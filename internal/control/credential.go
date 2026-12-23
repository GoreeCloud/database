package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/jackc/pgx/v5"
)

// MaxCredentialTTL bounds how long an issued password stays valid.
const MaxCredentialTTL = 90 * 24 * time.Hour

// Credential is written only to a private file, never to output or the catalog.
type Credential struct {
	Host      string    `json:"host"`
	Port      uint16    `json:"port"`
	Database  string    `json:"database"`
	User      string    `json:"user"`
	Password  string    `json:"password"`
	ExpiresAt time.Time `json:"expires_at"`
}

// credentialRole resolves a login purpose. The owner never logs in, and the
// deploy login exists only while migrations run.
func credentialRole(p provision.Plan, purpose string) (string, error) {
	for _, r := range roleNames(p)[1:] {
		if r[0] == purpose && purpose != "deploy" {
			return r[1], nil
		}
	}
	return "", errors.New("role must be app, reader, migrate or api")
}

func requireReady(ctx context.Context, q querier, project string) error {
	var state string
	err := q.QueryRow(ctx, `SELECT state FROM control.projects WHERE slug = $1`, project).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrProjectUnknown
	}
	if err != nil {
		return err
	}
	if state != "ready" {
		return ErrProjectNotReady
	}
	return nil
}

// credentialJob locks a ready project and confirms the role is really ours.
func (m *Manager) credentialJob(ctx context.Context, project, purpose string) (job, string, error) {
	plan, err := provision.Preview(project)
	if err != nil {
		return job{}, "", err
	}
	role, err := credentialRole(plan, purpose)
	if err != nil {
		return job{}, "", err
	}
	conn, err := m.open(ctx, project, false)
	if err != nil {
		return job{}, "", err
	}
	j := job{m, conn, plan}
	err = requireReady(ctx, conn, project)
	if err == nil {
		var exists bool
		if exists, err = j.ownedRole(ctx, conn, purpose, role); err == nil && !exists {
			err = ErrProjectNotReady
		}
	}
	if err != nil {
		closeConn(conn)
		return job{}, "", err
	}
	return j, role, nil
}

// IssueCredential sets a new random password for one role and writes it to a new
// private file. Any earlier password of that role stops working.
func (m *Manager) IssueCredential(ctx context.Context, project, purpose string, ttl time.Duration, path string) (time.Time, error) {
	if ttl < time.Minute || ttl > MaxCredentialTTL {
		return time.Time{}, fmt.Errorf("credential lifetime must be between 1m and %s", MaxCredentialTTL)
	}
	j, role, err := m.credentialJob(ctx, project, purpose)
	if err != nil {
		return time.Time{}, err
	}
	defer closeConn(j.conn)
	c := Credential{
		Host: m.engine.Host, Port: m.engine.Port, Database: j.plan.Database, User: role,
		Password: engine.NewPassword(), ExpiresAt: time.Now().UTC().Add(ttl).Truncate(time.Second),
	}
	verifier, err := engine.Verifier(c.Password)
	if err != nil {
		return time.Time{}, err
	}
	// Save first: a password the operator cannot read must never become active.
	if err := writePrivate(path, c); err != nil {
		return time.Time{}, err
	}
	err = pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		// The verifier alphabet is base64, '$' and ':', so quoting is exact.
		sql := fmt.Sprintf("ALTER ROLE %s LOGIN PASSWORD '%s' VALID UNTIL '%s'", ident(role), verifier, c.ExpiresAt.Format(time.RFC3339))
		if _, err := tx.Exec(ctx, sql); err != nil {
			return errors.New("engine refused the new credential")
		}
		_, err := tx.Exec(ctx, `INSERT INTO control.credential_events (project, role, action, expires_at) VALUES ($1, $2, 'issued', $3)`, project, role, c.ExpiresAt)
		return err
	})
	if err != nil {
		return time.Time{}, errors.Join(err, os.Remove(path))
	}
	return c.ExpiresAt, nil
}

