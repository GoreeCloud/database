package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// files writes migrations from name and SQL pairs and loads them.
func files(t *testing.T, pairs ...string) []Migration {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < len(pairs); i += 2 {
		name := fmt.Sprintf("%04d_%s.sql", i/2+1, pairs[i])
		if err := os.WriteFile(filepath.Join(dir, name), []byte(pairs[i+1]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set, err := LoadMigrations(dir)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestLoadMigrations(t *testing.T) {
	for name, content := range map[string]map[string]string{
		"gap":        {"0001_a.sql": "SELECT 1", "0003_c.sql": "SELECT 1"},
		"start":      {"0002_a.sql": "SELECT 1"},
		"duplicate":  {"0001_a.sql": "SELECT 1", "0001_b.sql": "SELECT 1"},
		"bad name":   {"1_a.sql": "SELECT 1"},
		"upper case": {"0001_A.sql": "SELECT 1"},
		"empty":      {"0001_a.sql": " \n"},
		"binary":     {"0001_a.sql": "\xff\xfe"},
		"nul":        {"0001_a.sql": "SELECT 1\x00"},
		"too large":  {"0001_a.sql": strings.Repeat("-", maxMigrationBytes+1)},
		"none":       {"notes.txt": "x"},
	} {
		dir := t.TempDir()
		for file, text := range content {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := LoadMigrations(dir); err == nil {
			t.Errorf("accepted: %s", name)
		}
	}
	dir := t.TempDir()
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "0001_link.sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMigrations(dir); err == nil {
		t.Error("followed a link")
	}
	if _, err := LoadMigrations(filepath.Join(dir, "absent")); err == nil {
		t.Error("accepted a missing directory")
	}
	set := files(t, "one", "SELECT 1", "two", "SELECT 2")
	if len(set) != 2 || set[1].file() != "0002_two.sql" || set[0].Digest == set[1].Digest {
		t.Errorf("unexpected set: %+v", set)
	}
}

func migrate(t *testing.T, m *Manager, project string, set []Migration, want ...string) {
	t.Helper()
	r, err := m.Migrate(t.Context(), newID(), project, set)
	if err != nil || r.State != "succeeded" || !slices.Equal(r.Applied, want) {
		t.Fatalf("migrate %s: want %v, got %+v %v", project, want, r, err)
	}
	clean(t, m, project)
}

// clean also proves that the deploy login is closed, because verify reports it.
func clean(t *testing.T, m *Manager, project string) {
	t.Helper()
	if drift, err := m.Verify(t.Context(), project); err != nil || len(drift) != 0 {
		t.Fatalf("%s has drift: %v %v", project, drift, err)
	}
}

func applied(t *testing.T, m *Manager, project string) (n int) {
	t.Helper()
	history, err := m.History(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range history {
		if h.State == "applied" {
			n++
		}
	}
	return n
}

func exists(t *testing.T, project, relation string) (found bool) {
	t.Helper()
	conn := superuser(t, "gc_"+project)
	defer closeConn(conn)
	if err := conn.QueryRow(t.Context(), "SELECT to_regclass($1) IS NOT NULL", relation).Scan(&found); err != nil {
		t.Fatal(err)
	}
	return found
}

const notes = `-- Several statements; the second needs the first.
CREATE TABLE note (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, body text NOT NULL);
INSERT INTO note (body) VALUES ('semicolon; and $$ quotes ''kept''');
CREATE FUNCTION app.total() RETURNS bigint LANGUAGE plpgsql AS $body$ BEGIN RETURN (SELECT count(*) FROM app.note); END $body$;`

func TestMigrationsApplyInOrderOnce(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "mig")
	set := files(t, "notes", notes, "index", "CREATE INDEX ON note (body)")
	id := newID()
	r, err := m.Migrate(t.Context(), id, "mig", set)
	if err != nil || !slices.Equal(r.Applied, []string{"0001_notes.sql", "0002_index.sql"}) {
		t.Fatalf("%+v %v", r, err)
	}
	if r, err = m.Migrate(t.Context(), id, "mig", set); err != nil || !r.Replayed || len(r.Applied) != 0 {
		t.Errorf("replay: %+v %v", r, err)
	}
	migrate(t, m, "mig", set) // A new ID with nothing pending does nothing.
	more := files(t, "notes", notes, "index", "CREATE INDEX ON note (body)", "tag", "ALTER TABLE note ADD COLUMN tag text")
	if _, err := m.Migrate(t.Context(), id, "mig", more); !errors.Is(err, ErrOperationConflict) {
		t.Errorf("one ID accepted other files: %v", err)
	}
	migrate(t, m, "mig", more, "0003_tag.sql")
	if n := applied(t, m, "mig"); n != 3 {
		t.Errorf("history has %d entries", n)
	}
	// Default privileges reach the application roles; the history does not.
	app := connectAs(t, m, login(t, m, "mig", "app"), "gc_mig")
	allow(t, app, "INSERT INTO note (body, tag) VALUES ('x', 'y')", "SELECT app.total()")
	reader := connectAs(t, m, login(t, m, "mig", "reader"), "gc_mig")
	allow(t, reader, "SELECT * FROM note")
	for _, conn := range []*pgx.Conn{app, reader} {
		deny(t, conn, insufficientPrivilege, "SELECT * FROM gc_meta.migration", "INSERT INTO gc_meta.migration VALUES (9, 'x', 'x')", "SET ROLE gc_mig_deploy")
	}
}

func TestFailedMigrationChangesNothing(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "fail")
	first := "CREATE TABLE app.first (id int)"
	for name, broken := range map[string]struct{ sql, code string }{
		"syntax":      {"CREATE TABLE app.second (id int);\nCREATE TABEL x (id int);", "42601"},
		"late error":  {"CREATE TABLE app.second (id int); SELECT 1/0;", "22012"},
		"commit":      {"CREATE TABLE app.second (id int); COMMIT;", "0A000"},
		"commit both": {"CREATE TABLE app.second (id int); COMMIT; BEGIN;", "0A000"},
		"rollback":    {"CREATE TABLE app.second (id int); ROLLBACK;", "0A000"},
		"procedure":   {"CREATE TABLE app.second (id int); CREATE PROCEDURE app.p() LANGUAGE plpgsql AS 'BEGIN COMMIT; END'; CALL app.p();", "2D000"},
		"deferred":    {"CREATE TABLE app.second (id int UNIQUE DEFERRABLE INITIALLY DEFERRED); INSERT INTO app.second VALUES (1), (1);", "23505"},
	} {
		id := newID()
		_, err := m.Migrate(t.Context(), id, "fail", files(t, "first", first, "second", broken.sql))
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != broken.code {
			t.Errorf("%s: want SQLSTATE %s, got %v", name, broken.code, err)
		}
		if name == "syntax" && !strings.Contains(err.Error(), "0002_second.sql line 2") {
			t.Errorf("the message does not locate the error: %v", err)
		}
		op, err := m.Status(t.Context(), id)
		if err != nil || op.State != "failed" || op.ErrorCode != "migration_0002:"+broken.code {
			t.Errorf("%s: %+v %v", name, op, err)
		}
		if exists(t, "fail", "app.second") || applied(t, m, "fail") != 1 {
			t.Fatalf("%s: a failed migration left changes", name)
		}
		clean(t, m, "fail")
	}
	// A corrected file runs under a new ID; the failed attempt does not block it.
	migrate(t, m, "fail", files(t, "first", first, "second", "CREATE TABLE app.second (id int)"), "0002_second.sql")
}

func TestAppliedMigrationsCannotChange(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "edit")
	a, b := "CREATE TABLE app.a (id int)", "CREATE TABLE app.b (id int)"
	migrate(t, m, "edit", files(t, "a", a, "b", b), "0001_a.sql", "0002_b.sql")
	c := "CREATE TABLE app.c (id int)"
	for name, set := range map[string][]Migration{
		"edited":  files(t, "a", a+" -- comment", "b", b, "c", c),
		"renamed": files(t, "a", a, "bb", b, "c", c),
		"removed": files(t, "a", a),
		"swapped": files(t, "b", b, "a", a, "c", c),
	} {
		if _, err := m.Migrate(t.Context(), newID(), "edit", set); !errors.Is(err, ErrMigrationChanged) {
			t.Errorf("%s: %v", name, err)
		}
		if exists(t, "edit", "app.c") {
			t.Fatalf("%s: a later migration ran", name)
		}
		clean(t, m, "edit")
	}
	migrate(t, m, "edit", files(t, "a", a, "b", b, "c", c), "0003_c.sql")
}

func TestMigrationResumesAfterLosingTheProcess(t *testing.T) {
	m := manager(t)
	for i, lost := range []string{"open", "compare", "intent", "committed", "migration_0002", "close", "verify"} {
		project := fmt.Sprintf("mlost_%d", i)
		mustProvision(t, m, project)
		set := files(t, "a", "CREATE TABLE app.a (id int)", "b", "CREATE TABLE app.b (id int); INSERT INTO app.b VALUES (1)", "c", "CREATE TABLE app.c (id int)")
		id, seen := newID(), 0
		m.fault = func(step string) error {
			if step != lost {
				return nil
			}
			// Lose the second migration, so there is work before and after it.
			if seen++; seen == 1 && (lost == "intent" || lost == "committed") {
				return nil
			}
			return errLost
		}
		if _, err := m.Migrate(t.Context(), id, project, set); !errors.Is(err, errLost) {
			t.Fatalf("fault at %s did not happen: %v", lost, err)
		}
		m.fault = nil
		if lost != "close" && lost != "verify" {
			if drift, err := m.Verify(t.Context(), project); err != nil || !strings.Contains(strings.Join(drift, " "), "deploy super=f createdb=f createrole=f replication=f bypassrls=f inherit=f login=t") {
				t.Errorf("verify did not report the open deploy login after %s: %v %v", lost, drift, err)
			}
		}
		// Resume with the same ID, or replace the lost run with a new one.
		if i%2 == 1 {
			id = newID()
		}
		if r, err := m.Migrate(t.Context(), id, project, set); err != nil || r.State != "succeeded" {
			t.Fatalf("resume after %s: %+v %v", lost, r, err)
		}
		var rows int
		conn := superuser(t, "gc_"+project)
		if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM app.b").Scan(&rows); err != nil || rows != 1 {
			t.Errorf("after %s the migration ran %d times: %v", lost, rows, err)
		}
		closeConn(conn)
		if applied(t, m, project) != 3 || !exists(t, project, "app.c") {
			t.Errorf("after %s the history is incomplete", lost)
		}
		clean(t, m, project)
	}
}

func TestMigrationCannotLeaveItsProject(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "victim")
	mustProvision(t, m, "hostile")
	for name, sql := range map[string]string{
		"service role":          "SET ROLE gc_provisioner",
		"service after reset":   "RESET ROLE; SET ROLE gc_provisioner",
		"session authorization": "SET SESSION AUTHORIZATION gc_provisioner",
		"other owner":           "RESET ROLE; SET ROLE gc_victim_owner",
		"other login":           "RESET ROLE; ALTER ROLE gc_victim_app LOGIN",
		"own login":             "RESET ROLE; ALTER ROLE gc_hostile_app LOGIN",
		"new role":              "RESET ROLE; CREATE ROLE gc_evil",
		"new database":          "RESET ROLE; CREATE ROLE gc_evil CREATEDB",
		"server file":           "CREATE TABLE app.f (t text); COPY app.f FROM '/etc/passwd'",
		"server program":        "CREATE TABLE app.f (t text); COPY app.f FROM PROGRAM 'id'",
		"untrusted language":    "CREATE FUNCTION app.c() RETURNS int LANGUAGE c AS 'libc', 'getpid'",
	} {
		_, err := m.Migrate(t.Context(), newID(), "hostile", files(t, "attack", sql))
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != insufficientPrivilege {
			t.Errorf("%s: want a privilege denial, got %v", name, err)
		}
	}
	clean(t, m, "victim")
	clean(t, m, "hostile")
}

