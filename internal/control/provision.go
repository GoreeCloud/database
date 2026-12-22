package control

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
)

const (
	projectSchema = "app"
	metaSchema    = "gc_meta" // The project's own migration history.
)

// Enforced limits. A role can raise its own timeouts, but not these.
const (
	databaseConnections = 36
	ownerConnections    = 0
	migrateConnections  = 2
	appConnections      = 12
	readerConnections   = 4
	deployConnections   = 2
	apiConnections      = 12
)

func connectionLimit(purpose string) int {
	switch purpose {
	case "migrate":
		return migrateConnections
	case "app":
		return appConnections
	case "reader":
		return readerConnections
	case "deploy":
		return deployConnections
	case "api":
		return apiConnections
	}
	return ownerConnections
}

// changesSchema reports whether a role may switch to the project owner.
func changesSchema(purpose string) bool { return purpose == "migrate" || purpose == "deploy" }

// roleSettings are per-database session defaults, not a security boundary.
func roleSettings(purpose string) []string {
	statement := "30s"
	if changesSchema(purpose) {
		statement = "15min"
	}
	return []string{
		"search_path=app, pg_temp",
		"statement_timeout=" + statement,
		"lock_timeout=5s",
		"idle_in_transaction_session_timeout=60s",
	}
}

type job struct {
	m    *Manager
	conn *pgx.Conn
	plan provision.Plan
}

func (j job) service() string { return j.m.engine.User }

// Provision creates one isolated project database and its roles. The same
// operation ID can be sent again after any failure and never provisions twice.
func (m *Manager) Provision(ctx context.Context, id, project string) (Operation, error) {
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
		op, err = j.reserve(ctx, tx, id)
		return err
	})
	if err != nil || op.State == "succeeded" {
		return op, err
	}
	err = m.run(ctx, conn, &op, []step{
		{"roles", j.createRoles},
		{"database", j.createDatabase},
		{"seal", j.seal},
		{"schema", j.createSchema},
		{"settings", j.applySettings},
		{"retire", j.retire},
		{"verify", j.requireNoDrift},
	})
	if err != nil {
		return op, err
	}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE control.projects SET state = 'ready', updated_at = now() WHERE slug = $1`, project); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE control.operations SET state = 'succeeded', updated_at = now(), finished_at = now() WHERE id = $1::uuid`, id)
		return err
	})
	if err != nil {
		return op, fmt.Errorf("finish operation: %w", err)
	}
	op.State = "succeeded"
	return op, nil
}

// reserve records the request and every engine name before the engine changes.
func (j job) reserve(ctx context.Context, tx pgx.Tx, id string) (Operation, error) {
	project := j.plan.Project
	op, known, err := resume(ctx, tx, id, "provision", project, "")
	if known || err != nil {
		return op, err
	}
	var state string
	var open bool
	err = tx.QueryRow(ctx, `SELECT state, EXISTS (SELECT FROM control.operations o
		WHERE o.project = p.slug AND o.state IN ('running', 'failed'))
		FROM control.projects p WHERE slug = $1`, project).Scan(&state, &open)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := j.reserveNames(ctx, tx); err != nil {
			return op, err
		}
	case err != nil:
		return op, fmt.Errorf("read project: %w", err)
	case open:
		return op, ErrOperationOpen
	case state != "reserved":
		return op, ErrProjectExists
	}
	op = Operation{ID: id, Kind: "provision", Project: project, State: "running", Step: "reserved", Attempts: 1}
	if _, err := tx.Exec(ctx, `INSERT INTO control.operations (id, kind, project, state) VALUES ($1::uuid, 'provision', $2, 'running')`, id, project); err != nil {
		return op, fmt.Errorf("record operation: %w", err)
	}
	return op, nil
}

