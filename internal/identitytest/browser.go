package identitytest

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// NewSpace is NewEngine with the account rules that the founder approved for
// GoreeCloud Identity: passkeys, recovery codes and no password grant. The rules
// come from Identity's own generator. Nobody has an account yet; see Enroll.
func NewSpace(t *testing.T, keys map[string][]byte) (*Engine, string) {
	t.Helper()
	made, err := exec.CommandContext(t.Context(), "python3", "-B", filepath.Join(source(t), "integrations/accounts/space_security.py"),
		"--space", "personal", "--host", "localhost", "--title", "Synthetic Identity").Output()
	if err != nil {
		t.Fatal("Identity's generator failed: ", err)
	}
	var realm Claims
	if err := json.Unmarshal(made, &realm); err != nil {
		t.Fatal(err)
	}
	realm["enabled"] = true
	return newEngine(t, keys, realm)
}

// source is a checkout of GoreeCloud/identity at the commit that
// scripts/identity-test.sh names.
func source(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("GC_DATABASE_TEST_IDENTITY_SOURCE")
	if dir == "" {
		t.Fatal("run scripts/identity-test.sh")
	}
	return dir
}

// Browser drives Identity's own test browser: Chromium with a simulated passkey
// device that checks a fingerprint, face or PIN.
type Browser struct {
	e       *Engine
	in      io.WriteCloser
	out     *bufio.Reader
	pending trip
}

type trip struct{ application, verifier, state string }

func (e *Engine) Browser(authority string) *Browser {
	e.t.Helper()
	command := exec.CommandContext(e.t.Context(), "node", filepath.Join(source(e.t), "tools/sign-in-browser.mjs"))
	in, err := command.StdinPipe()
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := command.StdoutPipe()
	if err != nil {
		e.t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		e.t.Fatal(err)
	}
	b := &Browser{e: e, in: in, out: bufio.NewReader(out)}
	// Closing its input ends the browser and removes its files.
	command.Cancel = in.Close
	command.WaitDelay = 20 * time.Second
	e.t.Cleanup(func() { _ = in.Close(); _ = command.Wait() })
	if b.exchange(Claims{"caFile": authority, "callback": Callback})["ready"] != true {
		e.t.Fatal("the test browser did not start")
	}
	return b
}

func (b *Browser) exchange(request Claims) (answer Claims) {
	b.e.t.Helper()
	line, err := json.Marshal(request)
	if err != nil {
		b.e.t.Fatal(err)
	}
	if _, err := b.in.Write(append(line, '\n')); err != nil {
		b.e.t.Fatal("the test browser stopped")
	}
	text, err := b.out.ReadString('\n')
	if err != nil {
		b.e.t.Fatal("the test browser stopped")
	}
	b.e.Parse(text, &answer)
	return answer
}

func (b *Browser) ask(action, person string, more Claims) Claims {
	b.e.t.Helper()
	request := Claims{"do": action, "name": person}
	maps.Copy(request, more)
	answer := b.exchange(request)
	if problem := answer["error"]; problem != nil {
		b.e.t.Fatalf("test browser: %s %v: %v", action, more["selector"], problem)
	}
	return answer
}

// on waits for a part of a page and returns the page's text.
func (b *Browser) on(person, selector string) string {
	b.e.t.Helper()
	seen := b.ask("wait", person, Claims{"selector": selector})
	if seen["landed"] != nil || seen["timeout"] != nil {
		b.e.t.Fatalf("%s did not appear: %v", selector, seen["text"])
	}
	return seen["text"].(string)
}

func (b *Browser) press(person, selector string, fields Claims) {
	b.e.t.Helper()
	if fields == nil {
		fields = Claims{} // Identity's program does not accept null.
	}
	b.ask("press", person, Claims{"selector": selector, "fields": fields})
}

const (
	signInForm    = "#kc-form-login"
	passkeyButton = "#authenticateWebAuthnButton"
)

