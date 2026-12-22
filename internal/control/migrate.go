package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxMigrationBytes = 1 << 20
	deployLoginTTL    = time.Hour
)

var migrationFile = regexp.MustCompile(`^([0-9]{4})_([a-z0-9_]{1,60})\.sql$`)

// Migration is one ordered schema change of a project.
type Migration struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	Digest  string `json:"digest"`

	sql string
}

func (g Migration) file() string { return fmt.Sprintf("%04d_%s.sql", g.Version, g.Name) }

// LoadMigrations reads NNNN_name.sql files, numbered from 0001 without gaps.
// Files without the .sql extension are ignored.
func LoadMigrations(dir string) ([]Migration, error) {
	entries, err := os.ReadDir(dir) // Sorted by file name.
	if err != nil {
		return nil, errors.New("cannot read the migration directory")
	}
	var set []Migration
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".sql" {
			continue
		}
		parts := migrationFile.FindStringSubmatch(e.Name())
		if parts == nil {
			return nil, fmt.Errorf("%q must be named like 0001_create_notes.sql", e.Name())
		}
		version, _ := strconv.Atoi(parts[1])
		if version != len(set)+1 {
			return nil, fmt.Errorf("%q is out of sequence; expected number %04d", e.Name(), len(set)+1)
		}
		text, err := readMigration(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("%q: %w", e.Name(), err)
		}
		sum := sha256.Sum256([]byte(text))
		set = append(set, Migration{version, parts[2], hex.EncodeToString(sum[:]), text})
	}
	if len(set) == 0 {
		return nil, errors.New("the directory has no migrations")
	}
	return set, nil
}

func readMigration(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("cannot open file; links are not followed")
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMigrationBytes+1))
	switch {
	case err != nil:
		return "", errors.New("cannot read file")
	case len(raw) > maxMigrationBytes:
		return "", errors.New("file is larger than 1 MiB")
	case !utf8.Valid(raw) || strings.ContainsRune(string(raw), 0):
		return "", errors.New("file is not UTF-8 text")
	case strings.TrimSpace(string(raw)) == "":
		return "", errors.New("file is empty")
	}
	return string(raw), nil
}

// MigrationResult reports an operation and the files it applied.
type MigrationResult struct {
	Operation
	Applied []string `json:"applied"`
}

// Migrate applies every pending migration in order. Each one commits together
// with its history row, or changes nothing.
func (m *Manager) Migrate(ctx context.Context, id, project string, set []Migration) (MigrationResult, error) {
	result := MigrationResult{Applied: []string{}}
	plan, err := provision.Preview(project)
	if err != nil {
		return result, err
	}
	if !operationID.MatchString(id) {
		return result, ErrInvalidOperation
	}
	if len(set) == 0 {
		return result, errors.New("no migrations to apply")
	}
	conn, err := m.open(ctx, project, false)
	if err != nil {
		return result, err
	}
	defer closeConn(conn)
	j := job{m, conn, plan}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		result.Operation, err = j.beginMigrate(ctx, tx, id, set)
		return err
	})
	if err != nil || result.State == "succeeded" {
		return result, err
	}
	err = j.deploy(ctx, &result, set)
	if err != nil {
		return result, err
	}
	if _, err := conn.Exec(ctx, `UPDATE control.operations SET state = 'succeeded', updated_at = now(), finished_at = now() WHERE id = $1::uuid`, id); err != nil {
		return result, fmt.Errorf("finish operation: %w", err)
	}
	result.State = "succeeded"
	return result, nil
}

