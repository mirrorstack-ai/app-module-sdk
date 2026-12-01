package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mirrorstack-ai/app-module-sdk/db"
	"github.com/mirrorstack-ai/app-module-sdk/internal/httputil"
	"github.com/mirrorstack-ai/app-module-sdk/internal/migration"
	"github.com/mirrorstack-ai/app-module-sdk/internal/runtime"
)

// LifecycleResult is the JSON response for install/upgrade/downgrade. Install
// and upgrade return Applied; downgrade returns Reverted.
type LifecycleResult struct {
	Applied  []string `json:"applied,omitempty"`
	Reverted []string `json:"reverted,omitempty"`
}

// LifecycleError is the JSON shape for partial-failure responses: it carries
// whatever the runner managed to apply/revert before the failure plus the
// error message. The platform uses this to update its own state with the
// versions that actually ran before retrying.
type LifecycleError struct {
	LifecycleResult
	Error string `json:"error"`
}

// VersionRequest is the migration window for upgrade and downgrade. Both
// fields MUST be numeric migration numbers ("0008"), not semver strings
// ("v0.1.0"). The platform does semver→migration translation before calling
// the SDK, using the Versions map exposed via the manifest endpoint.
type VersionRequest struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// UpgradeRequest is the full body shape for upgrade and downgrade: the
// migration window plus the same optional install context the platform sends
// on install (appId, schema, credential). It mirrors api-platform's
// upgradeRequest verbatim — the wire shape is the contract.
//
// A bare {from, to} body (the dev-tunnel path, where the module runs against
// its own env DB) keeps the pre-existing behavior: no schema or credential is
// injected and migrations run on the SDK's DATABASE_URL pool. When the
// platform drives a DEPLOYED (non-tunnel) upgrade it populates Schema +
// Credential so the (from, to] migrations run under the per-(app, module)
// r_* role against the app schema — exactly like install.
type UpgradeRequest struct {
	VersionRequest
	InstallRequest
}

// InstallRequest is the optional body for the install endpoint. The
// platform populates Credential + Schema so the SDK runs migrations
// under the per-(app, module) role provisioned at install time; AppID
// is metadata for module-side logging/auditing.
//
// All fields are optional — an empty body falls back to the dev path
// (DATABASE_URL pool, default schema), matching the pre-B2b behavior
// that `mirrorstack dev`'s migration auto-apply relies on.
type InstallRequest struct {
	AppID      string             `json:"appId,omitempty"`
	Schema     string             `json:"schema,omitempty"`
	Credential *InstallCredential `json:"credential,omitempty"`

	// AppliedThrough is the platform's watermark for this (app, module): the
	// highest migration it knows was applied before this call. On a REINSTALL the
	// platform keeps it across uninstall (the tables stay) and sends it here, and
	// the SDK records every migration at or below it in the ledger instead of
	// running it. Optional: an install without it still works (see
	// InstallHandler), and the field is ignored off the ledger path.
	AppliedThrough string `json:"appliedThrough,omitempty"`
}

// InstallCredential is the per-install Postgres credential delivered in
// the install request body. Only Username + Token live here — those are
// the per-(app, module) values only the platform knows (minted when the
// per-module role was created).
//
// Host/Port/Database deliberately do NOT live here. They come from the
// module's own environment (db.EnvBaseCredential — backed by
// MS_LOCAL_DB_URL / DATABASE_URL in dev, AWS Secrets Manager in
// production) so the platform doesn't leak its DB location to every
// install payload.
type InstallCredential struct {
	Username string `json:"username"`
	Token    string `json:"token"`
}

// UninstallResult is the response for uninstall.
type UninstallResult struct {
	Status string `json:"status"`
}

