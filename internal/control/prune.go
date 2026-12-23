package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
)

// Limits for how long the record of changes is kept. The founder chose one year
// on December 22, 2026. A shorter time than the minimum could hide a recent
// mistake, or a misuse, before anyone looks for it.
const (
	KeepDaysDefault = 365
	KeepDaysMinimum = 30
	keepDaysMaximum = 36500
	pruneBatch      = 10000
	pruneBatches    = 1000 // A project's own trigger cannot keep this running.
)

var (
	ErrKeepDays    = fmt.Errorf("the record of changes must be kept for %d to %d days", KeepDaysMinimum, keepDaysMaximum)
	errPruneFailed = errors.New("some projects could not be pruned")
)

// Pruned reports one project.
type Pruned struct {
	Project string `json:"project"`
	Removed int64  `json:"removed"`
	Problem string `json:"problem,omitempty"`
}

// Prune removes entries older than keepDays from the record of changes of every
// ready project, and from the record of administration. A project that fails does not stop the others.
func (m *Manager) Prune(ctx context.Context, keepDays int) ([]Pruned, error) {
	if keepDays < KeepDaysMinimum || keepDays > keepDaysMaximum {
		return nil, ErrKeepDays
	}
	projects, err := m.ready(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]Pruned, 0, len(projects))
	for _, project := range projects {
		removed, err := m.pruneProject(ctx, project, keepDays)
		result := Pruned{Project: project, Removed: removed}
		if err != nil {
			result.Problem = "failed"
			if Refused(err) {
				result.Problem = err.Error()
			}
		}
		results = append(results, result)
	}
	own := Pruned{Project: adminPruneLabel}
	if own.Removed, err = m.pruneAdministration(ctx, keepDays); err != nil {
		own.Problem = "failed"
	}
	results = append(results, own)
	for _, r := range results {
		if r.Problem != "" {
			return results, errPruneFailed
		}
	}
	return results, nil
}

func (m *Manager) ready(ctx context.Context) ([]string, error) {
	conn, err := m.connect(ctx, catalogDatabase)
	if err != nil {
		return nil, err
	}
	defer closeConn(conn)
	if err := m.checkCatalog(ctx, conn); err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, `SELECT slug FROM control.projects WHERE state = 'ready' ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// pruneProject works on the project's own deploy login, like a migration. The
// service role never touches a project's tables, where project code could run.
func (m *Manager) pruneProject(ctx context.Context, project string, keepDays int) (removed int64, err error) {
	plan, err := provision.Preview(project)
	if err != nil {
		return 0, err
	}
	conn, err := m.open(ctx, project, false)
	if err != nil {
		return 0, err
	}
	defer closeConn(conn)
	if err := requireReady(ctx, conn, project); err != nil {
		return 0, err
	}
	j, password := job{m, conn, plan}, engine.NewPassword()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		err = errors.Join(err, j.closeDeployLogin(cleanup))
	}()
	if err := j.openDeployLogin(ctx, password); err != nil {
		return 0, err
	}
	for range pruneBatches {
		var batch int64
		err := j.inProject(ctx, password, func(tx pgx.Tx) error {
			done, err := tx.Exec(ctx, `DELETE FROM gc_meta.change WHERE id IN (
				SELECT id FROM gc_meta.change WHERE at < now() - make_interval(days => $1) ORDER BY id LIMIT $2)`, keepDays, pruneBatch)
			batch = done.RowsAffected()
			return err
		})
		if err != nil {
			return removed, err
		}
		if removed += batch; batch < pruneBatch {
			break
		}
	}
	return removed, nil
}
