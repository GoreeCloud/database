package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These tests need the disposable engine started by scripts/engine-test.sh.

func load(t *testing.T, variable string) engine.Config {
	t.Helper()
	path := os.Getenv(variable)
	if path == "" {
		t.Skip("no disposable engine; run scripts/engine-test.sh")
	}
	c, err := engine.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func manager(t *testing.T) *Manager {
	t.Helper()
	m := New(load(t, "GC_DATABASE_TEST_ENGINE"))
	if err := m.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m
}

func superuser(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	conn, err := load(t, "GC_DATABASE_TEST_SUPERUSER").Connect(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeConn(conn) })
	return conn
}

var sequence struct {
	sync.Mutex
	n int
}

func newID() string {
	sequence.Lock()
	defer sequence.Unlock()
	sequence.n++
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffff<<12|int64(sequence.n))
}

func mustProvision(t *testing.T, m *Manager, project string) {
	t.Helper()
	op, err := m.Provision(t.Context(), newID(), project)
	if err != nil || op.State != "succeeded" {
		t.Fatalf("provision %s: %+v %v", project, op, err)
	}
}

func login(t *testing.T, m *Manager, project, role string) Credential {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential.json")
	if _, err := m.IssueCredential(t.Context(), project, role, time.Hour, path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c Credential
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func connectAs(t *testing.T, m *Manager, c Credential, database string) *pgx.Conn {
	t.Helper()
	conn, err := m.engine.ConnectAs(t.Context(), database, c.User, c.Password)
	if err != nil {
		t.Fatalf("connect %s to %s: %v", c.User, database, err)
	}
	t.Cleanup(func() { closeConn(conn) })
	return conn
}

func allow(t *testing.T, conn *pgx.Conn, statements ...string) {
	t.Helper()
	for _, sql := range statements {
		if _, err := conn.Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// deny requires one exact SQLSTATE, so an unrelated error cannot pass as denial.
func deny(t *testing.T, conn *pgx.Conn, code string, statements ...string) {
	t.Helper()
	for _, sql := range statements {
		_, err := conn.Exec(t.Context(), sql)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != code {
			t.Errorf("%s: want SQLSTATE %s, got %v", sql, code, err)
		}
	}
}

const insufficientPrivilege = "42501"

func names(t *testing.T, project string) int {
	t.Helper()
	var n int
	if err := superuser(t, "postgres").QueryRow(t.Context(), `SELECT (SELECT count(*) FROM pg_roles WHERE rolname LIKE $1)
		+ (SELECT count(*) FROM pg_database WHERE datname = $2)`,
		strings.ReplaceAll("gc_"+project+"_", "_", `\_`)+"%", "gc_"+project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRolesHaveOnlyTheirPrivileges(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "roles")
	migrate := connectAs(t, m, login(t, m, "roles", "migrate"), "gc_roles")
	deny(t, migrate, insufficientPrivilege, "CREATE TABLE app.direct (id int)", "CREATE TABLE public.direct (id int)", "CREATE TEMP TABLE t (id int)")
	allow(t, migrate, "SET ROLE gc_roles_owner",
		"CREATE TABLE note (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, body text NOT NULL)",
		"CREATE FUNCTION app.twice(n int) RETURNS int LANGUAGE sql IMMUTABLE RETURN n * 2", "RESET ROLE")

	app := connectAs(t, m, login(t, m, "roles", "app"), "gc_roles")
	allow(t, app, "INSERT INTO note (body) VALUES ('synthetic')", "UPDATE note SET body = 'changed'", "SELECT * FROM note", "SELECT app.twice(2)")
	deny(t, app, insufficientPrivilege, "CREATE TABLE app.x (id int)", "CREATE TABLE public.x (id int)", "CREATE TEMP TABLE x (id int)",
		"CREATE SCHEMA x", "DROP TABLE note", "TRUNCATE note", "ALTER TABLE note ADD COLUMN x int", "SET ROLE gc_roles_owner",
		"SET ROLE gc_roles_migrate", "SET ROLE gc_provisioner", "CREATE ROLE x", "CREATE DATABASE x",
		"COPY note TO PROGRAM 'true'", "COPY note TO '/tmp/x'", "SELECT pg_read_file('/etc/passwd')")

	reader := connectAs(t, m, login(t, m, "roles", "reader"), "gc_roles")
	allow(t, reader, "SELECT * FROM note")
	deny(t, reader, insufficientPrivilege, "INSERT INTO note (body) VALUES ('x')", "UPDATE note SET body = 'x'", "DELETE FROM note", "SELECT app.twice(2)")

	// The service role sees names and settings, never project data.
	service, err := m.engine.Connect(t.Context(), "gc_roles")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeConn(service) })
	deny(t, service, insufficientPrivilege, "SELECT * FROM app.note", "SET ROLE gc_roles_owner", "SET ROLE gc_roles_app")
	if drift, err := m.Verify(t.Context(), "roles"); err != nil || len(drift) != 0 {
		t.Fatalf("normal use must not count as drift: %v %v", drift, err)
	}
}

func TestProjectsCannotReachEachOther(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "tenant_a")
	mustProvision(t, m, "tenant_b")
	for _, role := range []string{"app", "reader", "migrate"} {
		c := login(t, m, "tenant_a", role)
		connectAs(t, m, c, "gc_tenant_a")
		for _, other := range []string{"gc_tenant_b", "gc_control", "postgres", "template1"} {
			conn, err := m.engine.ConnectAs(t.Context(), other, c.User, c.Password)
			if err == nil {
				closeConn(conn)
				t.Errorf("%s of tenant_a connected to %s", role, other)
				continue
			}
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != insufficientPrivilege {
				t.Errorf("%s to %s: want a privilege denial, got %v", role, other, err)
			}
		}
	}
	conn := connectAs(t, m, login(t, m, "tenant_a", "migrate"), "gc_tenant_a")
	deny(t, conn, insufficientPrivilege, "SET ROLE gc_tenant_b_owner", "GRANT gc_tenant_b_owner TO gc_tenant_a_app",
		"ALTER ROLE gc_tenant_b_app CONNECTION LIMIT 1", "ALTER DATABASE gc_tenant_b CONNECTION LIMIT 1")
	// Acting as an owner gives no reach either.
	allow(t, conn, "SET ROLE gc_tenant_a_owner")
	deny(t, conn, insufficientPrivilege, "SET ROLE gc_tenant_b_owner", "ALTER DATABASE gc_tenant_b CONNECTION LIMIT 1", "DROP ROLE gc_tenant_b_app")
}

func TestOperationIDsAreIdempotent(t *testing.T) {
	m := manager(t)
	id := newID()
	first, err := m.Provision(t.Context(), id, "replay")
	if err != nil || first.Replayed {
		t.Fatalf("%+v %v", first, err)
	}
	again, err := m.Provision(t.Context(), id, "replay")
	if err != nil || !again.Replayed || again.Attempts != 1 {
		t.Fatalf("replay changed the operation: %+v %v", again, err)
	}
	if _, err := m.Provision(t.Context(), id, "other"); !errors.Is(err, ErrOperationConflict) {
		t.Errorf("reused ID for another project: %v", err)
	}
	if _, err := m.Rollback(t.Context(), id, "replay"); !errors.Is(err, ErrOperationConflict) {
		t.Errorf("reused ID for another kind: %v", err)
	}
	if _, err := m.Provision(t.Context(), newID(), "replay"); !errors.Is(err, ErrProjectExists) {
		t.Errorf("provisioned an existing project: %v", err)
	}
	if n := names(t, "other"); n != 0 {
		t.Errorf("a refused request created %d resources", n)
	}
	for _, bad := range []string{"", "x", strings.ToUpper("abcdef00-0000-4000-8000-000000000000"), id + " "} {
		if _, err := m.Provision(t.Context(), bad, "badid"); !errors.Is(err, ErrInvalidOperation) {
			t.Errorf("accepted operation ID %q", bad)
		}
	}
	if _, err := m.Status(t.Context(), newID()); !errors.Is(err, ErrOperationUnknown) {
		t.Errorf("unknown operation: %v", err)
	}
}

func TestConcurrentRequestsProvisionOnce(t *testing.T) {
	m := manager(t)
	const workers = 6
	run := func(project string, id func() string) (created, replayed, exists int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for range workers {
			wg.Go(func() {
				op, err := m.Provision(context.Background(), id(), project)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil && op.Replayed:
					replayed++
				case err == nil:
					created++
				case errors.Is(err, ErrProjectExists):
					exists++
				default:
					t.Errorf("unexpected result: %v", err)
				}
			})
		}
		wg.Wait()
		return
	}
	shared := newID()
	if c, r, _ := run("race_same", func() string { return shared }); c != 1 || r != workers-1 {
		t.Errorf("same ID: created %d, replayed %d", c, r)
	}
	if c, _, e := run("race_diff", newID); c != 1 || e != workers-1 {
		t.Errorf("different IDs: created %d, refused %d", c, e)
	}
}

var provisionSteps = []string{"roles", "database", "seal", "schema", "settings", "retire", "verify"}

func TestProvisionResumesAfterLosingTheProcess(t *testing.T) {
	m := manager(t)
	for i, lost := range provisionSteps {
		project := fmt.Sprintf("lost_%d", i)
		id := newID()
		m.fault = func(step string) error {
			if step == lost {
				return errLost
			}
			return nil
		}
		if _, err := m.Provision(t.Context(), id, project); !errors.Is(err, errLost) {
			t.Fatalf("fault after %s did not happen: %v", lost, err)
		}
		m.fault = nil
		if op, err := m.Status(t.Context(), id); err != nil || op.State != "running" {
			t.Fatalf("lost operation must stay running: %+v %v", op, err)
		}
		if _, err := m.Provision(t.Context(), newID(), project); !errors.Is(err, ErrOperationOpen) {
			t.Errorf("a second operation started over a lost one: %v", err)
		}
		if _, err := m.IssueCredential(t.Context(), project, "app", time.Hour, filepath.Join(t.TempDir(), "c")); !errors.Is(err, ErrProjectNotReady) {
			t.Errorf("issued a login for an unfinished project: %v", err)
		}
		op, err := m.Provision(t.Context(), id, project)
		if err != nil || op.State != "succeeded" || op.Attempts != 2 {
			t.Fatalf("resume after %s: %+v %v", lost, op, err)
		}
		if drift, err := m.Verify(t.Context(), project); err != nil || len(drift) != 0 {
			t.Fatalf("drift after resume from %s: %v %v", lost, drift, err)
		}
	}
}

func TestFailureIsRecordedWithoutEngineText(t *testing.T) {
	m := manager(t)
	id := newID()
	m.fault = func(step string) error {
		if step == "schema" {
			return &pgconn.PgError{Code: "53100", Message: "private detail"}
		}
		return nil
	}
	if _, err := m.Provision(t.Context(), id, "failing"); err == nil {
		t.Fatal("fault was ignored")
	}
	m.fault = nil
	op, err := m.Status(t.Context(), id)
	if err != nil || op.State != "failed" || op.ErrorCode != "schema:53100" {
		t.Fatalf("%+v %v", op, err)
	}
	if op, err = m.Provision(t.Context(), id, "failing"); err != nil || op.State != "succeeded" || op.ErrorCode != "" {
		t.Fatalf("retry after failure: %+v %v", op, err)
	}
}

func TestForeignNamesAreNeverAdopted(t *testing.T) {
	m := manager(t)
	su := superuser(t, "postgres")
	allow(t, su, "CREATE ROLE gc_foreign_app", "CREATE DATABASE gc_foreign_db ALLOW_CONNECTIONS false")
	for _, project := range []string{"foreign", "foreign_db"} {
		if _, err := m.Provision(t.Context(), newID(), project); !errors.Is(err, ErrCollision) {
			t.Errorf("%s: %v", project, err)
		}
		if n := names(t, project); n != 1 {
			t.Errorf("%s: want only the foreign resource, found %d", project, n)
		}
		if _, err := m.Rollback(t.Context(), newID(), project); !errors.Is(err, ErrProjectUnknown) {
			t.Errorf("rollback of a foreign name: %v", err)
		}
	}
	// A role swapped in after the reservation is refused as well.
	id := newID()
	m.fault = func(string) error { return errLost }
	_, _ = m.Provision(t.Context(), id, "swapped")
	m.fault = nil
	allow(t, su, "COMMENT ON ROLE gc_swapped_app IS 'someone else'")
	if _, err := m.Provision(t.Context(), id, "swapped"); !errors.Is(err, ErrCollision) {
		t.Errorf("adopted a role without our marker: %v", err)
	}
	if _, err := m.Rollback(t.Context(), newID(), "swapped"); !errors.Is(err, ErrCollision) {
		t.Errorf("dropped a role without our marker: %v", err)
	}
	if n := names(t, "swapped"); n != 6 {
		t.Errorf("roles were removed: %d left", n)
	}
}

func TestVerifyReportsDrift(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "drift")
	su, inside := superuser(t, "postgres"), superuser(t, "gc_drift")
	for name, c := range map[string]struct {
		conn          *pgx.Conn
		change, reset string
		want          string
	}{
		"public connect":   {su, "GRANT CONNECT ON DATABASE gc_drift TO PUBLIC", "REVOKE CONNECT ON DATABASE gc_drift FROM PUBLIC", ""},
		"public temporary": {su, "GRANT TEMPORARY ON DATABASE gc_drift TO PUBLIC", "REVOKE TEMPORARY ON DATABASE gc_drift FROM PUBLIC", "PUBLIC may TEMPORARY"},
		"role attribute":   {su, "ALTER ROLE gc_drift_app BYPASSRLS", "ALTER ROLE gc_drift_app NOBYPASSRLS", "bypassrls=t"},
		"membership":       {su, "GRANT gc_drift_owner TO gc_drift_app", "REVOKE gc_drift_owner FROM gc_drift_app", "member gc_drift_app of gc_drift_owner"},
		"broad membership": {su, "GRANT pg_read_all_data TO gc_drift_reader", "REVOKE pg_read_all_data FROM gc_drift_reader", "of pg_read_all_data"},
		"setting":          {su, "ALTER ROLE gc_drift_app IN DATABASE gc_drift SET statement_timeout = 0", "ALTER ROLE gc_drift_app IN DATABASE gc_drift SET statement_timeout = '30s'", "statement_timeout=0"},
		"connection limit": {su, "ALTER DATABASE gc_drift CONNECTION LIMIT -1", "ALTER DATABASE gc_drift CONNECTION LIMIT 36", "limit=-1"},
		"schema grant":     {inside, "GRANT CREATE ON SCHEMA app TO gc_drift_app", "REVOKE CREATE ON SCHEMA app FROM gc_drift_app", "gc_drift_app may CREATE"},
		"public table":     {inside, "CREATE TABLE app.open (id int); ALTER TABLE app.open OWNER TO gc_drift_owner; GRANT SELECT ON app.open TO PUBLIC", "DROP TABLE app.open", "app.open open to PUBLIC"},
		"foreign owner":    {inside, "CREATE TABLE app.odd (id int)", "DROP TABLE app.odd", "app.odd owned by postgres"},
	} {
		allow(t, c.conn, c.change)
		drift, err := m.Verify(t.Context(), "drift")
		if name == "public connect" {
			if !errors.Is(err, ErrEngineRefused) {
				t.Errorf("%s: want the engine to be refused, got %v %v", name, drift, err)
			}
		} else if err != nil || !strings.Contains(strings.Join(drift, "\n"), c.want) {
			t.Errorf("%s: want %q, got %v %v", name, c.want, drift, err)
		}
		allow(t, c.conn, c.reset)
		if drift, err := m.Verify(t.Context(), "drift"); err != nil || len(drift) != 0 {
			t.Fatalf("%s: reset left drift %v %v", name, drift, err)
		}
	}
}

