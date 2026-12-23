//go:build identity

package admin

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/identitytest"
)

// This test signs synthetic people in to a disposable copy of the engine behind
// GoreeCloud Identity. scripts/identity-test.sh starts it.
func TestWithTheIdentityEngine(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "identity.key")
	_, public := identitytest.ServiceKey(t, keyFile)
	e, authority := identitytest.NewEngine(t, map[string][]byte{Audience: public})
	alex := e.One("/personal/users?exact=true&username=alex")["id"].(string)
	f := start(t, func(c *Config) {
		c.Issuer, c.CAFile, c.KeyFile = e.Base+"/realms/personal", authority, keyFile
		c.Administrators = []string{alex}
	})
	// Five minutes is too long to wait for here. The rule is the same.
	usual := freshness
	freshness = 4 * time.Second
	t.Cleanup(func() { freshness = usual })

	both := "openid " + ReadScope + " " + WriteScope
	session := e.SignIn("database-admin", "alex", both)
	f.want(200, "", "GET", "/v1/projects", session.Access, "")
	f.want(403, "forbidden", "GET", "/v1/projects", e.SignIn("database-admin", "blair", both).Access, "")
	f.want(403, "insufficient_scope", "POST", "/v1/plans", e.SignIn("database-admin", "alex", "openid "+ReadScope).Access, `{"action":"create_project","project":"admin_real"}`)
	for name, token := range map[string]string{
		"ID token":       session.ID,
		"refresh token":  session.Refresh,
		"data API token": e.SignIn("database-admin", "alex", "openid database.rows.read").Access,
		"for both APIs":  e.SignIn("database-admin", "alex", both+" database.rows.read").Access,
		"other app":      e.SignIn("notes-app", "alex", "openid database.rows.read").Access,
	} {
		if response, text := f.send("GET", "/v1/projects", token, ""); token == "" || response.StatusCode != 401 {
			t.Errorf("%s: %d %s", name, response.StatusCode, text)
		}
	}

	p := f.plan(session.Access, control.ActionCreateProject, "admin_real", "")
	time.Sleep(5 * time.Second)
	var renewed identitytest.Session
	e.Parse(e.Form(e.Endpoint("token"), url.Values{"grant_type": {"refresh_token"}, "client_id": {"database-admin"}, "refresh_token": {session.Refresh}}, 200), &renewed)
	f.want(200, "", "GET", "/v1/projects", renewed.Access, "")
	f.want(401, "insufficient_user_authentication", "POST", "/v1/plans/"+p.ID+"/confirm", renewed.Access, "")
	again := e.SignIn("database-admin", "alex", both).Access
	if result := f.confirm(again, p); result != "done" {
		t.Errorf("after a new sign-in: %q", result)
	}
	p = f.plan(again, control.ActionRemoveProject, "admin_real", "")
	if result := f.confirm(e.SignIn("database-admin", "alex", both).Access, p); result != "done" {
		t.Errorf("remove: %q", result)
	}

	// Turning the person off at Identity stops the next request.
	person := e.One("/personal/users?exact=true&username=alex")
	person["enabled"] = false
	e.Manage("PUT", "/personal/users/"+alex, person, 204)
	f.want(401, "invalid_token", "GET", "/v1/projects", again, "")
}

// The same with the account rules that the founder approved for GoreeCloud
// Identity, a real browser and a simulated passkey device.
func TestWithIdentitysAccountRules(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "identity.key")
	_, public := identitytest.ServiceKey(t, keyFile)
	e, authority := identitytest.NewSpace(t, map[string][]byte{Audience: public})
	browser := e.Browser(authority)
	both := "openid " + ReadScope + " " + WriteScope
	first := browser.Enroll("alex", "database-admin", both)
	alex := e.One("/personal/users?exact=true&username=alex")["id"].(string)
	f := start(t, func(c *Config) {
		c.Issuer, c.CAFile, c.KeyFile = e.Base+"/realms/personal", authority, keyFile
		c.Administrators = []string{alex}
	})
	usual := freshness
	freshness = 6 * time.Second
	t.Cleanup(func() { freshness = usual })

	p := f.plan(first.Access, control.ActionCreateProject, "admin_passkey", "")
	time.Sleep(freshness + time.Second)
	refused := func(how, token string) {
		t.Helper()
		f.want(200, "", "GET", "/v1/projects", token, "")
		if response, text := f.send("POST", "/v1/plans/"+p.ID+"/confirm", token, ""); response.StatusCode != 401 || !strings.Contains(text, "insufficient_user_authentication") {
			t.Errorf("%s: %d %s", how, response.StatusCode, text)
		}
	}
	refused("the first sign-in, now old", first.Access)
	// Someone holds the unlocked phone. The session is still open there.
	browser.Go("alex", "database-admin", both, nil)
	if browser.Asked("alex") {
		t.Fatal("the session was not open")
	}
	refused("an open session", browser.Finish("alex").Access)
	// Starting to add a passkey and giving up is not a sign-in either.
	browser.Go("alex", "database-admin", both, url.Values{"kc_action": {"webauthn-register-passwordless"}})
	browser.Press("alex", "#cancelWebAuthnAIA")
	refused("an action that was given up", browser.Finish("alex").Access)

	// The application asks for a new sign-in, and the person uses the passkey.
	browser.Go("alex", "database-admin", both, url.Values{"prompt": {"login"}})
	if !browser.Asked("alex") {
		t.Fatal("Identity did not ask the person to sign in again")
	}
	fresh := browser.Passkey("alex")
	if result := f.confirm(fresh.Access, p); result != "done" {
		t.Errorf("after the passkey: %q", result)
	}
	p = f.plan(fresh.Access, control.ActionRemoveProject, "admin_passkey", "")
	time.Sleep(2 * time.Second) // Identity counts whole seconds.
	browser.Go("alex", "database-admin", both, url.Values{"max_age": {"0"}})
	if !browser.Asked("alex") {
		t.Fatal("max_age did not ask the person to sign in again")
	}
	last := browser.Passkey("alex").Access
	if result := f.confirm(last, p); result != "done" {
		t.Errorf("remove: %q", result)
	}

	// Another person with an account and a passkey is still nobody here.
	f.want(403, "forbidden", "GET", "/v1/projects", browser.Enroll("blair", "database-admin", both).Access, "")
	// A lost device: Identity signs the person out everywhere.
	e.Manage("POST", "/personal/users/"+alex+"/logout", nil, 204)
	f.want(401, "invalid_token", "GET", "/v1/projects", last, "")
}
