package control

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
)

// Rollback removes a project whose database holds no objects, including one that
// was only partly provisioned. It refuses a database with any content.
func (m *Manager) Rollback(ctx context.Context, id, project string) (Operation, error) {
	plan, err := provision.Preview(project)
	if err != nil {
		return Operation{}, err
	}
	if !operationID.MatchString(id) {
		return Operation{}, ErrInvalidOperation
	}
	conn, err := m.open(ctx, project, false)
	if err != nil {
		return Operation{}, err
	}
	defer closeConn(conn)
	j := job{m, conn, plan}
	var op Operation
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		op, err = j.beginRollback(ctx, tx, id)
		return err
	})
	if err != nil || op.State == "succeeded" {
		return op, err
	}
	err = m.run(ctx, conn, &op, []step{{"database", j.dropEmptyDatabase}, {"roles", j.dropRoles}})
	if errors.Is(err, ErrNotEmpty) || errors.Is(err, ErrBusy) {
		if restoreErr := j.restore(ctx, id); restoreErr != nil {
			return op, errors.Join(err, restoreErr)
		}
		op.State = "superseded"
		return op, err
	}
	if err != nil {
		return op, err
	}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		for _, sql := range []string{
			`DELETE FROM control.resources WHERE project = $1`,
			`DELETE FROM control.projects WHERE slug = $1`,
		} {
			if _, err := tx.Exec(ctx, sql, project); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE control.operations SET state = 'succeeded', updated_at = now(), finished_at = now() WHERE id = $1::uuid`, id)
		return err
	})
	if err != nil {
		return op, fmt.Errorf("finish rollback: %w", err)
	}
	op.State = "succeeded"
	return op, nil
}

func (j job) beginRollback(ctx context.Context, tx pgx.Tx, id string) (Operation, error) {
	project := j.plan.Project
	op, known, err := resume(ctx, tx, id, "rollback", project, "")
	if known || err != nil {
		return op, err
	}
	tag, err := tx.Exec(ctx, `UPDATE control.projects SET state = 'releasing', updated_at = now() WHERE slug = $1`, project)
	if err != nil {
		return op, err
	}
	if tag.RowsAffected() == 0 {
		return op, ErrProjectUnknown
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM control.operations
		WHERE project = $1 AND kind = 'rollback' AND state IN ('running', 'failed'))`, project).Scan(&open); err != nil {
		return op, err
	}
	if open {
		return op, ErrOperationOpen
	}
	if _, err := tx.Exec(ctx, `UPDATE control.operations SET state = 'superseded', updated_at = now(), finished_at = now()
		WHERE project = $1 AND state IN ('running', 'failed')`, project); err != nil {
		return op, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO control.operations (id, kind, project, state) VALUES ($1::uuid, 'rollback', $2, 'running')`, id, project)
	return Operation{ID: id, Kind: "rollback", Project: project, State: "running", Step: "reserved", Attempts: 1}, err
}

// contents counts everything a person could have put in the database. The
// history tables that provisioning creates do not count.
const contents = `
	WITH user_schema AS (SELECT oid, nspname FROM pg_namespace
		WHERE nspname <> 'information_schema' AND nspname !~ '^pg_')
	SELECT (SELECT count(*) FROM pg_class JOIN user_schema s ON s.oid = relnamespace
	           WHERE NOT (nspname = 'gc_meta' AND relname IN ('migration', 'migration_pkey', 'change', 'change_pkey', 'change_id_seq')))
	     + (SELECT count(*) FROM pg_proc WHERE pronamespace IN (SELECT oid FROM user_schema))
	     + (SELECT count(*) FROM pg_type JOIN user_schema s ON s.oid = typnamespace
	           WHERE NOT (nspname = 'gc_meta' AND typname IN ('migration', '_migration', 'change', '_change')))
	     + (SELECT count(*) FROM pg_operator WHERE oprnamespace IN (SELECT oid FROM user_schema))
	     + (SELECT count(*) FROM pg_collation WHERE collnamespace IN (SELECT oid FROM user_schema))
	     + (SELECT count(*) FROM pg_ts_config WHERE cfgnamespace IN (SELECT oid FROM user_schema))
	     + (SELECT count(*) FROM pg_ts_dict WHERE dictnamespace IN (SELECT oid FROM user_schema))
	     + (SELECT count(*) FROM pg_publication)
	     + (SELECT count(*) FROM pg_foreign_server)
	     + (SELECT count(*) FROM user_schema WHERE nspname NOT IN ('app', 'public', 'gc_meta'))
	     + (SELECT count(*) FROM pg_extension WHERE extname <> 'plpgsql')
	     + (SELECT count(*) FROM pg_largeobject_metadata)`

func (j job) dropEmptyDatabase(ctx context.Context) error {
	owner, err := j.ownedRole(ctx, j.conn, "owner", j.plan.OwnerRole)
	if err != nil {
		return err
	}
	exists, err := j.ownedDatabase(ctx)
	if err != nil || !exists {
		return err
	}
	if !owner {
		return ErrCollision
	}
	if _, err := j.conn.Exec(ctx, j.assumeOwner()); err != nil {
		return err
	}
	if err := j.seal(ctx); err != nil {
		return err
	}
	inside, err := j.m.engine.Connect(ctx, j.plan.Database)
	if err != nil {
		return err
	}
	defer closeConn(inside)
	// Refuse new sessions first, then look: nothing can be added after the count.
	if err := j.asOwner(ctx, j.conn, "ALTER DATABASE "+ident(j.plan.Database)+" WITH ALLOW_CONNECTIONS false"); err != nil {
		return err
	}
	var others, objects int64
	if err := j.conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND pid <> $2`,
		j.plan.Database, inside.PgConn().PID()).Scan(&others); err != nil {
		return err
	}
	if others > 0 {
		return ErrBusy
	}
	if err := inside.QueryRow(ctx, contents).Scan(&objects); err != nil {
		return err
	}
	if objects > 0 {
		return ErrNotEmpty
	}
	closeConn(inside)
	// DROP DATABASE cannot run in a transaction. No FORCE: a session blocks it.
	if _, err := j.conn.Exec(ctx, "SET ROLE "+ident(j.plan.OwnerRole)); err != nil {
		return err
	}
	_, dropErr := j.conn.Exec(ctx, "DROP DATABASE "+ident(j.plan.Database))
	_, resetErr := j.conn.Exec(context.WithoutCancel(ctx), "RESET ROLE")
	return errors.Join(dropErr, resetErr)
}