// Provisioner is SDK-owned per-app setup the install and upgrade handlers run
// BEFORE the author's migrations, inside the already-injected lifecycle context
// (schema + credential). Nil means this scope has nothing to provision.
//
// It exists because some per-app state belongs to the SDK rather than to the
// module author's sql/app set — today the contributions store — and this is the
// only window on the deployed plane where the SDK holds an app schema together
// with a credential allowed to create tables in it. A failure fails the
// lifecycle call: reporting install success over a module whose declared
// contribution slots have no store is the silent half-install this hook exists
// to remove.
type Provisioner func(ctx context.Context) error

// InstallHandler returns an http.HandlerFunc that runs provision (when
// non-nil), then applies all migrations from sqlFS in numeric ascending order.
//
// On the deployed app-scope path (a schema in the body) the SDK keeps a per-app
// migration ledger in the app schema and install skips versions already
// recorded there. That is what makes a REINSTALL work: uninstall keeps the
// tables but the platform's watermark goes with the install row, and the old
// stateless install re-ran every migration, failing on the first that is not
// repeatable. Applied lists every version now in effect, skipped ones included.
// Elsewhere (module scope, the dev tunnel's bare body) it stays stateless.
//
// A reinstall of an app uninstalled BEFORE its module shipped the ledger has the
// tables and no ledger. Two ways close it, neither guessing: the platform's
// appliedThrough in the body baselines every version at or below it; without
// it, a migration that Postgres rejects as "already exists" over the module's
// kept tables is adopted (see migration.ApplyTracked).
func InstallHandler(sqlFS fs.FS, scope migration.Scope, runTx migration.TxRunner, provision Provisioner, opts ...LifecycleOption) http.HandlerFunc {
	o := newLifecycleOptions(opts)
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, req, ok := injectInstallContext(w, r)
		if !ok {
			return
		}
		if !runProvision(w, ctx, provision, o, "install", scope) {
			return
		}
		migrations, err := migration.List(sqlFS, scope)
		var baseline []migration.Migration
		if err == nil && useLedger(ctx, scope) && req.AppliedThrough != "" {
			baseline, err = migration.Through(migrations, req.AppliedThrough)
		}
		if err != nil {
			o.fail(w, ctx, "install", scope, "list", http.StatusInternalServerError, err, nil)
			return
		}
		applied, err := applyMigrations(ctx, scope, runTx, sqlFS, migrations, baseline)
		if err != nil {
			o.fail(w, ctx, "install", scope, "migrate", http.StatusInternalServerError, err, &LifecycleResult{Applied: applied})
			return
		}
		httputil.JSON(w, http.StatusOK, LifecycleResult{Applied: applied})
	}
}

// useLedger reports whether this call runs against the per-app ledger: the
// app-scope track with an app schema in the request. Module scope has no
// per-app state (mod_<id> is shared, and its querier does not resolve the
// module-id placeholder); a body with no schema is the dev tunnel, where the dev
// runner tracks versions and a ledger would land in the default schema.
func useLedger(ctx context.Context, scope migration.Scope) bool {
	return scope == migration.ScopeApp && db.SchemaFrom(ctx) != ""
}

// applyMigrations runs migrations through the ledger when useLedger says so,
// statelessly otherwise. baseline is what the platform vouches was applied
// before this call (upgrade's "from" watermark); only the ledger uses it.
func applyMigrations(ctx context.Context, scope migration.Scope, runTx migration.TxRunner, sqlFS fs.FS, migrations, baseline []migration.Migration) ([]string, error) {
	if useLedger(ctx, scope) {
		return migration.ApplyTracked(ctx, runTx, sqlFS, migrations, baseline)
	}
	return migration.Apply(ctx, runTx, sqlFS, migrations)
}

// LifecycleOption configures the install, upgrade and downgrade handlers.
type LifecycleOption func(*lifecycleOptions)

type lifecycleOptions struct {
	logger func(context.Context) *slog.Logger
}

// WithLogger supplies the logger a failed hop is reported on (the SDK passes the
// request logger, which carries module_id and request_id); default slog.Default.
func WithLogger(logger func(context.Context) *slog.Logger) LifecycleOption {
	return func(o *lifecycleOptions) { o.logger = logger }
}

