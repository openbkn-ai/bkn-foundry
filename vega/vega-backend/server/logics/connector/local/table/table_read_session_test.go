// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package table

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type tableSessionConnectorMock struct {
	*vmock.MockTableConnector
	*vmock.MockTableReadSessionConnector
}

type earlyCloseRows struct {
	ctx        context.Context
	next       int
	closeErr   error
	blockAfter int
	onNext     func(int)
}

func (*earlyCloseRows) Columns() []string { return []string{"id"} }

func (r *earlyCloseRows) Next(values []driver.Value) error {
	if r.onNext != nil {
		r.onNext(r.next)
	}
	if r.blockAfter > 0 && r.next == r.blockAfter {
		select {
		case <-r.ctx.Done():
			return r.ctx.Err()
		case <-time.After(2 * time.Second):
			return errors.New("source read was not canceled")
		}
	}
	if r.next == 3 {
		return io.EOF
	}
	r.next++
	values[0] = int64(r.next)
	return nil
}

func (r *earlyCloseRows) Close() error {
	r.closeErr = r.ctx.Err()
	return nil
}

type earlyCloseDriver struct {
	driver.Connector
	driver.Conn
	rows *earlyCloseRows
}

func (d *earlyCloseDriver) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (*earlyCloseDriver) Close() error                                   { return nil }

func (d *earlyCloseDriver) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	d.rows.ctx = ctx
	return d.rows, nil
}

type earlyCloseConnector struct {
	interfaces.TableConnector
	interfaces.TableReadSessionConnector
	db *sql.DB
}

func (*earlyCloseConnector) SupportsReadTransaction() bool      { return false }
func (*earlyCloseConnector) MapType(string) string              { return interfaces.DataType_Integer }
func (*earlyCloseConnector) IsWallClockType(string) bool        { return false }
func (*earlyCloseConnector) ClassifyQueryError(err error) error { return err }

func (c *earlyCloseConnector) QueryContext(ctx context.Context, _ *sql.Tx, query string, args ...any) (*sql.Rows, error) {
	return c.db.QueryContext(ctx, query, args...)
}

func (*earlyCloseConnector) ScanQueryRow(rows *sql.Rows, columns []interfaces.ColumnInfo,
	options interfaces.QueryRowOptions) (map[string]any, error) {
	return scanTestQueryRow(rows, columns, options)
}

func scanTestQueryRow(rows *sql.Rows, columns []interfaces.ColumnInfo,
	options interfaces.QueryRowOptions) (map[string]any, error) {
	values := make([]any, len(columns))
	destinations := make([]any, len(values))
	for i := range values {
		destinations[i] = &values[i]
	}
	if err := rows.Scan(destinations...); err != nil {
		return nil, err
	}
	row := make(map[string]any, len(columns))
	for i, column := range columns {
		value := values[i]
		if data, ok := value.([]byte); ok {
			value = string(data)
		}
		row[column.Name] = value
	}
	if options.PreserveBinaryContent {
		for _, i := range options.BinaryColumns {
			row[columns[i].Name] = values[i]
		}
	}
	return row, nil
}

func (*tableSessionConnectorMock) SupportsReadTransaction() bool { return true }

func (*tableSessionConnectorMock) QueryContext(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Rows, error) {
	return tx.QueryContext(ctx, query, args...)
}

func (*tableSessionConnectorMock) QueryRowContext(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Row, error) {
	return tx.QueryRowContext(ctx, query, args...), nil
}

