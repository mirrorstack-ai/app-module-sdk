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

Never guessed: a version is recorded because its SQL committed here, or because
the platform's watermark vouches for it. Install carries no watermark, so tables
with **no** ledger re-run everything exactly as before. The remaining exposure is
an app uninstalled before its module ships on this SDK and reinstalled after,
with no upgrade call between: it meets today's non-repeatable migrations once
(module fixes: ms-app-modules#929). An `appliedThrough` sent by the platform
would close it; not built.

Editing an already-applied migration does nothing on an app that recorded it.
