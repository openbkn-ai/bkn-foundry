// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package mariadb stores notifications in the shared openbkn database. The
// tables come from migrations/bkn-notify; this package never changes them.
package mariadb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

const (
	notificationTable = "bkn_notify_notification"
	keyTable          = "bkn_notify_key"

	columns = "id, recipient_id, source, kind, dedup_key, params, fallback_title, link, actions, " +
		"todo_reminder, created_at, seen_at, read_at, closed_at, deleted_at, expire_at"

	// MySQL error numbers after which a whole transaction is run again once.
	errDeadlock        = 1213
	errLockWaitTimeout = 1205
)

// Config is how to reach the database.
type Config struct {
	Host         string
	Port         int
	User         string
	Password     string
	Database     string
	MaxOpenConns int
}

// DSN returns the driver's connection string. Times are read and written in
// UTC. clientFoundRows stays off: the publish insert tells new rows from
// duplicates by the affected-row count, which that option would break.
func (c Config) DSN() string {
	cfg := mysql.NewConfig()
	cfg.User = c.User
	cfg.Passwd = c.Password
	cfg.Net = "tcp"
	cfg.Addr = fmt.Sprintf("%s:%d", c.Host, c.Port)
	cfg.DBName = c.Database
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.ClientFoundRows = false
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	return cfg.FormatDSN()
}

// Open connects to the database and checks that it answers.
func Open(ctx context.Context, c Config) (*sql.DB, error) {
	db, err := sql.Open("mysql", c.DSN())
	if err != nil {
		return nil, err
	}
	if c.MaxOpenConns > 0 {
		db.SetMaxOpenConns(c.MaxOpenConns)
		db.SetMaxIdleConns(c.MaxOpenConns)
	}
	db.SetConnMaxLifetime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return db, nil
}

// Store implements driven.Store on MariaDB.
type Store struct {
	db *sql.DB
}

var _ driven.Store = (*Store)(nil)

// New returns a store on an open database.
func New(db *sql.DB) *Store { return &Store{db: db} }

// Ping reports whether the database answers, for the readiness probe.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// retryable reports a deadlock or a lock wait timeout. InnoDB rolls back the
// whole transaction on a deadlock, so the caller runs it again from the start.
func retryable(err error) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && (myErr.Number == errDeadlock || myErr.Number == errLockWaitTimeout)
}

// inTx runs fn in one READ COMMITTED transaction, and runs it again once after
// a deadlock or lock wait timeout.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	err := s.tryTx(ctx, fn)
	if retryable(err) {
		err = s.tryTx(ctx, fn)
	}
	return err
}

func (s *Store) tryTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// exec runs one write statement on its own and counts the rows it changed. A
// single statement can still deadlock with a close that locks the same rows in
// another order, so it is retried once as well.
func (s *Store) exec(ctx context.Context, query string, args ...any) (int64, error) {
	var changed int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		return err
	})
	return changed, err
}

// WithKey locks the key record and runs fn while holding the lock.
//
// Race: a publish that reads "not closed" and a close whose UPDATE cannot see
// the publish's uncommitted rows would leave a reminder unread for good.
// Scope: the one bkn_notify_key row of (source, dedup_key). Order: that row
// first, then the key's notification rows, in both publish and close.
// Acquired by the upsert's exclusive lock; released at commit or rollback.
// Whoever comes second waits for the row and, at READ COMMITTED, then sees
// what the first committed. The read of closed_at needs no FOR UPDATE: the
// transaction already holds the row's exclusive lock, so no other version of
// it can be newer than the one a plain read returns.
func (s *Store) WithKey(ctx context.Context, lock driven.KeyLock, fn func(driven.KeyTx) error) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO "+keyTable+" (source, dedup_key, closed_at, expire_at) VALUES (?, ?, ?, ?) "+
				"ON DUPLICATE KEY UPDATE expire_at = GREATEST(expire_at, VALUES(expire_at)), "+
				"closed_at = COALESCE(closed_at, VALUES(closed_at))",
			lock.Source, lock.DedupKey, nullTime(lock.CloseAt), lock.ExpireAt); err != nil {
			return fmt.Errorf("lock dedup key: %w", err)
		}
		var closedAt sql.NullTime
		if err := tx.QueryRowContext(ctx,
			"SELECT closed_at FROM "+keyTable+" WHERE source = ? AND dedup_key = ?",
			lock.Source, lock.DedupKey).Scan(&closedAt); err != nil {
			return fmt.Errorf("read dedup key: %w", err)
		}
		return fn(&keyTx{tx: tx, source: lock.Source, key: lock.DedupKey, closedAt: timePtr(closedAt)})
	})
}

