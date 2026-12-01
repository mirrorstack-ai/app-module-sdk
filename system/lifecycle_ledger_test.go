package system

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/mirrorstack-ai/app-module-sdk/db"
	"github.com/mirrorstack-ai/app-module-sdk/internal/migration"
	"github.com/mirrorstack-ai/app-module-sdk/internal/testutil"
)

const (
	appBody   = `{"appId":"a1","schema":"app_a1"}`
	bareBody  = `{}`
	nonRepSQL = "ALTER TABLE t ADD CONSTRAINT c -- " + testutil.NonRepeatable
)

func ledgerFS() fstest.MapFS {
	return fstest.MapFS{
		"sql/app/0001_init.up.sql":    {Data: []byte("CREATE TABLE IF NOT EXISTS t ()")},
		"sql/app/0001_init.down.sql":  {Data: []byte("DROP TABLE t")},
		"sql/app/0002_shape.up.sql":   {Data: []byte(nonRepSQL)},
		"sql/app/0002_shape.down.sql": {Data: []byte("ALTER TABLE t DROP CONSTRAINT c")},
	}
}

func post(h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", strings.NewReader(body)))
	return rec
}

// The acceptance case at the HTTP surface: install, uninstall, install again,
// with a migration that is not repeatable. The control — the same handler on
// the dev/tunnel body (no schema) — is still the stateless executor and fails
// the second time, so the test cannot pass for the wrong reason.
func TestInstallHandler_ReinstallSucceedsOnTheLedgerPath(t *testing.T) {
	fake := testutil.NewFakeLedgerDB()
	h := InstallHandler(ledgerFS(), migration.ScopeApp, fake.RunTx, nil)

	if rec := post(h, appBody); rec.Code != 200 {
		t.Fatalf("first install = %d %s", rec.Code, rec.Body.String())
	}
	post(UninstallHandler(), appBody) // keeps tables and ledger
	rec := post(h, appBody)
	var out LifecycleError
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || !reflect.DeepEqual(out.Applied, []string{"0001", "0002"}) {
		t.Fatalf("REINSTALL = %d %s, want 200 listing every version in effect", rec.Code, rec.Body.String())
	}

	ctl := testutil.NewFakeLedgerDB()
	hc := InstallHandler(ledgerFS(), migration.ScopeApp, ctl.RunTx, nil)
	post(hc, bareBody)
	if rec := post(hc, bareBody); rec.Code != 500 || ctl.Table {
		t.Errorf("control: the schema-less dev body must stay stateless (second install = %d, ledger table = %v)", rec.Code, ctl.Table)
	}
}

func TestUseLedger(t *testing.T) {
	ctx := db.WithSchema(context.Background(), "app_a1")
	if !useLedger(ctx, migration.ScopeApp) || useLedger(ctx, migration.ScopeModule) || useLedger(context.Background(), migration.ScopeApp) {
		t.Error("the ledger is for the app scope with a schema only: mod_<id> is shared, a schema-less body is the dev tunnel")
	}
}

// Upgrade baselines from the platform's "from" watermark (even for an empty
// window); downgrade deletes the reverted rows.
func TestUpgradeAndDowngradeKeepTheLedgerTruthful(t *testing.T) {
	fake := testutil.NewFakeLedgerDB()
	up := UpgradeHandler(ledgerFS(), migration.ScopeApp, fake.RunTx, nil)
	down := DowngradeHandler(ledgerFS(), migration.ScopeApp, fake.RunTx)

	if rec := post(up, `{"from":"0002","to":"0002","schema":"app_a1"}`); rec.Code != 200 {
		t.Fatalf("empty-window upgrade = %d %s", rec.Code, rec.Body.String())
	}
	if !fake.Rows["0001"] || !fake.Rows["0002"] || len(fake.Log) != 0 {
		t.Errorf("rows = %v, ran = %v; want both versions as baseline and nothing executed", fake.Rows, fake.Log)
	}
	if rec := post(down, `{"from":"0002","to":"0001","schema":"app_a1"}`); rec.Code != 200 {
		t.Fatalf("downgrade = %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := fake.Rows["0002"]; ok || len(fake.Rows) != 1 {
		t.Errorf("rows = %v, want only 0001 after reverting 0002", fake.Rows)
	}
}

// The swallowed-error fix: a failed hop logs its CLASS at Warn and never the
// module's own text (the fake's error message carries a marker for row data).
func TestFailedHopLogsTheClassNotTheText(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})).With("module_id", "mtest")
	fake := testutil.NewFakeLedgerDB()
	fake.Ran[nonRepSQL] = 1
	h := InstallHandler(ledgerFS(), migration.ScopeApp, fake.RunTx, nil, WithLogger(func(context.Context) *slog.Logger { return logger }))

	if rec := post(h, appBody); rec.Code != 500 {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	line := buf.String()
	for _, want := range []string{"level=WARN", "hop=install", "scope=app", "step=migrate", "status=500", "version=0002", "sqlstate=42710", "ledger=true", "module_id=mtest", "schema=app_a1"} {
		if !strings.Contains(line, want) {
			t.Errorf("log line missing %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "SECRET-ROW-TEXT") || strings.Contains(line, "ALTER TABLE") {
		t.Errorf("log line carries the module's text:\n%s", line)
	}
}

// The platform's watermark on install (appliedThrough): everything at or below
// it is recorded, not run — the pre-ledger reinstall, closed from the platform
// side. Without it, the SDK adopts what Postgres says already exists.
func TestInstallHandler_ReinstallOfAPreLedgerApp(t *testing.T) {
	h := func(f *testutil.FakeLedgerDB) http.HandlerFunc {
		return InstallHandler(ledgerFS(), migration.ScopeApp, f.RunTx, nil)
	}

	withMark := testutil.NewFakeLedgerDB()
	withMark.Tables = true
	withMark.Ran[nonRepSQL] = 1
	rec := post(h(withMark), `{"appId":"a1","schema":"app_a1","appliedThrough":"0002"}`)
	if rec.Code != 200 || len(withMark.Log) != 0 || !withMark.Rows["0001"] || !withMark.Rows["0002"] {
		t.Errorf("with appliedThrough = %d %s, ran %v, rows %v; want 200, nothing run, both baselined", rec.Code, rec.Body.String(), withMark.Log, withMark.Rows)
	}

	noMark := testutil.NewFakeLedgerDB()
	noMark.Tables = true
	noMark.Ran[nonRepSQL] = 1
	if rec := post(h(noMark), appBody); rec.Code != 200 || !noMark.Rows["0002"] {
		t.Errorf("without appliedThrough = %d %s, rows %v; want 200 with 0002 adopted", rec.Code, rec.Body.String(), noMark.Rows)
	}

	bad := testutil.NewFakeLedgerDB()
	if rec := post(h(bad), `{"appId":"a1","schema":"app_a1","appliedThrough":"v1"}`); rec.Code != 500 {
		t.Errorf("a non-numeric appliedThrough = %d, want it refused", rec.Code)
	}
}
