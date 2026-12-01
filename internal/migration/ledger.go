package migration

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mirrorstack-ai/app-module-sdk/db"
)

// The per-app migration ledger (#276; options and rollout in
// docs/concepts/migration-ledger.md): one table per (app, module) INSIDE the app
// schema with the module's own prefix, so it survives uninstall with the data,
// needs no new grant and is invisible to other modules. A migration and its row
// commit in ONE transaction, and the "already recorded?" check runs under an
// advisory lock. A version is recorded only because its SQL committed here, or
// because the platform's watermark vouches for it (baseline): never guessed.

// ledgerTable is placeholder-form: the app-scope lifecycle querier resolves
// __MODULE_ID__ to the module id (<= 36 + 17 chars, under Postgres's 63).
const ledgerTable = "__MODULE_ID___migration_ledger"

// ledgerLockSQL is transaction-scoped: it cannot leak to a pooled connection.
const ledgerLockSQL = `SELECT pg_advisory_xact_lock(hashtext(current_schema() || '.` + ledgerTable + `'))`

const ledgerCreateSQL = ledgerLockSQL + `;
CREATE TABLE IF NOT EXISTS ` + ledgerTable + ` (
    version    text PRIMARY KEY,
    name       text NOT NULL DEFAULT '',
    applied_at timestamptz NOT NULL DEFAULT now(),
    baseline   boolean NOT NULL DEFAULT false
)`

// preLedgerSQL answers "is this app in the pre-ledger state": the ledger holds no
// row AND the module already owns tables here (other than the ledger itself).
// That is exactly an app installed on an SDK without the ledger and uninstalled
// (uninstall keeps the tables): its migrations ran, nothing recorded them.
const preLedgerSQL = `SELECT NOT EXISTS (SELECT 1 FROM ` + ledgerTable + `)
	AND EXISTS (SELECT 1 FROM information_schema.tables
		WHERE table_schema = current_schema()
		AND starts_with(table_name, '__MODULE_ID___')
		AND table_name NOT IN ('` + ledgerTable + `', '__MODULE_ID___contributions', '__MODULE_ID___audit_outbox'))`

// schemaAlreadyAdvanced reports a Postgres error that says "the kept tables are
// already past this migration", the evidence the SDK adopts on a pre-ledger app:
//   - "already exists": 42710 duplicate_object (a constraint, a type), 42P07
//     duplicate_table (a table or index), 42701 duplicate_column, 42723
//     duplicate_function, 42P06 duplicate_schema: the migration's own object is
//     already there.
//   - "undefined": 42703 undefined_column, 42P01 undefined_table, 42704
//     undefined_object: a LATER migration renamed or dropped what this one names
//     (quiz-core 0001 indexes a column a later migration renamed).
//
// Both only count in the pre-ledger state (see preLedgerSQL): the module's tables
// are there and the platform sent no watermark, so every migration ran before on
// this app in order and the old install completed. On a fresh install, with
// ledger rows, or with a platform watermark, the same error stays fatal. Every
// adopted version is recorded baseline=true, so the guess is auditable in the
// ledger and the platform's appliedThrough still replaces it when it is sent.
// A syntax error, a permission error or anything else is never adopted.
func schemaAlreadyAdvanced(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return false
	}
	switch pe.Code {
	case "42710", "42P07", "42701", "42723", "42P06", "42703", "42P01", "42704":
		return true
	}
	return false
}

// StepError is a failed migration step; it lets a caller log the failing CLASS
// (version, SQLSTATE via errors.As) without reading the module's own message.
type StepError struct {
	Op      string // "apply" or "revert"
	Version string
	Err     error
}

func (e *StepError) Error() string {
	return fmt.Sprintf("mirrorstack/migration: %s %s: %v", e.Op, e.Version, e.Err)
}

func (e *StepError) Unwrap() error { return e.Err }

// Through returns the migrations at or below version (which need not exist: a
// squashed module can hold a platform watermark above anything on disk).
func Through(migrations []Migration, version string) ([]Migration, error) {
	limit, err := versionInt(version, -1)
	if err != nil {
		return nil, err
	}
	out := make([]Migration, 0, len(migrations))
	for _, m := range migrations {
		if n, err := strconv.Atoi(m.Version); err == nil && n <= limit {
			out = append(out, m)
		}
	}
	return out, nil
}