func newLifecycleOptions(opts []LifecycleOption) lifecycleOptions {
	o := lifecycleOptions{logger: func(context.Context) *slog.Logger { return slog.Default() }}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// fail logs the CLASS of a failed hop at Warn — hop, scope, step, the status
// answered, the app schema, the failing migration version and the Postgres SQLSTATE, never the
// error text, which is the module's own and may carry tenant data — then answers.
// The platform keeps only code=step_error, so the TB5 reinstall failure was
// logged nowhere and had to be inferred. partial, when non-nil, is the
// LifecycleResult the runner reached before the failure.
func (o lifecycleOptions) fail(w http.ResponseWriter, ctx context.Context, hop string, scope migration.Scope, step string, status int, err error, partial *LifecycleResult) {
	attrs := []any{"hop", hop, "scope", string(scope), "step", step, "status", status, "ledger", useLedger(ctx, scope)}
	if schema := db.SchemaFrom(ctx); schema != "" { // the app: an identifier, not tenant data
		attrs = append(attrs, "schema", schema)
	}
	var se *migration.StepError
	if errors.As(err, &se) {
		attrs = append(attrs, "version", se.Version)
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		attrs = append(attrs, "sqlstate", pe.Code)
	}
	o.logger(ctx).Warn("lifecycle hop failed", attrs...)
	if partial != nil {
		httputil.JSON(w, status, LifecycleError{LifecycleResult: *partial, Error: err.Error()})
		return
	}
	httputil.JSON(w, status, httputil.ErrorResponse{Error: err.Error()})
}

// runProvision runs the SDK-owned setup step, if any. Returns ok=false after
// writing a 500 when it fails; callers must return without touching w again.
//
// The failure is reported in the LifecycleError shape with an empty Applied
// list, which is the truth (no migration ran) and is what the platform's
// partial-apply parser expects — it leaves the install watermark at 0 so a
// retry re-runs the whole install rather than resuming past a store that was
// never created.
func runProvision(w http.ResponseWriter, ctx context.Context, provision Provisioner, o lifecycleOptions, hop string, scope migration.Scope) bool {
	if provision == nil {
		return true
	}
	if err := provision(ctx); err != nil {
		o.fail(w, ctx, hop, scope, "provision", http.StatusInternalServerError, fmt.Errorf("provision: %w", err), &LifecycleResult{})
		return false
	}
	return true
}

// injectInstallContext reads an optional InstallRequest body and folds its
// Credential + Schema into the request context. Empty body is allowed —
// the dev/legacy path keeps working with no body at all, falling through
// to the SDK's DATABASE_URL pool when nothing is in ctx.
//
// Returns ok=false after writing the response (400 or 413) when the body
// is present but malformed; callers must return without touching w again.
func injectInstallContext(w http.ResponseWriter, r *http.Request) (context.Context, InstallRequest, bool) {
	ctx := r.Context()
	var req InstallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if !errors.Is(err, io.EOF) {
			writeBodyDecodeError(w, err)
			return ctx, req, false
		}
		// An empty body is the dev path's legitimate shape, and it falls
		// THROUGH to the shared folder rather than returning here: an absent
		// body and a body with no schema are the same request as far as
		// search_path is concerned, so they must meet the same gate. Returning
		// early let the emptiest body of all skip the check below.
		req = InstallRequest{}
	}
	ctx, ok := injectLifecycleContext(w, ctx, req)
	return ctx, req, ok
}

