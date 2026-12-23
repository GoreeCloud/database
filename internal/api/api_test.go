package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
)

// These tests run the real server, the real token module and a real engine.
// Only Identity is a stand-in, with keys made for the test.

type claims map[string]any

var signingKey, strangerKey = newKey(), newKey()

func newKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

type identity struct {
	*httptest.Server
	mu      sync.Mutex
	issued  map[string]claims
	broken  bool
	counter int
	public  *ecdsa.PublicKey // The key registered for this service.
	used    map[string]bool
}

// signedIn accepts one assertion once, if the registered key signed it.
func (i *identity) signedIn(kind, assertion string) bool {
	parts := strings.Split(assertion, ".")
	if kind != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" || len(parts) != 3 || i.public == nil {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	body, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Issuer   string `json:"iss"`
		Subject  string `json:"sub"`
		Audience string `json:"aud"`
		ID       string `json:"jti"`
		Expiry   int64  `json:"exp"`
	}
	if len(signature) != 64 || json.Unmarshal(body, &c) != nil {
		return false
	}
	if c.Issuer != Audience || c.Subject != Audience || c.Audience != i.name() || c.Expiry < time.Now().Unix() || c.ID == "" || i.used[c.ID] {
		return false
	}
	i.used[c.ID] = true
	return ecdsa.Verify(i.public, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]))
}

// serviceKey makes the key file of this service and returns its public half.
func serviceKey(t *testing.T, path string) (*ecdsa.PublicKey, []byte) {
	t.Helper()
	key, err := accesstoken.NewClientKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Save(path); err != nil {
		t.Fatal(err)
	}
	set, err := accesstoken.PublicKeys(key)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct{ Keys []struct{ X, Y string } }
	if err := json.Unmarshal(set, &parsed); err != nil {
		t.Fatal(err)
	}
	number := func(text string) *big.Int {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil {
			t.Fatal(err)
		}
		return new(big.Int).SetBytes(raw)
	}
	return &ecdsa.PublicKey{Curve: elliptic.P256(), X: number(parsed.Keys[0].X), Y: number(parsed.Keys[0].Y)}, set
}

func (i *identity) name() string { return i.URL + "/realms/personal" }

