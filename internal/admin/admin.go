// Package admin lets the people whom the founder named manage projects by signing
// in. No action here can read, change or destroy stored data, or give out a
// password. docs/ADMIN-API.md explains every rule.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/GoreeCloud/database/internal/serve"
	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
)

const (
	// Audience differs from the data API's, so that a token for one never works
	// at the other.
	Audience   = "databaseadmin-api"
	ReadScope  = "databaseadmin.projects.read"
	WriteScope = "databaseadmin.projects.write"

	clockLeeway   = 5 * time.Second
	maxBody       = 4 << 10
	readTimeout   = 30 * time.Second
	changeTimeout = 2 * time.Minute
)

// freshness is how recent a sign-in must be to confirm a change. Only a test
// changes it.
var freshness = 5 * time.Minute

// Config is the operator's private definition of the administration process.
type Config struct {
	Environment string `json:"environment"`
	// Enabled must be true. Without it the program refuses to start.
	Enabled    bool   `json:"enabled"`
	Socket     string `json:"socket"`
	EngineFile string `json:"engine_file"`
	Issuer     string `json:"issuer"`
	KeyFile    string `json:"key_file"`
	CAFile     string `json:"ca_file,omitempty"`
	// Application is the only client that may send requests.
	Application string `json:"application"`
	// Administrators lists the permanent Identity IDs of the named people.
	Administrators []string `json:"administrators"`
	// MaxProjects stops new projects at this number. Zero means the default.
	MaxProjects int `json:"max_projects,omitempty"`
}

func loadConfig(path string) (c Config, err error) {
	if err := serve.Decode(path, &c); err != nil {
		return c, errors.New("administration configuration: " + err.Error())
	}
	fail := func(text string) (Config, error) {
		return Config{}, errors.New("administration configuration: " + text)
	}
	if !c.Enabled {
		return fail("administration is turned off")
	}
	if c.Environment != engine.SyntheticDevelopment {
		return fail("environment must be " + engine.SyntheticDevelopment)
	}
	for _, p := range []string{c.Socket, c.EngineFile, c.KeyFile} {
		if !filepath.IsAbs(p) {
			return fail("paths must be absolute")
		}
	}
	if c.CAFile != "" && !filepath.IsAbs(c.CAFile) {
		return fail("paths must be absolute")
	}
	if c.Application == "" || len(c.Administrators) == 0 {
		return fail("one application and at least one administrator are required")
	}
	for _, id := range c.Administrators {
		if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, "*@") {
			return fail("name each administrator by a permanent Identity ID, not a name or an address")
		}
	}
	if c.MaxProjects < 0 || c.MaxProjects > 200 {
		return fail("max_projects must be 1 to 200")
	}
	return c, nil
}

type server struct {
	verify   func(ctx context.Context, token, scope string) (accesstoken.Principal, error)
	manager  *control.Manager
	people   []string
	log      *slog.Logger
	changing sync.Mutex // One change at a time.
}

// Serve runs until ctx ends. Only the user that started it can reach the socket.
func Serve(ctx context.Context, path string, log io.Writer) error {
	c, err := loadConfig(path)
	if err != nil {
		return err
	}
	definition, err := engine.LoadConfig(c.EngineFile)
	if err != nil {
		return err
	}
	m := control.New(definition)
	if c.MaxProjects > 0 {
		m.MaxProjects = c.MaxProjects
	}
	if _, err := m.Projects(ctx); err != nil {
		return err
	}
	v, err := serve.Verifier(ctx, serve.Identity{Issuer: c.Issuer, Audience: Audience, KeyFile: c.KeyFile, CAFile: c.CAFile,
		Callers: map[string]accesstoken.CallerType{c.Application: accesstoken.Person}})
	if err != nil {
		return err
	}
	s := &server{verify: v.VerifyOnline, manager: m, people: c.Administrators, log: slog.New(slog.NewJSONHandler(log, nil))}
	return serve.Run(ctx, s, c.Socket, s.log, changeTimeout+30*time.Second)
}