// restore reopens a project after a refused rollback.
func (j job) restore(ctx context.Context, id string) error {
	if err := j.seal(ctx); err != nil {
		return err
	}
	if err := j.retire(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		// It gets back the state it had. A difference from the plan is no reason to
		// stop managing a project; verify reports it. A project that was never
		// finished stays reserved, and a new provision operation can finish it.
		if _, err := tx.Exec(ctx, `UPDATE control.projects p SET updated_at = now(), state = CASE WHEN EXISTS (
			SELECT FROM control.operations o WHERE o.project = p.slug AND o.kind = 'provision' AND o.state = 'succeeded' AND o.created_at >= p.created_at)
			THEN 'ready' ELSE 'reserved' END WHERE slug = $1`, j.plan.Project); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE control.operations SET state = 'superseded', updated_at = now(), finished_at = now() WHERE id = $1::uuid`, id)
		return err
	})
}

func (j job) dropRoles(ctx context.Context) error {
	return pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		roles := roleNames(j.plan)
		for i := len(roles) - 1; i >= 0; i-- {
			exists, err := j.ownedRole(ctx, tx, roles[i][0], roles[i][1])
			if err != nil {
				return err
			}
			if exists {
				if _, err := tx.Exec(ctx, "DROP ROLE "+ident(roles[i][1])); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