func newIdentity(t *testing.T) *identity {
	t.Helper()
	i := &identity{issued: map[string]claims{}, used: map[string]bool{}}
	i.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		defer i.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var out any
		switch r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] {
		case "openid-configuration":
			out = claims{"issuer": i.name(), "jwks_uri": i.name() + "/certs", "introspection_endpoint": i.name() + "/introspect"}
		case "certs":
			out = claims{"keys": []claims{{"kty": "RSA", "kid": "current", "alg": "RS256", "use": "sig",
				"n": encode(signingKey.N.Bytes()), "e": encode(big.NewInt(int64(signingKey.E)).Bytes())}}}
		case "introspect":
			if i.broken || !i.signedIn(r.PostFormValue("client_assertion_type"), r.PostFormValue("client_assertion")) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			out = claims{"active": false}
			if live, ok := i.issued[r.PostFormValue("token")]; ok {
				out = live
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(i.Close)
	return i
}

func encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func sign(t *testing.T, key *rsa.PrivateKey, kind string, c claims) string {
	t.Helper()
	header, _ := json.Marshal(claims{"alg": "RS256", "kid": "current", "typ": kind})
	body, _ := json.Marshal(c)
	text := encode(header) + "." + encode(body)
	digest := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + encode(signature)
}

// token issues a live token. A change with a nil value removes the claim.
func (i *identity) token(t *testing.T, subject string, changes claims) string {
	t.Helper()
	i.mu.Lock()
	defer i.mu.Unlock()
	i.counter++
	now := time.Now().Unix()
	c := claims{"iss": i.name(), "aud": Audience, "sub": subject, "client_id": "notes-app", "azp": "notes-app",
		"scope": "openid " + ReadScope + " " + WriteScope, "jti": fmt.Sprint("token-", i.counter), "iat": now, "exp": now + 300, "auth_time": now - 60}
	for name, value := range changes {
		if c[name] = value; value == nil {
			delete(c, name)
		}
	}
	token := sign(t, signingKey, "at+jwt", c)
	live := maps.Clone(c)
	live["active"] = true
	i.issued[token] = live
	return token
}

func (i *identity) set(change func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	change()
}

type fixture struct {
	*identity
	t      *testing.T
	client *http.Client
	log    *bytes.Buffer
	stop   func()
	// strict reports a refusal by a limit instead of sending again.
	strict bool
	api    *engineLogin
	// migrate adds a migration to the project while the server runs.
	migrate func(sql string)
}

type engineLogin struct {
	config   engine.Config
	database string
	control.Credential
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

func operation() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

const schema = `
CREATE TABLE app.note (id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	owner text NOT NULL DEFAULT current_setting('gc.caller'), title text NOT NULL CHECK (length(title) < 100),
	done boolean NOT NULL DEFAULT false, extra jsonb, hidden text DEFAULT 'synthetic-hidden');
ALTER TABLE app.note ENABLE ROW LEVEL SECURITY;
CREATE POLICY own ON app.note TO %[1]s USING (owner = current_setting('gc.caller', true));
GRANT SELECT (id, owner, title, done, extra), INSERT (id, owner, title, extra), UPDATE (owner, title, done, extra), DELETE ON app.note TO %[1]s;
CREATE TABLE app.tag (code varchar(3) PRIMARY KEY, "odd "" name" int);
ALTER TABLE app.tag ENABLE ROW LEVEL SECURITY;
CREATE POLICY everyone ON app.tag TO %[1]s USING (true);
GRANT SELECT, INSERT, UPDATE, DELETE ON app.tag TO %[1]s;
CREATE TABLE app.private (id int PRIMARY KEY);
ALTER TABLE app.private ENABLE ROW LEVEL SECURITY;
CREATE TABLE app.unprotected (id int PRIMARY KEY);
GRANT SELECT ON app.unprotected TO %[1]s;
CREATE TABLE app.keyless (id int);
ALTER TABLE app.keyless ENABLE ROW LEVEL SECURITY;
GRANT SELECT ON app.keyless TO %[1]s;
CREATE TABLE app.pair (a int, b int, PRIMARY KEY (a, b));
ALTER TABLE app.pair ENABLE ROW LEVEL SECURITY;
GRANT SELECT ON app.pair TO %[1]s;
CREATE VIEW app.peek AS SELECT * FROM app.note;
GRANT SELECT ON app.peek TO %[1]s;
CREATE TABLE app.guarded (id int PRIMARY KEY);
ALTER TABLE app.guarded ENABLE ROW LEVEL SECURITY;
CREATE POLICY none ON app.guarded TO %[1]s USING (true) WITH CHECK (false);
GRANT SELECT, INSERT ON app.guarded TO %[1]s;`

// start provisions two projects and serves them on a private socket.
func start(t *testing.T, project string, change func(*Config)) *fixture {
	t.Helper()
	path := os.Getenv("GC_DATABASE_TEST_ENGINE")
	if path == "" {
		t.Skip("no disposable engine; run scripts/engine-test.sh")
	}
	c, err := engine.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := control.New(c)
	if err := m.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	i := newIdentity(t)
	// A socket path is short, so it cannot be in the long test directory.
	dir, err := os.MkdirTemp("", "gc-api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fixture{identity: i, t: t, log: &bytes.Buffer{}}
	config := Config{Environment: engine.SyntheticDevelopment, Socket: filepath.Join(dir, "api.sock"), Issuer: i.name(),
		KeyFile:  filepath.Join(dir, "identity.key"),
		CAFile:   private(t, filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.Certificate().Raw})),
		Projects: map[string]Project{}}
	i.public, _ = serviceKey(t, config.KeyFile)
	for name, clients := range map[string]map[string]accesstoken.CallerType{
		project:            {"notes-app": accesstoken.Person, "notes-worker": accesstoken.Service},
		project + "_other": {"other-app": accesstoken.Person},
	} {
		if op, err := m.Provision(t.Context(), operation(), name); err != nil || op.State != "succeeded" {
			t.Fatalf("provision: %+v %v", op, err)
		}
		migrations := t.TempDir()
		private(t, filepath.Join(migrations, "0001_api.sql"), []byte(fmt.Sprintf(schema, "gc_"+name+"_api")))
		set, err := control.LoadMigrations(migrations)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Migrate(t.Context(), operation(), name, set); err != nil {
			t.Fatal(err)
		}
		if report, err := m.Verify(t.Context(), name); err != nil || len(report) > 0 {
			t.Fatalf("a project with API grants must verify cleanly: %+v %v", report, err)
		}
		credential := filepath.Join(dir, name+".json")
		if _, err := m.IssueCredential(t.Context(), name, "api", time.Hour, credential); err != nil {
			t.Fatal(err)
		}
		config.Projects[name] = Project{CredentialFile: credential, Clients: clients}
		if name == project {
			f.migrate = func(sql string) {
				t.Helper()
				private(t, filepath.Join(migrations, "0002_more.sql"), []byte(sql))
				set, err := control.LoadMigrations(migrations)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := m.Migrate(t.Context(), operation(), name, set); err != nil {
					t.Fatal(err)
				}
			}
			f.api = &engineLogin{config: c, database: "gc_" + name}
			if err := decode(credential, &f.api.Credential); err != nil {
				t.Fatal(err)
			}
		}
	}
	if change != nil {
		change(&config)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, private(t, filepath.Join(dir, "api.json"), config), f.log) }()
	f.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("server: %v", err)
		}
	})
	t.Cleanup(f.stop)
	f.client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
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

// send accepts any version. Tests of versions name one with sendIf.
func (f *fixture) send(method, path, token, body string) (*http.Response, string) {
	f.t.Helper()
	if method == "PATCH" || method == "DELETE" {
		return f.sendIf([]string{"*"}, method, path, token, body)
	}
	return f.sendIf(nil, method, path, token, body)
}

