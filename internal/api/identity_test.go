//go:build identity

package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// This test uses the engine behind GoreeCloud Identity, started by
// scripts/identity-test.sh, with client records from Identity's own generator.
// The realm, people, passwords and secrets exist only for one run.

const callback = "http://127.0.0.1:18772/callback"

type realEngine struct {
	t         *testing.T
	base      string
	roots     *x509.CertPool
	admin     string
	passwords map[string]string
	secrets   map[string]string
}

func (e *realEngine) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Timeout: 30 * time.Second, Jar: jar,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.roots}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (e *realEngine) call(c *http.Client, method, path, bearer, kind, body string, want int) (string, http.Header) {
	e.t.Helper()
	r, err := http.NewRequestWithContext(e.t.Context(), method, e.base+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if body != "" {
		r.Header.Set("Content-Type", kind)
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := c.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	if response.StatusCode != want {
		e.t.Fatalf("Identity engine: %s %s: status %d, want %d", method, path, response.StatusCode, want)
	}
	return string(raw), response.Header
}

func (e *realEngine) form(path string, values url.Values, want int) string {
	e.t.Helper()
	text, _ := e.call(e.client(), "POST", path, "", "application/x-www-form-urlencoded", values.Encode(), want)
	return text
}

func (e *realEngine) manage(method, path string, payload any, want int) string {
	e.t.Helper()
	body := ""
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			e.t.Fatal(err)
		}
		body = string(raw)
	}
	var session struct {
		Token string `json:"access_token"`
	}
	e.parse(e.form("/realms/master/protocol/openid-connect/token", url.Values{"grant_type": {"password"},
		"client_id": {"admin-cli"}, "username": {"synthetic-admin"}, "password": {e.admin}}, 200), &session)
	text, _ := e.call(e.client(), method, "/admin/realms"+path, session.Token, "application/json", body, want)
	return text
}

func (e *realEngine) parse(text string, into any) {
	e.t.Helper()
	if err := json.Unmarshal([]byte(text), into); err != nil {
		e.t.Fatal(err)
	}
}

func (e *realEngine) endpoint(name string) string {
	return "/realms/personal/protocol/openid-connect/" + name
}

type session struct {
	Access  string `json:"access_token"`
	ID      string `json:"id_token"`
	Refresh string `json:"refresh_token"`
}

var loginForm = regexp.MustCompile(`<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"`)

// signIn follows the browser's steps: authorization code with PKCE.
func (e *realEngine) signIn(name, scope string) (s session) {
	e.t.Helper()
	verifier, state := rand.Text()+rand.Text(), rand.Text()
	digest := sha256.Sum256([]byte(verifier))
	browser := e.client()
	page, _ := e.call(browser, "GET", e.endpoint("auth")+"?"+url.Values{"client_id": {"notes-app"}, "response_type": {"code"},
		"scope": {scope}, "redirect_uri": {callback}, "state": {state}, "nonce": {rand.Text()},
		"code_challenge": {encode(digest[:])}, "code_challenge_method": {"S256"}}.Encode(), "", "", "", 200)
	found := loginForm.FindStringSubmatch(page)
	if found == nil {
		e.t.Fatal("no sign-in form")
	}
	action, ok := strings.CutPrefix(html.UnescapeString(found[1]), e.base)
	if !ok {
		e.t.Fatal("the sign-in form leads elsewhere")
	}
	_, header := e.call(browser, "POST", action, "", "application/x-www-form-urlencoded",
		url.Values{"username": {name}, "password": {e.passwords[name]}}.Encode(), 302)
	location, err := url.Parse(header.Get("Location"))
	if err != nil || !strings.HasPrefix(location.String(), callback+"?") || location.Query().Get("state") != state {
		e.t.Fatal("unexpected redirect after sign-in")
	}
	e.parse(e.form(e.endpoint("token"), url.Values{"grant_type": {"authorization_code"}, "client_id": {"notes-app"},
		"redirect_uri": {callback}, "code": {location.Query().Get("code")}, "code_verifier": {verifier}}, 200), &s)
	return s
}

// register makes the changes that Identity's generator makes for --public-keys.
func register(client claims, public []byte) {
	client["clientAuthenticatorType"] = "client-jwt"
	attributes, _ := client["attributes"].(map[string]any)
	if attributes == nil {
		attributes = map[string]any{}
	}
	maps.Copy(attributes, map[string]any{"use.jwks.string": "true", "use.jwks.url": "false", "jwks.string": string(public),
		"token.endpoint.auth.signing.alg": "ES256", "token.endpoint.auth.signing.max.exp": "60"})
	client["attributes"] = attributes
}