// injectLifecycleContext folds an already-decoded install context (Schema +
// Credential) into ctx. It is the single implementation shared by install
// (whole body) and upgrade/downgrade (embedded in UpgradeRequest) so the
// credential semantics cannot drift between the lifecycle verbs.
//
// Returns ok=false after writing a 500 when the env DB base cannot be
// resolved; callers must return without touching w again.
func injectLifecycleContext(w http.ResponseWriter, ctx context.Context, req InstallRequest) (context.Context, bool) {
	// 🔴 A DEPLOYED lifecycle call with no schema is refused, never run.
	//
	// Schema is optional because the dev/tunnel path legitimately omits it: the
	// module owns its DATABASE_URL there and ensureSchemaMigrated creates the
	// per-app schema itself. On Lambda neither is true. Nothing sets
	// search_path, so the migrations run against whatever the connection's
	// default resolves to — and the failure mode is not a clean error but a
	// question of luck: Postgres answers 3F000 "no schema has been selected to
	// create in" when it resolves to nothing, and CREATES THE TABLES IN THE
	// WRONG SCHEMA when it happens to resolve to something.
	//
	// The platform cannot send this body today — ModuleLifecycleClient.Install
	// refuses an empty p.Schema, and the deployed branch of deliverLifecycle
	// calls payload("") precisely to attach schema + credential. That is the
	// argument for the guard rather than against it: this is the shape that
	// should be impossible, so the honest response to receiving it is to refuse
	// and say so, not to migrate something and report success. A module that
	// answers 200 here has told the platform its schema is at version N, and
	// the platform pins that watermark without ever checking which database
	// answered (mirrorstack-core-v2#1609).
	if refuseDeployedWithoutSchema(onLambda(), req.Schema) {
		httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{
			Error: "lifecycle: refusing a deployed migration with no schema in the request body — " +
				"the app schema is not optional off the dev path, and running the migrations " +
				"without one would apply them to whatever search_path resolves to",
		})
		return ctx, false
	}
	if req.Schema != "" {
		ctx = db.WithSchema(ctx, req.Schema)
	}
	// Treat empty username AND empty token as "no credential supplied" —
	// caller sent `"credential":{}` for shape compat but the dev pool
	// fallback should still apply. Avoids injecting a half-credential that
	// would later trip resolvePool's "credential missing required fields"
	// validation.
	if req.Credential != nil && (req.Credential.Username != "" || req.Credential.Token != "") {
		base, err := db.EnvBaseCredential()
		if err != nil {
			httputil.JSON(w, http.StatusInternalServerError, httputil.ErrorResponse{Error: "resolve DB env base: " + err.Error()})
			return ctx, false
		}
		base.Username = req.Credential.Username
		base.Token = req.Credential.Token
		ctx = db.WithCredential(ctx, base)
	}
	return ctx, true
}

// onLambda is runtime.IsLambda behind one indirection, and it exists for a
// reason worth stating: runtime.IsLambda is resolved ONCE at process start from
// the runtime's own environment variable, so nothing in a test can move it. The
// guard below would therefore only ever be observable in its OFF position —
// and a gate nobody has seen refuse is a gate that ships inert. Swapped by the
// tests, never by production code.
var onLambda = runtime.IsLambda

// refuseDeployedWithoutSchema reports whether a lifecycle body must be refused
// rather than run: on Lambda, with no schema to put on search_path.
func refuseDeployedWithoutSchema(deployed bool, schema string) bool {
	return deployed && schema == ""
}

// writeBodyDecodeError maps a JSON body decode failure onto the lifecycle
// error contract: 413 when the MaxBytes cap tripped, 400 otherwise.
func writeBodyDecodeError(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		httputil.JSON(w, http.StatusRequestEntityTooLarge, httputil.ErrorResponse{Error: "request body too large"})
		return
	}
	httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{Error: "invalid request body: " + err.Error()})
}