// A refused rollback must not cost the project anything, also when someone has
// changed it by hand.
func TestRefusedRollbackKeepsAChangedProjectManaged(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "handmade")
	allow(t, superuser(t, "gc_handmade"), "CREATE TABLE app.by_hand (id int)")
	before, err := m.Verify(t.Context(), "handmade")
	if err != nil || len(before) == 0 {
		t.Fatalf("the change by hand is not reported: %v %v", before, err)
	}
	if _, err := m.Rollback(t.Context(), newID(), "handmade"); !errors.Is(err, ErrNotEmpty) && !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback: %v", err)
	}
	if after, err := m.Verify(t.Context(), "handmade"); err != nil || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("after a refused rollback: %v %v", after, err)
	}
	login(t, m, "handmade", "app")

	// One that was never finished is still not ready.
	m.fault = func(step string) error {
		if step == "schema" {
			return errors.New("synthetic")
		}
		return nil
	}
	if _, err := m.Provision(t.Context(), newID(), "halfmade"); err == nil {
		t.Fatal("not interrupted")
	}
	m.fault = nil
	allow(t, superuser(t, "gc_halfmade"), "CREATE TABLE public.by_hand (id int)")
	if _, err := m.Rollback(t.Context(), newID(), "halfmade"); !errors.Is(err, ErrNotEmpty) && !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := m.Verify(t.Context(), "halfmade"); !errors.Is(err, ErrProjectNotReady) {
		t.Errorf("an unfinished project became ready: %v", err)
	}
}