// refusal is an answer that reveals nothing about the engine.
type refusal struct {
	status int
	code   string
}

func (r *refusal) Error() string { return r.code }

func refuse(status int, code string) error { return &refusal{status, code} }

var (
	errNotFound  = refuse(http.StatusNotFound, "not_found")
	errSignIn    = refuse(http.StatusUnauthorized, "insufficient_user_authentication")
	errForbidden = refuse(http.StatusForbidden, "forbidden")
)

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	begin := time.Now()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	status, answer, err := s.answer(w, r)
	code := ""
	if err != nil {
		known := translate(err)
		status, code = known.status, known.code
		switch code {
		case accesstoken.InvalidToken, accesstoken.InsufficientScope:
			h.Set("WWW-Authenticate", `Bearer error="`+code+`"`)
		case "insufficient_user_authentication": // RFC 9470: sign the person in again.
			h.Set("WWW-Authenticate", `Bearer error="insufficient_user_authentication", max_age="300"`)
		case "too_many_requests", "busy":
			h.Set("Retry-After", "60")
		}
		answer = map[string]map[string]string{"error": {"code": code}}
	}
	body, err := json.Marshal(answer)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"code":"internal"}}`)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
	// The catalog records who did what. This log names no person and no token.
	s.log.Info("request", "method", r.Method, "status", status, "code", code, "ms", time.Since(begin).Milliseconds())
}

func (s *server) answer(w http.ResponseWriter, r *http.Request) (int, any, error) {
	// No browser page may send requests, not even with a token.
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		return 0, nil, errForbidden
	}
	scope, limit := ReadScope, readTimeout
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		scope, limit = WriteScope, changeTimeout
	default:
		w.Header().Set("Allow", "GET, POST")
		return 0, nil, refuse(http.StatusMethodNotAllowed, "method_not_allowed")
	}
	token, ok := serve.Bearer(r)
	if !ok {
		return 0, nil, refuse(http.StatusUnauthorized, accesstoken.InvalidToken)
	}
	// A change goes on when the connection is lost, so that it ends cleanly.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), limit)
	defer cancel()
	caller, err := s.verify(ctx, token, scope)
	if err != nil {
		return 0, nil, err
	}
	// The issuer is fixed by the configuration, so the ID alone names a person.
	if caller.CallerType != accesstoken.Person || caller.Intermediary || !slices.Contains(s.people, caller.Subject) {
		return 0, nil, errForbidden
	}
	who := control.Actor{Person: caller.Issuer + "#" + caller.Subject, Application: caller.ClientID}
	if r.URL.RawQuery != "" {
		return 0, nil, refuse(http.StatusBadRequest, "invalid_query")
	}
	path, versioned := strings.CutPrefix(r.URL.EscapedPath(), "/v1/")
	if !versioned {
		return 0, nil, errNotFound
	}
	parts := strings.Split(path, "/")
	switch {
	case r.Method == http.MethodGet && path == "projects":
		list, err := s.manager.Projects(ctx)
		return http.StatusOK, map[string]any{"projects": list}, err
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "projects":
		return s.project(ctx, parts[1])
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "plans":
		p, err := s.manager.ReadPlan(ctx, who, parts[1])
		return http.StatusOK, p, err
	case r.Method == http.MethodPost && path == "plans":
		return s.plan(ctx, w, r, who)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "plans" && parts[2] == "confirm":
		return s.confirm(ctx, r, who, caller.SignedInAt, parts[1])
	}
	return 0, nil, errNotFound
}

func (s *server) project(ctx context.Context, name string) (int, any, error) {
	if _, err := provision.Preview(name); err != nil {
		return 0, nil, errNotFound
	}
	list, err := s.manager.Projects(ctx)
	if err != nil {
		return 0, nil, err
	}
	i := slices.IndexFunc(list, func(p control.ProjectInfo) bool { return p.Project == name })
	if i < 0 {
		return 0, nil, errNotFound
	}
	answer := map[string]any{"project": list[i]}
	if list[i].State == "ready" {
		differences, err := s.manager.Verify(ctx, name)
		if err != nil {
			return 0, nil, err
		}
		history, err := s.manager.History(ctx, name)
		if err != nil {
			return 0, nil, err
		}
		answer["differences"], answer["migrations"] = differences, history
	}
	return http.StatusOK, answer, nil
}

func (s *server) plan(ctx context.Context, w http.ResponseWriter, r *http.Request, who control.Actor) (int, any, error) {
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
		return 0, nil, refuse(http.StatusUnsupportedMediaType, "unsupported_media_type")
	}
	var request struct {
		Action  string `json:"action"`
		Project string `json:"project"`
		Role    string `json:"role"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.More() {
		return 0, nil, refuse(http.StatusBadRequest, "invalid_body")
	}
	if _, err := provision.Preview(request.Project); err != nil {
		return 0, nil, refuse(http.StatusBadRequest, "invalid_project")
	}
	p, err := s.manager.PlanChange(ctx, who, request.Action, request.Project, request.Role)
	if err != nil {
		action := request.Action
		if errors.Is(err, control.ErrUnknownAction) {
			action = "unknown"
		}
		return 0, nil, s.recorded(ctx, who, action, "", err)
	}
	return http.StatusCreated, p, nil
}