func (f *fixture) sendIf(versions []string, method, path, token, body string) (*http.Response, string) {
	f.t.Helper()
	for {
		response, text := f.once(versions, method, path, token, body)
		if f.strict || response.Header.Get("Retry-After") == "" {
			return response, text
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (f *fixture) once(versions []string, method, path, token, body string) (*http.Response, string) {
	f.t.Helper()
	r, err := http.NewRequestWithContext(f.t.Context(), method, "http://api"+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if versions != nil {
		r.Header["If-Match"] = versions
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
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
	return response, string(raw)
}

func (f *fixture) want(status int, method, path, token, body string, contains ...string) string {
	f.t.Helper()
	response, text := f.send(method, path, token, body)
	if response.StatusCode != status {
		f.t.Errorf("%s %s: status %d, want %d: %s", method, path, response.StatusCode, status, text)
	}
	for _, part := range contains {
		if !strings.Contains(text, part) {
			f.t.Errorf("%s %s: %s lacks %s", method, path, text, part)
		}
	}
	return text
}

func failure(code string) string { return `{"error":{"code":"` + code + `"}}` }

func TestTokensAreRefused(t *testing.T) {
	f := start(t, "api_token", nil)
	path := "/v1/api_token/note"
	good := f.token(t, "person-1", nil)
	f.want(200, "GET", path, good, "", `{"rows":[]}`)

	now := time.Now().Unix()
	forged := claims{"iss": f.name(), "aud": Audience, "sub": "person-1", "client_id": "notes-app", "azp": "notes-app",
		"scope": ReadScope, "jti": "forged", "iat": now, "exp": now + 300}
	stranger, identityToken := sign(t, strangerKey, "at+jwt", forged), sign(t, signingKey, "JWT", forged)
	f.set(func() {
		live := maps.Clone(forged)
		live["active"] = true
		f.issued[stranger], f.issued[identityToken] = live, live
	})
	revoked := f.token(t, "person-1", nil)
	f.want(200, "GET", path, revoked, "")
	f.set(func() { delete(f.issued, revoked) })
	for name, token := range map[string]string{
		"missing": "", "garbage": "x.y.z", "altered": good[:len(good)-8] + "AAAAAAAA", "another key": stranger, "identity token": identityToken,
		"revoked":         revoked,
		"expired":         f.token(t, "person-1", claims{"iat": now - 400, "exp": now - 100}),
		"other audience":  f.token(t, "person-1", claims{"aud": "mesh-api"}),
		"two audiences":   f.token(t, "person-1", claims{"aud": []string{Audience, "mesh-api"}}),
		"other issuer":    f.token(t, "person-1", claims{"iss": f.URL + "/realms/other"}),
		"unlisted client": f.token(t, "person-1", claims{"client_id": "stranger-app", "azp": "stranger-app"}),
	} {
		response, text := f.send("GET", path, token, "")
		if response.StatusCode != 401 || text != failure("invalid_token") || response.Header.Get("WWW-Authenticate") != `Bearer error="invalid_token"` {
			t.Errorf("%s: %d %s", name, response.StatusCode, text)
		}
	}
	readOnly := f.token(t, "person-1", claims{"scope": ReadScope})
	writeOnly := f.token(t, "person-1", claims{"scope": WriteScope})
	f.want(200, "GET", path, readOnly, "")
	f.want(201, "POST", path, writeOnly, `{"title":"x"}`)
	f.want(403, "GET", path, writeOnly, "", failure("insufficient_scope"))
	f.want(403, "POST", path, readOnly, `{"title":"x"}`, failure("insufficient_scope"))
	f.want(403, "PATCH", path+"/1", readOnly, `{"title":"x"}`, failure("insufficient_scope"))
	f.want(403, "DELETE", path+"/1", readOnly, "", failure("insufficient_scope"))
	f.want(403, "GET", path, f.token(t, "person-1", claims{"scope": ReadScope + ".all database.rows"}), "", failure("insufficient_scope"))

	// A token in the URL is not a token, and two headers are ambiguous.
	f.want(401, "GET", path+"?access_token="+good, "", "")
	r, _ := http.NewRequestWithContext(t.Context(), "GET", "http://api"+path, nil)
	r.Header["Authorization"] = []string{"Bearer " + good, "Bearer " + good}
	response, err := f.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if response.Body.Close(); response.StatusCode != 401 {
		t.Errorf("two headers: %d", response.StatusCode)
	}

	// When Identity is down, nothing is served, not even to a known token.
	f.set(func() { f.broken = true })
	f.want(503, "GET", path, good, "", failure(accesstoken.Unavailable))
	f.want(503, "DELETE", path+"/1", good, "", failure(accesstoken.Unavailable))
	f.set(func() { f.broken = false })
	f.want(200, "GET", path, good, "")
}

func TestPeopleAndProjectsStayApart(t *testing.T) {
	f := start(t, "api_apart", nil)
	path := "/v1/api_apart/note"
	one, two := f.token(t, "person-1", nil), f.token(t, "person-2", nil)
	f.want(201, "POST", path, one, `{"id":1,"title":"first"}`, `"owner":"`+f.name()+`#person-1"`)
	f.want(201, "POST", path, two, `{"id":2,"title":"second"}`)

	if text := f.want(200, "GET", path, one, "", "first"); strings.Contains(text, "second") {
		t.Errorf("one person sees another: %s", text)
	}
	f.want(200, "GET", path+"/1", one, "", "first")
	same := failure("not_found")
	f.want(404, "GET", path+"/2", one, "", same)
	f.want(404, "PATCH", path+"/2", one, `{"title":"taken"}`, same)
	f.want(404, "DELETE", path+"/2", one, "", same)
	f.want(403, "POST", path, one, `{"title":"planted","owner":"`+f.name()+`#person-2"}`, failure("forbidden"))
	f.want(403, "PATCH", path+"/1", one, `{"owner":"`+f.name()+`#person-2"}`, failure("forbidden"))
	f.want(200, "GET", path+"/2", two, "", "second")

	// The same person on a client of the other project reaches only that one.
	other := f.token(t, "person-1", claims{"client_id": "other-app", "azp": "other-app"})
	f.want(200, "GET", "/v1/api_apart_other/note", other, "", `{"rows":[]}`)
	f.want(404, "GET", path, other, "", same)
	f.want(404, "GET", "/v1/api_apart_other/note", one, "", same)
	f.want(404, "GET", "/v1/api_absent/note", one, "", same)

	// A service has its own identity and gets no person's rows.
	worker := f.token(t, "worker-1", claims{"client_id": "notes-worker", "azp": "notes-worker", "auth_time": nil})
	f.want(200, "GET", path, worker, "", `{"rows":[]}`)

	// Many requests share few connections; no caller leaks into another.
	var group sync.WaitGroup
	for n := range 60 {
		group.Go(func() {
			token, mine, theirs := one, "first", "second"
			if n%2 == 1 {
				token, mine, theirs = two, "second", "first"
			}
			response, text := f.send("GET", path, token, "")
			if response.StatusCode != 200 || !strings.Contains(text, mine) || strings.Contains(text, theirs) {
				t.Errorf("mixed callers: %d %s", response.StatusCode, text)
			}
		})
	}
	group.Wait()
}

func TestOnlyDeclaredTablesAreServed(t *testing.T) {
	f := start(t, "api_tables", nil)
	token := f.token(t, "person-1", nil)
	for _, name := range []string{"private", "unprotected", "keyless", "pair", "peek", "absent", "NOTE", "note;", "app.note",
		"note%22", "note%2F1", "gc_meta.change", "change", "migration", "pg_authid", "pg_class", "", ".", "..", "note/1/2", "note/"} {
		f.want(404, "GET", "/v1/api_tables/"+name, token, "", failure("not_found"))
		f.want(404, "POST", "/v1/api_tables/"+name, token, `{"id":1}`, failure("not_found"))
	}
	for _, path := range []string{"/", "/v1", "/v1/", "/v1/api_tables", "/v2/api_tables/note", "/v1//note"} {
		f.want(404, "GET", path, token, "", failure("not_found"))
	}
	f.want(403, "POST", "/v1/api_tables/guarded", token, `{"id":1}`, failure("forbidden"))
	f.want(403, "DELETE", "/v1/api_tables/guarded/1", token, "", failure("forbidden"))
	for _, method := range []string{"PUT", "OPTIONS", "TRACE"} {
		if response, _ := f.send(method, "/v1/api_tables/note", token, ""); response.StatusCode != 405 || response.Header.Get("Allow") == "" {
			t.Errorf("%s: %d", method, response.StatusCode)
		}
	}
	f.want(405, "POST", "/v1/api_tables/note/1", token, `{"title":"x"}`)
	if response, _ := f.sendIf(nil, "DELETE", "/v1/api_tables/note", token, ""); response.StatusCode != 405 {
		t.Errorf("delete without a key: %d", response.StatusCode)
	}
	if response, _ := f.sendIf(nil, "PATCH", "/v1/api_tables/note", token, `{"title":"x"}`); response.StatusCode != 405 {
		t.Errorf("change without a key: %d", response.StatusCode)
	}
}

func TestReadAndWriteRows(t *testing.T) {
	f := start(t, "api_rows", nil)
	path, token := "/v1/api_rows/note", f.token(t, "person-1", nil)
	created := f.want(201, "POST", path, token, `{"title":"synthetic","extra":{"a":[1,null]}}`, `"done":false`, `"extra":{"a": [1, null]}`)
	if strings.Contains(created, "hidden") {
		t.Errorf("an answer shows a column without a grant: %s", created)
	}
	var row struct{ ID int }
	if err := json.Unmarshal([]byte(created), &row); err != nil {
		t.Fatal(err)
	}
	item := fmt.Sprint(path, "/", row.ID)
	f.want(200, "PATCH", item, token, `{"done":true,"extra":null}`, `"done":true`, `"title":"synthetic"`, `"extra":null`)
	f.want(200, "GET", item+"?select=id,done", token, "", fmt.Sprintf(`{"id":%d,"done":true}`, row.ID))
	if response, text := f.send("DELETE", item, token, ""); response.StatusCode != 204 || text != "" {
		t.Errorf("delete: %d %s", response.StatusCode, text)
	}
	f.want(404, "GET", item, token, "")
	f.want(404, "DELETE", item, token, "")

	for n := 101; n <= 105; n++ {
		f.want(201, "POST", path, token, fmt.Sprintf(`{"id":%d,"title":"n%d"}`, n, n%2))
	}
	list := func(query string, ids ...int) {
		t.Helper()
		var answer struct{ Rows []struct{ ID int } }
		if err := json.Unmarshal([]byte(f.want(200, "GET", path+"?"+query, token, "")), &answer); err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, r := range answer.Rows {
			got = append(got, r.ID)
		}
		if fmt.Sprint(got) != fmt.Sprint(ids) {
			t.Errorf("%s: got %v, want %v", query, got, ids)
		}
	}
	list("", 101, 102, 103, 104, 105)
	list("limit=2", 101, 102)
	list("limit=2&after=102", 103, 104)
	list("limit=2&after=104&order=desc", 103, 102)
	list("filter=title.eq.n1&filter=id.gt.101", 103, 105)
	list("filter=title.ne.n1&filter=id.lte.102", 102)
	list("filter=id.gte.104&filter=id.lt.105&filter=extra.is.null", 104)
	list("filter=extra.is.notnull")
	list("filter=title.eq.n1'+OR+'1'='1")
	list("filter=title.eq.a.b.c")

	// Every change is recorded with its caller, but not its values. The API can
	// neither read nor alter the record.
	var changes string
	super, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := super.Connect(t.Context(), "gc_api_rows")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.WithoutCancel(t.Context()))
	if err := conn.QueryRow(t.Context(), `SELECT string_agg(action || ' ' || relation || ' ' || row_key, ',' ORDER BY id)
		FROM gc_meta.change WHERE caller = $1 AND client = 'notes-app' AND id <= 3`, f.name()+"#person-1").Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("insert note %[1]d,update note %[1]d,delete note %[1]d", row.ID); changes != want {
		t.Errorf("changes: %q, want %q", changes, want)
	}
	own, err := f.api.config.ConnectAs(t.Context(), f.api.database, f.api.User, f.api.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close(context.WithoutCancel(t.Context()))
	for _, sql := range []string{"SELECT caller FROM gc_meta.change", "DELETE FROM gc_meta.change", "UPDATE gc_meta.change SET caller = ''",
		"INSERT INTO gc_meta.change (at, caller, client, action, relation, row_key) VALUES (now(), '', '', '', '', '')",
		"SELECT version FROM gc_meta.migration", "SELECT id FROM app.private", "SELECT hidden FROM app.note", "SET ROLE gc_api_rows_owner", "CREATE TABLE app.x (id int)"} {
		if _, err := own.Exec(t.Context(), sql); err == nil || translate(err).status != 403 {
			t.Errorf("%s: %v", sql, err)
		}
	}
	var n int
	if err := own.QueryRow(t.Context(), "SELECT count(id) FROM app.note").Scan(&n); err != nil || n != 0 {
		t.Errorf("without a caller the login sees %d rows: %v", n, err)
	}
}

func TestBadRequestsRevealNothing(t *testing.T) {
	f := start(t, "api_bad", nil)
	path, token := "/v1/api_bad/note", f.token(t, "person-1", nil)
	f.want(201, "POST", path, token, `{"id":1,"title":"synthetic"}`)
	for _, query := range []string{"limit=0", "limit=201", "limit=x", "limit=1&limit=2", "order=id", "order=asc;drop", "select=", "select=hidden", "select=id,id",
		"select=*", "select=id::text", "filter=hidden.eq.x", "filter=ctid.eq.(0,1)", "filter=title.like.x", "filter=title.eq", "filter=title.is.true",
		`filter=title%22.eq.x`, "unknown=1", "%zz=1", "a;b", "filter=extra.gt",
		strings.Repeat("filter=id.gt.0&", maxFilters+1)} {
		f.want(400, "GET", path+"?"+query, token, "", failure("invalid_query"))
	}
	f.want(400, "GET", path+"/1?limit=1", token, "", failure("invalid_query"))
	f.want(400, "DELETE", path+"/1?filter=id.eq.1", token, "", failure("invalid_query"))
	f.want(422, "GET", path+"?after=x", token, "", failure("invalid_value"))
	f.want(422, "GET", path+"?filter=id.eq.x", token, "", failure("invalid_value"))
	f.want(422, "GET", path+"/not-a-number", token, "", failure("invalid_value"))
	f.want(422, "GET", path+"/%00", token, "", failure("invalid_value"))
	for _, body := range []string{"[]", "null", "1", "{", `{"title":"a"}{}`, `{"titel":"a"}`, `{"Title":"a"}`, `{"title\"":"a"}`} {
		f.want(400, "POST", path, token, body, failure("invalid_body"))
	}
	f.want(400, "PATCH", path+"/1", token, `{}`, failure("invalid_body"))
	f.want(400, "PATCH", path+"/1", token, `{"id":2}`, failure("invalid_body"))
	f.want(403, "POST", path, token, `{"title":"a","hidden":"b"}`, failure("forbidden"))
	f.want(422, "POST", path, token, `{}`, failure("invalid_value"))
	f.want(422, "POST", path, token, `{"title":null}`, failure("invalid_value"))
	f.want(422, "POST", path, token, `{"id":"x","title":"a"}`, failure("invalid_value"))
	f.want(422, "POST", path, token, `{"title":"`+strings.Repeat("x", 100)+`"}`, failure("invalid_value"))
	f.want(409, "POST", path, token, `{"id":1,"title":"again"}`, failure("conflict"))
	f.want(413, "POST", path, token, `{"title":"`+strings.Repeat("x", maxBody)+`"}`, failure("body_too_large"))
	r, _ := http.NewRequestWithContext(t.Context(), "POST", "http://api"+path, strings.NewReader(`{"title":"a"}`))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "text/plain")
	response, err := f.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if response.Body.Close(); response.StatusCode != 415 {
		t.Errorf("content type: %d", response.StatusCode)
	}

	// A key that is too long must not be cut down to a shorter key that exists.
	tags := "/v1/api_bad/tag"
	f.want(201, "POST", tags, token, `{"code":"abc","odd \" name":7}`)
	f.want(404, "DELETE", tags+"/abcdef", token, "")
	f.want(200, "GET", tags+"/abc", token, "", `"odd \" name":7`)
	f.want(201, "POST", tags, token, `{"code":"a/b"}`)
	f.want(200, "GET", tags+"/a%2Fb", token, "")

	f.want(200, "GET", path+"/1", token, "", "synthetic")
	f.stop()
	log := f.log.String()
	if !strings.Contains(log, `"table":"note"`) || !strings.Contains(log, `"client":"notes-app"`) {
		t.Error("the log lacks the request")
	}
	for _, private := range []string{token, token[:40], "person-1", "synthetic", "titel", "abcdef", "hidden"} {
		if strings.Contains(log, private) {
			t.Errorf("the log holds %q", private)
		}
	}
}

func TestChangesNeedTheCurrentVersion(t *testing.T) {
	f := start(t, "api_version", nil)
	path, token := "/v1/api_version/note", f.token(t, "person-1", nil)
	tag := func(response *http.Response) string { return response.Header.Get("ETag") }
	created, _ := f.send("POST", path, token, `{"id":1,"title":"é \"quoted\" \u2028","extra":{"b":1.50,"a":[null]}}`)
	first := tag(created)
	read, _ := f.send("GET", path+"/1", token, "")
	if len(first) != 66 || tag(read) != first {
		t.Fatalf("a new row and the same row read back: %q %q", first, tag(read))
	}
	for _, partial := range []string{path, path + "/1?select=id,title", path + "/2"} {
		if response, _ := f.send("GET", partial, token, ""); tag(response) != "" {
			t.Errorf("%s: a version for something that is not one whole row", partial)
		}
	}

	// A change without a version, or with an unclear one, does nothing.
	for name, versions := range map[string][]string{"none": nil, "two": {first, first}} {
		want := map[string]int{"none": 428, "two": 400}[name]
		for _, method := range []string{"PATCH", "DELETE"} {
			if response, text := f.sendIf(versions, method, path+"/1", token, map[string]string{"PATCH": `{"title":"x"}`}[method]); response.StatusCode != want {
				t.Errorf("%s %s: %d %s", method, name, response.StatusCode, text)
			}
		}
	}
	for _, bad := range []string{"", "x", strings.Trim(first, `"`), "W/" + first, first + ", " + first, `"` + strings.ToUpper(first[1:]), first[:60] + `"`, `"*"`} {
		if response, text := f.sendIf([]string{bad}, "PATCH", path+"/1", token, `{"title":"x"}`); response.StatusCode != 400 || text != failure("invalid_version") {
			t.Errorf("version %q: %d %s", bad, response.StatusCode, text)
		}
	}
	if response, _ := f.sendIf([]string{first}, "POST", path, token, `{"title":"x"}`); response.StatusCode != 400 {
		t.Errorf("a version on a new row: %d", response.StatusCode)
	}

	// The right version works once and gives the next one.
	changed, text := f.sendIf([]string{first}, "PATCH", path+"/1", token, `{"title":"second"}`)
	second := tag(changed)
	if changed.StatusCode != 200 || second == first || second == "" {
		t.Fatalf("change with the current version: %d %s", changed.StatusCode, text)
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		response, text := f.sendIf([]string{first}, method, path+"/1", token, map[string]string{"PATCH": `{"title":"lost"}`}[method])
		if response.StatusCode != 412 || text != failure("version_changed") || tag(response) != "" {
			t.Errorf("%s with an old version: %d %s", method, response.StatusCode, text)
		}
	}
	f.want(200, "GET", path+"/1", token, "", "second")

	// Another person's row stays unknown, whatever version is sent.
	other := f.token(t, "person-2", nil)
	for _, version := range []string{first, second} {
		if response, text := f.sendIf([]string{version}, "PATCH", path+"/1", other, `{"title":"x"}`); response.StatusCode != 404 || text != failure("not_found") {
			t.Errorf("another person: %d %s", response.StatusCode, text)
		}
	}

	// Many changes based on one version arrive together. Exactly one wins, and
	// only that one is recorded.
	for round := range 5 {
		read, _ := f.send("GET", path+"/1", token, "")
		var group sync.WaitGroup
		var mu sync.Mutex
		results := map[int]int{}
		for n := range 8 {
			group.Go(func() {
				response, _ := f.sendIf([]string{tag(read)}, "PATCH", path+"/1", token, fmt.Sprintf(`{"title":"round %d writer %d"}`, round, n))
				mu.Lock()
				defer mu.Unlock()
				results[response.StatusCode]++
			})
		}
		group.Wait()
		if results[200] != 1 || results[412] != 7 {
			t.Errorf("round %d: %v", round, results)
		}
	}

	// The same, with the second writer certainly waiting for the first.
	conn, err := f.api.config.ConnectAs(t.Context(), f.api.database, f.api.User, f.api.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.WithoutCancel(t.Context()))
	read, _ = f.send("GET", path+"/1", token, "")
	for _, sql := range []string{"BEGIN", "SELECT set_config('gc.caller', '" + f.name() + "#person-1', true)", "UPDATE app.note SET title = 'first writer' WHERE id = 1"} {
		if _, err := conn.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	late := make(chan int, 1)
	go func() {
		response, _ := f.sendIf([]string{tag(read)}, "PATCH", path+"/1", token, `{"title":"late writer"}`)
		late <- response.StatusCode
	}()
	select {
	case status := <-late:
		t.Fatalf("the second writer did not wait: %d", status)
	case <-time.After(time.Second):
	}
	if _, err := conn.Exec(t.Context(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if status := <-late; status != 412 {
		t.Errorf("the second writer got %d", status)
	}
	f.want(200, "GET", path+"/1", token, "", "first writer")

	last, _ := f.send("GET", path+"/1", token, "")
	if response, _ := f.sendIf([]string{tag(last)}, "DELETE", path+"/1", token, ""); response.StatusCode != 204 {
		t.Errorf("delete with the current version: %d", response.StatusCode)
	}
	if response, _ := f.sendIf([]string{tag(last)}, "DELETE", path+"/1", token, ""); response.StatusCode != 404 {
		t.Errorf("delete again: %d", response.StatusCode)
	}

	// A row that a policy protects from changes looks missing, not changed.
	f.migrate(`CREATE TABLE app.fixed (id int PRIMARY KEY, title text);
		ALTER TABLE app.fixed ENABLE ROW LEVEL SECURITY;
		CREATE POLICY see ON app.fixed FOR SELECT TO gc_api_version_api USING (true);
		CREATE POLICY never ON app.fixed FOR UPDATE TO gc_api_version_api USING (false);
		GRANT SELECT, UPDATE ON app.fixed TO gc_api_version_api;
		INSERT INTO app.fixed VALUES (1, 'synthetic');`)
	fixed, _ := f.send("GET", "/v1/api_version/fixed/1", token, "")
	if response, text := f.sendIf([]string{tag(fixed)}, "PATCH", "/v1/api_version/fixed/1", token, `{"title":"x"}`); response.StatusCode != 404 {
		t.Errorf("protected row: %d %s", response.StatusCode, text)
	}
}

func TestRequestsAreLimited(t *testing.T) {
	f := start(t, "api_limit", func(c *Config) {
		p := c.Projects["api_limit"]
		p.RequestsPerSecond = 2
		c.Projects["api_limit"] = p
	})
	f.strict = true
	path := "/v1/api_limit/note"
	one, two := f.token(t, "person-1", nil), f.token(t, "person-2", nil)
	results := map[int]int{}
	for n := range 12 {
		token := []string{one, two}[n%2]
		response, text := f.send("GET", path, token, "")
		results[response.StatusCode]++
		if response.StatusCode == 429 && (text != failure("too_many_requests") || response.Header.Get("Retry-After") != "1") {
			t.Errorf("limit: %s", text)
		}
	}
	// Six at once, and a few more if the machine is slow. People share it.
	if results[200] < 6 || results[429] < 1 || results[200]+results[429] != 12 {
		t.Errorf("one application: %v", results)
	}
	// Another application has its own allowance.
	worker := f.token(t, "worker-1", claims{"client_id": "notes-worker", "azp": "notes-worker", "auth_time": nil})
	f.want(200, "GET", path, worker, "")
	other := f.token(t, "person-1", claims{"client_id": "other-app", "azp": "other-app"})
	f.want(200, "GET", "/v1/api_limit_other/note", other, "")
	time.Sleep(1100 * time.Millisecond)
	f.want(200, "GET", path, one, "")

	// One person cannot use up Identity for everyone, whatever the application.
	limited := 0
	for range 200 {
		if response, _ := f.send("GET", "/v1/api_limit_other/note", other, ""); response.StatusCode == 503 {
			limited++
			if response.Header.Get("Retry-After") != "1" {
				t.Error("a busy answer does not say when to retry")
			}
			break
		}
	}
	if limited == 0 {
		t.Error("one person sent 200 requests without a limit")
	}
	f.want(200, "GET", "/v1/api_limit_other/note", f.token(t, "person-3", claims{"client_id": "other-app", "azp": "other-app"}), "")
	// Without a limit there is nothing to wait for.
	f.set(func() { f.broken = true })
	if response, _ := f.send("GET", "/v1/api_limit_other/note", f.token(t, "person-4", claims{"client_id": "other-app", "azp": "other-app"}), ""); response.StatusCode != 503 || response.Header.Get("Retry-After") != "" {
		t.Errorf("outage: %d", response.StatusCode)
	}
}

// The example in the guide must work as written, without a restart.
func TestDocumentedExample(t *testing.T) {
	f := start(t, "api_guide", nil)
	guide, err := os.ReadFile("../../docs/DATA-API.md")
	if err != nil {
		t.Fatal(err)
	}
	_, sql, _ := strings.Cut(string(guide), "```sql\n")
	sql, _, found := strings.Cut(sql, "```")
	if !found {
		t.Fatal("the guide has no example")
	}
	one, two := f.token(t, "person-1", nil), f.token(t, "person-2", nil)
	path := "/v1/api_guide/shared"
	f.want(404, "GET", path, one, "")
	f.migrate(strings.NewReplacer("gc_family_notes_api", "gc_api_guide_api", "app.note", "app.shared").Replace(sql))
	created := f.want(201, "POST", path, one, `{"title":"synthetic"}`, `#person-1"`)
	var row struct{ ID string }
	if err := json.Unmarshal([]byte(created), &row); err != nil {
		t.Fatal(err)
	}
	f.want(200, "PATCH", path+"/"+row.ID, one, `{"title":"changed"}`, "changed")
	f.want(200, "GET", path, two, "", `{"rows":[]}`)
	f.want(403, "POST", path, one, `{"title":"x","owner":"other"}`)
	f.want(404, "DELETE", path+"/"+row.ID, two, "")
	f.want(204, "DELETE", path+"/"+row.ID, one, "")
}

func TestServeRefusesUnsafeSettings(t *testing.T) {
	var saved Config
	f := start(t, "api_unsafe", func(c *Config) { saved = *c })
	f.stop()
	dir := filepath.Dir(saved.Socket)
	attempt := func(name string, change func(*Config)) {
		t.Helper()
		c := saved
		c.Projects = maps.Clone(saved.Projects)
		change(&c)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := Serve(ctx, private(t, filepath.Join(dir, "changed.json"), c), io.Discard); err == nil {
			t.Errorf("accepted: %s", name)
		}
	}
	project := func(change func(*Project)) func(*Config) {
		return func(c *Config) {
			p := c.Projects["api_unsafe"]
			p.Clients = maps.Clone(p.Clients)
			change(&p)
			c.Projects["api_unsafe"] = p
		}
	}
	attempt("production", func(c *Config) { c.Environment = "production" })
	attempt("relative socket", func(c *Config) { c.Socket = "api.sock" })
	attempt("no project", func(c *Config) { c.Projects = nil })
	attempt("bad project name", func(c *Config) { c.Projects["control"] = c.Projects["api_unsafe"] })
	attempt("no client", project(func(p *Project) { p.Clients = nil }))
	attempt("intermediary", project(func(p *Project) { p.Clients["proxy"] = accesstoken.Intermediary }))
	attempt("one client, two types", project(func(p *Project) { p.Clients["other-app"] = accesstoken.Service }))
	attempt("login of another project", project(func(p *Project) { p.CredentialFile = saved.Projects["api_unsafe_other"].CredentialFile }))
	attempt("plain HTTP issuer", func(c *Config) { c.Issuer = strings.Replace(c.Issuer, "https", "http", 1) })
	attempt("another key", func(c *Config) {
		c.KeyFile = filepath.Join(dir, "missing.key")
	})
	attempt("open key file", func(c *Config) {
		c.KeyFile = filepath.Join(dir, "open.key")
		serviceKey(t, c.KeyFile)
		if err := os.Chmod(c.KeyFile, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	attempt("negative limit", project(func(p *Project) { p.RequestsPerSecond = -1 }))
	attempt("unknown authority", func(c *Config) { c.CAFile = "" })
	attempt("socket in use", func(c *Config) { c.Socket = private(t, filepath.Join(dir, "used"), []byte("x")) })
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	attempt("open socket directory", func(c *Config) { c.Socket = filepath.Join(open, "api.sock") })

	// The wider app login of the same project is not accepted either.
	c, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	wider := filepath.Join(dir, "app.json")
	if _, err := control.New(c).IssueCredential(t.Context(), "api_unsafe", "app", time.Hour, wider); err != nil {
		t.Fatal(err)
	}
	attempt("app login", project(func(p *Project) { p.CredentialFile = wider }))

	super, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := super.Connect(t.Context(), "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.WithoutCancel(t.Context()))
	for grant, undo := range map[string]string{
		"ALTER ROLE gc_api_unsafe_api BYPASSRLS":         "ALTER ROLE gc_api_unsafe_api NOBYPASSRLS",
		"GRANT gc_api_unsafe_owner TO gc_api_unsafe_api": "REVOKE gc_api_unsafe_owner FROM gc_api_unsafe_api",
		"ALTER ROLE gc_api_unsafe_api CREATEROLE":        "ALTER ROLE gc_api_unsafe_api NOCREATEROLE",
	} {
		if _, err := conn.Exec(t.Context(), grant); err != nil {
			t.Fatal(err)
		}
		attempt(grant, func(*Config) {})
		if _, err := conn.Exec(t.Context(), undo); err != nil {
			t.Fatal(err)
		}
	}
}
