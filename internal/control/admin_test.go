package control

import (
	"errors"
	"testing"
)

// The process can be lost at any moment of a confirmed change. The same
// confirmation then finishes it, once.
func TestConfirmedChangeSurvivesLosingTheProcess(t *testing.T) {
	m := manager(t)
	catalog := superuser(t, "gc_control")
	who := Actor{"synthetic#admin", "database-admin"}
	for _, at := range []string{"admin_started", "roles", "database", "seal", "schema", "settings", "retire", "verify", "admin_done"} {
		allow(t, catalog, "DELETE FROM control.admin_plans", "DELETE FROM control.admin_events")
		project := "adminlost_" + at
		p, err := m.PlanChange(t.Context(), who, ActionCreateProject, project, "")
		if err != nil {
			t.Fatal(err)
		}
		lost := true
		m.fault = func(step string) error {
			if lost && step == at {
				lost = false
				return errLost
			}
			return nil
		}
		if _, err := m.ConfirmPlan(t.Context(), who, p.ID); !errors.Is(err, errLost) {
			t.Fatalf("%s: %v", at, err)
		}
		if again, err := m.ReadPlan(t.Context(), who, p.ID); err != nil || again.Result != "" {
			t.Errorf("%s: an unfinished change looks finished: %+v %v", at, again, err)
		}
		done, err := m.ConfirmPlan(t.Context(), who, p.ID)
		if err != nil || done.Result != "done" {
			t.Errorf("%s: not continued: %+v %v", at, done, err)
		}
		var started, finished int
		if err := catalog.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE result = 'started'), count(*) FILTER (WHERE result = 'done') FROM control.admin_events`).Scan(&started, &finished); err != nil || started != 1 || finished != 1 {
			t.Errorf("%s: recorded started %d, done %d: %v", at, started, finished, err)
		}
		if drift, err := m.Verify(t.Context(), project); err != nil || len(drift) > 0 {
			t.Errorf("%s: %v %v", at, drift, err)
		}
	}
	m.fault = nil

	// After an hour, only the server can finish it.
	p, err := m.PlanChange(t.Context(), who, ActionRemoveProject, "adminlost_roles", "")
	if err != nil {
		t.Fatal(err)
	}
	m.fault = func(string) error { return errLost }
	_, _ = m.ConfirmPlan(t.Context(), who, p.ID)
	m.fault = nil
	allow(t, catalog, "UPDATE control.admin_plans SET started_at = now() - interval '61 minutes'")
	if _, err := m.ConfirmPlan(t.Context(), who, p.ID); !errors.Is(err, ErrPlanExpired) {
		t.Errorf("an old unfinished change was continued: %v", err)
	}
}

func TestPruneAlsoCoversAdministration(t *testing.T) {
	m := manager(t)
	catalog := superuser(t, "gc_control")
	allow(t, catalog, "DELETE FROM control.admin_events",
		"INSERT INTO control.admin_events (at, person, application, action, project, result) VALUES (now() - interval '366 days', 'p', 'a', 'x', 'old', 'done'), (now() - interval '364 days', 'p', 'a', 'x', 'kept', 'done')")
	results, _ := m.Prune(t.Context(), KeepDaysDefault)
	if r := pruned(t, results, adminPruneLabel); r.Removed != 1 || r.Problem != "" {
		t.Errorf("%+v", r)
	}
	var left string
	if err := catalog.QueryRow(t.Context(), "SELECT string_agg(project, ' ') FROM control.admin_events").Scan(&left); err != nil || left != "kept" {
		t.Errorf("left %q: %v", left, err)
	}
}