// UpgradeHandler applies the migrations strictly between (req.From, req.To].
// Both fields must be migration numbers; semver must be translated by the
// platform before calling this endpoint (the platform reads the Versions map
// from the manifest and uses the scope-matching field of MigrationVersions).
//
// When the body also carries Schema + Credential (the platform's non-tunnel
// path), the migrations run under that per-(app, module) credential with
// search_path = schema — identical to InstallHandler. A bare {from, to}
// body keeps the dev-tunnel env-pool behavior.
//
// On the ledger path (see InstallHandler) upgrade also BASELINES the ledger:
// every migration at or below req.From is recorded without running (the
// platform's watermark vouches for it), even for an empty window; recorded
// versions of the window are skipped.
//
// provision runs here as well as on install, and BEFORE the (From, To] window
// is even resolved: upgrade is the only lifecycle call an already-installed app
// ever receives, so it is the only place SDK-owned per-app state can converge
// for an install that predates it. An empty window must still provision.
func UpgradeHandler(sqlFS fs.FS, scope migration.Scope, runTx migration.TxRunner, provision Provisioner, opts ...LifecycleOption) http.HandlerFunc {
	o := newLifecycleOptions(opts)
	return func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeUpgradeRequest(w, r)
		if !ok {
			return
		}
		ctx, ok := injectLifecycleContext(w, r.Context(), req.InstallRequest)
		if !ok {
			return
		}
		if !runProvision(w, ctx, provision, o, "upgrade", scope) {
			return
		}

		migrations, err := migration.List(sqlFS, scope)
		if err != nil {
			o.fail(w, ctx, "upgrade", scope, "list", http.StatusInternalServerError, err, nil)
			return
		}
		slice, err := migration.Slice(migrations, req.From, req.To)
		var baseline []migration.Migration
		if err == nil && useLedger(ctx, scope) {
			baseline, err = migration.Through(migrations, req.From)
		}
		if err != nil {
			o.fail(w, ctx, "upgrade", scope, "window", http.StatusBadRequest, err, nil)
			return
		}

		applied, err := applyMigrations(ctx, scope, runTx, sqlFS, slice, baseline)
		if err != nil {
			o.fail(w, ctx, "upgrade", scope, "migrate", http.StatusInternalServerError, err, &LifecycleResult{Applied: applied})
			return
		}
		httputil.JSON(w, http.StatusOK, LifecycleResult{Applied: applied})
	}
}

// DowngradeHandler reverts migrations between (req.To, req.From] in newest-first
// order. Each migration must have a .down.sql or the request fails before any
// SQL runs. Both fields must be migration numbers (see UpgradeHandler).
// Schema + Credential in the body behave exactly as in UpgradeHandler. On the
// ledger path each reverted version's row is deleted with its down SQL.
func DowngradeHandler(sqlFS fs.FS, scope migration.Scope, runTx migration.TxRunner, opts ...LifecycleOption) http.HandlerFunc {
	o := newLifecycleOptions(opts)
	return func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeUpgradeRequest(w, r)
		if !ok {
			return
		}
		ctx, ok := injectLifecycleContext(w, r.Context(), req.InstallRequest)
		if !ok {
			return
		}

		migrations, err := migration.List(sqlFS, scope)
		if err != nil {
			o.fail(w, ctx, "downgrade", scope, "list", http.StatusInternalServerError, err, nil)
			return
		}
		slice, err := migration.SliceDown(migrations, req.From, req.To)
		if err != nil {
			o.fail(w, ctx, "downgrade", scope, "window", http.StatusBadRequest, err, nil)
			return
		}

		var reverted []string
		if useLedger(ctx, scope) {
			var baseline []migration.Migration
			if baseline, err = migration.Through(migrations, req.From); err != nil {
				o.fail(w, ctx, "downgrade", scope, "window", http.StatusBadRequest, err, nil)
				return
			}
			reverted, err = migration.ApplyDownTracked(ctx, runTx, sqlFS, slice, baseline)
		} else {
			reverted, err = migration.ApplyDown(ctx, runTx, sqlFS, slice)
		}
		if err != nil {
			o.fail(w, ctx, "downgrade", scope, "revert", http.StatusInternalServerError, err, &LifecycleResult{Reverted: reverted})
			return
		}
		httputil.JSON(w, http.StatusOK, LifecycleResult{Reverted: reverted})
	}
}

// UninstallHandler is a no-op that returns success. The platform handles
// soft-delete and retention separately — modules are not asked to drop their
// own data, because that would prevent restore.
func UninstallHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		httputil.JSON(w, http.StatusOK, UninstallResult{Status: "ok"})
	}
}