func (j job) beginMigrate(ctx context.Context, tx pgx.Tx, id string, set []Migration) (Operation, error) {
	h := sha256.New()
	for _, g := range set {
		fmt.Fprintf(h, "%s %s\n", g.file(), g.Digest)
	}
	request, project := hex.EncodeToString(h.Sum(nil)), j.plan.Project
	op, known, err := resume(ctx, tx, id, "migrate", project, request)
	if known || err != nil {
		return op, err
	}
	if err := requireReady(ctx, tx, project); err != nil {
		return op, err
	}
	// A stopped run leaves whole migrations only, so a new run may replace it.
	if _, err := tx.Exec(ctx, `UPDATE control.operations SET state = 'superseded', updated_at = now(), finished_at = now()
		WHERE project = $1 AND kind = 'migrate' AND state IN ('running', 'failed')`, project); err != nil {
		return op, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO control.operations (id, kind, project, state, request) VALUES ($1::uuid, 'migrate', $2, 'running', $3)`, id, project, request)
	return Operation{ID: id, Kind: "migrate", Project: project, State: "running", Step: "reserved", Attempts: 1}, err
}

// deploy opens the project's deploy login, applies pending files, and closes
// the login again, also after a failure.
func (j job) deploy(ctx context.Context, result *MigrationResult, set []Migration) (err error) {
	op, password, pending := &result.Operation, engine.NewPassword(), []Migration(nil)
	defer func() {
		if err != nil && !errors.Is(err, errLost) {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			defer cancel()
			err = errors.Join(err, j.closeDeployLogin(cleanup))
		}
	}()
	err = j.m.run(ctx, j.conn, op, []step{
		{"open", func(ctx context.Context) error { return j.openDeployLogin(ctx, password) }},
		{"compare", func(ctx context.Context) (err error) {
			pending, err = j.pending(ctx, password, set)
			return err
		}},
	})
	if err != nil {
		return err
	}
	steps := make([]step, 0, len(pending)+2)
	for _, g := range pending {
		steps = append(steps, step{fmt.Sprintf("migration_%04d", g.Version), func(ctx context.Context) error {
			if err := j.apply(ctx, op.ID, password, g); err != nil {
				return err
			}
			result.Applied = append(result.Applied, g.file())
			return nil
		}})
	}
	return j.m.run(ctx, j.conn, op, append(steps, step{"close", j.closeDeployLogin}, step{"verify", j.requireNoDrift}))
}

// openDeployLogin ends sessions left by a lost run before a new one can start.
func (j job) openDeployLogin(ctx context.Context, password string) error {
	verifier, err := engine.Verifier(password)
	if err != nil {
		return err
	}
	exists, err := j.ownedRole(ctx, j.conn, "deploy", j.plan.DeployRole)
	if err != nil {
		return err
	}
	if !exists {
		return ErrProjectNotReady
	}
	if err := j.closeDeployLogin(ctx); err != nil {
		return err
	}
	_, err = j.conn.Exec(ctx, fmt.Sprintf("ALTER ROLE %s LOGIN PASSWORD '%s' VALID UNTIL '%s'", ident(j.plan.DeployRole),
		verifier, time.Now().UTC().Add(deployLoginTTL).Format(time.RFC3339)))
	return err
}

func (j job) closeDeployLogin(ctx context.Context) error {
	if _, err := j.conn.Exec(ctx, "ALTER ROLE "+ident(j.plan.DeployRole)+" NOLOGIN PASSWORD NULL"); err != nil {
		return err
	}
	return j.endSessions(ctx, j.plan.DeployRole)
}

// inProject runs work in one transaction as the project owner, on a session that
// belongs to the deploy role. Project SQL must never run on a service session:
// RESET ROLE there would return to a role that administers every project.
func (j job) inProject(ctx context.Context, password string, work func(pgx.Tx) error) error {
	conn, err := j.m.engine.ConnectAs(ctx, j.plan.Database, j.plan.DeployRole, password)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := j.becomeOwner(ctx, tx); err != nil {
			return err
		}
		return work(tx)
	})
}

func (j job) becomeOwner(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SET LOCAL ROLE "+ident(j.plan.OwnerRole))
	return err
}

type record struct {
	version      int
	name, digest string
	applied      bool
}

func records(ctx context.Context, q querier, sql string, args ...any) ([]record, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (r record, err error) {
		return r, row.Scan(&r.version, &r.name, &r.digest, &r.applied)
	})
}

// pending compares the files, the project's own history and the catalog. The
// project owner can edit its history, so the catalog copy exposes a change.
func (j job) pending(ctx context.Context, password string, set []Migration) ([]Migration, error) {
	var history []record
	err := j.inProject(ctx, password, func(tx pgx.Tx) (err error) {
		history, err = records(ctx, tx, `SELECT version, name, digest, true FROM gc_meta.migration ORDER BY version LIMIT 10000`)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && strings.HasPrefix(pg.Code, "42") {
			return fmt.Errorf("%w: its history cannot be read: %w", ErrHistoryMismatch, err)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	catalog, err := records(ctx, j.conn, `SELECT version, name, digest, state = 'applied' FROM control.project_migrations WHERE project = $1 ORDER BY version`, j.plan.Project)
	if err != nil {
		return nil, err
	}
	for i, c := range catalog {
		if c.applied && i >= len(history) {
			return nil, fmt.Errorf("%w: migration %04d is missing from the database", ErrHistoryMismatch, c.version)
		}
	}
	for i, h := range history {
		if h.version != i+1 || i >= len(catalog) || catalog[i].version != h.version || catalog[i].digest != h.digest || catalog[i].name != h.name {
			return nil, fmt.Errorf("%w: entry %d differs", ErrHistoryMismatch, i+1)
		}
		if i >= len(set) || set[i].Digest != h.digest || set[i].Name != h.name {
			return nil, fmt.Errorf("%w: %04d_%s.sql", ErrMigrationChanged, h.version, h.name)
		}
		if !catalog[i].applied {
			// The run was lost after the commit and before the catalog update.
			if i != len(history)-1 {
				return nil, fmt.Errorf("%w: entry %d was never confirmed", ErrHistoryMismatch, i+1)
			}
			if err := j.confirm(ctx, h.version); err != nil {
				return nil, err
			}
		}
	}
	return set[len(history):], nil
}

func (j job) confirm(ctx context.Context, version int) error {
	_, err := j.conn.Exec(ctx, `UPDATE control.project_migrations SET state = 'applied', applied_at = now() WHERE project = $1 AND version = $2`, j.plan.Project, version)
	return err
}

// apply records the intent, runs one migration, then confirms it.
func (j job) apply(ctx context.Context, operation, password string, g Migration) error {
	if _, err := j.conn.Exec(ctx, `INSERT INTO control.project_migrations AS p (project, version, name, digest, state, operation)
		VALUES ($1, $2, $3, $4, 'running', $5::uuid)
		ON CONFLICT (project, version) DO UPDATE SET name = excluded.name, digest = excluded.digest,
			operation = excluded.operation, started_at = now() WHERE p.state = 'running'`,
		j.plan.Project, g.Version, g.Name, g.Digest, operation); err != nil {
		return err
	}
	if err := j.m.checkpoint("intent"); err != nil {
		return err
	}
	err := j.inProject(ctx, password, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_catalog.set_config('gc.migration', $1, true)`, g.sql); err != nil {
			return err
		}
		// PL/pgSQL EXECUTE runs a whole script but refuses COMMIT and ROLLBACK,
		// so a file cannot break out of the transaction.
		if _, err := tx.Exec(ctx, `DO $$ BEGIN EXECUTE pg_catalog.current_setting('gc.migration'); END $$`); err != nil {
			return describe(g, err)
		}
		if err := j.becomeOwner(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO gc_meta.migration (version, name, digest) VALUES ($1, $2, $3)`, g.Version, g.Name, g.Digest)
		return err
	})
	if err != nil {
		return err
	}
	if err := j.m.checkpoint("committed"); err != nil {
		return err
	}
	return j.confirm(ctx, g.Version)
}

// describe names the file and, when the engine gives a position, the line.
func describe(g Migration, err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.InternalPosition > 0 && pg.InternalQuery == g.sql {
		text := []rune(g.sql)
		before := string(text[:min(int(pg.InternalPosition)-1, len(text))])
		return fmt.Errorf("%s line %d: %w", g.file(), strings.Count(before, "\n")+1, err)
	}
	return fmt.Errorf("%s: %w", g.file(), err)
}

// AppliedMigration is one catalog entry.
type AppliedMigration struct {
	Version   int        `json:"version"`
	Name      string     `json:"name"`
	Digest    string     `json:"digest"`
	State     string     `json:"state"`
	AppliedAt *time.Time `json:"applied_at"`
}

// History lists a project's migrations from the catalog. It does not open the
// project database.
func (m *Manager) History(ctx context.Context, project string) ([]AppliedMigration, error) {
	if _, err := provision.Preview(project); err != nil {
		return nil, err
	}
	conn, err := m.open(ctx, project, true)
	if err != nil {
		return nil, err
	}
	defer closeConn(conn)
	if err := requireReady(ctx, conn, project); err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, `SELECT version, name, digest, state, applied_at FROM control.project_migrations WHERE project = $1 ORDER BY version`, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[AppliedMigration])
}
