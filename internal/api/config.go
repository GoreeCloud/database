// Package api answers row requests for project databases. It verifies every
// caller with GoreeCloud Identity and lets PostgreSQL decide on each row.
package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
	"golang.org/x/time/rate"
)

// Audience is this service's client ID at Identity.
const Audience = "database-api"

const (
	poolSize = 10 // Below the api role's own connection limit.
	// How many requests one application may send to one project each second,
	// unless the project names its own number. A burst may be three times that.
	// Identity's module limits each person as well.
	defaultRate = 50
	burstFactor = 3
)

// Config is the operator's private definition of one API process. It holds no
// engine administration credential.
type Config struct {
	Environment string `json:"environment"`
	// Socket is the only way in. A network listener waits for a qualified gateway.
	Socket string `json:"socket"`
	Issuer string `json:"issuer"`
	// KeyFile holds the private key this service signs in to Identity with.
	KeyFile  string             `json:"key_file"`
	CAFile   string             `json:"ca_file,omitempty"`
	Projects map[string]Project `json:"projects"`
}

// Project names the login for one database and the clients that may use it.
type Project struct {
	CredentialFile string `json:"credential_file"`
	// Clients maps each allowed Identity client ID to person or service.
	Clients map[string]accesstoken.CallerType `json:"clients"`
	// RequestsPerSecond limits each application. Zero means the default.
	RequestsPerSecond int `json:"requests_per_second,omitempty"`
}

func decode(path string, into any) error {
	raw, err := engine.ReadPrivate(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(into) != nil {
		return errors.New("invalid or unknown JSON field")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data")
	}
	return nil
}

func loadConfig(path string) (c Config, err error) {
	if err := decode(path, &c); err != nil {
		return c, fmt.Errorf("API configuration: %w", err)
	}
	fail := func(text string) (Config, error) { return Config{}, errors.New("API configuration: " + text) }
	if c.Environment != engine.SyntheticDevelopment {
		return fail("environment must be " + engine.SyntheticDevelopment)
	}
	if !filepath.IsAbs(c.Socket) || !filepath.IsAbs(c.KeyFile) || c.CAFile != "" && !filepath.IsAbs(c.CAFile) {
		return fail("paths must be absolute")
	}
	if len(c.Projects) == 0 {
		return fail("at least one project is required")
	}
	for name, p := range c.Projects {
		if _, err := provision.Preview(name); err != nil {
			return fail("invalid project name")
		}
		if !filepath.IsAbs(p.CredentialFile) || len(p.Clients) == 0 {
			return fail("each project needs a credential file and at least one client")
		}
		if p.RequestsPerSecond < 0 || p.RequestsPerSecond > 1000 {
			return fail("requests_per_second must be 1 to 1000")
		}
		for _, kind := range p.Clients {
			if kind != accesstoken.Person && kind != accesstoken.Service {
				return fail("a client must be person or service; forwarded calls are not accepted")
			}
		}
	}
	return c, nil
}

// callers joins the clients of all projects. One client cannot be both types.
func (c Config) callers() (map[string]accesstoken.CallerType, error) {
	all := map[string]accesstoken.CallerType{}
	for _, p := range c.Projects {
		for id, kind := range p.Clients {
			if known, ok := all[id]; ok && known != kind {
				return nil, errors.New("API configuration: a client is listed as both person and service")
			}
			all[id] = kind
		}
	}
	return all, nil
}

func (c Config) verifier(ctx context.Context) (*accesstoken.Verifier, error) {
	callers, err := c.callers()
	if err != nil {
		return nil, err
	}
	key, err := accesstoken.LoadClientKey(c.KeyFile)
	if err != nil {
		return nil, errors.New("API configuration: key_file is not a private P-256 key file (mode 0600)")
	}
	var roots *x509.CertPool
	if c.CAFile != "" {
		pem, err := engine.ReadPrivate(c.CAFile)
		roots = x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("API configuration: ca_file is not a private PEM file")
		}
	}
	v, err := accesstoken.Connect(ctx, accesstoken.Config{
		Issuer: c.Issuer, Audience: Audience, Key: key, Callers: callers, RootCAs: roots,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to Identity: %w", err)
	}
	return v, nil
}

// open connects one project and refuses a login with more rights than planned.
func open(ctx context.Context, name string, p Project) (*project, error) {
	var c control.Credential
	if err := decode(p.CredentialFile, &c); err != nil {
		return nil, fmt.Errorf("credential of %s: %w", name, err)
	}
	plan, err := provision.Preview(name)
	if err != nil {
		return nil, err
	}
	if c.User != plan.APIRole || c.Database != plan.Database {
		return nil, fmt.Errorf("credential of %s: it is not this project's api login", name)
	}
	pool, err := engine.Pool(ctx, c.Host, c.Port, c.Database, c.User, c.Password, poolSize)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	var version int
	var limited bool
	err = pool.QueryRow(ctx, `SELECT current_setting('server_version_num')::int,
		NOT (rolsuper OR rolbypassrls OR rolcreaterole OR rolcreatedb OR rolreplication)
		AND NOT EXISTS (SELECT FROM pg_auth_members WHERE member = r.oid)
		FROM pg_roles r WHERE rolname = session_user`).Scan(&version, &limited)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	if !limited || version < engine.MinimumVersion || version/10000 != engine.SupportedMajor {
		pool.Close()
		return nil, fmt.Errorf("open %s: %w", name, control.ErrEngineRefused)
	}
	limits := map[string]*rate.Limiter{}
	for id := range p.Clients {
		each := cmp.Or(p.RequestsPerSecond, defaultRate)
		limits[id] = rate.NewLimiter(rate.Limit(each), burstFactor*each)
	}
	return &project{name, p.Clients, limits, pool}, nil
}

// Serve runs until ctx ends. Only the user that started it can reach the socket.
func Serve(ctx context.Context, path string, log io.Writer) error {
	c, err := loadConfig(path)
	if err != nil {
		return err
	}
	v, err := c.verifier(ctx)
	if err != nil {
		return err
	}
	s := &Server{verify: v.VerifyOnline, projects: map[string]*project{}, log: slog.New(slog.NewJSONHandler(log, nil))}
	defer func() {
		for _, p := range s.projects {
			p.pool.Close()
		}
	}()
	for name, definition := range c.Projects {
		p, err := open(ctx, name, definition)
		if err != nil {
			return err
		}
		s.projects[name] = p
	}
	listener, err := listen(c.Socket)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
		ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	s.log.Info("ready", "projects", len(s.projects))
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		return server.Shutdown(drain)
	}
}

// listen never replaces a file that is there, so two processes cannot share a
// socket path by accident. Its directory must be private to this user.
func listen(path string) (net.Listener, error) {
	info, err := os.Stat(filepath.Dir(path))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the socket directory must exist with mode 0700")
	}
	if _, err := os.Lstat(path); err == nil {
		return nil, errors.New("the socket path already exists; stop the other process or remove a leftover socket")
	}
	return net.Listen("unix", path)
}
