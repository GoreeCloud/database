// Package control owns the durable catalog of projects, reserved engine names
// and operations, and provisions isolated project databases from it.
package control

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Refusals. Each leaves existing resources unchanged.
var (
	ErrInvalidOperation   = errors.New("operation ID must be a lowercase UUID")
	ErrOperationConflict  = errors.New("operation ID was already used for a different request")
	ErrOperationClosed    = errors.New("operation was superseded; use a new operation ID")
	ErrOperationOpen      = errors.New("another operation for this project is unfinished; resume it by its ID")
	ErrOperationUnknown   = errors.New("operation does not exist")
	ErrOperationExhausted = errors.New("operation reached its attempt limit; inspect it before a new operation")
	ErrProjectExists      = errors.New("project already exists")
	ErrLoginOff           = errors.New("the login is turned off; use issue to turn it on")
	ErrOtherCredential    = errors.New("the file holds the login of another project or role")
	ErrProjectUnknown     = errors.New("project does not exist")
	ErrProjectNotReady    = errors.New("project is not ready")
	ErrCollision          = errors.New("an engine database or role with a required name exists and is not owned by this project")
	ErrNotEmpty           = errors.New("project database contains objects; rollback never deletes data")
	ErrBusy               = errors.New("project database has active sessions")
	ErrEngineRefused      = errors.New("engine failed preflight")
	ErrLocked             = errors.New("another operation for this project is running; try again")
	ErrMigrationChanged   = errors.New("an applied migration was edited, renamed or removed; restore the file and add a new migration")
	ErrHistoryMismatch    = errors.New("the project's migration history does not match the catalog")
	ErrNotInitialized     = errors.New("control catalog is missing or does not match this build; run init")
)

// Refused reports whether an error is a deliberate refusal, not a malfunction.
func Refused(err error) bool {
	return slices.ContainsFunc([]error{
		ErrInvalidOperation, ErrOperationConflict, ErrOperationClosed, ErrOperationOpen, ErrOperationUnknown,
		ErrOperationExhausted, ErrProjectExists, ErrProjectUnknown, ErrProjectNotReady, ErrCollision,
		ErrNotEmpty, ErrBusy, ErrLocked, ErrMigrationChanged, ErrHistoryMismatch, ErrEngineRefused, ErrNotInitialized, ErrKeepDays,
		ErrUnknownAction, ErrPlanUnknown, ErrPlanExpired, ErrPlanChanged, ErrTooManyChanges, ErrTooManyProjects, ErrLoginOff, ErrOtherCredential,
	}, func(refusal error) bool { return errors.Is(err, refusal) })
}

const (
	catalogDatabase = "gc_control"
	advisoryClass   = 0x6763 // "gc"
	maxAttempts     = 20
	databaseOptions = "TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LC_COLLATE 'C' LC_CTYPE 'C' ALLOW_CONNECTIONS false"
)

var operationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

//go:embed migrations/*.sql
var migrations embed.FS

// Manager runs control operations against one engine. It trusts its caller: a
// command on the server, or internal/admin, which identifies a remote person first.
type Manager struct {
	// MaxProjects limits what the administration API may create.
	MaxProjects int
	engine      engine.Config
	fault       func(step string) error // Test hook that simulates losing the process.
}

// New returns a manager for one engine.
func New(c engine.Config) *Manager { return &Manager{MaxProjects: defaultMaxProjects, engine: c} }

// Operation is the durable record of one request.
type Operation struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Project   string `json:"project"`
	State     string `json:"state"`
	Step      string `json:"step"`
	Attempts  int    `json:"attempts"`
	ErrorCode string `json:"error_code,omitempty"`
	Replayed  bool   `json:"replayed"`
}

// Preflight checks the engine without changing it.
func (m *Manager) Preflight(ctx context.Context) (engine.Report, error) {
	conn, err := m.engine.Connect(ctx, "postgres")
	if err != nil {
		return engine.Report{}, err
	}
	defer closeConn(conn)
	return engine.Preflight(ctx, conn)
}

// connect opens a database and refuses an engine that fails preflight.
func (m *Manager) connect(ctx context.Context, database string) (*pgx.Conn, error) {
	conn, err := m.engine.Connect(ctx, database)
	if err != nil {
		return nil, err
	}
	report, err := engine.Preflight(ctx, conn)
	if err == nil && len(report.Problems) > 0 {
		err = fmt.Errorf("%w: %v", ErrEngineRefused, report.Problems)
	}
	if err != nil {
		closeConn(conn)
		return nil, err
	}
	return conn, nil
}

