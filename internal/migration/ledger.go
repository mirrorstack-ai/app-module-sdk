package migration

import (
	"context"
	"fmt"
	"io/fs"
	"strconv"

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
// applied before this call (upgrade's "from"): recorded baseline=true, not run;
// install passes none. Only for the app-scope runner with a schema in ctx.
func ApplyTracked(ctx context.Context, runTx TxRunner, fsys fs.FS, migrations, baseline []Migration) (applied []string, err error) {
	if len(migrations) == 0 && len(baseline) == 0 {
		return nil, nil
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
		content, err := fs.ReadFile(fsys, mig.UpFile)
		if err == nil {
			err = runTx(ctx, func(q db.Querier) error { return runIfUnrecorded(ctx, q, mig, string(content)) })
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
func ApplyDownTracked(ctx context.Context, runTx TxRunner, fsys fs.FS, migrations []Migration) (reverted []string, err error) {
	if len(migrations) == 0 {
		return nil, nil
	}
	for _, mig := range migrations {
		if mig.DownFile == "" {
			return nil, fmt.Errorf("mirrorstack/migration: missing down file for version %s", mig.Version)
		}
	}
	if err := runTx(ctx, func(q db.Querier) error { _, err := q.Exec(ctx, ledgerCreateSQL); return err }); err != nil {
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
