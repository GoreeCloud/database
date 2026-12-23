package identitytest

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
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

//go:embed identity-records.json
var identityRecords []byte

// Callback is where the synthetic applications receive their sign-in.
const Callback = "http://127.0.0.1:18772/callback"

type Engine struct {
	t         *testing.T
	Base      string
	roots     *x509.CertPool
	admin     string
	Passwords map[string]string
	Secrets   map[string]string
}

func (e *Engine) Client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Timeout: 30 * time.Second, Jar: jar,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.roots}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (e *Engine) Call(c *http.Client, method, path, bearer, kind, body string, want int) (string, http.Header) {
	e.t.Helper()
	r, err := http.NewRequestWithContext(e.t.Context(), method, e.Base+path, strings.NewReader(body))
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

func (e *Engine) Form(path string, values url.Values, want int) string {
	e.t.Helper()
	text, _ := e.Call(e.Client(), "POST", path, "", "application/x-www-form-urlencoded", values.Encode(), want)
	return text
}

func (e *Engine) Manage(method, path string, payload any, want int) string {
	e.t.Helper()
	body := ""
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			e.t.Fatal(err)
		}
		body = string(raw)
	}
	var Session struct {
		Token string `json:"access_token"`
	}
	e.Parse(e.Form("/realms/master/protocol/openid-connect/token", url.Values{"grant_type": {"password"},
		"client_id": {"admin-cli"}, "username": {"synthetic-admin"}, "password": {e.admin}}, 200), &Session)
	text, _ := e.Call(e.Client(), method, "/admin/realms"+path, Session.Token, "application/json", body, want)
	return text
}

func (e *Engine) Parse(text string, into any) {
	e.t.Helper()
	if err := json.Unmarshal([]byte(text), into); err != nil {
		e.t.Fatal(err)
	}
}

func (e *Engine) Endpoint(name string) string {
	return "/realms/personal/protocol/openid-connect/" + name
}

type Session struct {
	Access  string `json:"access_token"`
	ID      string `json:"id_token"`
	Refresh string `json:"refresh_token"`
}

var loginForm = regexp.MustCompile(`<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"`)

// signIn follows the browser's steps: authorization code with PKCE.
func (e *Engine) SignIn(application, name, scope string) (s Session) {
	e.t.Helper()
	verifier, state := rand.Text()+rand.Text(), rand.Text()
	digest := sha256.Sum256([]byte(verifier))
	browser := e.Client()
	page, _ := e.Call(browser, "GET", e.Endpoint("auth")+"?"+url.Values{"client_id": {application}, "response_type": {"code"},
		"scope": {scope}, "redirect_uri": {Callback}, "state": {state}, "nonce": {rand.Text()},
		"code_challenge": {Encode(digest[:])}, "code_challenge_method": {"S256"}}.Encode(), "", "", "", 200)
	found := loginForm.FindStringSubmatch(page)
	if found == nil {
		e.t.Fatal("no sign-in form")
	}
	action, ok := strings.CutPrefix(html.UnescapeString(found[1]), e.Base)
	if !ok {
		e.t.Fatal("the sign-in form leads elsewhere")
	}
	_, header := e.Call(browser, "POST", action, "", "application/x-www-form-urlencoded",
		url.Values{"username": {name}, "password": {e.Passwords[name]}}.Encode(), 302)
	location, err := url.Parse(header.Get("Location"))
	if err != nil || !strings.HasPrefix(location.String(), Callback+"?") || location.Query().Get("state") != state {
		e.t.Fatal("unexpected redirect after sign-in")
	}
	e.Parse(e.Form(e.Endpoint("token"), url.Values{"grant_type": {"authorization_code"}, "client_id": {application},
		"redirect_uri": {Callback}, "code": {location.Query().Get("code")}, "code_verifier": {verifier}}, 200), &s)
	return s
}

// Register makes the changes that Identity's generator makes for --public-keys.
func Register(client Claims, public []byte) {
	client["clientAuthenticatorType"] = "client-jwt"
	attributes, _ := client["attributes"].(map[string]any)
	if attributes == nil {
		attributes = map[string]any{}
	}
	maps.Copy(attributes, map[string]any{"use.jwks.string": "true", "use.jwks.url": "false", "jwks.string": string(public),
		"token.endpoint.auth.signing.alg": "ES256", "token.endpoint.auth.signing.max.exp": "60"})
	client["attributes"] = attributes
}

// NewEngine makes a realm with two people and every registered client. keys holds
// the public keys of the services that sign in with one. It also returns the
// certificate file.
func NewEngine(t *testing.T, keys map[string][]byte) (*Engine, string) {
	t.Helper()
	passwords := map[string]string{"alex": rand.Text(), "blair": rand.Text()}
	var people []Claims
	for name, password := range passwords {
		people = append(people, Claims{"username": name, "enabled": true, "email": name + "@example.invalid", "emailVerified": true,
			"firstName": "Synthetic", "lastName": "Person", "credentials": []Claims{{"type": "password", "value": password}}})
	}
	e, authority := newEngine(t, keys, Claims{"realm": "personal", "enabled": true, "users": people})
	e.Passwords = passwords
	return e, authority
}

func newEngine(t *testing.T, keys map[string][]byte, realm Claims) (*Engine, string) {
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
	e := &Engine{t: t, Base: read("base"), admin: read("admin"), roots: x509.NewCertPool(),
		Secrets: map[string]string{"mesh-api": rand.Text(), "notes-worker": rand.Text()}}
	if !e.roots.AppendCertsFromPEM([]byte(read("tls.crt"))) {
		t.Fatal("no certificate")
	}
	var records struct{ Scopes, Clients []Claims }
	e.Parse(string(identityRecords), &records)
	// An earlier package may have left its realm.
	if strings.Contains(e.Manage("GET", "", nil, 200), `"realm":"personal"`) {
		e.Manage("DELETE", "/personal", nil, 204)
	}
	e.Manage("POST", "", realm, 201)
	for _, scope := range records.Scopes {
		e.Manage("POST", "/personal/client-scopes", scope, 201)
	}
	for _, client := range records.Clients {
		client["enabled"] = true
		if secret := e.Secrets[client["clientId"].(string)]; secret != "" {
			client["secret"] = secret
		}
		if public := keys[client["clientId"].(string)]; public != nil {
			Register(client, public)
		}
		e.Manage("POST", "/personal/clients", client, 201)
	}
	return e, filepath.Join(dir, "tls.crt")
}

func (e *Engine) One(path string) Claims {
	e.t.Helper()
	var found []Claims
	e.Parse(e.Manage("GET", path, nil, 200), &found)
	if len(found) != 1 {
		e.t.Fatalf("%s: %d results", path, len(found))
	}
	return found[0]
}