// Init creates or upgrades the control catalog. It is safe to repeat.
func (m *Manager) Init(ctx context.Context) error {
	admin, err := m.connect(ctx, "postgres")
	if err != nil {
		return err
	}
	defer closeConn(admin)
	if err := lock(ctx, admin, "", false); err != nil {
		return err
	}
	var owned bool
	err = admin.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) = session_user FROM pg_database WHERE datname = $1`, catalogDatabase).Scan(&owned)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+ident(catalogDatabase)+" "+databaseOptions+" CONNECTION LIMIT 20"); err != nil {
			return fmt.Errorf("create control catalog: %w", err)
		}
	case err != nil:
		return fmt.Errorf("inspect control catalog: %w", err)
	case !owned:
		return ErrCollision
	}
	// Connections stay disabled until PUBLIC access is gone.
	err = pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		return execAll(ctx, tx,
			"REVOKE ALL ON DATABASE "+ident(catalogDatabase)+" FROM PUBLIC",
			"ALTER DATABASE "+ident(catalogDatabase)+" WITH ALLOW_CONNECTIONS true")
	})
	if err != nil {
		return fmt.Errorf("protect control catalog: %w", err)
	}
	conn, err := m.connect(ctx, catalogDatabase)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		all, err := loadMigrations()
		if err != nil {
			return err
		}
		return m.upgrade(ctx, tx, all)
	})
}

type migration struct {
	version int
	digest  string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	var all []migration
	for i, e := range entries { // Embedded entries are sorted by name.
		raw, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		if want := fmt.Sprintf("%04d_", i+1); len(e.Name()) < 5 || e.Name()[:5] != want {
			return nil, fmt.Errorf("migration %q is out of sequence", e.Name())
		}
		sum := sha256.Sum256(raw)
		all = append(all, migration{i + 1, hex.EncodeToString(sum[:]), string(raw)})
	}
	return all, nil
}

// upgrade brings the control catalog to the given schema.
func (m *Manager) upgrade(ctx context.Context, tx pgx.Tx, all []migration) error {
	err := execAll(ctx, tx,
		"REVOKE ALL ON SCHEMA public FROM PUBLIC",
		"CREATE SCHEMA IF NOT EXISTS control",
		`CREATE TABLE IF NOT EXISTS control.schema_migrations (
			version integer PRIMARY KEY, digest text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	if err != nil {
		return fmt.Errorf("prepare control catalog: %w", err)
	}
	applied, err := appliedDigests(ctx, tx)
	if err != nil {
		return err
	}
	if len(applied) > len(all) {
		return fmt.Errorf("%w: catalog is newer than this build", ErrNotInitialized)
	}
	for i, step := range all {
		if i < len(applied) {
			if applied[i] != step.digest {
				return fmt.Errorf("%w: migration %d was altered after it was applied", ErrNotInitialized, step.version)
			}
			continue
		}
		if _, err := tx.Exec(ctx, step.sql); err != nil {
			return fmt.Errorf("apply migration %d: %w", step.version, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO control.schema_migrations (version, digest) VALUES ($1, $2)`, step.version, step.digest); err != nil {
			return fmt.Errorf("record migration %d: %w", step.version, err)
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO control.settings (environment) VALUES ($1) ON CONFLICT DO NOTHING`, m.engine.Environment)
	return err
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func appliedDigests(ctx context.Context, q querier) ([]string, error) {
	return texts(ctx, q, `SELECT digest FROM control.schema_migrations ORDER BY version`)
}

// open returns a catalog connection that holds the project's advisory lock.
// Closing the connection releases the lock, also after a crash.
func (m *Manager) open(ctx context.Context, project string, shared bool) (*pgx.Conn, error) {
	conn, err := m.connect(ctx, catalogDatabase)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "3D000" {
			return nil, ErrNotInitialized
		}
		return nil, err
	}
	err = m.checkCatalog(ctx, conn)
	if err == nil {
		err = lock(ctx, conn, project, shared)
	}
	if err != nil {
		closeConn(conn)
		return nil, err
	}
	return conn, nil
}

func (m *Manager) checkCatalog(ctx context.Context, conn *pgx.Conn) error {
	all, err := loadMigrations()
	if err != nil {
		return err
	}
	applied, err := appliedDigests(ctx, conn)
	if err != nil {
		return ErrNotInitialized
	}
	if len(applied) != len(all) || !slices.EqualFunc(all, applied, func(a migration, b string) bool { return a.digest == b }) {
		return ErrNotInitialized
	}
	var environment string
	if err := conn.QueryRow(ctx, `SELECT environment FROM control.settings`).Scan(&environment); err != nil {
		return ErrNotInitialized
	}
	if environment != m.engine.Environment {
		return fmt.Errorf("%w: catalog environment does not match", ErrEngineRefused)
	}
	return nil
}

// lock serializes work per project. A hash collision only causes extra waiting.
func lock(ctx context.Context, conn *pgx.Conn, project string, shared bool) error {
	call := "pg_advisory_lock"
	if shared {
		call = "pg_advisory_lock_shared"
	}
	if _, err := conn.Exec(ctx, "SELECT "+call+"($1::int, hashtext($2))", advisoryClass, project); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "55P03" {
			return ErrLocked
		}
		return fmt.Errorf("wait for project lock: %w", err)
	}
	return nil
}

// Status reads one operation.
func (m *Manager) Status(ctx context.Context, id string) (Operation, error) {
	if !operationID.MatchString(id) {
		return Operation{}, ErrInvalidOperation
	}
	conn, err := m.connect(ctx, catalogDatabase)
	if err != nil {
		return Operation{}, err
	}
	defer closeConn(conn)
	if err := m.checkCatalog(ctx, conn); err != nil {
		return Operation{}, err
	}
	return readOperation(ctx, conn, id)
}

func readOperation(ctx context.Context, q querier, id string) (Operation, error) {
	op := Operation{ID: id}
	err := q.QueryRow(ctx, `SELECT kind, project, state, step, attempts, coalesce(error_code, '')
		FROM control.operations WHERE id = $1::uuid`, id).Scan(&op.Kind, &op.Project, &op.State, &op.Step, &op.Attempts, &op.ErrorCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return op, ErrOperationUnknown
	}
	if err != nil {
		return op, fmt.Errorf("read operation: %w", err)
	}
	return op, nil
}

// resume continues a known operation ID, or reports that the ID is new.
func resume(ctx context.Context, tx pgx.Tx, id, kind, project, request string) (op Operation, known bool, err error) {
	op, err = readOperation(ctx, tx, id)
	if errors.Is(err, ErrOperationUnknown) {
		return op, false, nil
	}
	if err != nil {
		return op, false, err
	}
	var earlier string
	if err := tx.QueryRow(ctx, `SELECT request FROM control.operations WHERE id = $1::uuid`, id).Scan(&earlier); err != nil {
		return op, false, fmt.Errorf("read operation: %w", err)
	}
	switch {
	case op.Kind != kind || op.Project != project || earlier != request:
		return op, true, ErrOperationConflict
	case op.State == "superseded":
		return op, true, ErrOperationClosed
	case op.State == "succeeded":
		op.Replayed = true
		return op, true, nil
	case op.Attempts >= maxAttempts:
		return op, true, ErrOperationExhausted
	}
	op.State, op.ErrorCode = "running", ""
	op.Attempts++
	_, err = tx.Exec(ctx, `UPDATE control.operations SET state = 'running', error_code = NULL,
		attempts = $2, updated_at = now() WHERE id = $1::uuid`, id, op.Attempts)
	return op, true, err
}

type step struct {
	name string
	run  func(context.Context) error
}

// errLost marks a simulated crash: nothing may be recorded after it.
var errLost = errors.New("process lost")

// checkpoint is where a test can fail an operation or lose the process.
func (m *Manager) checkpoint(name string) error {
	if m.fault == nil {
		return nil
	}
	return m.fault(name)
}

// run executes idempotent steps and records progress after each one.
func (m *Manager) run(ctx context.Context, conn *pgx.Conn, op *Operation, steps []step) error {
	for _, s := range steps {
		err := s.run(ctx)
		if err == nil {
			err = m.checkpoint(s.name)
		}
		if errors.Is(err, errLost) {
			return err
		}
		if err != nil {
			m.recordFailure(ctx, conn, op, s.name, err)
			return fmt.Errorf("%s step: %w", s.name, err)
		}
		op.Step = s.name
		if _, err := conn.Exec(ctx, `UPDATE control.operations SET step = $2, updated_at = now() WHERE id = $1::uuid`, op.ID, s.name); err != nil {
			return fmt.Errorf("record %s step: %w", s.name, err)
		}
	}
	return nil
}

// recordFailure stores a stable code, never the engine's message text. If it
// cannot be stored, the operation stays "running" and is resumed the same way.
func (m *Manager) recordFailure(ctx context.Context, conn *pgx.Conn, op *Operation, name string, cause error) {
	code := "internal"
	var pg *pgconn.PgError
	switch {
	case errors.Is(cause, ErrHistoryMismatch):
		code = "history_mismatch"
	case errors.Is(cause, ErrMigrationChanged):
		code = "migration_changed"
	case errors.As(cause, &pg):
		code = pg.Code
	case errors.Is(cause, ErrCollision):
		code = "collision"
	case errors.Is(cause, ErrNotEmpty):
		code = "not_empty"
	case errors.Is(cause, ErrBusy):
		code = "busy"
	case errors.Is(cause, context.Canceled), errors.Is(cause, context.DeadlineExceeded):
		code = "canceled"
	}
	op.State, op.ErrorCode = "failed", name+":"+code
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = conn.Exec(ctx, `UPDATE control.operations SET state = 'failed', error_code = $2, updated_at = now()
		WHERE id = $1::uuid`, op.ID, op.ErrorCode)
}

// roleNames lists purpose and engine name in a fixed order.
func roleNames(p provision.Plan) [][2]string {
	return [][2]string{
		{"owner", p.OwnerRole}, {"migrate", p.MigrationRole},
		{"app", p.ApplicationRole}, {"reader", p.ReaderRole},
		{"deploy", p.DeployRole}, {"api", p.APIRole},
	}
}

// marker ties an engine role to its reservation, so a foreign role that has the
// same name is never adopted or dropped.
func marker(project, purpose string) string {
	return "gc-database project=" + project + " purpose=" + purpose
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func execAll(ctx context.Context, q querier, statements ...string) error {
	for _, s := range statements {
		if _, err := q.Exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func texts(ctx context.Context, q querier, sql string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}