func TestRollbackRemovesOnlyEmptyProjects(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "undo")
	c := login(t, m, "undo", "migrate")
	conn := connectAs(t, m, c, "gc_undo")
	if _, err := m.Rollback(t.Context(), newID(), "undo"); !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback under an active session: %v", err)
	}
	allow(t, conn, "SET ROLE gc_undo_owner", "CREATE TABLE app.keep AS SELECT 'family' AS body")
	closeConn(conn)
	id := newID()
	if _, err := m.Rollback(t.Context(), id, "undo"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("rollback of a database with data: %v", err)
	}
	if _, err := m.Rollback(t.Context(), id, "undo"); !errors.Is(err, ErrOperationClosed) {
		t.Errorf("a refused rollback stayed open: %v", err)
	}
	// The project is fully usable again and its data is intact.
	if drift, err := m.Verify(t.Context(), "undo"); err != nil || len(drift) != 0 {
		t.Fatalf("refused rollback left drift: %v %v", drift, err)
	}
	conn = connectAs(t, m, c, "gc_undo")
	var body string
	allow(t, conn, "SET ROLE gc_undo_owner")
	if err := conn.QueryRow(t.Context(), "SELECT body FROM app.keep").Scan(&body); err != nil || body != "family" {
		t.Fatalf("data after refused rollback: %q %v", body, err)
	}
	allow(t, conn, "DROP TABLE app.keep")
	closeConn(conn)
	id = newID()
	op, err := m.Rollback(t.Context(), id, "undo")
	if err != nil || op.State != "succeeded" {
		t.Fatalf("%+v %v", op, err)
	}
	if n := names(t, "undo"); n != 0 {
		t.Errorf("rollback left %d resources", n)
	}
	if op, err = m.Rollback(t.Context(), id, "undo"); err != nil || !op.Replayed {
		t.Errorf("rollback replay: %+v %v", op, err)
	}
	mustProvision(t, m, "undo")
}

