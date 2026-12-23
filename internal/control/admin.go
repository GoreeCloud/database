package control

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
)

// The actions that an administrator may request remotely. None of them can
// read, change or destroy stored data, or give out a password. See
// docs/ADMIN-API.md before adding one.
const (
	ActionCreateProject = "create_project"
	ActionDisableLogin  = "disable_login"
	ActionRemoveProject = "remove_project" // Refused unless the project is empty.
)

const (
	planLifetime       = 5 * time.Minute
	maxChangesPerHour  = 10
	maxPlansPerHour    = 60
	maxRefusalsPerHour = 300
	defaultMaxProjects = 50
	adminLockClass     = advisoryClass + 1
	adminPruneLabel    = "(administration)" // Not a possible project name.
	resultDone         = "done"
	unusedPlanKeptDays = 1
)

var (
	ErrUnknownAction   = errors.New("this action does not exist here")
	ErrPlanUnknown     = errors.New("plan does not exist")
	ErrPlanExpired     = errors.New("plan has ended; ask for a new one")
	ErrPlanChanged     = errors.New("the project changed after the plan was made; ask for a new one")
	ErrTooManyChanges  = errors.New("too many changes in the last hour")
	ErrTooManyProjects = errors.New("the limit on projects is reached")
)

// Actor is a person whom the API has already identified and allowed.
type Actor struct{ Person, Application string }

// ProjectInfo is one project's entry in the catalog.
type ProjectInfo struct {
	Project   string    `json:"project"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

// AdminPlan is one requested change. It does nothing until it is confirmed.
type AdminPlan struct {
	ID        string    `json:"id"`
	Action    string    `json:"action"`
	Project   string    `json:"project"`
	Role      string    `json:"role,omitempty"`
	Effects   []string  `json:"effects"`
	ExpiresAt time.Time `json:"expires_at"`
	// Result is empty until the change has ended. Then it is "done", or
	// "refused:" and a reason.
	Result string `json:"result,omitempty"`
}

func effects(action string, p provision.Plan, role string) []string {
	switch action {
	case ActionCreateProject:
		return []string{
			"Create the database " + p.Database + ", with no tables and no data.",
			"Create its six logins, all turned off.",
		}
	case ActionDisableLogin:
		return []string{
			"Turn off the login " + role + " and end its sessions.",
			"Applications that use it stop until a new password is issued on the server.",
		}
	default:
		return []string{
			"Remove the database " + p.Database + " and its logins.",
			"Refused if the database holds anything or is in use.",
		}
	}
}

// resolve checks a request and returns the engine role it names, if any.
func resolve(action, project, purpose string) (provision.Plan, string, error) {
	plan, err := provision.Preview(project)
	if err != nil {
		return plan, "", err
	}
	switch action {
	case ActionCreateProject, ActionRemoveProject:
		if purpose != "" {
			return plan, "", ErrUnknownAction
		}
		return plan, "", nil
	case ActionDisableLogin:
		role, err := credentialRole(plan, purpose)
		if err != nil {
			return plan, "", ErrUnknownAction
		}
		return plan, role, nil
	}
	return plan, "", ErrUnknownAction
}

// inCatalog runs work in one catalog transaction. Administration requests run
// one after another, so that their limits hold.
func (m *Manager) inCatalog(ctx context.Context, work func(pgx.Tx) error) error {
	conn, err := m.connect(ctx, catalogDatabase)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	if err := m.checkCatalog(ctx, conn); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int, 0)", adminLockClass); err != nil {
			return err
		}
		return work(tx)
	})
}

// Projects lists the catalog. It does not open a project's database.
func (m *Manager) Projects(ctx context.Context) (list []ProjectInfo, err error) {
	err = m.inCatalog(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT slug, state, created_at FROM control.projects ORDER BY slug`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ProjectInfo])
		return err
	})
	return list, err
}