// ApplyTracked is Apply with the ledger: recorded versions are skipped, and the
// result lists every version now in effect, skipped ones included (the platform
// reads the highest as its watermark). baseline is what the PLATFORM says was
// applied before this call (upgrade's "from", install's appliedThrough):
// recorded baseline=true, not run. Only for the app-scope runner with a schema
// in ctx.
//
// With no baseline on a pre-ledger app (no ledger row, but the module's tables
// are there: see preLedgerSQL) a migration that fails with an "already exists"
// or "undefined column/table" error (schemaAlreadyAdvanced) is ADOPTED: recorded baseline=true and the run continues. That is the
// reinstall after an uninstall on an SDK that predates the ledger, where the
// platform sent no watermark. Any other failure still stops the call.
func ApplyTracked(ctx context.Context, runTx TxRunner, fsys fs.FS, migrations, baseline []Migration) (applied []string, err error) {
	if len(migrations) == 0 && len(baseline) == 0 {
		return nil, nil
	}
	var adopt bool
	if err := runTx(ctx, func(q db.Querier) error {
		if _, err := q.Exec(ctx, ledgerCreateSQL); err != nil {
			return err
		}
		if len(baseline) == 0 {
			if err := q.QueryRow(ctx, preLedgerSQL).Scan(&adopt); err != nil {
				return err
			}
		}
		for _, m := range baseline {
			if _, err := q.Exec(ctx, `INSERT INTO `+ledgerTable+` (version, name, baseline)
				VALUES ($1, $2, true) ON CONFLICT (version) DO NOTHING`, m.Version, m.Name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("mirrorstack/migration: ledger: %w", err)
	}
	for _, mig := range migrations {
		content, err := fs.ReadFile(fsys, mig.UpFile)
		if err == nil {
			err = runTx(ctx, func(q db.Querier) error { return runIfUnrecorded(ctx, q, mig, string(content)) })
		}
		if err != nil && adopt && schemaAlreadyAdvanced(err) {
			// The failed transaction rolled back whole; record the version on its own.
			err = runTx(ctx, func(q db.Querier) error {
				_, err := q.Exec(ctx, `INSERT INTO `+ledgerTable+` (version, name, baseline)
					VALUES ($1, $2, true) ON CONFLICT (version) DO NOTHING`, mig.Version, mig.Name)
				return err
			})
		}
		if err != nil {
			return applied, &StepError{Op: "apply", Version: mig.Version, Err: err}
		}
		applied = append(applied, mig.Version)
	}
	return applied, nil
}

func runIfUnrecorded(ctx context.Context, q db.Querier, mig Migration, sql string) error {
	if _, err := q.Exec(ctx, ledgerLockSQL); err != nil {
		return fmt.Errorf("lock ledger: %w", err)
	}
	var recorded bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+ledgerTable+` WHERE version = $1)`,
		mig.Version).Scan(&recorded); err != nil {
		return fmt.Errorf("read ledger: %w", err)
	}
	if recorded {
		return nil
	}
	if _, err := q.Exec(ctx, sql); err != nil {
		return fmt.Errorf("exec migration sql: %w", err)
	}
	_, err := q.Exec(ctx, `INSERT INTO `+ledgerTable+` (version, name) VALUES ($1, $2)
		ON CONFLICT (version) DO NOTHING`, mig.Version, mig.Name)
	return err
}

// ApplyDownTracked is ApplyDown with the ledger: each reverted version's row is
// deleted in the same transaction as its down SQL, so it re-applies later.
// baseline is what the platform says is applied before the call (downgrade's
// "from"): a pre-ledger app gets those versions recorded, as upgrade does, so a
// ledger born here is not an empty one that later re-runs the versions never
// reverted. Reverted rows are then deleted from it.
func ApplyDownTracked(ctx context.Context, runTx TxRunner, fsys fs.FS, migrations, baseline []Migration) (reverted []string, err error) {
	if len(migrations) == 0 {
		return nil, nil
	}
	for _, mig := range migrations {
		if mig.DownFile == "" {
			return nil, fmt.Errorf("mirrorstack/migration: missing down file for version %s", mig.Version)
		}
	}
	if err := runTx(ctx, func(q db.Querier) error {
		if _, err := q.Exec(ctx, ledgerCreateSQL); err != nil {
			return err
		}
		for _, m := range baseline {
			if _, err := q.Exec(ctx, `INSERT INTO `+ledgerTable+` (version, name, baseline)
				VALUES ($1, $2, true) ON CONFLICT (version) DO NOTHING`, m.Version, m.Name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("mirrorstack/migration: ledger: %w", err)
	}
	for _, mig := range migrations {
		content, err := fs.ReadFile(fsys, mig.DownFile)
		if err == nil {
			err = runTx(ctx, func(q db.Querier) error { return runDownAndForget(ctx, q, mig, string(content)) })
		}
		if err != nil {
			return reverted, &StepError{Op: "revert", Version: mig.Version, Err: err}
		}
		reverted = append(reverted, mig.Version)
	}
	return reverted, nil
}

func runDownAndForget(ctx context.Context, q db.Querier, mig Migration, sql string) error {
	if _, err := q.Exec(ctx, ledgerLockSQL); err != nil {
		return fmt.Errorf("lock ledger: %w", err)
	}
	if _, err := q.Exec(ctx, sql); err != nil {
		return fmt.Errorf("exec down sql: %w", err)
	}
	_, err := q.Exec(ctx, `DELETE FROM `+ledgerTable+` WHERE version = $1`, mig.Version)
	return err
}