type keyTx struct {
	tx       *sql.Tx
	source   string
	key      string
	closedAt *time.Time
}

func (k *keyTx) ClosedAt() *time.Time { return k.closedAt }

// Insert writes the notifications in one statement. A recipient that already
// has the key keeps its row: "id = id" changes nothing, so the driver counts
// that row as 0 affected and each new row as 1.
func (k *keyTx) Insert(ctx context.Context, notifications []entity.Notification) (int, error) {
	if len(notifications) == 0 {
		return 0, nil
	}
	const row = "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	var query strings.Builder
	query.WriteString("INSERT INTO " + notificationTable + " (recipient_id, source, kind, dedup_key, params, " +
		"fallback_title, link, actions, todo_reminder, created_at, seen_at, read_at, closed_at, deleted_at, expire_at) VALUES ")
	args := make([]any, 0, len(notifications)*15)
	for i, n := range notifications {
		if i > 0 {
			query.WriteString(", ")
		}
		query.WriteString(row)
		params, err := encodeParams(n.Params)
		if err != nil {
			return 0, err
		}
		actions, err := encodeActions(n.Actions)
		if err != nil {
			return 0, err
		}
		args = append(args, n.RecipientID, n.Source, n.Kind, n.DedupKey, params, n.FallbackTitle,
			nullString(n.Link), actions, n.TodoReminder, n.CreatedAt, nullTime(n.SeenAt), nullTime(n.ReadAt),
			nullTime(n.ClosedAt), nullTime(n.DeletedAt), n.ExpireAt)
	}
	query.WriteString(" ON DUPLICATE KEY UPDATE id = id")
	result, err := k.tx.ExecContext(ctx, query.String(), args...)
	if err != nil {
		return 0, fmt.Errorf("insert notifications: %w", err)
	}
	created, err := result.RowsAffected()
	return int(created), err
}

// Close marks the key's open notifications seen, read and closed, for every
// recipient or only the given ones.
func (k *keyTx) Close(ctx context.Context, recipients []string, now time.Time) (int64, error) {
	query := "UPDATE " + notificationTable + " SET seen_at = COALESCE(seen_at, ?), read_at = COALESCE(read_at, ?), " +
		"closed_at = ? WHERE source = ? AND dedup_key = ? AND closed_at IS NULL"
	args := []any{now, now, now, k.source, k.key}
	if len(recipients) > 0 {
		query += " AND recipient_id IN (" + placeholders(len(recipients)) + ")"
		for _, r := range recipients {
			args = append(args, r)
		}
	}
	result, err := k.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("close notifications: %w", err)
	}
	return result.RowsAffected()
}

// viewCondition is the WHERE clause, after the recipient, of each list filter.
func viewCondition(filter entity.Filter) string {
	switch filter {
	case entity.FilterTrash:
		return " AND deleted_at IS NOT NULL"
	case entity.FilterUnread:
		return " AND read_at IS NULL AND deleted_at IS NULL"
	default:
		return " AND deleted_at IS NULL"
	}
}

// searchCondition is the WHERE clause, after the view, of the search. Params
// are stored as a JSON object: JSON_TABLE gives each value decoded, as one
// row, so the keyword is looked for in each value on its own, never in the
// quotes, separators or escapes of the stored text, across two values or in
// a key. Both sides are lowered in SQL, by the same mapping.
func searchCondition(query entity.ListQuery) (string, []any) {
	var where string
	var args []any
	if query.Source != "" {
		where += " AND source = ?"
		args = append(args, query.Source)
	}
	if query.Keyword != "" {
		pattern := lower("CONVERT(? USING utf8mb4)")
		where += " AND (" + lower("fallback_title") + " LIKE " + pattern + " ESCAPE '!'" +
			" OR EXISTS (SELECT 1 FROM JSON_TABLE(params, '$.*'" +
			" COLUMNS (v TEXT CHARACTER SET utf8mb4 PATH '$')) AS param" +
			" WHERE " + lower("param.v") + " LIKE " + pattern + " ESCAPE '!'))"
		keyword := likeContains(query.Keyword)
		args = append(args, keyword, keyword)
	}
	return where, args
}

