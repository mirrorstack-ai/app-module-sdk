# Reinstall and the migration ledger

Uninstall keeps a module's per-app tables (the data stays) but removes the
platform's install row and, with it, the migration watermark. A reinstall then
reaches the SDK as a first install over existing tables, and the old stateless
`InstallHandler` re-ran every `sql/app` migration: any that was not repeatable
(`ADD CONSTRAINT` with no `DROP`, an unguarded `CREATE INDEX`) failed the install
with a 500 on every reinstall (TB5, 2026-11-30: user-core, quiz-core; #276).

## How it works

On the deployed app-scope path (the body carries an app `schema`) the SDK keeps
`<module id>_migration_ledger(version PK, name, applied_at, baseline)` in the
app schema, one per (app, module).

- A migration and its ledger row commit in **one transaction**, under a
  transaction-scoped advisory lock: a version is recorded iff its SQL ran, and
  concurrent lifecycle calls serialise.
- **Install** skips recorded versions; `applied` lists every version in effect
  (the platform reads the highest as its watermark).
- **Upgrade** also records every migration at or below `from` as `baseline=true`
  without running it: the platform's watermark vouches for them. This is how an
  install that predates the ledger gets one, even for an empty window.
- **Downgrade** deletes the reverted rows with the down SQL, so they re-apply later.
- Module scope and the dev tunnel's bare body are unchanged (stateless).

A failed hop logs one Warn line on the request logger: `hop`, `scope`, `step`,
`status`, `version`, `sqlstate`, `ledger` (plus `module_id`, `request_id`),
never the error text, which is the module's and may hold tenant data.

## Isolation

One table per (app, module), in that app's schema, with the module's own prefix:
the module's role owns what it owned before and nothing of anyone else's, and the
platform's prefix-based `RepairModuleTableOwnership` hands it to the new role on
reinstall. No grant is added and no other app's ledger is read.

## Baseline rule

Never guessed: a version is recorded because its SQL committed here, because
the platform's watermark vouches for it, or because Postgres itself said its
object already exists (below).

**An app uninstalled before its module ships on this SDK** has tables and no
ledger. Two paths close it:

1. `appliedThrough` on the install body (the platform keeps its per-(app, module)
   watermark across uninstall and sends it): every migration at or below it is
   recorded `baseline=true` and not run. The SDK half is built; the platform
   sending it is the follow-up (api-platform).
2. Without it, the SDK checks the app is in the pre-ledger state (the ledger
   holds no row AND the module already owns tables here, not counting the
   SDK-owned `_contributions`, `_audit_outbox` and the ledger itself) and
   **adopts** a migration that fails with Postgres's own schema evidence: an
   "already exists" error (SQLSTATE 42710, 42P07, 42701, 42723, 42P06: the object
   is there) or an "undefined" one (42703, 42P01, 42704: a later migration
   renamed or dropped what this one names, e.g. quiz-core 0001 indexing a
   renamed column). The failed transaction rolled back whole, and the version is
   recorded `baseline=true` (auditable in the ledger) and the run continues. The
   reasoning: in that state every migration already ran in order on this app and
   the old install completed. A fresh install (no tables), a ledger that already
   has rows, a platform watermark, and every other failure (syntax, permission)
   still stop the call. This is a guess the SDK can audit, not prove: the
   platform's `appliedThrough` (path 1) replaces it as soon as it is sent.

Downgrade baselines from `from` the same way upgrade does, so a ledger born on a
downgrade is not an empty one.

The error text of a failed hop goes into the HTTP response body as before; only
the log line is class-only.

Editing an already-applied migration does nothing on an app that recorded it.
