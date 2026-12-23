package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/identitytest"
	"github.com/GoreeCloud/database/internal/serve"
	"github.com/jackc/pgx/v5"
)

// These tests run the real program, the real token module and a real engine.

type claims = identitytest.Claims

const (
	founder = "synthetic-admin-1"
	second  = "synthetic-admin-2"
)

type fixture struct {
	*identitytest.Identity
	t       *testing.T
	manager *control.Manager
	socket  string
	client  *http.Client
	log     *bytes.Buffer
	stop    func()
	answers *strings.Builder // Everything the API said.
	mu      *sync.Mutex
}

func private(t *testing.T, path string, content any) string {
	t.Helper()
	raw, ok := content.([]byte)
	if !ok {
		var err error
		if raw, err = json.Marshal(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func superuser(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	c, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := c.Connect(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

func exec(t *testing.T, conn *pgx.Conn, statements ...string) {
	t.Helper()
	for _, sql := range statements {
		if _, err := conn.Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func scalar[T any](t *testing.T, conn *pgx.Conn, sql string, args ...any) (value T) {
	t.Helper()
	if err := conn.QueryRow(t.Context(), sql, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return value
}

func start(t *testing.T, change func(*Config)) *fixture {
	t.Helper()
	path := os.Getenv("GC_DATABASE_TEST_ENGINE")
	if path == "" {
		t.Skip("no disposable engine; run scripts/engine-test.sh")
	}
	definition, err := engine.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := control.New(definition)
	if err := m.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The limits count what earlier tests did.
	exec(t, superuser(t, "gc_control"), "DELETE FROM control.admin_plans", "DELETE FROM control.admin_events")
	i := identitytest.New(t, Audience, claims{"client_id": "database-admin", "azp": "database-admin", "scope": "openid " + ReadScope + " " + WriteScope})
	dir, err := os.MkdirTemp("", "gc-admin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fixture{Identity: i, t: t, manager: m, log: &bytes.Buffer{}, answers: &strings.Builder{}, mu: &sync.Mutex{}}
	config := Config{Environment: engine.SyntheticDevelopment, Enabled: true, Socket: filepath.Join(dir, "admin.sock"), EngineFile: path,
		Issuer: i.Name(), KeyFile: filepath.Join(dir, "identity.key"), Application: "database-admin", Administrators: []string{founder, second}, MaxProjects: 200,
		CAFile: private(t, filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.Certificate().Raw}))}
	i.Public, _ = identitytest.ServiceKey(t, config.KeyFile)
	if change != nil {
		change(&config)
	}
	f.socket = config.Socket
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, private(t, filepath.Join(dir, "admin.json"), config), f.log) }()
	f.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("server: %v", err)
		}
	})
	t.Cleanup(f.stop)
	f.client = &http.Client{Timeout: time.Minute, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", config.Socket)
		}}}
	for range 100 {
		if _, err := os.Stat(config.Socket); err == nil {
			return f
		}
		select {
		case err := <-done:
			done <- err
			t.Fatalf("server stopped: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("server did not start")
	return nil
}

func (f *fixture) send(method, path, token, body string, headers ...string) (*http.Response, string) {
	f.t.Helper()
	r, err := http.NewRequestWithContext(f.t.Context(), method, "http://admin"+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	response, err := f.client.Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers.Write(raw)
	return response, string(raw)
}

func (f *fixture) want(status int, code, method, path, token, body string, headers ...string) string {
	f.t.Helper()
	response, text := f.send(method, path, token, body, headers...)
	if response.StatusCode != status || code != "" && text != `{"error":{"code":"`+code+`"}}` {
		f.t.Errorf("%s %s: got %d %s, want %d %s", method, path, response.StatusCode, text, status, code)
	}
	return text
}

func (f *fixture) plan(token, action, project, role string) control.AdminPlan {
	f.t.Helper()
	body, _ := json.Marshal(map[string]string{"action": action, "project": project, "role": role})
	var p control.AdminPlan
	if err := json.Unmarshal([]byte(f.want(201, "", "POST", "/v1/plans", token, string(body))), &p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) confirm(token string, p control.AdminPlan) string {
	f.t.Helper()
	var done control.AdminPlan
	text := f.want(200, "", "POST", "/v1/plans/"+p.ID+"/confirm", token, "")
	_ = json.Unmarshal([]byte(text), &done)
	return done.Result
}

func (f *fixture) events() string {
	f.t.Helper()
	return scalar[string](f.t, superuser(f.t, "gc_control"), `SELECT coalesce(string_agg(action || ' ' || project || ' ' || result, ', ' ORDER BY id), '') FROM control.admin_events`)
}

func TestOnlyNamedPeopleMayUseIt(t *testing.T) {
	f := start(t, nil)
	good := f.Token(t, founder, nil)
	f.want(200, "", "GET", "/v1/projects", good, "")
	ready := f.plan(good, control.ActionCreateProject, "admin_who", "")
	before := f.events()

	revoked := f.Token(t, founder, nil)
	f.Set(func() { delete(f.Issued, revoked) })
	for name, c := range map[string]struct {
		token  string
		status int
		code   string
	}{
		"no token":                 {"", 401, "invalid_token"},
		"data API token":           {f.Token(t, founder, claims{"aud": "database-api"}), 401, "invalid_token"},
		"token for both":           {f.Token(t, founder, claims{"aud": []string{Audience, "database-api"}}), 401, "invalid_token"},
		"another application":      {f.Token(t, founder, claims{"client_id": "notes-app", "azp": "notes-app"}), 401, "invalid_token"},
		"service account":          {f.Token(t, founder, claims{"auth_time": nil}), 401, "invalid_token"},
		"revoked":                  {revoked, 401, "invalid_token"},
		"expired":                  {f.Token(t, founder, claims{"iat": time.Now().Unix() - 400, "exp": time.Now().Unix() - 100}), 401, "invalid_token"},
		"another person":           {f.Token(t, "synthetic-person", nil), 403, "forbidden"},
		"a name like the ID":       {f.Token(t, founder+"0", nil), 403, "forbidden"},
		"data API permissions":     {f.Token(t, founder, claims{"scope": "openid database.rows.read database.rows.write"}), 403, "insufficient_scope"},
		"permissions of no action": {f.Token(t, founder, claims{"scope": "openid"}), 403, "insufficient_scope"},
	} {
		for _, r := range [][3]string{{"GET", "/v1/projects", ""}, {"GET", "/v1/plans/" + ready.ID, ""}, {"GET", "/v1/absent", ""},
			{"POST", "/v1/plans", `{"action":"create_project","project":"admin_who_not"}`}, {"POST", "/v1/plans/" + ready.ID + "/confirm", ""}} {
			if response, text := f.send(r[0], r[1], c.token, r[2]); response.StatusCode != c.status || !strings.Contains(text, `"`+c.code+`"`) {
				t.Errorf("%s: %s %s: %d %s", name, r[0], r[1], response.StatusCode, text)
			}
		}
	}
	reader, writer := f.Token(t, founder, claims{"scope": ReadScope}), f.Token(t, founder, claims{"scope": WriteScope})
	f.want(403, "insufficient_scope", "POST", "/v1/plans", reader, `{"action":"create_project","project":"admin_who_not"}`)
	f.want(403, "insufficient_scope", "POST", "/v1/plans/"+ready.ID+"/confirm", reader, "")
	f.want(403, "insufficient_scope", "GET", "/v1/projects", writer, "")
	for _, header := range [][2]string{{"Origin", "https://example.invalid"}, {"Origin", "null"}, {"Sec-Fetch-Site", "same-origin"}} {
		f.want(403, "forbidden", "GET", "/v1/projects", good, "", header[0], header[1])
		f.want(403, "forbidden", "POST", "/v1/plans/"+ready.ID+"/confirm", good, "", header[0], header[1])
	}
	f.Set(func() { f.Broken = true })
	f.want(503, "", "GET", "/v1/projects", good, "")
	f.want(503, "", "POST", "/v1/plans/"+ready.ID+"/confirm", good, "")
	f.Set(func() { f.Broken = false })

	if after := f.events(); after != before {
		t.Errorf("a refused caller reached the catalog: %s", after)
	}
	list := f.want(200, "", "GET", "/v1/projects", good, "")
	if strings.Contains(list, "admin_who") {
		t.Errorf("a refused request made a project: %s", list)
	}
}

func TestChangesNeedAPlanAndANewSignIn(t *testing.T) {
	f := start(t, nil)
	now := time.Now().Unix()
	token := f.Token(t, founder, nil)
	p := f.plan(token, control.ActionCreateProject, "admin_create", "")
	if text := strings.Join(p.Effects, " "); !strings.Contains(text, "gc_admin_create") || p.Result != "" || time.Until(p.ExpiresAt) > 5*time.Minute {
		t.Errorf("plan: %+v", p)
	}
	engineConn := superuser(t, "postgres")
	exists := func(name string) bool {
		return scalar[bool](t, engineConn, "SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)", name)
	}
	if exists("gc_admin_create") {
		t.Fatal("a plan changed the engine")
	}
	for name, at := range map[string]int64{"six minutes old": now - 360, "just too old": now - 302, "in the future": now + 60, "zero": 0} {
		response, text := f.send("POST", "/v1/plans/"+p.ID+"/confirm", f.Token(t, founder, claims{"auth_time": at}), "")
		if response.StatusCode != 401 || !strings.Contains(text, "insufficient_user_authentication") ||
			response.Header.Get("WWW-Authenticate") != `Bearer error="insufficient_user_authentication", max_age="300"` {
			t.Errorf("%s: %d %s", name, response.StatusCode, text)
		}
	}
	if exists("gc_admin_create") {
		t.Fatal("an old sign-in changed the engine")
	}
	f.want(400, "invalid_body", "POST", "/v1/plans/"+p.ID+"/confirm", token, `{}`)
	if result := f.confirm(f.Token(t, founder, claims{"auth_time": now - 280}), p); result != "done" || !exists("gc_admin_create") {
		t.Fatalf("result %q", result)
	}
	oid := scalar[uint32](t, engineConn, "SELECT oid FROM pg_database WHERE datname = 'gc_admin_create'")
	if result := f.confirm(token, p); result != "done" || scalar[uint32](t, engineConn, "SELECT oid FROM pg_database WHERE datname = 'gc_admin_create'") != oid {
		t.Errorf("a repeated confirmation did the work again: %q", result)
	}
	var shown struct {
		Project     control.ProjectInfo
		Differences []string
	}
	if err := json.Unmarshal([]byte(f.want(200, "", "GET", "/v1/projects/admin_create", token, "")), &shown); err != nil || shown.Project.State != "ready" || len(shown.Differences) != 0 {
		t.Errorf("project: %+v %v", shown, err)
	}
	f.want(409, "project_exists", "POST", "/v1/plans", token, `{"action":"create_project","project":"admin_create"}`)

	// Turn off a login that is in use.
	credential := filepath.Join(t.TempDir(), "app.json")
	if _, err := f.manager.IssueCredential(t.Context(), "admin_create", "app", time.Hour, credential); err != nil {
		t.Fatal(err)
	}
	var c control.Credential
	if err := serve.Decode(credential, &c); err != nil {
		t.Fatal(err)
	}
	definition, _ := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_ENGINE"))
	app, err := definition.ConnectAs(t.Context(), c.Database, c.User, c.Password)
	if err != nil {
		t.Fatal(err)
	}
	if result := f.confirm(token, f.plan(token, control.ActionDisableLogin, "admin_create", "app")); result != "done" {
		t.Errorf("disable: %q", result)
	}
	if err := app.Ping(t.Context()); err == nil {
		t.Error("the session went on")
	}
	if _, err := definition.ConnectAs(t.Context(), c.Database, c.User, c.Password); err == nil {
		t.Error("the login still works")
	}

	// A project that holds something is never removed.
	data := superuser(t, "gc_admin_create")
	exec(t, data, "CREATE TABLE app.keep (value text)", "INSERT INTO app.keep VALUES ('synthetic')")
	_ = data.Close(t.Context())
	if result := f.confirm(token, f.plan(token, control.ActionRemoveProject, "admin_create", "")); result != "refused:not_empty" {
		t.Errorf("remove a full project: %q", result)
	}
	data = superuser(t, "gc_admin_create")
	if value := scalar[string](t, data, "SELECT value FROM app.keep"); value != "synthetic" {
		t.Error("stored data was lost")
	}
	exec(t, data, "DROP TABLE app.keep")
	_ = data.Close(t.Context())
	if result := f.confirm(token, f.plan(token, control.ActionRemoveProject, "admin_create", "")); result != "done" || exists("gc_admin_create") {
		t.Errorf("remove an empty project: %q", result)
	}
	f.want(404, "not_found", "GET", "/v1/projects/admin_create", token, "")
	want := "create_project admin_create planned, " + strings.Repeat("confirm  refused:insufficient_user_authentication, ", 4) +
		"create_project admin_create started, create_project admin_create done, create_project  refused:project_exists, " +
		"disable_login admin_create planned, disable_login admin_create started, disable_login admin_create done, " +
		"remove_project admin_create planned, remove_project admin_create started, remove_project admin_create refused:not_empty, " +
		"remove_project admin_create planned, remove_project admin_create started, remove_project admin_create done"
	if got := f.events(); got != want {
		t.Errorf("record:\n%s\nwant:\n%s", got, want)
	}
	if n := scalar[int](t, superuser(t, "gc_control"), "SELECT count(*) FROM control.admin_events WHERE person <> $1 OR application <> 'database-admin'", f.Name()+"#"+founder); n != 0 {
		t.Errorf("%d entries name someone else", n)
	}
}

func TestPlansBelongToOnePersonAndEnd(t *testing.T) {
	f := start(t, nil)
	one, two := f.Token(t, founder, nil), f.Token(t, second, nil)
	p := f.plan(one, control.ActionCreateProject, "admin_plans", "")
	f.want(404, "not_found", "GET", "/v1/plans/"+p.ID, two, "")
	f.want(404, "not_found", "POST", "/v1/plans/"+p.ID+"/confirm", two, "")
	f.want(200, "", "GET", "/v1/plans/"+p.ID, one, "")
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "x", strings.ToUpper(p.ID), p.ID + "0", "%27"} {
		f.want(404, "not_found", "POST", "/v1/plans/"+id+"/confirm", one, "")
	}
	catalog := superuser(t, "gc_control")
	exec(t, catalog, "UPDATE control.admin_plans SET expires_at = now() - interval '1 second'")
	f.want(409, "plan_ended", "POST", "/v1/plans/"+p.ID+"/confirm", one, "")

	// Anything that happened to the project since makes the plan useless.
	p = f.plan(one, control.ActionCreateProject, "admin_plans", "")
	if _, err := f.manager.Provision(t.Context(), "00000000-0000-4000-8000-00000000ad01", "admin_plans"); err != nil {
		t.Fatal(err)
	}
	f.want(409, "project_changed", "POST", "/v1/plans/"+p.ID+"/confirm", one, "")
	p = f.plan(one, control.ActionDisableLogin, "admin_plans", "app")
	if _, err := f.manager.IssueCredential(t.Context(), "admin_plans", "reader", time.Hour, filepath.Join(t.TempDir(), "r.json")); err != nil {
		t.Fatal(err)
	}
	f.want(409, "project_changed", "POST", "/v1/plans/"+p.ID+"/confirm", one, "")

	// Many confirmations of one plan at once do the work once.
	p = f.plan(one, control.ActionRemoveProject, "admin_plans", "")
	var group sync.WaitGroup
	var mu sync.Mutex
	results := map[int]int{}
	for range 6 {
		group.Go(func() {
			response, _ := f.send("POST", "/v1/plans/"+p.ID+"/confirm", one, "")
			mu.Lock()
			defer mu.Unlock()
			results[response.StatusCode]++
		})
	}
	group.Wait()
	if results[200] < 1 || results[200]+results[503] != 6 {
		t.Errorf("at once: %v", results)
	}
	if n := scalar[int](t, catalog, "SELECT count(*) FROM control.admin_events WHERE plan = $1::uuid AND result = 'done'", p.ID); n != 1 {
		t.Errorf("done %d times", n)
	}
}

func TestLimits(t *testing.T) {
	f := start(t, nil)
	token := f.Token(t, founder, nil)
	catalog := superuser(t, "gc_control")
	exec(t, catalog, `INSERT INTO control.admin_plans (id, person, application, action, project, seen, expires_at, started_at, finished_at, result)
		SELECT gen_random_uuid(), 'p', 'a', 'create_project', 'x', '', now(), now() - interval '10 minutes', now(), 'done' FROM generate_series(1, 9)`)
	p, q := f.plan(token, control.ActionCreateProject, "admin_limit", ""), f.plan(token, control.ActionCreateProject, "admin_limit_two", "")
	if result := f.confirm(token, p); result != "done" {
		t.Errorf("tenth change: %q", result)
	}
	f.want(429, "too_many_requests", "POST", "/v1/plans/"+q.ID+"/confirm", token, "")
	exec(t, catalog, "UPDATE control.admin_plans SET started_at = started_at - interval '2 hours'")
	f.confirm(token, f.plan(token, control.ActionRemoveProject, "admin_limit", ""))

	exec(t, catalog, `INSERT INTO control.admin_plans (id, person, application, action, project, seen, expires_at)
		SELECT gen_random_uuid(), 'p', 'a', 'create_project', 'x', '', now() + interval '5 minutes' FROM generate_series(1, 60)`)
	f.want(429, "too_many_requests", "POST", "/v1/plans", token, `{"action":"create_project","project":"admin_limit"}`)
	exec(t, catalog, "DELETE FROM control.admin_plans")

	// Refusals are kept up to a number each hour. Changes are always kept.
	exec(t, catalog, `INSERT INTO control.admin_events (person, application, action, project, result)
		SELECT 'p', 'a', 'unknown', '', 'refused:unknown_action' FROM generate_series(1, 299)`)
	kept := func() int {
		return scalar[int](t, catalog, "SELECT count(*) FROM control.admin_events WHERE project = '' AND at > now() - interval '1 hour'")
	}
	exec(t, catalog, "DELETE FROM control.admin_events WHERE project = '' AND person <> 'p'")
	for range 3 {
		f.want(400, "unknown_action", "POST", "/v1/plans", token, `{"action":"sql","project":"admin_limit"}`)
	}
	if n := kept(); n != 300 {
		t.Errorf("%d refusals kept", n)
	}
	all := scalar[int](t, catalog, "SELECT count(*) FROM control.admin_events")
	f.plan(token, control.ActionCreateProject, "admin_limit", "")
	if n := scalar[int](t, catalog, "SELECT count(*) FROM control.admin_events"); n != all+1 {
		t.Error("a plan was not recorded")
	}
	exec(t, catalog, "DELETE FROM control.admin_plans", "DELETE FROM control.admin_events")
	f.stop()

	count := scalar[int](t, catalog, "SELECT count(*) FROM control.projects")
	g := start(t, func(c *Config) { c.MaxProjects = max(1, count) })
	if count == 0 {
		t.Skip("no project exists") // Not reached: earlier packages leave some.
	}
	g.want(409, "too_many_projects", "POST", "/v1/plans", g.Token(t, founder, nil), `{"action":"create_project","project":"admin_limit"}`)
}

// Someone with a stolen, fresh administrator token tries everything they can
// think of. The project's data and passwords stay out of reach.
func TestStolenTokenReachesNoData(t *testing.T) {
	f := start(t, nil)
	if _, err := f.manager.Provision(t.Context(), "00000000-0000-4000-8000-00000000ad02", "admin_family"); err != nil {
		t.Fatal(err)
	}
	conn := superuser(t, "gc_admin_family")
	exec(t, conn, "CREATE TABLE app.note (title text)", "INSERT INTO app.note VALUES ('synthetic family secret')")
	fingerprint := func() string {
		return scalar[string](t, conn, "SELECT string_agg(title || xmin, ',') FROM app.note")
	}
	before := fingerprint()
	token := f.Token(t, founder, nil)
	for _, action := range []string{"migrate", "issue", "issue_credential", "enable_login", "prune", "restore", "backup", "sql", "init", "drop_project", "CREATE_PROJECT", "", "remove_project;"} {
		f.want(400, "unknown_action", "POST", "/v1/plans", token, fmt.Sprintf(`{"action":%q,"project":"admin_family"}`, action))
	}
	for _, role := range []string{"owner", "deploy", "superuser", "postgres", "gc_provisioner", ""} {
		f.want(400, "unknown_action", "POST", "/v1/plans", token, fmt.Sprintf(`{"action":"disable_login","project":"admin_family","role":%q}`, role))
	}
	for _, project := range []string{"control", "provisioner", "../x", "admin_family; DROP TABLE x", "Admin", "", strings.Repeat("a", 40)} {
		body, _ := json.Marshal(map[string]string{"action": "remove_project", "project": project})
		f.want(400, "invalid_project", "POST", "/v1/plans", token, string(body))
	}
	for _, body := range []string{"[]", "{", `{"action":"remove_project","project":"admin_family","force":true}`, `{"action":"remove_project","project":"admin_family"}{}`,
		`{"action":"remove_project","project":"` + strings.Repeat("a", maxBody) + `"}`} {
		f.want(400, "invalid_body", "POST", "/v1/plans", token, body)
	}
	for _, r := range [][2]string{{"DELETE", "/v1/projects/admin_family"}, {"PUT", "/v1/projects/admin_family"}, {"PATCH", "/v1/projects"}, {"OPTIONS", "/v1/projects"}} {
		f.want(405, "method_not_allowed", r[0], r[1], token, "")
	}
	for _, path := range []string{"/", "/v1/", "/v1/sql", "/v1/admin_family/note", "/v1/projects/admin_family/note", "/v1/projects/", "/v1/projects/gc_control", "/v1/plans", "/v1/plans/", "/v2/projects",
		"/v1/projects/..%2fplans"} {
		f.want(404, "not_found", "GET", path, token, "")
	}
	f.want(400, "invalid_query", "GET", "/v1/projects?sql=1", token, "")
	f.want(415, "unsupported_media_type", "POST", "/v1/plans", token, `{}`, "Content-Type", "text/plain")
	f.want(200, "", "GET", "/v1/projects/admin_family", token, "")
	for _, action := range [][2]string{{control.ActionRemoveProject, ""}, {control.ActionDisableLogin, "app"}, {control.ActionDisableLogin, "api"}} {
		f.confirm(token, f.plan(token, action[0], "admin_family", action[1]))
	}
	if conn.IsClosed() || fingerprint() != before {
		t.Error("stored data changed")
	}
	f.stop()
	said, log := f.answers.String(), f.log.String()
	for _, secret := range []string{"secret", "SCRAM", "synthetic family", "gc_provisioner", "postgresql", "ERROR", "SQLSTATE", token} {
		if strings.Contains(said, secret) {
			t.Errorf("an answer holds %q", secret)
		}
	}
	for _, secret := range []string{token, token[:40], founder, "synthetic family"} {
		if strings.Contains(log, secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	if strings.Contains(strings.ToLower(said), "password") && !strings.Contains(said, "until a new password is issued on the server") {
		t.Error("an answer mentions a password")
	}
}

func TestItStartsOnlyWithSafeSettings(t *testing.T) {
	var saved Config
	f := start(t, func(c *Config) { saved = *c })
	f.stop()
	dir := filepath.Dir(saved.Socket)
	for name, change := range map[string]func(*Config){
		"turned off":             func(c *Config) { c.Enabled = false },
		"no administrator":       func(c *Config) { c.Administrators = nil },
		"empty administrator":    func(c *Config) { c.Administrators = []string{""} },
		"everyone":               func(c *Config) { c.Administrators = []string{"*"} },
		"an address":             func(c *Config) { c.Administrators = []string{"someone@example.invalid"} },
		"no application":         func(c *Config) { c.Application = "" },
		"production":             func(c *Config) { c.Environment = "production" },
		"relative socket":        func(c *Config) { c.Socket = "admin.sock" },
		"no engine":              func(c *Config) { c.EngineFile = filepath.Join(dir, "missing.json") },
		"no key":                 func(c *Config) { c.KeyFile = filepath.Join(dir, "missing.key") },
		"unencrypted Identity":   func(c *Config) { c.Issuer = strings.Replace(c.Issuer, "https", "http", 1) },
		"unknown authority":      func(c *Config) { c.CAFile = "" },
		"too many projects":      func(c *Config) { c.MaxProjects = 201 },
		"negative project limit": func(c *Config) { c.MaxProjects = -1 },
	} {
		c := saved
		change(&c)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if err := Serve(ctx, private(t, filepath.Join(dir, "changed.json"), c), io.Discard); err == nil {
			t.Errorf("accepted: %s", name)
		}
		cancel()
	}
	if err := os.WriteFile(filepath.Join(dir, "typo.json"), []byte(`{"enabled":true,"administrator":["x"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Serve(t.Context(), filepath.Join(dir, "typo.json"), io.Discard); err == nil {
		t.Error("accepted an unknown setting")
	}
}