func TestRollbackCountsEveryKindOfObject(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "kinds")
	c := login(t, m, "kinds", "migrate")
	for _, kind := range [][2]string{
		{"CREATE SEQUENCE app.s", "DROP SEQUENCE app.s"},
		{"CREATE VIEW app.v AS SELECT 1", "DROP VIEW app.v"},
		{"CREATE FUNCTION app.f() RETURNS int LANGUAGE sql RETURN 1", "DROP FUNCTION app.f"},
		{"CREATE DOMAIN app.d AS text", "DROP DOMAIN app.d"},
		{"CREATE COLLATION app.c FROM \"C\"", "DROP COLLATION app.c"},
		{"CREATE OPERATOR app.=== (LEFTARG = int, RIGHTARG = int, FUNCTION = int4eq)", "DROP OPERATOR app.=== (int, int)"},
		{"CREATE TEXT SEARCH CONFIGURATION app.t (COPY = simple)", "DROP TEXT SEARCH CONFIGURATION app.t"},
		{"CREATE TEXT SEARCH DICTIONARY app.y (TEMPLATE = simple)", "DROP TEXT SEARCH DICTIONARY app.y"},
		{"CREATE PUBLICATION p", "DROP PUBLICATION p"},
		{"CREATE SCHEMA extra", "DROP SCHEMA extra"},
		{"CREATE TABLE gc_meta.hidden (id int)", "DROP TABLE gc_meta.hidden"},
		{"CREATE SEQUENCE gc_meta.hidden", "DROP SEQUENCE gc_meta.hidden"},
		{"SELECT lo_create(4242)", "SELECT lo_unlink(4242)"},
	} {
		change := func(sql string) {
			conn := connectAs(t, m, c, "gc_kinds")
			allow(t, conn, "SET ROLE gc_kinds_owner", sql)
			closeConn(conn)
		}
		change(kind[0])
		if _, err := m.Rollback(t.Context(), newID(), "kinds"); !errors.Is(err, ErrNotEmpty) {
			t.Fatalf("rollback ignored %q: %v", kind[0], err)
		}
		change(kind[1])
	}
	if op, err := m.Rollback(t.Context(), newID(), "kinds"); err != nil || op.State != "succeeded" {
		t.Fatalf("rollback after cleanup: %+v %v", op, err)
	}
}