func testOpenReadSessionProjectionMetadata(t *testing.T, rawSQL bool) {
	t.Helper()
	ctx := t.Context()
	db, driver, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	const first = "2026-08-13 09:30:00.123456789"
	const second = "2026-08-13 09:30:00.123456790"
	stamp := time.Date(2026, time.August, 13, 9, 30, 0, 0, time.UTC)
	query := SQLStatement{Text: "SELECT event_time AS recorded_at, label, created_at, updated_at FROM events"}
	rows := sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("recorded_at").OfType("CHAR", ""),
		sqlmock.NewColumn("label").OfType("VARCHAR", ""),
		sqlmock.NewColumn("created_at").OfType("VARCHAR", ""),
		sqlmock.NewColumn("updated_at").OfType("DATETIME", time.Time{}).WithPrecisionAndScale(0, 3),
	).AddRow(first, first, "2026-08-13 09:30:00", stamp).AddRow(second, second, "2026-08-13 09:30:00", stamp)
	driver.ExpectBegin()
	driver.ExpectQuery(query.Text).WillReturnRows(rows).RowsWillBeClosed()
	driver.ExpectRollback()

	ctrl := gomock.NewController(t)
	connector := vmock.NewMockTableConnector(ctrl)
	reader := vmock.NewMockTableReadSessionConnector(ctrl)
	reader.EXPECT().BeginReadTx(ctx).
		DoAndReturn(func(txCtx context.Context) (*sql.Tx, error) { return db.BeginTx(txCtx, nil) })
	connector.EXPECT().MapType("CHAR").Return(interfaces.DataType_String)
	connector.EXPECT().MapType("VARCHAR").Return(interfaces.DataType_String).Times(2)
	connector.EXPECT().MapType("DATETIME").Return(interfaces.DataType_Datetime)
	connector.EXPECT().IsWallClockType(gomock.Any()).Return(false).Times(4)
	fields := map[string]*interfaces.Property{
		"recorded_at": {Name: "recorded_at", Type: interfaces.DataType_Datetime, OriginalType: "timestamp_ns",
			Attributes: map[string]any{"datetime_precision": 9}},
		"created_at": {Name: "created_at", Type: interfaces.DataType_Datetime, OriginalType: "datetime",
			Attributes: map[string]any{"datetime_precision": 0}},
		"updated_at": {Name: "updated_at", Type: interfaces.DataType_Datetime, OriginalType: "timestamp",
			Attributes: map[string]any{"datetime_precision": 6}},
	}
	if !rawSQL {
		fields["label"] = &interfaces.Property{Name: "label", Type: interfaces.DataType_String}
	}
	wantColumns := []interfaces.ColumnInfo{
		{Name: "recorded_at", Type: interfaces.DataType_Datetime, NativeType: "timestamp_ns", DatetimePrecision: new(9)},
		{Name: "label", Type: interfaces.DataType_String, NativeType: "VARCHAR"},
		{Name: "created_at", Type: interfaces.DataType_Datetime, NativeType: "datetime", DatetimePrecision: new(0)},
		{Name: "updated_at", Type: interfaces.DataType_Datetime, NativeType: "DATETIME", DatetimePrecision: new(3)},
	}
	reader.EXPECT().ScanQueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(rows *sql.Rows, columns []interfaces.ColumnInfo, options interfaces.QueryRowOptions) (map[string]any, error) {
			assert.Equal(t, rawSQL, options.RawSQL)
			assert.Equal(t, rawSQL, options.PreserveBinaryContent)
			assert.Equal(t, fields, options.Fields)
			assert.Equal(t, []int{0, 2, 3}, options.TemporalColumns)
			assert.Equal(t, []int{1}, options.NormalColumns)
			assert.Equal(t, []string{interfaces.DataType_String, interfaces.DataType_String, interfaces.DataType_String, interfaces.DataType_Datetime}, options.SourceColumnTypes)
			return scanTestQueryRow(rows, columns, options)
		}).Times(2)

	var resource *interfaces.Resource
	var params *interfaces.ResourceDataQueryParams
	if !rawSQL {
		resource = &interfaces.Resource{SchemaDefinition: []*interfaces.Property{fields["recorded_at"], fields["label"], fields["created_at"], fields["updated_at"]}}
		params = &interfaces.ResourceDataQueryParams{}
	}
	session, err := OpenReadSession(ctx, &tableSessionConnectorMock{connector, reader}, query, nil, resource, params, fields, 0)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	for i, value := range []string{first, second} {
		page, err := session.ReadPage(ctx, 1)
		require.NoError(t, err)
		assert.Equal(t, wantColumns, page.Columns)
		assert.Equal(t, []map[string]any{{"recorded_at": value, "label": value, "created_at": "2026-08-13 09:30:00", "updated_at": stamp}}, page.Entries)
		assert.Equal(t, i == 0, page.HasMore)
	}
	require.NoError(t, session.Close())
	require.NoError(t, driver.ExpectationsWereMet())
}

