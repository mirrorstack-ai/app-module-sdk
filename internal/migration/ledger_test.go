package migration

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mirrorstack-ai/app-module-sdk/internal/testutil"
)

const nonRepeatableSQL = "ALTER TABLE t ADD CONSTRAINT c -- " + testutil.NonRepeatable

// 0002 has the shape of user-core 0004: ADD CONSTRAINT with no preceding DROP.
func setup(t *testing.T) (fstest.MapFS, []Migration, *testutil.FakeLedgerDB) {
	t.Helper()
	fsys := fstest.MapFS{
		"sql/app/0001_init.up.sql":    {Data: []byte("CREATE TABLE IF NOT EXISTS t ()")},
		"sql/app/0001_init.down.sql":  {Data: []byte("DROP TABLE t")},
		"sql/app/0002_shape.up.sql":   {Data: []byte(nonRepeatableSQL)},
		"sql/app/0002_shape.down.sql": {Data: []byte("ALTER TABLE t DROP CONSTRAINT c")},
		"sql/app/0003_more.up.sql":    {Data: []byte("CREATE INDEX IF NOT EXISTS i ON t (a)")},
		"sql/app/0003_more.down.sql":  {Data: []byte("DROP INDEX i")},
	}
	ms, err := List(fsys, ScopeApp)
	if err != nil {
		t.Fatal(err)
	}
	return fsys, ms, testutil.NewFakeLedgerDB()
}

// Install, uninstall (tables and ledger stay), install again. The stateless
// Apply fails the second time; ApplyTracked does not run the migration at all.
func TestApplyTracked_ReinstallWithNonRepeatableMigration(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	if _, err := Apply(ctx, db.RunTx, fsys, ms); err != nil {
		t.Fatal(err)
	}
	var pe *pgconn.PgError
	if _, err := Apply(ctx, db.RunTx, fsys, ms); !errors.As(err, &pe) || pe.Code != "42710" {
		t.Fatalf("control: stateless reinstall must fail 42710, got %v", err)
	}

	db = testutil.NewFakeLedgerDB()
	if _, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil); err != nil {
		t.Fatal(err)
	}
	before := len(db.Log)
	again, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil)
	if err != nil || !reflect.DeepEqual(again, []string{"0001", "0002", "0003"}) || len(db.Log) != before {
		t.Fatalf("reinstall = %v, %v, %d statements run; want every version in effect and none executed", again, err, len(db.Log)-before)
	}
}

// A failure records nothing for that version (SQL and row share one
// transaction), keeps earlier ones, and returns the partial list; a retry runs
// only what is missing.
func TestApplyTracked_FailureAndResume(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	db.Ran[nonRepeatableSQL] = 1 // the constraint already exists

	applied, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil)
	var se *StepError
	if !errors.As(err, &se) || se.Version != "0002" || se.Op != "apply" || !reflect.DeepEqual(applied, []string{"0001"}) {
		t.Fatalf("applied = %v, err = %v; want [0001] and a StepError for 0002", applied, err)
	}
	if _, ok := db.Rows["0002"]; ok || len(db.Rows) != 1 {
		t.Errorf("rows = %v, want only 0001", db.Rows)
	}
	before := len(db.Log)
	if _, err := ApplyTracked(ctx, db.RunTx, fsys, ms[:1], nil); err != nil || len(db.Log) != before {
		t.Errorf("retry re-ran a recorded version: %d statements, err = %v", len(db.Log)-before, err)
	}
}

