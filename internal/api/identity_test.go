//go:build identity

package api

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoreeCloud/database/internal/identitytest"
)

// This test uses the engine behind GoreeCloud Identity, started by
// scripts/identity-test.sh, with client records from Identity's own generator.
// The realm, people, passwords and secrets exist only for one run.

func TestWithTheIdentityEngine(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "identity.key")
	_, public := identitytest.ServiceKey(t, keyFile)
	e, authority := identitytest.NewEngine(t, map[string][]byte{Audience: public})
	issuer := e.Base + "/realms/personal"
	f := start(t, "api_real", func(c *Config) {
		c.Issuer, c.CAFile, c.KeyFile = issuer, authority, keyFile
	})
	path, both := "/v1/api_real/note", "openid "+ReadScope+" "+WriteScope

	// Two people sign in to one application and see only their own rows.
	alexSession := e.SignIn("notes-app", "alex", both)
	alex, blair := alexSession.Access, e.SignIn("notes-app", "blair", both).Access
	alexID := e.One("/personal/users?exact=true&username=alex")["id"].(string)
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
	reader, writer := e.SignIn("notes-app", "alex", "openid "+ReadScope).Access, e.SignIn("notes-app", "alex", "openid "+WriteScope).Access
	f.want(200, "GET", path+"/1", reader, "")
	f.want(403, "PATCH", path+"/1", reader, `{"title":"x"}`, failure("insufficient_scope"))
	f.want(403, "GET", path, writer, "", failure("insufficient_scope"))
	f.want(200, "PATCH", path+"/1", writer, `{"title":"changed"}`)
	for name, token := range map[string]string{
		"ID token":      alexSession.ID,
		"refresh token": alexSession.Refresh,
		"sign-in only":  e.SignIn("notes-app", "alex", "openid").Access,
		"other service": e.SignIn("notes-app", "alex", "openid mesh.status.read").Access,
		"two services":  e.SignIn("notes-app", "alex", both+" mesh.status.read").Access,
	} {
		if response, text := f.send("GET", path, token, ""); token == "" || response.StatusCode != 401 {
			t.Errorf("%s: %d %s", name, response.StatusCode, text)
		}
	}

	// A service gets its own identity and none of a person's rows.
	var worker identitytest.Session
	e.Parse(e.Form(e.Endpoint("token"), url.Values{"grant_type": {"client_credentials"}, "client_id": {"notes-worker"},
		"client_secret": {e.Secrets["notes-worker"]}, "scope": {ReadScope}}, 200), &worker)
	f.want(200, "GET", path, worker.Access, "", `{"rows":[]}`)

	// Ending access at Identity stops the next request here.
	second := e.SignIn("notes-app", "alex", both).Access
	e.Form(e.Endpoint("revoke"), url.Values{"client_id": {"notes-app"}, "token": {alex}, "token_type_hint": {"access_token"}}, 200)
	f.want(401, "GET", path, alex, "")
	f.want(200, "GET", path, second, "", "changed")
	person := e.One("/personal/users?exact=true&username=blair")
	e.Manage("POST", "/personal/users/"+person["id"].(string)+"/logout", nil, 204)
	f.want(401, "GET", path, blair, "")
	blair = e.SignIn("notes-app", "blair", both).Access
	f.want(200, "GET", path, blair, "", "from blair")
	person["enabled"] = false
	e.Manage("PUT", "/personal/users/"+person["id"].(string), person, 204)
	f.want(401, "GET", path, blair, "")

	// If this service can no longer ask Identity, it refuses everyone.
	client := e.One("/personal/clients?clientId=database-api")
	_, replaced := identitytest.ServiceKey(t, filepath.Join(t.TempDir(), "other.key"))
	identitytest.Register(client, replaced)
	e.Manage("PUT", "/personal/clients/"+client["id"].(string), client, 204)
	f.want(503, "GET", path, second, "")
	f.want(503, "DELETE", path+"/1", second, "")
}

// The same with the account rules that the founder approved for GoreeCloud
// Identity, a real browser and a simulated passkey device.
func TestWithIdentitysAccountRules(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "identity.key")
	_, public := identitytest.ServiceKey(t, keyFile)
	e, authority := identitytest.NewSpace(t, map[string][]byte{Audience: public})
	f := start(t, "api_passkey", func(c *Config) {
		c.Issuer, c.CAFile, c.KeyFile = e.Base+"/realms/personal", authority, keyFile
	})
	browser := e.Browser(authority)
	path, both := "/v1/api_passkey/note", "openid "+ReadScope+" "+WriteScope
	alex, blair := browser.Enroll("alex", "notes-app", both), browser.Enroll("blair", "notes-app", both)
	f.want(201, "POST", path, alex.Access, `{"id":1,"title":"from alex"}`)
	f.want(201, "POST", path, blair.Access, `{"id":2,"title":"from blair"}`)
	if text := f.want(200, "GET", path, alex.Access, "", "from alex"); strings.Contains(text, "blair") {
		t.Errorf("one person sees another: %s", text)
	}

	// The app renews quietly. Each refresh token works once under these rules.
	renew := url.Values{"grant_type": {"refresh_token"}, "client_id": {"notes-app"}, "refresh_token": {alex.Refresh}}
	var renewed identitytest.Session
	e.Parse(e.Form(e.Endpoint("token"), renew, 200), &renewed)
	f.want(200, "GET", path, renewed.Access, "", "from alex")
	// Using a stolen, old refresh token ends the session for everyone who holds it.
	e.Form(e.Endpoint("token"), renew, 400)
	f.want(401, "GET", path, renewed.Access, "")

	// The person signs in again with only the passkey and finds the same rows.
	browser.Go("alex", "notes-app", both, url.Values{"prompt": {"login"}})
	f.want(200, "GET", path, browser.Passkey("alex").Access, "", "from alex")
	f.want(200, "GET", path, blair.Access, "", "from blair")
}