func TestOpenReadSession(t *testing.T) {
	t.Run("raw SQL", func(t *testing.T) {
		testOpenReadSessionRows(t, false, "first", "second")
	})
	t.Run("raw SQL with partial projection types", func(t *testing.T) {
		testOpenReadSessionProjectionMetadata(t, true)
	})
	t.Run("structured query with projection metadata", func(t *testing.T) {
		testOpenReadSessionProjectionMetadata(t, false)
	})
	t.Run("structured query", func(t *testing.T) {
		testOpenReadSessionRows(t, true, []byte("first"), []byte("second"))
	})
	t.Run("structured query timeout", func(t *testing.T) {
		for _, operation := range []string{"count", "first page"} {
			t.Run(operation, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					db, driver, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
					require.NoError(t, err)
					defer func() { _ = db.Close() }()
					driver.ExpectBegin()
					ctrl := gomock.NewController(t)
					readConnector := vmock.NewMockTableReadSessionConnector(ctrl)
					connector := &tableSessionConnectorMock{vmock.NewMockTableConnector(ctrl), readConnector}
					readConnector.EXPECT().BeginReadTx(gomock.Any()).
						DoAndReturn(func(ctx context.Context) (*sql.Tx, error) { return db.BeginTx(ctx, nil) })
					readConnector.EXPECT().ClassifyQueryError(sqlmock.ErrCancelled).Return(sqlmock.ErrCancelled)

					ctx := context.WithoutCancel(t.Context())
					query := SQLStatement{Text: "SELECT id"}
					count := SQLStatement{Text: "SELECT COUNT(*)"}
					params := &interfaces.ResourceDataQueryParams{Timeout: time.Second}
					session, err := OpenReadSession(ctx, connector, query, &count, &interfaces.Resource{}, params, nil, 0)
					require.NoError(t, err)
					defer func() { _ = session.Close() }()

					started := time.Now()
					if operation == "count" {
						driver.ExpectQuery(count.Text).WillDelayFor(2 * time.Second).
							WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
						driver.ExpectRollback()
						total, err := session.ReadTotal(ctx)
						assert.ErrorIs(t, err, sqlmock.ErrCancelled)
						assert.Nil(t, total)
					} else {
						driver.ExpectQuery(query.Text).WillDelayFor(2 * time.Second).WillReturnError(sqlmock.ErrCancelled)
						driver.ExpectRollback()
						page, err := session.ReadPage(ctx, 1)
						assert.ErrorIs(t, err, sqlmock.ErrCancelled)
						assert.Nil(t, page)
					}
					assert.Equal(t, time.Second, time.Since(started))
					driver.ExpectClose()
					require.NoError(t, session.Close())
					require.NoError(t, db.Close())
					require.NoError(t, driver.ExpectationsWereMet())
				})
			})
		}
	})
	t.Run("structured read errors use the connector classifier", func(t *testing.T) {
		ctx := t.Context()
		db, driver, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() {
			driver.ExpectClose()
			assert.NoError(t, db.Close())
		})
		driver.ExpectBegin()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		cause := errors.New("driver read error")
		query := SQLStatement{Text: "SELECT id FROM events"}
		column := sqlmock.NewColumn("id").OfType("BIGINT", int64(0))
		rows := sqlmock.NewRowsWithColumnDefinition(column).AddRow(1).RowError(0, cause)
		driver.ExpectQuery(query.Text).WillReturnRows(rows).RowsWillBeClosed()
		driver.ExpectRollback()

		ctrl := gomock.NewController(t)
		base := vmock.NewMockTableConnector(ctrl)
		sessionConnector := vmock.NewMockTableReadSessionConnector(ctrl)
		want := interfaces.NewSourceQueryInvalidParameterError(interfaces.SourceQueryInvalidParameterUnknownColumn, cause)
		gomock.InOrder(
			sessionConnector.EXPECT().BeginReadTx(ctx).Return(tx, nil),
			base.EXPECT().MapType("BIGINT").Return(interfaces.DataType_Integer),
			base.EXPECT().IsWallClockType("BIGINT").Return(false),
			sessionConnector.EXPECT().ClassifyQueryError(cause).Return(want),
		)
		session, err := OpenReadSession(ctx, &tableSessionConnectorMock{base, sessionConnector}, query, nil,
			&interfaces.Resource{}, &interfaces.ResourceDataQueryParams{}, nil, 0)
		require.NoError(t, err)
		defer func() { _ = session.Close() }()
		page, err := session.ReadPage(ctx, 1)
		assert.Nil(t, page)
		assert.ErrorIs(t, err, want)
		assert.ErrorIs(t, err, cause)
		require.NoError(t, session.Close())
		require.NoError(t, driver.ExpectationsWereMet())
	})
}

