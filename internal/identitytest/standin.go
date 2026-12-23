// Package identitytest is for tests only. It has a strict stand-in for GoreeCloud
// Identity, and drives a disposable copy of the engine that Identity is built on.
package identitytest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
)

type Claims map[string]any

var SigningKey, StrangerKey = newKey(), newKey()

func newKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

type Identity struct {
	*httptest.Server
	audience string
	person   Claims
	mu       sync.Mutex
	Issued   map[string]Claims
	Broken   bool
	counter  int
	Public   *ecdsa.PublicKey // The key registered for this service.
	used     map[string]bool
}

// signedIn accepts one assertion once, if the registered key signed it.
func (i *Identity) signedIn(kind, assertion string) bool {
	parts := strings.Split(assertion, ".")
	if kind != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" || len(parts) != 3 || i.Public == nil {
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
	if c.Issuer != i.audience || c.Subject != i.audience || c.Audience != i.Name() || c.Expiry < time.Now().Unix() || c.ID == "" || i.used[c.ID] {
		return false
	}
	i.used[c.ID] = true
	return ecdsa.Verify(i.Public, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]))
}

// ServiceKey makes the key file of this service and returns its public half.
func ServiceKey(t *testing.T, path string) (*ecdsa.PublicKey, []byte) {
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

func (i *Identity) Name() string { return i.URL + "/realms/personal" }

func New(t *testing.T, audience string, person Claims) *Identity {
	t.Helper()
	i := &Identity{audience: audience, person: person, Issued: map[string]Claims{}, used: map[string]bool{}}
	i.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		defer i.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var out any
		switch r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] {
		case "openid-configuration":
			out = Claims{"issuer": i.Name(), "jwks_uri": i.Name() + "/certs", "introspection_endpoint": i.Name() + "/introspect"}
		case "certs":
			out = Claims{"keys": []Claims{{"kty": "RSA", "kid": "current", "alg": "RS256", "use": "sig",
				"n": Encode(SigningKey.N.Bytes()), "e": Encode(big.NewInt(int64(SigningKey.E)).Bytes())}}}
		case "introspect":
			if i.Broken || !i.signedIn(r.PostFormValue("client_assertion_type"), r.PostFormValue("client_assertion")) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			out = Claims{"active": false}
			if live, ok := i.Issued[r.PostFormValue("token")]; ok {
				out = live
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(i.Close)
	return i
}

func Encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func Sign(t *testing.T, key *rsa.PrivateKey, kind string, c Claims) string {
	t.Helper()
	header, _ := json.Marshal(Claims{"alg": "RS256", "kid": "current", "typ": kind})
	body, _ := json.Marshal(c)
	text := Encode(header) + "." + Encode(body)
	digest := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + Encode(signature)
}

// token issues a live token. A change with a nil value removes the claim.
func (i *Identity) Token(t *testing.T, subject string, changes Claims) string {
	t.Helper()
	i.mu.Lock()
	defer i.mu.Unlock()
	i.counter++
	now := time.Now().Unix()
	c := Claims{"iss": i.Name(), "aud": i.audience, "sub": subject, "jti": fmt.Sprint("token-", i.counter),
		"iat": now, "exp": now + 300, "auth_time": now - 60}
	maps.Copy(c, i.person)
	for name, value := range changes {
		if c[name] = value; value == nil {
			delete(c, name)
		}
	}
	token := Sign(t, SigningKey, "at+jwt", c)
	live := maps.Clone(c)
	live["active"] = true
	i.Issued[token] = live
	return token
}

func (i *Identity) Set(change func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	change()
}