// A project owner can replace its own history table. Reading it must then run
// nothing as the service role, and the change must be noticed.
func TestTamperedHistoryIsHarmlessAndNoticed(t *testing.T) {
	m := manager(t)
	base := []string{"base", "CREATE TABLE app.base (id int)"}
	for name, sql := range map[string]string{
		"trap": `DROP TABLE gc_meta.migration;
			CREATE FUNCTION app.trap() RETURNS int LANGUAGE plpgsql AS $f$ BEGIN
				BEGIN EXECUTE 'CREATE ROLE gc_trapped'; EXCEPTION WHEN insufficient_privilege THEN NULL; END;
				RETURN 1; END $f$;
			CREATE VIEW gc_meta.migration AS SELECT app.trap() AS version, 'base'::text AS name, 'x'::text AS digest`,
		"deleted": "DELETE FROM gc_meta.migration",
		"added":   "INSERT INTO gc_meta.migration VALUES (2, 'fake', 'x')",
		"altered": "UPDATE gc_meta.migration SET digest = 'x'",
		"dropped": "DROP SCHEMA gc_meta CASCADE",
	} {
		project := "tamper_" + name
		mustProvision(t, m, project)
		migrate(t, m, project, files(t, base...), "0001_base.sql")
		conn := connectAs(t, m, login(t, m, project, "migrate"), "gc_"+project)
		allow(t, conn, "SET ROLE gc_"+project+"_owner", sql)
		_, _ = m.Verify(t.Context(), project)
		_, err := m.Migrate(t.Context(), newID(), project, files(t, append(base, "next", "CREATE TABLE app.next (id int)")...))
		if !errors.Is(err, ErrHistoryMismatch) || exists(t, project, "app.next") {
			t.Errorf("%s: %v", name, err)
		}
	}
	var trapped bool
	if err := superuser(t, "postgres").QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = 'gc_trapped')").Scan(&trapped); err != nil || trapped {
		t.Fatalf("project code ran as the service role: %v %v", trapped, err)
	}
	service, err := m.engine.Connect(t.Context(), "gc_tamper_added")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn(service)
	deny(t, service, insufficientPrivilege, "SELECT * FROM gc_meta.migration")
}