func TestTableReadSessionReadPage(t *testing.T) {
	t.Run("request cancellation during lookahead leaves the page readable", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		driver := &earlyCloseRows{onNext: func(previousRows int) {
			if previousRows == 1 {
				cancel()
			}
		}}
		db := sql.OpenDB(&earlyCloseDriver{rows: driver})
		defer func() { _ = db.Close() }()
		rows, err := db.QueryContext(context.WithoutCancel(ctx), "SELECT id")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		columns := []interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer}}
		session := &tableReadSession{
			connector:   &earlyCloseConnector{},
			rows:        rows,
			columns:     columns,
			scanOptions: PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{RawSQL: true}, nil),
		}

		page, err := session.ReadPage(ctx, 1)
		require.NoError(t, err)
		assert.ErrorIs(t, ctx.Err(), context.Canceled)
		assert.Equal(t, []map[string]any{{"id": int64(1)}}, page.Entries)
		assert.True(t, page.HasMore)
		require.NoError(t, rows.Err())
	})
	t.Run("date format error is reported when its row is emitted", func(t *testing.T) {
		value := time.Date(2026, 8, 13, 9, 30, 0, 123456789, time.UTC)
		db, driver, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		driver.ExpectQuery("SELECT at").WillReturnRows(sqlmock.NewRows([]string{"at"}).AddRow(value).AddRow("invalid"))
		rows, err := db.QueryContext(t.Context(), "SELECT at")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		reader := vmock.NewMockTableReadSessionConnector(gomock.NewController(t))
		columns := []interfaces.ColumnInfo{{Name: "at", Type: interfaces.DataType_Datetime}}
		options := PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{RawSQL: true}, nil)
		session := &tableReadSession{
			connector: &tableSessionConnectorMock{MockTableReadSessionConnector: reader},
			rows:      rows, columns: columns, scanOptions: options,
		}
		scan := func(rows *sql.Rows, columns []interfaces.ColumnInfo, _ interfaces.QueryRowOptions) (map[string]any, error) {
			var native any
			if err := rows.Scan(&native); err != nil {
				return nil, err
			}
			if stamp, ok := native.(time.Time); ok {
				return map[string]any{columns[0].Name: common.MillisTime{Time: stamp}}, nil
			}
			return nil, errors.New("invalid date-time result column")
		}
		reader.EXPECT().ScanQueryRow(rows, columns, options).DoAndReturn(scan)
		first, err := session.ReadPage(t.Context(), 1)
		require.NoError(t, err)
		assert.True(t, first.HasMore)
		require.Len(t, first.Entries, 1)
		instant, ok := first.Entries[0]["at"].(common.MillisTime)
		require.True(t, ok)
		assert.True(t, value.Equal(instant.Time))
		reader.EXPECT().ScanQueryRow(rows, columns, options).DoAndReturn(scan)
		reader.EXPECT().ClassifyQueryError(gomock.Any()).DoAndReturn(func(err error) error { return err })
		next, err := session.ReadPage(t.Context(), 1)
		assert.ErrorContains(t, err, "date-time result column")
		assert.Nil(t, next)
		require.NoError(t, rows.Err())
		require.NoError(t, driver.ExpectationsWereMet())
	})
	t.Run("structured continuation gets its own timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rows := &earlyCloseRows{blockAfter: 2}
			db := sql.OpenDB(&earlyCloseDriver{rows: rows})
			defer func() { _ = db.Close() }()
			requestCtx, cancel := context.WithCancel(t.Context())
			ctx := context.WithoutCancel(requestCtx)
			defer cancel()
			session, err := OpenReadSession(ctx, &earlyCloseConnector{db: db}, SQLStatement{Text: "SELECT id"},
				nil, &interfaces.Resource{}, &interfaces.ResourceDataQueryParams{Timeout: time.Second}, nil, 0)
			require.NoError(t, err)
			defer func() { _ = session.Close() }()

			first, err := session.ReadPage(ctx, 1)
			require.NoError(t, err)
			require.True(t, first.HasMore)
			assert.Equal(t, []map[string]any{{"id": int64(1)}}, first.Entries)
			cancel()
			time.Sleep(2 * time.Second)
			assert.NoError(t, rows.ctx.Err())

			started := time.Now()
			page, err := session.ReadPage(context.WithoutCancel(t.Context()), 1)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Nil(t, page)
			assert.Equal(t, time.Second, time.Since(started))
			require.NoError(t, session.Close())
			assert.ErrorIs(t, rows.closeErr, context.Canceled)
		})
	})
}