// decodeUpgradeRequest reads and validates the upgrade/downgrade body. From
// and To are required and must be numeric migration numbers (not semver) —
// the platform does semver resolution before calling. AppID, Schema and
// Credential are optional (see UpgradeRequest). Returns ok=false after
// writing a 400 response if the body is missing, malformed, or contains
// non-numeric version values.
//
// The numeric check here duplicates the parse inside migration.Slice, which
// is intentional: rejecting semver at the boundary gives us a tailored error
// message pointing at the platform-side translation step, and fast-fails
// before we bother reading the sql/ directory.
func decodeUpgradeRequest(w http.ResponseWriter, r *http.Request) (UpgradeRequest, bool) {
	var req UpgradeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeBodyDecodeError(w, err)
		return req, false
	}
	if req.From == "" || req.To == "" {
		httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{Error: "from and to are required"})
		return req, false
	}
	if _, err := strconv.Atoi(req.From); err != nil {
		httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{Error: "from must be a migration number (did you forget to translate semver on the platform side?)"})
		return req, false
	}
	if _, err := strconv.Atoi(req.To); err != nil {
		httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{Error: "to must be a migration number (did you forget to translate semver on the platform side?)"})
		return req, false
	}
	return req, true
}

// seedMaxBodyBytes caps one seed POST's body. The platform's devseed.Seeder
// batches each COPY-text chunk to <=1MB (seedBatchBytes there); 2MB leaves
// headroom for the JSON envelope + column list without ever being the
// binding constraint on a well-behaved caller.
const seedMaxBodyBytes = 2 << 20

// SeedRequest is the platform->SDK wire shape for the dev-mount seed endpoint
// (devseed.Seeder on the api-platform side — a cross-repo contract; keep
// field tags byte-for-byte in sync with that package's seedRequest). One
// POST carries one Postgres COPY-text chunk for one table.
type SeedRequest struct {
	AppID     string   `json:"appId"`
	Table     string   `json:"table"`   // physical m<uuid-hex>_* relation name
	Columns   []string `json:"columns"` // explicit COPY column list, ordinal order
	CreateSQL string   `json:"createSql,omitempty"`
	Data      string   `json:"data"`  // Postgres COPY text rows
	First     bool     `json:"first"` // first chunk for this table
}

// SeedResponse is the SDK's per-chunk answer.
type SeedResponse struct {
	Skipped bool `json:"skipped,omitempty"`
}

// SeedConn is the connection seam SeedHandler needs: the db.Querier surface
// for CreateSQL and the if-empty guard, plus the raw driver connection COPY
// FROM STDIN requires (db.Querier exposes neither PgConn() nor the
// low-level copy protocol). *pgxpool.Conn satisfies this directly — its
// Conn() method returns the *pgx.Conn that PgConn() rides on.
type SeedConn interface {
	db.Querier
	Conn() *pgx.Conn
}

// SeedConnAcquirer resolves a SeedConn scoped to ctx's app schema for one
// request. Implementations must NOT route this through a cross-module dev
// guard the way Module.DB/Tx do: the seed endpoint legitimately writes into
// another module's exposure-anchored dependency tables, a grant the platform
// already enforced before it ever sent the chunk.
type SeedConnAcquirer func(ctx context.Context) (SeedConn, func(), error)