// look describes a project as far as a plan depends on it. Any operation or
// change of a login since then gives another text.
func look(ctx context.Context, tx pgx.Tx, project string) (state, seen string, err error) {
	err = tx.QueryRow(ctx, `SELECT coalesce(p.state, 'absent'), concat_ws(' ', coalesce(p.state, 'absent'), p.created_at,
			(SELECT o.id FROM control.operations o WHERE o.project = $1 ORDER BY o.created_at DESC, o.id LIMIT 1),
			(SELECT max(c.id) FROM control.credential_events c WHERE c.project = $1))
		FROM (SELECT) AS always LEFT JOIN control.projects p ON p.slug = $1`, project).Scan(&state, &seen)
	return state, seen, err
}

func (m *Manager) checkState(ctx context.Context, tx pgx.Tx, action, state string) error {
	if action != ActionCreateProject {
		switch state {
		case "ready":
			return nil
		case "absent":
			return ErrProjectUnknown
		}
		return ErrProjectNotReady
	}
	if state != "absent" {
		return ErrProjectExists
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM control.projects`).Scan(&count); err != nil {
		return err
	}
	if count >= m.MaxProjects {
		return ErrTooManyProjects
	}
	return nil
}

func recordEvent(ctx context.Context, q querier, who Actor, action, project, plan, result string) error {
	_, err := q.Exec(ctx, `INSERT INTO control.admin_events (person, application, action, project, plan, result)
		VALUES ($1, $2, $3, $4, nullif($5, '')::uuid, $6)`, who.Person, who.Application, action, project, plan, result)
	return err
}

// RecordRefusal keeps a refusal that the API made before it reached a plan. It
// stops at a number each hour, so that repeated requests cannot fill the disk.
// Changes are always recorded.
func (m *Manager) RecordRefusal(ctx context.Context, who Actor, action, plan, reason string) error {
	if !operationID.MatchString(plan) {
		plan = ""
	}
	return m.inCatalog(ctx, func(tx pgx.Tx) error {
		var recent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM control.admin_events WHERE at > now() - interval '1 hour' AND project = ''`).Scan(&recent); err != nil {
			return err
		}
		if recent >= maxRefusalsPerHour {
			return nil
		}
		return recordEvent(ctx, tx, who, action, "", plan, "refused:"+reason)
	})
}

