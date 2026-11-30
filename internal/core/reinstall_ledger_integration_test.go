package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
)

// postLifecycle drives one real app-scope platform lifecycle route.
func postLifecycle(t *testing.T, m *Module, verb, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/__mirrorstack/platform/lifecycle/app/"+verb, strings.NewReader(body))
	req.Header.Set("X-MS-Internal-Secret", "secret")
	rec := httptest.NewRecorder()
	m.Router().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// TestReinstallWithNonRepeatableMigration_Integration is the #276 proof against
// real Postgres through the mounted routes: a module whose migration 0002 is NOT
// repeatable (ADD CONSTRAINT, no DROP — the shape of user-core 0004) installs,
// is uninstalled (tables stay), and installs again with the customer's row
// intact. It also pins the baseline rule and the ledger lock.
func TestReinstallWithNonRepeatableMigration_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	resetDefault(t)
	t.Setenv(devMigrateEnvVar, "")
	dsn, databaseRequired := provisionIntegrationDSN()
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("MS_INTERNAL_SECRET", "secret")

	const moduleID = "m7e1d5c0a9b3f4e6d8a2c1b0f9e8d7c6b" // platform shape: m + 32 hex
	m, err := New(Config{ID: moduleID, Name: "Reinstall", SQL: fstest.MapFS{
		"sql/app/0001_items.up.sql": {Data: []byte(`CREATE TABLE IF NOT EXISTS __MODULE_ID___items (id int PRIMARY KEY, label text NOT NULL)`)},
		"sql/app/0002_shape.up.sql": {Data: []byte(`ALTER TABLE __MODULE_ID___items ADD CONSTRAINT __MODULE_ID___items_label_ck CHECK (char_length(label) > 0)`)},
		"sql/app/0003_index.up.sql": {Data: []byte(`CREATE INDEX IF NOT EXISTS __MODULE_ID___items_label_idx ON __MODULE_ID___items (label)`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, release, err := m.resolvePool(ctx)
	requireProvisionPostgres(t, databaseRequired, err)
	defer release()
	requireProvisionPostgres(t, databaseRequired, pool.Ping(ctx))

	schema, _ := runtimeAppSchema(t, "eeeeeeee-5555-5555-5555-555555555555")
	raceSchema, _ := runtimeAppSchema(t, "ffffffff-6666-6666-6666-666666666666")
	q := func(s string) string { return pgx.Identifier{s}.Sanitize() }
	cleanup := func() {
		for _, s := range []string{schema, raceSchema} {
			if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS `+q(s)+` CASCADE`); err != nil {
				t.Logf("cleanup %s: %v", s, err)
			}
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	for _, s := range []string{schema, raceSchema} {
		if _, err := pool.Exec(ctx, `CREATE SCHEMA `+q(s)); err != nil {
			t.Fatal(err)
		}
	}
	body := func(s string) string { return fmt.Sprintf(`{"appId":"a1","schema":%q}`, s) }
	expect := func(verb, b string, want int) {
		t.Helper()
		if code, resp := postLifecycle(t, m, verb, b); code != want {
			t.Fatalf("%s = %d %s, want %d", verb, code, resp, want)
		}
	}
	ledger := func(s string) (n, baseline int) {
		qry := fmt.Sprintf(`SELECT count(*), count(*) FILTER (WHERE baseline) FROM %s.%s`, q(s), q(moduleID+"_migration_ledger"))
		if err := pool.QueryRow(ctx, qry).Scan(&n, &baseline); err != nil {
			t.Fatalf("read ledger of %s: %v", s, err)
		}
		return n, baseline
	}
	items := q(schema) + "." + q(moduleID+"_items")

	// First install, a customer row, uninstall (keeps tables + ledger), REINSTALL.
	expect("install", body(schema), http.StatusOK)
	if _, err := pool.Exec(ctx, `INSERT INTO `+items+` VALUES (1, 'kept')`); err != nil {
		t.Fatal(err)
	}
	expect("uninstall", body(schema), http.StatusOK)
	expect("install", body(schema), http.StatusOK)
	var label string
	if err := pool.QueryRow(ctx, `SELECT label FROM `+items+` WHERE id = 1`).Scan(&label); err != nil || label != "kept" {
		t.Errorf("customer row after reinstall = %q, %v; want kept", label, err)
	}
	if n, base := ledger(schema); n != 3 || base != 0 {
		t.Errorf("ledger = %d rows (%d baseline), want 3 real applies", n, base)
	}

	// Isolation: every table in the app schema, the ledger included, carries the
	// module's prefix (what the platform's ownership repair keys on).
	var stray []string
	if err := pool.QueryRow(ctx, `SELECT coalesce(array_agg(table_name::text), '{}') FROM information_schema.tables
		WHERE table_schema = $1 AND table_name NOT LIKE $2`, schema, moduleID+"\\_%").Scan(&stray); err != nil || len(stray) > 0 {
		t.Errorf("tables outside the module prefix: %v (%v)", stray, err)
	}

	// Baseline rule: an install that predates the ledger has none; an upgrade
	// call carries the platform's watermark and baselines from it.
	if _, err := pool.Exec(ctx, `DROP TABLE `+q(schema)+"."+q(moduleID+"_migration_ledger")); err != nil {
		t.Fatal(err)
	}
	expect("upgrade", fmt.Sprintf(`{"appId":"a1","schema":%q,"from":"0003","to":"0003"}`, schema), http.StatusOK)
	if n, base := ledger(schema); n != 3 || base != 3 {
		t.Errorf("ledger after upgrade = %d rows (%d baseline), want 3 baseline rows", n, base)
	}
	expect("install", body(schema), http.StatusOK)

	// Four simultaneous first installs serialise on the ledger lock instead of
	// racing the non-repeatable ADD CONSTRAINT.
	codes := make([]int, 4)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = postLifecycle(t, m, "install", body(raceSchema))
		}()
	}
	wg.Wait()
	if n, _ := ledger(raceSchema); n != 3 || codes[0]+codes[1]+codes[2]+codes[3] != 4*http.StatusOK {
		t.Errorf("racing installs = %v with %d ledger rows, want all 200 and 3 rows", codes, n)
	}
}