var oneCode = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4}-[A-Z0-9]{4}\b`)

// Enroll creates an account as an administrator would. The person then does the
// first sign-in, on a device of their own: a new password, a passkey and
// recovery codes.
func (b *Browser) Enroll(person, application, scope string) Session {
	b.e.t.Helper()
	temporary, chosen := rand.Text(), rand.Text()
	b.e.Manage("POST", "/personal/users", Claims{"username": person, "enabled": true, "email": person + "@example.invalid", "emailVerified": true,
		"firstName": "Synthetic", "lastName": "Person", "credentials": []Claims{{"type": "password", "value": temporary, "temporary": true}}}, 201)
	b.ask("open", person, Claims{"device": true})
	b.Go(person, application, scope, nil)
	b.on(person, signInForm)
	b.press(person, "#kc-login", Claims{"#username": person, "#password": temporary})
	b.on(person, "#kc-passwd-update-form")
	b.press(person, "#kc-passwd-update-form [type=submit]", Claims{"[name=password-new]": chosen, "[name=password-confirm]": chosen})
	b.on(person, "#registerWebAuthn")
	b.press(person, "#registerWebAuthn", nil)
	if codes := oneCode.FindAllString(b.on(person, "#kc-recovery-codes-list"), -1); len(codes) != 12 {
		b.e.t.Fatalf("%d recovery codes", len(codes))
	}
	b.press(person, "#kcRecoveryCodesConfirmationCheck", nil)
	b.press(person, "#saveRecoveryAuthnCodesBtn", nil)
	return b.Finish(person)
}

// Go opens an application's sign-in address in the person's browser.
func (b *Browser) Go(person, application, scope string, more url.Values) {
	b.e.t.Helper()
	b.pending = trip{application, rand.Text() + rand.Text(), rand.Text()}
	digest := sha256.Sum256([]byte(b.pending.verifier))
	query := url.Values{"client_id": {application}, "response_type": {"code"}, "scope": {scope}, "redirect_uri": {Callback},
		"state": {b.pending.state}, "nonce": {rand.Text()}, "code_challenge": {Encode(digest[:])}, "code_challenge_method": {"S256"}}
	maps.Copy(query, more)
	b.ask("go", person, Claims{"url": b.e.Base + b.e.Endpoint("auth") + "?" + query.Encode()})
}

// Asked reports whether Identity shows the sign-in form instead of returning to
// the application at once.
func (b *Browser) Asked(person string) bool {
	b.e.t.Helper()
	seen := b.ask("wait", person, Claims{"selector": signInForm})
	if seen["timeout"] != nil {
		b.e.t.Fatalf("no sign-in form: %v", seen["text"])
	}
	return seen["landed"] == nil
}

// Passkey answers the sign-in form with the person's passkey.
func (b *Browser) Passkey(person string) Session {
	b.e.t.Helper()
	b.on(person, passkeyButton)
	b.press(person, passkeyButton, nil)
	return b.Finish(person)
}

// Finish waits for the return to the application and exchanges its code.
func (b *Browser) Finish(person string) (s Session) {
	b.e.t.Helper()
	seen := b.ask("wait", person, nil)
	landed, _ := seen["landed"].(string)
	back, err := url.Parse(landed)
	if err != nil || !strings.HasPrefix(landed, Callback+"?") || back.Query().Get("state") != b.pending.state || back.Query().Get("code") == "" {
		b.e.t.Fatalf("the person did not return to the application: %v", seen["text"])
	}
	b.e.Parse(b.e.Form(b.e.Endpoint("token"), url.Values{"grant_type": {"authorization_code"}, "client_id": {b.pending.application},
		"redirect_uri": {Callback}, "code": {back.Query().Get("code")}, "code_verifier": {b.pending.verifier}}, 200), &s)
	return s
}

// Press is for a page that the other methods do not cover.
func (b *Browser) Press(person, selector string) {
	b.e.t.Helper()
	b.on(person, selector)
	b.press(person, selector, nil)
}