// An install that predates the ledger acquires one from the platform's own
// watermark — an empty ledger with no watermark is re-run, never assumed.
func TestApplyTracked_Baseline(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	for version, want := range map[string]int{"": 0, "0001": 1, "0003": 3, "0012": 3} { // 0012: a squashed module's watermark
		if got, err := Through(ms, version); err != nil || len(got) != want {
			t.Errorf("Through(%q) = %d, %v; want %d", version, len(got), err, want)
		}
	}
	base, _ := Through(ms, "0002")
	if got, err := ApplyTracked(ctx, db.RunTx, fsys, ms[2:], base); err != nil || !reflect.DeepEqual(got, []string{"0003"}) {
		t.Fatalf("upgrade 0002->0003 = %v, %v", got, err)
	}
	if !db.Rows["0001"] || !db.Rows["0002"] || db.Rows["0003"] || len(db.Log) != 1 {
		t.Errorf("rows = %v, ran = %v; want 0001+0002 baseline, only 0003 executed", db.Rows, db.Log)
	}

	db = testutil.NewFakeLedgerDB() // an empty window still baselines (the redeploy call)
	base, _ = Through(ms, "0003")
	if _, err := ApplyTracked(ctx, db.RunTx, fsys, nil, base); err != nil || len(db.Rows) != 3 || len(db.Log) != 0 {
		t.Errorf("empty-window baseline: rows = %v, ran = %v, err = %v", db.Rows, db.Log, err)
	}
	db = testutil.NewFakeLedgerDB() // no watermark, no ledger: run it
	if _, err := ApplyTracked(ctx, db.RunTx, fsys, ms[:1], nil); err != nil || len(db.Log) != 1 {
		t.Errorf("unvouched install must run the migration: %v, %v", db.Log, err)
	}
}

// The reinstall after an uninstall on an SDK that predates the ledger: tables
// are there, no ledger, no watermark. A migration Postgres rejects as "already
// exists" is adopted (recorded baseline, not run twice), the rest run.
func TestApplyTracked_AdoptsAnAlreadyAppliedMigrationOnAPreLedgerApp(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	db.Tables = true
	db.Ran[nonRepeatableSQL] = 1 // 0002's constraint is already there

	got, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil)
	if err != nil || !reflect.DeepEqual(got, []string{"0001", "0002", "0003"}) {
		t.Fatalf("reinstall = %v, %v; want all three in effect", got, err)
	}
	if !db.Rows["0002"] || db.Rows["0001"] || db.Rows["0003"] {
		t.Errorf("rows = %v; want 0002 recorded as baseline (adopted), 0001 and 0003 as run", db.Rows)
	}
	if db.Ran[nonRepeatableSQL] != 1 {
		t.Errorf("the adopted migration ran again")
	}
	again, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil)
	if err != nil || len(again) != 3 {
		t.Errorf("second reinstall = %v, %v", again, err)
	}
}

// Adoption is narrow: no kept tables (a fresh install: a duplicate is a real
// module bug), a ledger that already holds rows, and any error that is not
// schema evidence (already exists / undefined column or table) all still fail
// the step.
func TestApplyTracked_AdoptionStaysNarrow(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	db.Ran[nonRepeatableSQL] = 1 // no Tables: fresh install
	if _, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil); err == nil || len(db.Rows) != 1 {
		t.Errorf("fresh install adopted a duplicate: err = %v, rows = %v", err, db.Rows)
	}

	_, ms2, db2 := setup(t)
	db2.Tables, db2.Table = true, true
	db2.Rows["0001"] = false // the ledger is in use
	db2.Ran[nonRepeatableSQL] = 1
	if _, err := ApplyTracked(ctx, db2.RunTx, fsys, ms2, nil); err == nil {
		t.Errorf("a ledger with rows must not adopt")
	}

	// A real defect is never adopted, pre-ledger state or not.
	fs4 := fstest.MapFS{
		"sql/app/0001_a.up.sql":   {Data: []byte("SELEKT -- " + testutil.SyntaxError)},
		"sql/app/0001_a.down.sql": {Data: []byte("SELECT 1")},
	}
	ms4, _ := List(fs4, ScopeApp)
	db4 := testutil.NewFakeLedgerDB()
	db4.Tables = true
	var pe *pgconn.PgError
	if _, err := ApplyTracked(ctx, db4.RunTx, fs4, ms4, nil); !errors.As(err, &pe) || pe.Code != "42601" || len(db4.Rows) != 0 {
		t.Errorf("a syntax error must stay fatal and record nothing: %v, rows = %v", err, db4.Rows)
	}

	// The undefined-column case is adopted only in the pre-ledger state: a fresh
	// install, or a platform watermark that did not cover it, still fails.
	fs3 := fstest.MapFS{
		"sql/app/0001_a.up.sql":   {Data: []byte("CREATE INDEX i ON t (renamed) -- " + testutil.UndefinedColumn)},
		"sql/app/0001_a.down.sql": {Data: []byte("DROP INDEX i")},
	}
	ms3, _ := List(fs3, ScopeApp)
	db3 := testutil.NewFakeLedgerDB() // no Tables: fresh install
	if _, err := ApplyTracked(ctx, db3.RunTx, fs3, ms3, nil); !errors.As(err, &pe) || pe.Code != "42703" || len(db3.Rows) != 0 {
		t.Errorf("an undefined-column failure on a fresh install must stay fatal: %v, rows = %v", err, db3.Rows)
	}
}