func (s *server) confirm(ctx context.Context, r *http.Request, who control.Actor, signedIn time.Time, id string) (int, any, error) {
	if r.ContentLength != 0 {
		return 0, nil, refuse(http.StatusBadRequest, "invalid_body")
	}
	// A renewed token keeps the old time, and a time ahead of ours proves nothing.
	if age := time.Since(signedIn); age > freshness || age < -clockLeeway {
		return 0, nil, s.recorded(ctx, who, "confirm", id, errSignIn)
	}
	if !s.changing.TryLock() {
		return 0, nil, refuse(http.StatusServiceUnavailable, "busy")
	}
	defer s.changing.Unlock()
	p, err := s.manager.ConfirmPlan(ctx, who, id)
	if err != nil {
		return 0, nil, s.recorded(ctx, who, "confirm", id, err)
	}
	return http.StatusOK, p, nil
}

// recorded stores a refusal of a named person before it is answered. If it cannot
// be stored, the answer says that the service is unavailable.
func (s *server) recorded(ctx context.Context, who control.Actor, action, plan string, cause error) error {
	if err := s.manager.RecordRefusal(ctx, who, action, plan, translate(cause).code); err != nil {
		return err
	}
	return cause
}

func translate(err error) *refusal {
	var known *refusal
	if errors.As(err, &known) {
		return known
	}
	var denied *accesstoken.Denied
	if errors.As(err, &denied) {
		if denied.Reason == "busy" {
			return &refusal{http.StatusServiceUnavailable, "busy"}
		}
		return &refusal{denied.Status(), denied.Code}
	}
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{control.ErrPlanUnknown, http.StatusNotFound, "not_found"},
		{control.ErrProjectUnknown, http.StatusNotFound, "not_found"},
		{control.ErrUnknownAction, http.StatusBadRequest, "unknown_action"},
		{control.ErrPlanExpired, http.StatusConflict, "plan_ended"},
		{control.ErrPlanChanged, http.StatusConflict, "project_changed"},
		{control.ErrProjectExists, http.StatusConflict, "project_exists"},
		{control.ErrProjectNotReady, http.StatusConflict, "project_not_ready"},
		{control.ErrOperationOpen, http.StatusConflict, "project_not_ready"},
		{control.ErrCollision, http.StatusConflict, "name_in_use"},
		{control.ErrTooManyProjects, http.StatusConflict, "too_many_projects"},
		{control.ErrTooManyChanges, http.StatusTooManyRequests, "too_many_requests"},
		{control.ErrLocked, http.StatusServiceUnavailable, "busy"},
	} {
		if errors.Is(err, c.err) {
			return &refusal{c.status, c.code}
		}
	}
	return &refusal{http.StatusServiceUnavailable, accesstoken.Unavailable}
}
