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