func TestRollbackFromEveryUnfinishedStep(t *testing.T) {
	m := manager(t)
	for i, lost := range provisionSteps {
		project := fmt.Sprintf("partial_%d", i)
		m.fault = func(step string) error {
			if step == lost {
				return errLost
			}
			return nil
		}
		_, _ = m.Provision(t.Context(), newID(), project)
		// Lose the rollback after each of its own steps as well.
		id := newID()
		for _, step := range []string{"database", "roles"} {
			m.fault = func(s string) error {
				if s == step {
					return errLost
				}
				return nil
			}
			if _, err := m.Rollback(t.Context(), id, project); !errors.Is(err, errLost) {
				t.Fatalf("rollback fault after %s: %v", step, err)
			}
		}
		m.fault = nil
		if op, err := m.Rollback(t.Context(), id, project); err != nil || op.State != "succeeded" {
			t.Fatalf("rollback from %s: %+v %v", lost, op, err)
		}
		if n := names(t, project); n != 0 {
			t.Errorf("rollback from %s left %d resources", lost, n)
		}
	}
}

func TestRenewingALogin(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "renewal")
	mustProvision(t, m, "renewal_other")
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	read := func() (c Credential) {
		t.Helper()
		raw, err := engine.ReadPrivate(path)
		if err != nil || json.Unmarshal(raw, &c) != nil {
			t.Fatal("unreadable credential: ", err)
		}
		return c
	}
	works := func(c Credential) bool {
		conn, err := m.engine.ConnectAs(t.Context(), c.Database, c.User, c.Password)
		if err != nil {
			return false
		}
		closeConn(conn)
		return true
	}
	renew := func() error {
		_, err := m.RenewCredential(t.Context(), "renewal", "api", time.Hour, path)
		return err
	}
	if renew() == nil {
		t.Error("renewed a file that does not exist")
	}
	if _, err := m.IssueCredential(t.Context(), "renewal", "api", time.Minute, path); err != nil {
		t.Fatal(err)
	}
	first := read()
	if err := renew(); err != nil {
		t.Fatal(err)
	}
	second := read()
	if second.Password == first.Password || !second.ExpiresAt.After(first.ExpiresAt) || works(first) || !works(second) {
		t.Error("the login was not renewed")
	}

	// Only one renewal of a file runs at a time.
	lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := renew(); !errors.Is(err, ErrLocked) || read() != second {
		t.Errorf("a second renewal at the same time: %v", err)
	}
	_ = lock.Close()

	// The process is lost after the engine has the new password, and before the file does.
	m.fault = func(name string) error {
		if name == "renewed" {
			return errors.New("lost")
		}
		return nil
	}
	if renew() == nil || works(read()) {
		t.Fatal("the exercise did not interrupt the renewal")
	}
	m.fault = nil
	if err := renew(); err != nil || !works(read()) {
		t.Errorf("an interrupted renewal was not repaired: %v", err)
	}
	if _, err := os.Stat(path + ".next"); !errors.Is(err, os.ErrNotExist) {
		t.Error("a second credential file stayed behind")
	}

	// It never touches another login, and never turns one on.
	before := read()
	if _, err := m.RenewCredential(t.Context(), "renewal_other", "api", time.Hour, path); err == nil {
		t.Error("accepted a login that is off, in another project's file")
	}
	for _, role := range []string{"app", "owner", "deploy", ""} {
		if _, err := m.RenewCredential(t.Context(), "renewal", role, time.Hour, path); err == nil {
			t.Errorf("accepted role %q", role)
		}
	}
	if _, err := m.IssueCredential(t.Context(), "renewal_other", "api", time.Hour, filepath.Join(dir, "other.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenewCredential(t.Context(), "renewal_other", "api", time.Hour, path); !errors.Is(err, ErrOtherCredential) {
		t.Errorf("another project's file: %v", err)
	}
	if _, err := m.RenewCredential(t.Context(), "renewal", "api", MaxCredentialTTL+time.Second, path); err == nil {
		t.Error("accepted a lifetime beyond the limit")
	}
	if read() != before || !works(before) {
		t.Error("a refused renewal changed something")
	}
	if err := m.RevokeCredential(t.Context(), "renewal", "api"); err != nil {
		t.Fatal(err)
	}
	if err := renew(); !errors.Is(err, ErrLoginOff) || works(read()) {
		t.Errorf("a renewal turned a revoked login on: %v", err)
	}
}