// lower is the SQL of the utf8mb4 text expr in lower case, to compare as
// bytes. It lowers by the Unicode 14 mappings of the uca1400 collations,
// which agree with Go's unicode.ToLower, and so the memory store, on every
// character Unicode 14 has; plain LOWER follows the operand's collation, and
// on utf8mb4_bin, as fallback_title, leaves "ẞ" and every letter beyond the
// BMP as they are. Comparing as bytes keeps LIKE from ignoring accents, as
// the _ci collation a JSON_TABLE column gets by default would.
//
// The uca1400 collations need MariaDB 10.10 or later, the database
// bkn-notify supports; a MySQL server or an older MariaDB has none, and every
// search there fails with an unknown collation. NOTIFY_DB_TYPE MySQL is only
// a compatibility label and does not change this.
func lower(expr string) string {
	return "LOWER(" + expr + " COLLATE utf8mb4_uca1400_as_cs) COLLATE utf8mb4_bin"
}

// likeContains is the LIKE pattern, with ! as the escape character, of text
// containing s literally.
func likeContains(s string) string {
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s) + "%"
}

// List reads one page in descending id order, one row more than the page to
// learn whether another page follows.
func (s *Store) List(ctx context.Context, recipient string, query entity.ListQuery) (entity.Page, error) {
	search, searchArgs := searchCondition(query)
	where := " WHERE recipient_id = ?" + viewCondition(query.Filter) + search
	args := append([]any{recipient}, searchArgs...)
	var page entity.Page
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+notificationTable+where, args...).
		Scan(&page.Total); err != nil {
		return entity.Page{}, fmt.Errorf("count notifications: %w", err)
	}
	if query.Before != 0 {
		where += " AND id < ?"
		args = append(args, query.Before)
	}
	args = append(args, query.Limit+1)
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+columns+" FROM "+notificationTable+where+" ORDER BY id DESC LIMIT ?", args...)
	if err != nil {
		return entity.Page{}, fmt.Errorf("list notifications: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return entity.Page{}, err
		}
		page.Entries = append(page.Entries, n)
	}
	if err := rows.Err(); err != nil {
		return entity.Page{}, fmt.Errorf("list notifications: %w", err)
	}
	if len(page.Entries) > query.Limit {
		page.Entries = page.Entries[:query.Limit]
		page.Next = page.Entries[query.Limit-1].ID
	}
	return page, nil
}

// Counts counts unseen and unread notifications, each up to limit, so a user
// with many unread notifications does not make every poll scan all of them.
func (s *Store) Counts(ctx context.Context, recipient string, limit int) (entity.Summary, error) {
	var summary entity.Summary
	err := s.db.QueryRowContext(ctx,
		"SELECT "+
			"(SELECT COUNT(*) FROM (SELECT 1 FROM "+notificationTable+" WHERE recipient_id = ? AND seen_at IS NULL "+
			"AND deleted_at IS NULL AND todo_reminder = 0 LIMIT ?) unseen), "+
			"(SELECT COUNT(*) FROM (SELECT 1 FROM "+notificationTable+" WHERE recipient_id = ? AND read_at IS NULL "+
			"AND deleted_at IS NULL LIMIT ?) unread)",
		recipient, limit, recipient, limit).Scan(&summary.Unseen, &summary.Unread)
	if err != nil {
		return entity.Summary{}, fmt.Errorf("count unseen and unread: %w", err)
	}
	return summary, nil
}

func (s *Store) MarkSeen(ctx context.Context, recipient string, untilID uint64, now time.Time) (int64, error) {
	return s.exec(ctx, "UPDATE "+notificationTable+" SET seen_at = ? "+
		"WHERE recipient_id = ? AND id <= ? AND seen_at IS NULL AND deleted_at IS NULL",
		now, recipient, untilID)
}

func (s *Store) MarkRead(ctx context.Context, recipient string, selection entity.Selection, now time.Time) (int64, error) {
	query := "UPDATE " + notificationTable + " SET read_at = ?, seen_at = COALESCE(seen_at, ?) " +
		"WHERE recipient_id = ? AND read_at IS NULL AND deleted_at IS NULL"
	args := []any{now, now, recipient}
	query, args = selectRows(query, args, selection)
	return s.exec(ctx, query, args...)
}

func (s *Store) MarkUnread(ctx context.Context, recipient string, ids []uint64) (int64, error) {
	query := "UPDATE " + notificationTable + " SET read_at = NULL " +
		"WHERE recipient_id = ? AND read_at IS NOT NULL AND closed_at IS NULL AND deleted_at IS NULL"
	query, args := selectRows(query, []any{recipient}, entity.Selection{IDs: ids})
	return s.exec(ctx, query, args...)
}

