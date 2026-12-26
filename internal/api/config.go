// Package api answers row requests for project databases. It verifies every
// caller with GoreeCloud Identity and lets PostgreSQL decide on each row.
package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/GoreeCloud/database/internal/serve"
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

func loadConfig(path string) (c Config, err error) {
	if err := serve.Decode(path, &c); err != nil {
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
	return serve.Verifier(ctx, serve.Identity{Issuer: c.Issuer, Audience: Audience, KeyFile: c.KeyFile, CAFile: c.CAFile, Callers: callers})
}

// open connects one project and refuses a login with more rights than planned.
func open(ctx context.Context, name string, p Project) (*project, error) {
	plan, err := provision.Preview(name)
	if err != nil {
		return nil, err
	}
	login := func() (c control.Credential, err error) {
		if err := serve.Decode(p.CredentialFile, &c); err != nil {
			return c, fmt.Errorf("credential of %s: %w", name, err)
		}
		if c.User != plan.APIRole || c.Database != plan.Database {
			return c, fmt.Errorf("credential of %s: it is not this project's api login", name)
		}
		return c, nil
	}
	c, err := login()
	if err != nil {
		return nil, err
	}
	pool, err := engine.Pool(ctx, c.Host, c.Port, c.Database, c.User, func() (string, error) {
		c, err := login()
		return c.Password, err
	}, poolSize)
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
	return &project{name: name, clients: p.Clients, limits: limits, pool: pool,
		people: people{each: map[string]*rate.Limiter{}}, bulks: make(chan struct{}, bulkAtOnce)}, nil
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
	return serve.Run(ctx, s, c.Socket, s.log, 30*time.Second)
}