func TestCredentialLifecycle(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "creds")
	dir := t.TempDir()
	path := filepath.Join(dir, "app.json")
	if _, err := m.IssueCredential(t.Context(), "creds", "app", time.Hour, path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode: %v %v", info, err)
	}
	if _, err := m.IssueCredential(t.Context(), "creds", "app", time.Hour, path); err == nil {
		t.Error("overwrote an existing file")
	}
	for _, role := range []string{"owner", "deploy", "", "gc_provisioner"} {
		if _, err := m.IssueCredential(t.Context(), "creds", role, time.Hour, filepath.Join(dir, "x")); err == nil {
			t.Errorf("issued a login for role %q", role)
		}
	}
	for _, ttl := range []time.Duration{0, -time.Hour, MaxCredentialTTL + time.Second} {
		if _, err := m.IssueCredential(t.Context(), "creds", "app", ttl, filepath.Join(dir, "x")); err == nil {
			t.Errorf("accepted lifetime %s", ttl)
		}
	}
	old := login(t, m, "creds", "app")
	current := login(t, m, "creds", "app")
	if conn, err := m.engine.ConnectAs(t.Context(), "gc_creds", old.User, old.Password); err == nil {
		closeConn(conn)
		t.Error("a replaced password still works")
	}
	conn := connectAs(t, m, current, "gc_creds")
	deny(t, conn, insufficientPrivilege, "ALTER ROLE gc_creds_app VALID UNTIL 'infinity'", "ALTER ROLE gc_creds_app CONNECTION LIMIT -1")
	if err := m.RevokeCredential(t.Context(), "creds", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), "SELECT 1"); err == nil {
		t.Error("a session survived revocation")
	}
	if conn, err := m.engine.ConnectAs(t.Context(), "gc_creds", current.User, current.Password); err == nil {
		closeConn(conn)
		t.Error("a revoked login still works")
	}
	if drift, err := m.Verify(t.Context(), "creds"); err != nil || len(drift) != 0 {
		t.Errorf("revocation left drift: %v %v", drift, err)
	}
	// An expired password is refused by the engine itself.
	expired := login(t, m, "creds", "reader")
	allow(t, superuser(t, "postgres"), "ALTER ROLE gc_creds_reader VALID UNTIL '2020-01-01'")
	if conn, err := m.engine.ConnectAs(t.Context(), "gc_creds", expired.User, expired.Password); err == nil {
		closeConn(conn)
		t.Error("an expired password still works")
	}
}