func TestTableReadSessionEarlyCloseCancelsQuery(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Minute} {
		t.Run(timeout.String(), func(t *testing.T) {
			rows := &earlyCloseRows{}
			db := sql.OpenDB(&earlyCloseDriver{rows: rows})
			defer func() { _ = db.Close() }()
			ctx := context.WithoutCancel(t.Context())
			session, err := OpenReadSession(ctx, &earlyCloseConnector{db: db}, SQLStatement{Text: "SELECT id"},
				nil, nil, nil, nil, timeout)
			require.NoError(t, err)
			defer func() { _ = session.Close() }()

			page, err := session.ReadPage(ctx, 1)
			require.NoError(t, err)
			require.True(t, page.HasMore)
			require.NoError(t, session.Close())
			assert.ErrorIs(t, rows.closeErr, context.Canceled)
		})
	}
}

func testOpenReadSessionRows(t *testing.T, structured bool, first, second any) {
	t.Helper()
	ctx := t.Context()
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	readCtx := context.WithoutCancel(requestCtx)
	db, driver, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() {
		driver.ExpectClose()
		assert.NoError(t, db.Close())
	})
	driver.ExpectBegin()
	query := SQLStatement{Text: "SELECT label FROM events"}
	count := SQLStatement{Text: "SELECT COUNT(*) FROM events"}

	ctrl := gomock.NewController(t)
	connector := vmock.NewMockTableConnector(ctrl)
	readConnector := vmock.NewMockTableReadSessionConnector(ctrl)
	columns := []interfaces.ColumnInfo{{Name: "label", Type: interfaces.DataType_Text, NativeType: "TEXT"}}
	gomock.InOrder(
		readConnector.EXPECT().BeginReadTx(readCtx).
			DoAndReturn(func(txCtx context.Context) (*sql.Tx, error) { return db.BeginTx(txCtx, nil) }),
		connector.EXPECT().MapType("TEXT").Return(interfaces.DataType_Text),
		connector.EXPECT().IsWallClockType("TEXT").Return(false),
	)
	var resource *interfaces.Resource
	var params *interfaces.ResourceDataQueryParams
	if structured {
		resource = &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
			{Name: "label", Type: interfaces.DataType_Binary, OriginalType: "bytea"},
		}}
		binaryMode := interfaces.BinaryModeContent
		params = &interfaces.ResourceDataQueryParams{BinaryMode: &binaryMode}
	}
	var firstIndexes *interfaces.QueryRowColumnIndexes
	readConnector.EXPECT().ScanQueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(rows *sql.Rows, columns []interfaces.ColumnInfo, options interfaces.QueryRowOptions) (map[string]any, error) {
			require.NotNil(t, options.QueryRowColumnIndexes)
			if firstIndexes == nil {
				firstIndexes = options.QueryRowColumnIndexes
			} else {
				assert.Same(t, firstIndexes, options.QueryRowColumnIndexes)
			}
			return scanTestQueryRow(rows, columns, options)
		}).Times(2)

	sessionConnector := &tableSessionConnectorMock{connector, readConnector}
	session, err := OpenReadSession(readCtx, sessionConnector, query, &count, resource, params, nil, 0)
	cancelRequest()
	require.NoError(t, err)
	require.NoError(t, driver.ExpectationsWereMet())
	defer func() { _ = session.Close() }()
	driver.ExpectQuery(count.Text).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0)).RowsWillBeClosed()
	total, err := session.ReadTotal(readCtx)
	require.NoError(t, err)
	require.NotNil(t, total)
	assert.Zero(t, *total)
	cached, err := session.ReadTotal(ctx)
	require.NoError(t, err)
	assert.Equal(t, total, cached)
	require.NoError(t, driver.ExpectationsWereMet())

	column := sqlmock.NewColumn("label").OfType("TEXT", "")
	rows := sqlmock.NewRowsWithColumnDefinition(column).AddRow([]byte("first")).AddRow([]byte("second"))
	driver.ExpectQuery(query.Text).WillReturnRows(rows).RowsWillBeClosed()
	driver.ExpectRollback()
	firstPageCtx, cancelFirstPage := context.WithCancel(ctx)
	cancelFirstPage()
	page, err := session.ReadPage(context.WithoutCancel(firstPageCtx), 1)
	require.NoError(t, err)
	if structured {
		columns[0].Type = interfaces.DataType_Binary
	}
	assert.Equal(t, columns, page.Columns)
	assert.Equal(t, []map[string]any{{"label": first}}, page.Entries)
	require.NotNil(t, page.TotalCount)
	assert.Zero(t, *page.TotalCount)
	assert.True(t, page.HasMore)
	last, err := session.ReadPage(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"label": second}}, last.Entries)
	assert.False(t, last.HasMore)
	require.NoError(t, session.Close())
	_, err = session.ReadPage(ctx, 1)
	require.ErrorIs(t, err, sql.ErrTxDone)
	require.NoError(t, driver.ExpectationsWereMet())
}