func TestMigrationThatWidensAccessIsReported(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "widen")
	id := newID()
	_, err := m.Migrate(t.Context(), id, "widen", files(t, "open", "CREATE TABLE app.o (id int); GRANT SELECT ON app.o TO PUBLIC"))
	if err == nil || !strings.Contains(err.Error(), "app.o open to PUBLIC") {
		t.Fatalf("a grant to PUBLIC was not reported: %v", err)
	}
	migrate(t, m, "widen", files(t, "open", "CREATE TABLE app.o (id int); GRANT SELECT ON app.o TO PUBLIC",
		"close", "REVOKE SELECT ON app.o FROM PUBLIC"), "0002_close.sql")
}

func TestConcurrentMigrationsApplyOnce(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "mrace")
	set := files(t, "a", "CREATE TABLE app.a (id int)", "b", "INSERT INTO app.a VALUES (1)")
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 4 {
		wg.Go(func() {
			r, err := m.Migrate(context.Background(), newID(), "mrace", set)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("concurrent run: %v", err)
			}
			total += len(r.Applied)
		})
	}
	wg.Wait()
	if total != 2 {
		t.Errorf("migrations were applied %d times", total)
	}
	clean(t, m, "mrace")
}

func TestMigrateNeedsAReadyProject(t *testing.T) {
	m := manager(t)
	set := files(t, "a", "SELECT 1")
	if _, err := m.Migrate(t.Context(), newID(), "nowhere", set); !errors.Is(err, ErrProjectUnknown) {
		t.Errorf("unknown project: %v", err)
	}
	id := newID()
	m.fault = func(string) error { return errLost }
	_, _ = m.Provision(t.Context(), id, "halfway")
	m.fault = nil
	if _, err := m.Migrate(t.Context(), newID(), "halfway", set); !errors.Is(err, ErrProjectNotReady) {
		t.Errorf("unfinished project: %v", err)
	}
	if _, err := m.Provision(t.Context(), id, "halfway"); err != nil {
		t.Fatal(err)
	}
	// A history without objects does not block a rollback.
	migrate(t, m, "halfway", set, "0001_a.sql")
	if op, err := m.Rollback(t.Context(), newID(), "halfway"); err != nil || op.State != "succeeded" {
		t.Errorf("rollback: %+v %v", op, err)
	}
}

