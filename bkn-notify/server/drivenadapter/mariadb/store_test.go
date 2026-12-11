// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package mariadb

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

func TestDSN(t *testing.T) {
	dsn := Config{Host: "db", Port: 3330, User: "u", Password: "p@ss:word", Database: "openbkn"}.DSN()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// clientFoundRows would count a duplicate as written; the publish insert
	// relies on it being off.
	if cfg.ClientFoundRows || !cfg.ParseTime || cfg.Loc != time.UTC || cfg.Addr != "db:3330" ||
		cfg.Passwd != "p@ss:word" || cfg.DBName != "openbkn" {
		t.Fatalf("dsn %s parsed as %+v", dsn, cfg)
	}
}

func TestRetryable(t *testing.T) {
	cases := map[error]bool{
		&mysql.MySQLError{Number: errDeadlock}:                          true,
		fmt.Errorf("close: %w", &mysql.MySQLError{Number: errDeadlock}): true,
		&mysql.MySQLError{Number: errLockWaitTimeout}:                   true,
		&mysql.MySQLError{Number: 1062}:                                 false,
		errors.New("deadlock"):                                          false,
		nil:                                                             false,
	}
	for err, want := range cases {
		if got := retryable(err); got != want {
			t.Errorf("retryable(%v) = %v, want %v", err, got, want)
		}
	}
}

func TestSelectRows(t *testing.T) {
	q, args := selectRows("Q", []any{"r"}, entitySelection(nil, 9))
	if q != "Q AND id <= ?" || len(args) != 2 {
		t.Fatalf("until: %s %v", q, args)
	}
	q, args = selectRows("Q", []any{"r"}, entitySelection([]uint64{1, 2}, 0))
	if q != "Q AND id IN (?, ?)" || len(args) != 3 {
		t.Fatalf("ids: %s %v", q, args)
	}
	if q, _ = selectRows("Q", nil, entitySelection(nil, 0)); q != "Q" {
		t.Fatalf("all: %s", q)
	}
}

func entitySelection(ids []uint64, until uint64) entity.Selection {
	return entity.Selection{IDs: ids, UntilID: until, All: len(ids) == 0}
}