// RenewCredential gives a login that is in use a new password, and puts it in the
// same private file. A program that reads the file for each new connection
// notices nothing. It never turns a login on: one that someone revoked, or that
// was never issued, is refused.
func (m *Manager) RenewCredential(ctx context.Context, project, purpose string, ttl time.Duration, path string) (time.Time, error) {
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return time.Time{}, errors.New("cannot open the lock file beside the credential")
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return time.Time{}, ErrLocked
	}
	raw, err := engine.ReadPrivate(path)
	if err != nil {
		return time.Time{}, fmt.Errorf("credential to renew: %w", err)
	}
	var current Credential
	if json.Unmarshal(raw, &current) != nil {
		return time.Time{}, errors.New("credential to renew: not a credential file")
	}
	j, role, err := m.credentialJob(ctx, project, purpose)
	if err != nil {
		return time.Time{}, err
	}
	var on bool
	err = j.conn.QueryRow(ctx, `SELECT rolcanlogin FROM pg_roles WHERE rolname = $1`, role).Scan(&on)
	closeConn(j.conn)
	if err != nil {
		return time.Time{}, err
	}
	if current.User != role || current.Database != j.plan.Database {
		return time.Time{}, ErrOtherCredential
	}
	if !on {
		return time.Time{}, ErrLoginOff
	}
	// An interrupted renewal leaves this file. Its password may be the active one,
	// and this renewal replaces it.
	next := path + ".next"
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return time.Time{}, errors.New("cannot remove the file of an interrupted renewal")
	}
	expires, err := m.IssueCredential(ctx, project, purpose, ttl, next)
	if err != nil {
		return time.Time{}, err
	}
	if err := m.checkpoint("renewed"); err != nil {
		return time.Time{}, err
	}
	if err := os.Rename(next, path); err != nil {
		return time.Time{}, errors.New("the new password is active, but it could not replace the old file; renew again")
	}
	return expires, nil
}

// RevokeCredential disables login for one role and ends its current sessions.
func (m *Manager) RevokeCredential(ctx context.Context, project, purpose string) error {
	j, role, err := m.credentialJob(ctx, project, purpose)
	if err != nil {
		return err
	}
	defer closeConn(j.conn)
	if err := pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "ALTER ROLE "+ident(role)+" NOLOGIN PASSWORD NULL"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO control.credential_events (project, role, action) VALUES ($1, $2, 'revoked')`, project, role)
		return err
	}); err != nil {
		return fmt.Errorf("revoke credential: %w", err)
	}
	return j.endSessions(ctx, role)
}

// endSessions ends a role's sessions after its login is disabled. That needs the
// role's privileges, which the service role holds only in this transaction.
func (j job) endSessions(ctx context.Context, role string) error {
	return pgx.BeginFunc(ctx, j.conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "GRANT "+ident(role)+" TO "+ident(j.service())+" WITH INHERIT TRUE, SET FALSE"); err != nil {
			return fmt.Errorf("end sessions: %w", err)
		}
		var ended bool
		if err := tx.QueryRow(ctx, `SELECT coalesce(bool_and(pg_terminate_backend(pid, 5000)), true)
			FROM pg_stat_activity WHERE usename = $1`, role).Scan(&ended); err != nil {
			return fmt.Errorf("end sessions: %w", err)
		}
		if _, err := tx.Exec(ctx, "REVOKE "+ident(role)+" FROM "+ident(j.service())); err != nil {
			return fmt.Errorf("end sessions: %w", err)
		}
		if !ended {
			return errors.New("login is disabled, but a session did not end in time")
		}
		return nil
	})
}

func writePrivate(path string, c Credential) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return errors.New("credential file must be a new file in an existing directory")
	}
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			err = errors.Join(errors.New("cannot save credential file"), os.Remove(path))
		}
	}()
	encoder := json.NewEncoder(f)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(c); err != nil {
		return err
	}
	return f.Sync()
}