func (j job) reserveNames(ctx context.Context, tx pgx.Tx) error {
	roles := roleNames(j.plan)
	names := make([]string, 0, len(roles))
	for _, r := range roles {
		names = append(names, r[1])
	}
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = ANY($1))
		OR EXISTS (SELECT FROM pg_database WHERE datname = $2)`, names, j.plan.Database).Scan(&taken); err != nil {
		return fmt.Errorf("check engine names: %w", err)
	}
	if taken {
		return ErrCollision
	}
	if _, err := tx.Exec(ctx, `INSERT INTO control.projects (slug, state) VALUES ($1, 'reserved')`, j.plan.Project); err != nil {
		return fmt.Errorf("reserve project: %w", err)
	}
	const insert = `INSERT INTO control.resources (kind, name, purpose, project) VALUES ($1, $2, $3, $4)`
	if _, err := tx.Exec(ctx, insert, "database", j.plan.Database, "database", j.plan.Project); err != nil {
		return fmt.Errorf("reserve database name: %w", err)
	}
	for _, r := range roles {
		if _, err := tx.Exec(ctx, insert, "role", r[1], r[0], j.plan.Project); err != nil {
			return fmt.Errorf("reserve role name: %w", err)
		}
	}
	return nil
}

// ownedRole reports whether a role exists, and refuses one without our marker.
func (j job) ownedRole(ctx context.Context, q querier, purpose, name string) (bool, error) {
	var comment string
	err := q.QueryRow(ctx, `SELECT coalesce(shobj_description(oid, 'pg_authid'), '') FROM pg_roles WHERE rolname = $1`, name).Scan(&comment)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if comment != marker(j.plan.Project, purpose) {
		return false, ErrCollision
	}
	return true, nil
}

func (j job) createRoles(ctx context.Context) error {
	return pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		for _, r := range roleNames(j.plan) {
			exists, err := j.ownedRole(ctx, tx, r[0], r[1])
			if err != nil {
				return err
			}
			if exists {
				continue
			}
			err = execAll(ctx, tx,
				fmt.Sprintf("CREATE ROLE %s NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT CONNECTION LIMIT %d", ident(r[1]), connectionLimit(r[0])),
				// The marker holds only the validated slug and a fixed purpose.
				fmt.Sprintf("COMMENT ON ROLE %s IS '%s'", ident(r[1]), marker(j.plan.Project, r[0])))
			if err != nil {
				return err
			}
		}
		// Migrations must switch to the owner explicitly; nothing is inherited.
		return execAll(ctx, tx,
			"GRANT "+ident(j.plan.OwnerRole)+" TO "+ident(j.plan.MigrationRole)+", "+ident(j.plan.DeployRole)+" WITH ADMIN FALSE, INHERIT FALSE, SET TRUE",
			j.assumeOwner())
	})
}

// assumeOwner lets the service role act as the project owner until retire.
func (j job) assumeOwner() string {
	return "GRANT " + ident(j.plan.OwnerRole) + " TO " + ident(j.service()) + " WITH INHERIT FALSE, SET TRUE"
}

// ownedDatabase reports whether the database exists, and refuses a foreign one.
func (j job) ownedDatabase(ctx context.Context) (bool, error) {
	var owner string
	err := j.conn.QueryRow(ctx, `SELECT pg_get_userbyid(datdba)::text FROM pg_database WHERE datname = $1`, j.plan.Database).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != j.plan.OwnerRole {
		return false, ErrCollision
	}
	return true, nil
}

func (j job) createDatabase(ctx context.Context) error {
	exists, err := j.ownedDatabase(ctx)
	if err != nil || exists {
		return err
	}
	_, err = j.conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s OWNER %s %s CONNECTION LIMIT %d",
		ident(j.plan.Database), ident(j.plan.OwnerRole), databaseOptions, databaseConnections))
	return err
}

// asOwner runs statements in one transaction as the project owner.
func (j job) asOwner(ctx context.Context, conn *pgx.Conn, statements ...string) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		return execAll(ctx, tx, append([]string{"SET LOCAL ROLE " + ident(j.plan.OwnerRole)}, statements...)...)
	})
}

// seal removes PUBLIC access before the database accepts its first connection.
// The service role keeps CONNECT to inspect catalogs; it can read no user data.
func (j job) seal(ctx context.Context) error {
	db := ident(j.plan.Database)
	return j.asOwner(ctx, j.conn,
		"REVOKE ALL ON DATABASE "+db+" FROM PUBLIC",
		fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s, %s, %s, %s, %s, %s", db,
			ident(j.plan.MigrationRole), ident(j.plan.ApplicationRole), ident(j.plan.ReaderRole), ident(j.plan.DeployRole), ident(j.plan.APIRole), ident(j.service())),
		"ALTER DATABASE "+db+" WITH ALLOW_CONNECTIONS true")
}

func (j job) createSchema(ctx context.Context) error {
	conn, err := j.m.engine.Connect(ctx, j.plan.Database)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	app, reader, api := ident(j.plan.ApplicationRole), ident(j.plan.ReaderRole), ident(j.plan.APIRole)
	in := "ALTER DEFAULT PRIVILEGES IN SCHEMA " + projectSchema
	return j.asOwner(ctx, conn,
		"REVOKE ALL ON SCHEMA public FROM PUBLIC",
		"CREATE SCHEMA IF NOT EXISTS "+projectSchema,
		// The api role gets no table by default. A migration grants each one.
		"GRANT USAGE ON SCHEMA "+projectSchema+" TO "+app+", "+reader+", "+api,
		"ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC",
		in+" GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO "+app,
		in+" GRANT SELECT ON TABLES TO "+reader,
		in+" GRANT USAGE, SELECT ON SEQUENCES TO "+app,
		in+" GRANT EXECUTE ON FUNCTIONS TO "+app,
		"CREATE SCHEMA IF NOT EXISTS "+metaSchema,
		"CREATE TABLE IF NOT EXISTS "+metaSchema+`.migration (
			version integer PRIMARY KEY, name text NOT NULL, digest text NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now())`,
		"CREATE TABLE IF NOT EXISTS "+metaSchema+`.change (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(),
			caller text NOT NULL, client text NOT NULL, action text NOT NULL, relation text NOT NULL, row_key text NOT NULL)`,
		// The API can add a change record, but not read, edit or remove one.
		"GRANT USAGE ON SCHEMA "+metaSchema+" TO "+api,
		"GRANT INSERT (caller, client, action, relation, row_key) ON "+metaSchema+".change TO "+api)
}

func (j job) applySettings(ctx context.Context) error {
	prefix := " IN DATABASE " + ident(j.plan.Database) + " SET "
	return pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		for _, r := range roleNames(j.plan)[1:] {
			alter := "ALTER ROLE " + ident(r[1]) + prefix
			statement := "'30s'"
			if changesSchema(r[0]) {
				statement = "'15min'"
			}
			if err := execAll(ctx, tx,
				alter+"search_path = "+projectSchema+", pg_temp",
				alter+"statement_timeout = "+statement,
				alter+"lock_timeout = '5s'",
				alter+"idle_in_transaction_session_timeout = '60s'"); err != nil {
				return err
			}
		}
		return nil
	})
}

// retire removes the service role's ability to act as the project owner.
func (j job) retire(ctx context.Context) error {
	_, err := j.conn.Exec(ctx, "REVOKE "+ident(j.plan.OwnerRole)+" FROM "+ident(j.service()))
	return err
}

func (j job) requireNoDrift(ctx context.Context) error {
	drift, err := j.drift(ctx)
	if err != nil {
		return err
	}
	if len(drift) > 0 {
		return fmt.Errorf("provisioned state differs from the plan: %v", drift)
	}
	return nil
}