func newOperationID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // It never fails; the program ends if randomness is missing.
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// PlanChange records a request and says what it would do. It changes nothing.
func (m *Manager) PlanChange(ctx context.Context, who Actor, action, project, purpose string) (AdminPlan, error) {
	names, role, err := resolve(action, project, purpose)
	if err != nil {
		return AdminPlan{}, err
	}
	p := AdminPlan{ID: newOperationID(), Action: action, Project: project, Role: purpose, Effects: effects(action, names, role)}
	err = m.inCatalog(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM control.admin_plans WHERE started_at IS NULL AND expires_at < now() - make_interval(days => $1)`, unusedPlanKeptDays); err != nil {
			return err
		}
		var recent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM control.admin_plans WHERE created_at > now() - interval '1 hour'`).Scan(&recent); err != nil {
			return err
		}
		if recent >= maxPlansPerHour {
			return ErrTooManyChanges
		}
		state, seen, err := look(ctx, tx, project)
		if err != nil {
			return err
		}
		if err := m.checkState(ctx, tx, action, state); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO control.admin_plans (id, person, application, action, project, role, seen, expires_at)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8)) RETURNING expires_at`,
			p.ID, who.Person, who.Application, action, project, purpose, seen, planLifetime.Seconds()).Scan(&p.ExpiresAt); err != nil {
			return err
		}
		return recordEvent(ctx, tx, who, action, project, p.ID, "planned")
	})
	if err != nil {
		return AdminPlan{}, err
	}
	return p, nil
}

// readPlan returns a plan only to the person and application that made it.
// An unfinished change can be continued here for an hour, then only on the server.
func readPlan(ctx context.Context, tx pgx.Tx, who Actor, id string) (p AdminPlan, seen string, started, ended bool, err error) {
	if !operationID.MatchString(id) {
		return p, "", false, false, ErrPlanUnknown
	}
	p.ID = id
	err = tx.QueryRow(ctx, `SELECT action, project, role, seen, expires_at, coalesce(result, ''), started_at IS NOT NULL,
			coalesce(started_at + interval '1 hour', expires_at) <= now()
		FROM control.admin_plans WHERE id = $1::uuid AND person = $2 AND application = $3 FOR UPDATE`, id, who.Person, who.Application).
		Scan(&p.Action, &p.Project, &p.Role, &seen, &p.ExpiresAt, &p.Result, &started, &ended)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, "", false, false, ErrPlanUnknown
	}
	if err != nil {
		return p, "", false, false, err
	}
	names, role, err := resolve(p.Action, p.Project, p.Role)
	p.Effects = effects(p.Action, names, role)
	return p, seen, started, ended, err
}

// ReadPlan shows one of the caller's own plans, for example after a lost answer.
func (m *Manager) ReadPlan(ctx context.Context, who Actor, id string) (p AdminPlan, err error) {
	err = m.inCatalog(ctx, func(tx pgx.Tx) error {
		p, _, _, _, err = readPlan(ctx, tx, who, id)
		return err
	})
	if err != nil {
		return AdminPlan{}, err
	}
	return p, nil
}

// ConfirmPlan carries out a plan once. The caller must have checked that the
// person signed in just now. A repeated request continues an interrupted
// change, or returns the result of a finished one.
func (m *Manager) ConfirmPlan(ctx context.Context, who Actor, id string) (AdminPlan, error) {
	var p AdminPlan
	err := m.inCatalog(ctx, func(tx pgx.Tx) error {
		plan, seen, started, ended, err := readPlan(ctx, tx, who, id)
		if err != nil {
			return err
		}
		p = plan
		if p.Result != "" {
			return nil
		}
		if ended {
			return ErrPlanExpired
		}
		if started {
			return nil
		}
		state, now, err := look(ctx, tx, p.Project)
		if err != nil {
			return err
		}
		if now != seen {
			return ErrPlanChanged
		}
		if err := m.checkState(ctx, tx, p.Action, state); err != nil {
			return err
		}
		var changes int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM control.admin_plans WHERE started_at > now() - interval '1 hour'`).Scan(&changes); err != nil {
			return err
		}
		if changes >= maxChangesPerHour {
			return ErrTooManyChanges
		}
		if _, err := tx.Exec(ctx, `UPDATE control.admin_plans SET started_at = now() WHERE id = $1::uuid`, id); err != nil {
			return err
		}
		return recordEvent(ctx, tx, who, p.Action, p.Project, id, "started")
	})
	if err != nil {
		return AdminPlan{}, err
	}
	if p.Result != "" {
		return p, nil
	}
	if err := m.checkpoint("admin_started"); err != nil {
		return p, err
	}
	switch p.Action {
	case ActionCreateProject:
		_, err = m.Provision(ctx, id, p.Project)
	case ActionDisableLogin:
		err = m.RevokeCredential(ctx, p.Project, p.Role)
	case ActionRemoveProject:
		_, err = m.Rollback(ctx, id, p.Project)
	default:
		err = ErrUnknownAction
	}
	p.Result = resultDone
	switch {
	case errors.Is(err, ErrNotEmpty):
		p.Result = "refused:not_empty"
	case errors.Is(err, ErrBusy):
		p.Result = "refused:in_use"
	case err != nil:
		// It stays unfinished, so that the same confirmation continues it.
		return p, err
	}
	if err := m.checkpoint("admin_done"); err != nil {
		return p, err
	}
	return p, m.inCatalog(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE control.admin_plans SET finished_at = now(), result = $2 WHERE id = $1::uuid`, id, p.Result); err != nil {
			return err
		}
		return recordEvent(ctx, tx, who, p.Action, p.Project, id, p.Result)
	})
}

// pruneAdministration keeps the API's own record as long as projects keep theirs.
func (m *Manager) pruneAdministration(ctx context.Context, keepDays int) (removed int64, err error) {
	err = m.inCatalog(ctx, func(tx pgx.Tx) error {
		events, err := tx.Exec(ctx, `DELETE FROM control.admin_events WHERE at < now() - make_interval(days => $1)`, keepDays)
		if err != nil {
			return err
		}
		plans, err := tx.Exec(ctx, `DELETE FROM control.admin_plans WHERE created_at < now() - make_interval(days => $1)`, keepDays)
		removed = events.RowsAffected() + plans.RowsAffected()
		return err
	})
	return removed, err
}
