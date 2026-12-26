package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Supported engine range. 18.7 carries the November 2026 security fixes for
// PostgreSQL 18; an older engine is refused.
const (
	SupportedMajor = 18
	MinimumVersion = 180007
)

// Connect opens one connection to a database on the configured engine. Every
// connection setting is explicit, so PG* environment variables cannot redirect it.
func (c Config) Connect(ctx context.Context, database string) (*pgx.Conn, error) {
	return c.ConnectAs(ctx, database, c.User, c.password)
}

// ConnectAs opens a connection as another role on the same engine. It exists to
// test issued credentials and role separation.
func (c Config) ConnectAs(ctx context.Context, database, user, password string) (*pgx.Conn, error) {
	cc, err := pgx.ParseConfig("host=127.0.0.1 port=1 user=unset dbname=unset sslmode=disable")
	if err != nil {
		return nil, errors.New("cannot prepare engine connection")
	}
	cc.Host, cc.Port, cc.Database = c.Host, c.Port, database
	cc.User, cc.Password = user, password
	harden(cc)
	if user == c.User {
		// Service sessions resolve only system names and always have limits.
		cc.RuntimeParams["search_path"] = "pg_catalog"
		cc.RuntimeParams["lock_timeout"] = "10s"
		cc.RuntimeParams["statement_timeout"] = "60s"
	}
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, fmt.Errorf("connect to engine database %q: %w", database, err)
	}
	return conn, nil
}

// harden drops every setting that could have come from the environment.
func harden(cc *pgx.ConnConfig) {
	cc.TLSConfig, cc.Fallbacks, cc.ValidateConnect = nil, nil, nil
	cc.ConnectTimeout = 5 * time.Second
	cc.RuntimeParams = map[string]string{"application_name": "gc-database", "client_encoding": "UTF8"}
}

// Pool opens a bounded pool for one role on a local engine. It asks for the
// password before each new connection, because a renewal may have changed it.
func Pool(ctx context.Context, host string, port uint16, database, user string, password func() (string, error), size int32) (*pgxpool.Pool, error) {
	local := Config{Environment: SyntheticDevelopment, Host: host, Port: port, User: user, PasswordFile: "/"}
	if err := local.validate(); err != nil {
		return nil, err
	}
	pc, err := pgxpool.ParseConfig("host=127.0.0.1 port=1 user=unset dbname=unset sslmode=disable")
	if err != nil {
		return nil, errors.New("cannot prepare engine pool")
	}
	cc := pc.ConnConfig
	cc.Host, cc.Port, cc.Database, cc.User = host, port, database, user
	harden(cc)
	pc.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) (err error) {
		cc.Password, err = password()
		return err
	}
	pc.MaxConns, pc.MinConns, pc.MaxConnIdleTime = size, 0, time.Minute
	return pgxpool.NewWithConfig(ctx, pc)
}

// Report is the result of a read-only engine preflight.
type Report struct {
	ServerVersion      int      `json:"server_version_num"`
	User               string   `json:"user"`
	Superuser          bool     `json:"superuser"`
	CreateRole         bool     `json:"create_role"`
	CreateDatabase     bool     `json:"create_database"`
	BypassRLS          bool     `json:"bypass_rls"`
	Replication        bool     `json:"replication"`
	PasswordEncryption string   `json:"password_encryption"`
	LogsValues         bool     `json:"logs_values"`
	OpenDatabases      []string `json:"open_databases"`
	Problems           []string `json:"problems"`
}

// Preflight reads engine facts and lists every reason to refuse the engine.
func Preflight(ctx context.Context, conn *pgx.Conn) (Report, error) {
	var r Report
	err := conn.QueryRow(ctx, `
		SELECT current_setting('server_version_num')::int, rolname::text, rolsuper,
		       rolcreaterole, rolcreatedb, rolbypassrls, rolreplication,
		       current_setting('password_encryption'),
		       current_setting('log_min_messages') NOT IN ('log', 'fatal', 'panic')
		           OR current_setting('log_min_error_statement') <> 'panic'
		           OR current_setting('log_error_verbosity') <> 'terse'
		           OR current_setting('log_statement') NOT IN ('none', 'ddl')
		           OR current_setting('log_min_duration_statement') <> '-1'
		           OR current_setting('log_min_duration_sample') <> '-1'
		           OR current_setting('log_transaction_sample_rate')::float8 <> 0,
		       ARRAY(SELECT datname::text FROM pg_database WHERE datallowconn AND EXISTS (
		           SELECT FROM aclexplode(coalesce(datacl, acldefault('d', datdba)))
		            WHERE grantee = 0 AND privilege_type = 'CONNECT') ORDER BY datname)
		  FROM pg_roles WHERE rolname = session_user`).Scan(
		&r.ServerVersion, &r.User, &r.Superuser, &r.CreateRole, &r.CreateDatabase,
		&r.BypassRLS, &r.Replication, &r.PasswordEncryption, &r.LogsValues, &r.OpenDatabases)
	if err != nil {
		return Report{}, fmt.Errorf("engine preflight: %w", err)
	}
	r.Problems = r.problems()
	return r, nil
}

func (r Report) problems() []string {
	found := []string{}
	add := func(bad bool, text string) {
		if bad {
			found = append(found, text)
		}
	}
	add(r.ServerVersion/10000 != SupportedMajor, "PostgreSQL major version is not qualified")
	add(r.ServerVersion/10000 == SupportedMajor && r.ServerVersion < MinimumVersion, "PostgreSQL minor release is missing required security fixes")
	add(r.Superuser, "service role must not be a superuser")
	add(r.BypassRLS, "service role must not bypass row-level security")
	add(r.Replication, "service role must not have replication")
	add(!r.CreateRole, "service role needs CREATEROLE")
	add(!r.CreateDatabase, "service role needs CREATEDB")
	add(r.PasswordEncryption != "scram-sha-256", "password_encryption must be scram-sha-256")
	add(r.LogsValues, "the engine writes stored values to its log; deploy/bootstrap.sql has the settings")
	// PostgreSQL opens postgres and template1 to every login role by default.
	add(len(r.OpenDatabases) > 0, "a database accepts connections from every role (PUBLIC)")
	return found
}
