//go:build load && identity

package api

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/identitytest"
)

// TestLoadWithIdentity measures what asking the real Identity engine about every
// request costs. It stays below Identity's limit for each person.
func TestLoadWithIdentity(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "identity.key")
	_, public := identitytest.ServiceKey(t, keyFile)
	e, authority := identitytest.NewEngine(t, map[string][]byte{Audience: public})
	var socket string
	f := start(t, "api_load", func(c *Config) {
		c.Issuer, c.CAFile, c.KeyFile = e.Base+"/realms/personal", authority, keyFile
		socket = c.Socket
	})
	c := &loadClient{http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}}}
	for _, name := range []string{"alex", "blair"} {
		c.tokens = append(c.tokens, e.SignIn("notes-app", name, "openid "+ReadScope+" "+WriteScope).Access)
	}
	for person := range c.tokens {
		f.want(201, "POST", "/v1/api_load/note", c.tokens[person], fmt.Sprintf(`{"id":%d,"title":"synthetic"}`, person+1))
	}
	fmt.Printf("\n| Request | At once | Per second | Half within ms | 95%% within ms | 99%% within ms | Held back |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	n := 0
	measure(t, "Read one row, real Identity engine", 1, 10*time.Second, func(*rand.Rand) (int, int) {
		n++
		response, _ := c.do(t, n%2, "GET", fmt.Sprint("note/", n%2+1), "", "")
		return response.StatusCode, 200
	})
}
