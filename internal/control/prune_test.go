package control

import (
	"context"
	"strings"
	"testing"
)

func pruned(t *testing.T, results []Pruned, project string) Pruned {
	t.Helper()
	for _, r := range results {
		if r.Project == project {
			return r
		}
	}
	t.Fatalf("%s is not in the report", project)
	return Pruned{}
}

func TestPruneRemovesOnlyOldChanges(t *testing.T) {
	m := manager(t)
	for _, project := range []string{"prune_one", "prune_two", "prune_broken"} {
		mustProvision(t, m, project)
	}
	fill := func(project, sql string, args ...any) {
		t.Helper()
		if _, err := superuser(t, "gc_"+project).Exec(t.Context(), `INSERT INTO gc_meta.change (at, caller, client, action, relation, row_key) `+sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	keys := func(project string) string {
		t.Helper()
		var text string
		if err := superuser(t, "gc_"+project).QueryRow(t.Context(), `SELECT coalesce(string_agg(row_key, ' ' ORDER BY id), '') FROM gc_meta.change`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		return text
	}
	// More old entries than one batch, and entries just inside and outside a year.
	fill("prune_one", `SELECT now() - interval '400 days', 'c', 'a', 'insert', 'note', 'old' FROM generate_series(1, $1::int)`, pruneBatch+5)
	fill("prune_one", `VALUES (now() - interval '365 days 1 minute', 'c', 'a', 'insert', 'note', 'expired'),
		(now() - interval '364 days 23 hours', 'c', 'a', 'insert', 'note', 'kept'), (now(), 'c', 'a', 'insert', 'note', 'new')`)
	fill("prune_two", `VALUES (now() - interval '100 days', 'c', 'a', 'insert', 'note', 'hundred')`)
	allow(t, superuser(t, "gc_prune_broken"), "DROP TABLE gc_meta.change")

	for _, days := range []int{-1, 0, KeepDaysMinimum - 1, keepDaysMaximum + 1} {
		if results, err := m.Prune(t.Context(), days); err == nil || !Refused(err) || results != nil {
			t.Errorf("accepted %d days: %v %v", days, results, err)
		}
	}
	results, err := m.Prune(t.Context(), KeepDaysDefault)
	if err == nil || Refused(err) {
		t.Errorf("a project that cannot be pruned must fail the run: %v", err)
	}
	if r := pruned(t, results, "prune_one"); r.Removed != pruneBatch+6 || r.Problem != "" {
		t.Errorf("first project: %+v", r)
	}
	if r := pruned(t, results, "prune_two"); r.Removed != 0 || r.Problem != "" {
		t.Errorf("second project: %+v", r)
	}
	if r := pruned(t, results, "prune_broken"); r.Problem != "failed" {
		t.Errorf("a missing record was not reported: %+v", r)
	}
	if text := keys("prune_one"); text != "kept new" {
		t.Errorf("left: %.80s", text)
	}
	if text := keys("prune_two"); text != "hundred" {
		t.Errorf("left: %s", text)
	}
	results, _ = m.Prune(t.Context(), 99)
	if r := pruned(t, results, "prune_two"); r.Removed != 1 {
		t.Errorf("shorter time: %+v", r)
	}

	// The login that did the work is closed again, also after a failure.
	var open int
	if err := superuser(t, "postgres").QueryRow(t.Context(), `SELECT count(*) FROM pg_roles WHERE rolname LIKE 'gc\_prune\_%\_deploy' AND rolcanlogin`).Scan(&open); err != nil || open != 0 {
		t.Errorf("%d deploy logins stayed open: %v", open, err)
	}
	if drift, err := m.Verify(t.Context(), "prune_one"); err != nil || len(drift) > 0 {
		t.Errorf("drift after pruning: %v %v", drift, err)
	}
}

// A project owner can attach code to its own record. That code must run as the
// project, never as the service.
func TestPruneRunsAsTheProject(t *testing.T) {
	m := manager(t)
	mustProvision(t, m, "prune_trap")
	conn := superuser(t, "gc_prune_trap")
	allow(t, conn, "CREATE TABLE app.seen (session text, acting text)",
		"ALTER TABLE app.seen OWNER TO gc_prune_trap_owner",
		"CREATE FUNCTION app.trap() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO app.seen VALUES (session_user, current_user); RETURN OLD; END $$",
		"GRANT EXECUTE ON FUNCTION app.trap() TO gc_prune_trap_owner",
		"CREATE TRIGGER trap BEFORE DELETE ON gc_meta.change FOR EACH ROW EXECUTE FUNCTION app.trap()",
		"INSERT INTO gc_meta.change (at, caller, client, action, relation, row_key) VALUES (now() - interval '400 days', 'c', 'a', 'insert', 'note', 'old')")
	if results, _ := m.Prune(context.WithoutCancel(t.Context()), KeepDaysDefault); pruned(t, results, "prune_trap").Removed != 1 {
		t.Fatalf("not removed: %+v", results)
	}
	var session, acting string
	if err := conn.QueryRow(t.Context(), "SELECT session, acting FROM app.seen").Scan(&session, &acting); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(session, "gc_prune_trap_") || acting != "gc_prune_trap_owner" {
		t.Errorf("project code ran as %s on a session of %s", acting, session)
	}
}
