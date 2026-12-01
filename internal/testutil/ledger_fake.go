package testutil

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mirrorstack-ai/app-module-sdk/db"
)

// NonRepeatable marks a migration the fake refuses to run twice: it answers
// 42710 the second time the same SQL executes, as an ADD CONSTRAINT with no
// preceding DROP does over an existing table.
const NonRepeatable = "NONREPEATABLE"

// UndefinedColumn marks a migration the fake always refuses with 42703, as an
// index on a column a later migration renamed does: on a pre-ledger app the SDK
// adopts it (the kept tables are past it), anywhere else it stays fatal.
const UndefinedColumn = "UNDEFCOL"

// SyntaxError marks a migration the fake always refuses with 42601: a real
// defect no pre-ledger state excuses, which the SDK must never adopt.
const SyntaxError = "SYNTAXERR"

// FakeLedgerDB models just enough Postgres for the migration ledger (the table,
// rollback on error, migrations counting their executions). The real-Postgres
// proof is internal/core's integration test.
type FakeLedgerDB struct {
	Table  bool            // the ledger table exists
	Tables bool            // the module already owns tables here (kept by an uninstall)
	Rows   map[string]bool // ledger version -> baseline flag
	Ran    map[string]int  // migration SQL -> successful executions
	Log    []string        // every migration/down SQL executed, in order
}

func NewFakeLedgerDB() *FakeLedgerDB {
	return &FakeLedgerDB{Rows: map[string]bool{}, Ran: map[string]int{}}
}

// RunTx is a migration.TxRunner. A failed fn is rolled back whole (ledger table,
// rows, execution counts, log), as a Postgres transaction would, so a test can
// see that a migration and its ledger row stand or fall together.
func (f *FakeLedgerDB) RunTx(_ context.Context, fn func(q db.Querier) error) error {
	table, rows, ran, log := f.Table, maps.Clone(f.Rows), maps.Clone(f.Ran), slices.Clone(f.Log)
	if err := fn(f); err != nil {
		f.Table, f.Rows, f.Ran, f.Log = table, rows, ran, log
		return err
	}
	return nil
}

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
		if strings.Contains(sql, SyntaxError) {
			return pgconn.CommandTag{}, &pgconn.PgError{Code: "42601", Message: "syntax: SECRET-ROW-TEXT"}
		}
		if strings.Contains(sql, UndefinedColumn) {
			return pgconn.CommandTag{}, &pgconn.PgError{Code: "42703", Message: "no column: SECRET-ROW-TEXT"}
		}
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
	if len(args) == 0 { // the pre-ledger probe: an empty ledger beside the module's own tables
		return fakeRow{recorded: len(f.Rows) == 0 && f.Tables, noTable: !f.Table}
	}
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