func newRealEngine(t *testing.T, public []byte) (*realEngine, string) {
	t.Helper()
	dir := os.Getenv("GC_DATABASE_TEST_IDENTITY")
	if dir == "" {
		t.Fatal("run scripts/identity-test.sh")
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	e := &realEngine{t: t, base: read("base"), admin: read("admin"), roots: x509.NewCertPool(),
		passwords: map[string]string{"alex": rand.Text(), "blair": rand.Text()},
		secrets:   map[string]string{"mesh-api": rand.Text(), "notes-worker": rand.Text()}}
	if !e.roots.AppendCertsFromPEM([]byte(read("tls.crt"))) {
		t.Fatal("no certificate")
	}
	raw, err := os.ReadFile("testdata/identity-records.json")
	if err != nil {
		t.Fatal(err)
	}
	var records struct{ Scopes, Clients []claims }
	e.parse(string(raw), &records)
	var people []claims
	for name, password := range e.passwords {
		people = append(people, claims{"username": name, "enabled": true, "email": name + "@example.invalid", "emailVerified": true,
			"firstName": "Synthetic", "lastName": "Person", "credentials": []claims{{"type": "password", "value": password}}})
	}
	e.manage("POST", "", claims{"realm": "personal", "enabled": true, "users": people}, 201)
	for _, scope := range records.Scopes {
		e.manage("POST", "/personal/client-scopes", scope, 201)
	}
	for _, client := range records.Clients {
		client["enabled"] = true
		if secret := e.secrets[client["clientId"].(string)]; secret != "" {
			client["secret"] = secret
		}
		if client["clientId"] == Audience {
			register(client, public)
		}
		e.manage("POST", "/personal/clients", client, 201)
	}
	return e, filepath.Join(dir, "tls.crt")
}

func (e *realEngine) one(path string) claims {
	e.t.Helper()
	var found []claims
	e.parse(e.manage("GET", path, nil, 200), &found)
	if len(found) != 1 {
		e.t.Fatalf("%s: %d results", path, len(found))
	}
	return found[0]
}

func TestWithTheIdentityEngine(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "identity.key")
	_, public := serviceKey(t, keyFile)
	e, authority := newRealEngine(t, public)
	issuer := e.base + "/realms/personal"
	f := start(t, "api_real", func(c *Config) {
		c.Issuer, c.CAFile, c.KeyFile = issuer, authority, keyFile
	})
	path, both := "/v1/api_real/note", "openid "+ReadScope+" "+WriteScope

	// Two people sign in to one application and see only their own rows.
	alexSession := e.signIn("alex", both)
	alex, blair := alexSession.Access, e.signIn("blair", both).Access
	alexID := e.one("/personal/users?exact=true&username=alex")["id"].(string)
	f.want(201, "POST", path, alex, `{"id":1,"title":"from alex"}`, `"owner":"`+issuer+"#"+alexID+`"`)
	f.want(201, "POST", path, blair, `{"id":2,"title":"from blair"}`)
	if text := f.want(200, "GET", path, alex, "", "from alex"); strings.Contains(text, "blair") {
		t.Errorf("one person sees another: %s", text)
	}
	f.want(404, "GET", path+"/2", alex, "")
	f.want(404, "PATCH", path+"/2", alex, `{"title":"taken"}`)
	f.want(404, "DELETE", path+"/2", alex, "")
	f.want(404, "GET", "/v1/api_real_other/note", alex, "")

	// Read and write are separate, and only an access token for this service works.
	reader, writer := e.signIn("alex", "openid "+ReadScope).Access, e.signIn("alex", "openid "+WriteScope).Access
	f.want(200, "GET", path+"/1", reader, "")
	f.want(403, "PATCH", path+"/1", reader, `{"title":"x"}`, failure("insufficient_scope"))
	f.want(403, "GET", path, writer, "", failure("insufficient_scope"))
	f.want(200, "PATCH", path+"/1", writer, `{"title":"changed"}`)
	for name, token := range map[string]string{
		"ID token":      alexSession.ID,
		"refresh token": alexSession.Refresh,
		"sign-in only":  e.signIn("alex", "openid").Access,
		"other service": e.signIn("alex", "openid mesh.status.read").Access,
		"two services":  e.signIn("alex", both+" mesh.status.read").Access,
	} {
		if response, text := f.send("GET", path, token, ""); token == "" || response.StatusCode != 401 {
			t.Errorf("%s: %d %s", name, response.StatusCode, text)
		}
	}

	// A service gets its own identity and none of a person's rows.
	var worker session
	e.parse(e.form(e.endpoint("token"), url.Values{"grant_type": {"client_credentials"}, "client_id": {"notes-worker"},
		"client_secret": {e.secrets["notes-worker"]}, "scope": {ReadScope}}, 200), &worker)
	f.want(200, "GET", path, worker.Access, "", `{"rows":[]}`)

	// Ending access at Identity stops the next request here.
	second := e.signIn("alex", both).Access
	e.form(e.endpoint("revoke"), url.Values{"client_id": {"notes-app"}, "token": {alex}, "token_type_hint": {"access_token"}}, 200)
	f.want(401, "GET", path, alex, "")
	f.want(200, "GET", path, second, "", "changed")
	person := e.one("/personal/users?exact=true&username=blair")
	e.manage("POST", "/personal/users/"+person["id"].(string)+"/logout", nil, 204)
	f.want(401, "GET", path, blair, "")
	blair = e.signIn("blair", both).Access
	f.want(200, "GET", path, blair, "", "from blair")
	person["enabled"] = false
	e.manage("PUT", "/personal/users/"+person["id"].(string), person, 204)
	f.want(401, "GET", path, blair, "")

	// If this service can no longer ask Identity, it refuses everyone.
	client := e.one("/personal/clients?clientId=database-api")
	_, replaced := serviceKey(t, filepath.Join(t.TempDir(), "other.key"))
	register(client, replaced)
	e.manage("PUT", "/personal/clients/"+client["id"].(string), client, 204)
	f.want(503, "GET", path, second, "")
	f.want(503, "DELETE", path+"/1", second, "")
}