// SeedHandler returns an http.HandlerFunc for the dev-mount seed endpoint:
// api-platform's devseed.Seeder POSTs one Postgres COPY-text chunk per call,
// targeting either the module's own table or an exposure-anchored producer
// dependency table (see package devseed on the platform side for the full
// design). This is the only lifecycle verb scoped to "app" alone — there is
// no module-scope seed, so the caller mounts it only under that scope's
// route (see internal/core/module.go's mountSystemRoutes).
//
// acquire resolves the connection for each request; it is responsible for
// putting ctx's app schema on search_path (via db.WithSchema + a scoped
// acquire, e.g. Module.seedConn) — SeedHandler itself only derives the
// schema NAME from RequestBody.AppID and injects it into ctx.
//
// First=true chunks run the create-then-if-empty sequence: CreateSQL (when
// non-empty) materializes a table the dev DB never migrated — a dependency
// table belonging to a producer module — then an if-empty check on Table
// decides whether to proceed. A non-empty table means the developer already
// has local data for it: the SDK answers {skipped:true} and does NOT touch
// the table, so a developer's local writes are never clobbered by a
// re-seed. First=false chunks (a continuation for a table already accepted
// on its first chunk) skip both steps and append unconditionally — the
// seeder stops sending further chunks the moment it sees {skipped:true} on
// the first one.
//
// Table and every entry of Columns are quoted via pgx.Identifier.Sanitize
// before use in any SQL. The platform derives them from its own pg_catalog
// read (see devseed.Seeder.columns), but the SDK quotes defensively rather
// than trust the wire.
func SeedHandler(acquire SeedConnAcquirer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, seedMaxBodyBytes)

		var req SeedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeBodyDecodeError(w, err)
			return
		}
		if req.Table == "" || len(req.Columns) == 0 {
			httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{Error: "table and columns are required"})
			return
		}
		schema, ok := runtime.AppSchemaName(req.AppID)
		if !ok {
			httputil.JSON(w, http.StatusBadRequest, httputil.ErrorResponse{Error: "invalid appId"})
			return
		}

		ctx := db.WithSchema(r.Context(), schema)
		conn, release, err := acquire(ctx)
		if err != nil {
			httputil.JSON(w, http.StatusInternalServerError, httputil.ErrorResponse{Error: "acquire db connection: " + err.Error()})
			return
		}
		defer release()

		quotedTable := pgx.Identifier{req.Table}.Sanitize()

		if req.First {
			if req.CreateSQL != "" {
				if _, err := conn.Exec(ctx, req.CreateSQL); err != nil {
					httputil.JSON(w, http.StatusInternalServerError, httputil.ErrorResponse{Error: "create table: " + err.Error()})
					return
				}
			}
			empty, err := seedTableIsEmpty(ctx, conn, quotedTable)
			if err != nil {
				httputil.JSON(w, http.StatusInternalServerError, httputil.ErrorResponse{Error: "check table empty: " + err.Error()})
				return
			}
			if !empty {
				// The developer's own local writes win — drop this and every
				// remaining chunk for the table (the seeder stops sending on
				// {skipped:true}) without touching a single row.
				httputil.JSON(w, http.StatusOK, SeedResponse{Skipped: true})
				return
			}
		}

		if req.Data != "" {
			quotedCols := make([]string, len(req.Columns))
			for i, c := range req.Columns {
				quotedCols[i] = pgx.Identifier{c}.Sanitize()
			}
			copySQL := fmt.Sprintf("COPY %s (%s) FROM STDIN", quotedTable, strings.Join(quotedCols, ", "))
			if _, err := conn.Conn().PgConn().CopyFrom(ctx, strings.NewReader(req.Data), copySQL); err != nil {
				httputil.JSON(w, http.StatusInternalServerError, httputil.ErrorResponse{Error: "copy data: " + err.Error()})
				return
			}
		}
		// Data == "" is valid: a First chunk that only needed CreateSQL to
		// materialize an empty dependency table (see devseed.Seeder.seedTable
		// on the platform side, the tail case for an empty own-table skip).

		httputil.JSON(w, http.StatusOK, SeedResponse{})
	}
}

// seedTableIsEmpty reports whether quotedTable (already identifier-quoted)
// has any row, scoped by conn's current search_path.
func seedTableIsEmpty(ctx context.Context, conn SeedConn, quotedTable string) (bool, error) {
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+quotedTable+" LIMIT 1)").Scan(&exists); err != nil {
		return false, err
	}
	return !exists, nil
}