func (s *Store) Delete(ctx context.Context, recipient string, ids []uint64, now, expireAt time.Time) (int64, error) {
	query := "UPDATE " + notificationTable + " SET deleted_at = ?, seen_at = COALESCE(seen_at, ?), expire_at = ? " +
		"WHERE recipient_id = ? AND deleted_at IS NULL"
	query, args := selectRows(query, []any{now, now, expireAt, recipient}, entity.Selection{IDs: ids})
	return s.exec(ctx, query, args...)
}

// Restore keeps a restored notification until the later of its original
// expiry (created_at plus retention) and minExpireAt.
func (s *Store) Restore(ctx context.Context, recipient string, ids []uint64, retention time.Duration, minExpireAt time.Time) (int64, error) {
	query := "UPDATE " + notificationTable + " SET deleted_at = NULL, " +
		"expire_at = GREATEST(created_at + INTERVAL ? MICROSECOND, ?) " +
		"WHERE recipient_id = ? AND deleted_at IS NOT NULL"
	query, args := selectRows(query, []any{retention.Microseconds(), minExpireAt, recipient}, entity.Selection{IDs: ids})
	return s.exec(ctx, query, args...)
}

func (s *Store) Purge(ctx context.Context, recipient string, selection entity.Selection) (int64, error) {
	query := "DELETE FROM " + notificationTable + " WHERE recipient_id = ? AND deleted_at IS NOT NULL"
	query, args := selectRows(query, []any{recipient}, selection)
	return s.exec(ctx, query, args...)
}

// DeleteExpired deletes up to batch expired rows from each table, oldest
// first, so the statement deletes the same rows under statement replication.
func (s *Store) DeleteExpired(ctx context.Context, now time.Time, batch int) (entity.CleanResult, error) {
	var result entity.CleanResult
	var err error
	result.Notifications, err = s.exec(ctx,
		"DELETE FROM "+notificationTable+" WHERE expire_at < ? ORDER BY expire_at LIMIT ?", now, batch)
	if err != nil {
		return result, fmt.Errorf("delete expired notifications: %w", err)
	}
	result.Keys, err = s.exec(ctx,
		"DELETE FROM "+keyTable+" WHERE expire_at < ? ORDER BY expire_at LIMIT ?", now, batch)
	if err != nil {
		return result, fmt.Errorf("delete expired dedup keys: %w", err)
	}
	return result, nil
}

// selectRows appends the selection to a statement on one recipient's rows:
// the listed ids, every row up to UntilID, or every row.
func selectRows(query string, args []any, selection entity.Selection) (string, []any) {
	switch {
	case len(selection.IDs) > 0:
		query += " AND id IN (" + placeholders(len(selection.IDs)) + ")"
		for _, id := range selection.IDs {
			args = append(args, id)
		}
	case selection.UntilID != 0:
		query += " AND id <= ?"
		args = append(args, selection.UntilID)
	}
	return query, args
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

type scanner interface{ Scan(...any) error }

func scanNotification(row scanner) (entity.Notification, error) {
	var (
		n                                   entity.Notification
		params                              string
		link, actions                       sql.NullString
		seenAt, readAt, closedAt, deletedAt sql.NullTime
	)
	if err := row.Scan(&n.ID, &n.RecipientID, &n.Source, &n.Kind, &n.DedupKey, &params, &n.FallbackTitle,
		&link, &actions, &n.TodoReminder, &n.CreatedAt, &seenAt, &readAt, &closedAt, &deletedAt, &n.ExpireAt); err != nil {
		return entity.Notification{}, fmt.Errorf("scan notification: %w", err)
	}
	if err := json.Unmarshal([]byte(params), &n.Params); err != nil {
		return entity.Notification{}, fmt.Errorf("decode params of notification %d: %w", n.ID, err)
	}
	if actions.Valid && actions.String != "" {
		if err := json.Unmarshal([]byte(actions.String), &n.Actions); err != nil {
			return entity.Notification{}, fmt.Errorf("decode actions of notification %d: %w", n.ID, err)
		}
	}
	n.Link = link.String
	n.SeenAt, n.ReadAt, n.ClosedAt, n.DeletedAt = timePtr(seenAt), timePtr(readAt), timePtr(closedAt), timePtr(deletedAt)
	return n, nil
}

func encodeParams(params map[string]string) (string, error) {
	if params == nil {
		params = map[string]string{}
	}
	encoded, err := json.Marshal(params)
	return string(encoded), err
}

func encodeActions(actions []entity.Action) (sql.NullString, error) {
	if len(actions) == 0 {
		return sql.NullString{}, nil
	}
	encoded, err := json.Marshal(actions)
	return sql.NullString{String: string(encoded), Valid: true}, err
}

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *t, Valid: true}
}

func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	at := t.Time.UTC()
	return &at
}