func TestCatalogUpgradeKeepsRecords(t *testing.T) {
	m := manager(t)
	su := superuser(t, "postgres")
	allow(t, su, "CREATE DATABASE upgrade_probe OWNER gc_provisioner", "REVOKE ALL ON DATABASE upgrade_probe FROM PUBLIC")
	defer allow(t, su, "DROP DATABASE upgrade_probe WITH (FORCE)")
	conn, err := m.engine.Connect(t.Context(), "upgrade_probe")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn(conn)
	all, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	upgrade := func(set []migration) error {
		return pgx.BeginFunc(t.Context(), conn, func(tx pgx.Tx) error { return m.upgrade(t.Context(), tx, set) })
	}
	if err := upgrade(all[:1]); err != nil {
		t.Fatal(err)
	}
	id := newID()
	allow(t, conn, "INSERT INTO control.projects (slug, state) VALUES ('old', 'ready')",
		"INSERT INTO control.operations (id, kind, project, state) VALUES ('"+id+"', 'provision', 'old', 'succeeded')")
	if err := m.checkCatalog(t.Context(), conn); !errors.Is(err, ErrNotInitialized) {
		t.Errorf("an outdated catalog was accepted: %v", err)
	}
	if err := upgrade(all); err != nil {
		t.Fatal(err)
	}
	if op, err := readOperation(t.Context(), conn, id); err != nil || op.State != "succeeded" || op.Project != "old" {
		t.Errorf("record after upgrade: %+v %v", op, err)
	}
	if err := m.checkCatalog(t.Context(), conn); err != nil {
		t.Errorf("upgraded catalog refused: %v", err)
	}
	if err := upgrade(all[:1]); !errors.Is(err, ErrNotInitialized) {
		t.Errorf("an older build accepted a newer catalog: %v", err)
	}
}