func TestUnsafeEnginesAreRefused(t *testing.T) {
	manager(t)
	if err := New(load(t, "GC_DATABASE_TEST_SUPERUSER")).Init(t.Context()); !errors.Is(err, ErrEngineRefused) {
		t.Errorf("a superuser service role was accepted: %v", err)
	}
	m := manager(t)
	su := superuser(t, "postgres")
	allow(t, su, "GRANT CONNECT ON DATABASE template1 TO PUBLIC")
	_, err := m.Provision(t.Context(), newID(), "unsafe")
	allow(t, su, "REVOKE CONNECT ON DATABASE template1 FROM PUBLIC")
	if !errors.Is(err, ErrEngineRefused) || names(t, "unsafe") != 0 {
		t.Errorf("an engine with an open database was accepted: %v", err)
	}
	catalog := superuser(t, catalogDatabase)
	var digest string
	if err := catalog.QueryRow(t.Context(), "SELECT digest FROM control.schema_migrations WHERE version = 1").Scan(&digest); err != nil {
		t.Fatal(err)
	}
	allow(t, catalog, "UPDATE control.schema_migrations SET digest = 'altered' WHERE version = 1")
	if _, err := m.Provision(t.Context(), newID(), "unsafe"); !errors.Is(err, ErrNotInitialized) {
		t.Errorf("an altered catalog was accepted: %v", err)
	}
	if err := m.Init(t.Context()); !errors.Is(err, ErrNotInitialized) {
		t.Errorf("init repaired an altered catalog: %v", err)
	}
	if _, err := catalog.Exec(t.Context(), "UPDATE control.schema_migrations SET digest = $1 WHERE version = 1", digest); err != nil {
		t.Fatal(err)
	}
	if err := m.Init(t.Context()); err != nil {
		t.Errorf("repeated init: %v", err)
	}
}