func TestDescribeSQLRows(t *testing.T) {
	ctrl := gomock.NewController(t)
	connector := vmock.NewMockTableConnector(ctrl)
	connector.EXPECT().MapType("NUMERIC").Return(interfaces.DataType_Decimal).Times(4)
	connector.EXPECT().IsWallClockType("NUMERIC").Return(false).Times(4)
	connector.EXPECT().DecimalSize(gomock.Any()).DoAndReturn((*sql.ColumnType).DecimalSize).Times(4)
	connector.EXPECT().MapType("DATETIME").Return(interfaces.DataType_Datetime)
	connector.EXPECT().IsWallClockType("DATETIME").Return(true)
	connector.EXPECT().MapType("TIME").Return(interfaces.DataType_Time)
	connector.EXPECT().IsWallClockType("TIME").Return(false)
	connector.EXPECT().MapType("TIMESTAMP").Return(interfaces.DataType_Timestamp).Times(5)
	connector.EXPECT().IsWallClockType("TIMESTAMP").Return(false).Times(5)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("amount").OfType("NUMERIC", "").WithPrecisionAndScale(12, 2),
		sqlmock.NewColumn("whole").OfType("NUMERIC", "").WithPrecisionAndScale(12, 0),
		sqlmock.NewColumn("rounded").OfType("NUMERIC", "").WithPrecisionAndScale(10, -2),
		sqlmock.NewColumn("unbounded").OfType("NUMERIC", ""),
		sqlmock.NewColumn("recorded_at").OfType("DATETIME", time.Time{}).WithPrecisionAndScale(6, 6),
		sqlmock.NewColumn("opened_at").OfType("TIME", "").WithPrecisionAndScale(3, 3),
		sqlmock.NewColumn("observed_at").OfType("TIMESTAMP", time.Time{}).WithPrecisionAndScale(0, 9),
		sqlmock.NewColumn("whole_seconds").OfType("TIMESTAMP", time.Time{}).WithPrecisionAndScale(0, 0),
		sqlmock.NewColumn("unknown").OfType("TIMESTAMP", time.Time{}),
		sqlmock.NewColumn("negative").OfType("TIMESTAMP", time.Time{}).WithPrecisionAndScale(0, -1),
		sqlmock.NewColumn("invalid").OfType("TIMESTAMP", time.Time{}).WithPrecisionAndScale(0, 31),
	))
	rows, err := db.QueryContext(t.Context(), "SELECT * FROM orders")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })

	columns, err := DescribeSQLRows(rows, connector)
	require.NoError(t, err)
	assert.Equal(t, []interfaces.ColumnInfo{
		{Name: "amount", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC", NumPrecision: 12, NumScale: 2},
		{Name: "whole", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC", NumPrecision: 12, NumScale: 0},
		{Name: "rounded", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC", NumPrecision: 10, NumScale: -2},
		{Name: "unbounded", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC"},
		{Name: "recorded_at", Type: interfaces.DataType_Datetime, NativeType: "DATETIME", DatetimePrecision: new(6), WallClock: true},
		{Name: "opened_at", Type: interfaces.DataType_Time, NativeType: "TIME", DatetimePrecision: new(3)},
		{Name: "observed_at", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMP", DatetimePrecision: new(9)},
		{Name: "whole_seconds", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMP", DatetimePrecision: new(0)},
		{Name: "unknown", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMP"},
		{Name: "negative", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMP"},
		{Name: "invalid", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMP"},
	}, columns)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStructuredResultFields(t *testing.T) {
	schema := []*interfaces.Property{
		{Name: "category", Type: interfaces.DataType_String},
		{Name: "created", Type: interfaces.DataType_Datetime},
		{Name: "total", Type: interfaces.DataType_Decimal},
	}
	resource := &interfaces.Resource{SchemaDefinition: schema}

	detail := StructuredResultFields(resource, &interfaces.ResourceDataQueryParams{OutputFields: []string{"total"}})
	require.Equal(t, map[string]*interfaces.Property{"total": schema[2]}, detail)
	assert.NotSame(t, schema[2], detail["total"])

	grouped := StructuredResultFields(resource, &interfaces.ResourceDataQueryParams{
		Aggregation: &interfaces.Aggregation{Aggr: "count", Property: "*", Alias: "total"},
		GroupBy: []*interfaces.GroupByItem{
			{Property: "category"},
			{Property: "created", CalendarInterval: interfaces.CALENDAR_UNIT_MONTH},
		},
	})
	assert.Equal(t, map[string]*interfaces.Property{"category": schema[0]}, grouped)
}