// The quiz-core reinstall (TB5): 0001 indexes a column a later migration
// renamed, so on the kept tables it answers 42703. On a pre-ledger app with no
// watermark it is adopted (baseline=true), the rest run, and the next reinstall
// is a no-op.
func TestApplyTracked_AdoptsAnUndefinedColumnOnAPreLedgerApp(t *testing.T) {
	ctx := context.Background()
	fsys := fstest.MapFS{
		"sql/app/0001_a.up.sql":   {Data: []byte("CREATE INDEX i ON t (renamed) -- " + testutil.UndefinedColumn)},
		"sql/app/0001_a.down.sql": {Data: []byte("DROP INDEX i")},
		"sql/app/0002_b.up.sql":   {Data: []byte("SELECT 2")},
		"sql/app/0002_b.down.sql": {Data: []byte("SELECT -2")},
	}
	ms, _ := List(fsys, ScopeApp)
	db := testutil.NewFakeLedgerDB()
	db.Tables = true
	got, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil)
	if err != nil || !reflect.DeepEqual(got, []string{"0001", "0002"}) {
		t.Fatalf("reinstall = %v, %v; want both in effect", got, err)
	}
	if !db.Rows["0001"] || db.Rows["0002"] {
		t.Errorf("rows = %v; want 0001 recorded as baseline (adopted), 0002 as run", db.Rows)
	}
	if again, err := ApplyTracked(ctx, db.RunTx, fsys, ms, nil); err != nil || len(again) != 2 {
		t.Errorf("second reinstall = %v, %v", again, err)
	}
}

// A migration and its ledger row commit together: the fake rolls a failed
// transaction back whole.
func TestFakeRollsBackAFailedTransaction(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	db.Ran[nonRepeatableSQL] = 1
	_, _ = ApplyTracked(ctx, db.RunTx, fsys, ms, nil)
	if _, ok := db.Rows["0002"]; ok || len(db.Log) != 1 {
		t.Errorf("rows = %v, log = %d; the failed step left a trace", db.Rows, len(db.Log))
	}
}

// Downgrade on a pre-ledger app baselines from "from" first, so the ledger it
// creates is not an empty one that later re-runs the versions never reverted.
func TestApplyDownTracked_BaselinesAPreLedgerApp(t *testing.T) {
	ctx := context.Background()
	fsys, ms, db := setup(t)
	base, _ := Through(ms, "0003")
	if _, err := ApplyDownTracked(ctx, db.RunTx, fsys, ms[2:], base); err != nil {
		t.Fatal(err)
	}
	if !db.Rows["0001"] || !db.Rows["0002"] || len(db.Rows) != 2 {
		t.Errorf("rows = %v, want 0001+0002 baseline and 0003 forgotten", db.Rows)
	}
}
