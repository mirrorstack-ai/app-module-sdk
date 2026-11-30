package testutil

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mirrorstack-ai/app-module-sdk/db"
)

// NonRepeatable marks a migration the fake refuses to run twice: it answers
// 42710 the second time the same SQL executes, as an ADD CONSTRAINT with no
// preceding DROP does over an existing table.
const NonRepeatable = "NONREPEATABLE"

// FakeLedgerDB models just enough Postgres for the migration ledger (the table,
// rollback on error, migrations counting their executions). The real-Postgres
// proof is internal/core's integration test.
type FakeLedgerDB struct {
	Table bool            // the ledger table exists
	Rows  map[string]bool // ledger version -> baseline flag
	Ran   map[string]int  // migration SQL -> successful executions
	Log   []string        // every migration/down SQL executed, in order
}

func NewFakeLedgerDB() *FakeLedgerDB {
	return &FakeLedgerDB{Rows: map[string]bool{}, Ran: map[string]int{}}
}

// RunTx is a migration.TxRunner. It does not roll back: every failure the
// ledger code can hit happens before it writes the row.
func (f *FakeLedgerDB) RunTx(_ context.Context, fn func(q db.Querier) error) error { return fn(f) }

func (f *FakeLedgerDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "CREATE TABLE IF NOT EXISTS __MODULE_ID___migration_ledger"):
		f.Table = true
	case strings.HasPrefix(sql, "SELECT pg_advisory_xact_lock"):
	case strings.Contains(sql, "INSERT INTO __MODULE_ID___migration_ledger"):
		if !f.Table {
			return pgconn.CommandTag{}, &pgconn.PgError{Code: "42P01"}
		}
		if _, ok := f.Rows[args[0].(string)]; !ok {
			f.Rows[args[0].(string)] = strings.Contains(sql, "true")
		}
	case strings.Contains(sql, "DELETE FROM __MODULE_ID___migration_ledger"):
		delete(f.Rows, args[0].(string))
	default:
		if strings.Contains(sql, NonRepeatable) && f.Ran[sql] > 0 {
			return pgconn.CommandTag{}, &pgconn.PgError{Code: "42710", Message: "constraint exists: SECRET-ROW-TEXT"}
		}
		f.Ran[sql]++
		f.Log = append(f.Log, sql)
	}
	return pgconn.CommandTag{}, nil
}

func (f *FakeLedgerDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("FakeLedgerDB: Query is not modelled")
}

func (f *FakeLedgerDB) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	_, ok := f.Rows[args[0].(string)]
	return fakeRow{recorded: ok, noTable: !f.Table}
}

type fakeRow struct{ recorded, noTable bool }

func (r fakeRow) Scan(dest ...any) error {
	if r.noTable {
		return &pgconn.PgError{Code: "42P01"}
	}
	*dest[0].(*bool) = r.recorded
	return nil
}
