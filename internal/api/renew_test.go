package api

import (
	"os"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
)

// A running server keeps working when its login is renewed. Every connection is
// ended first, so that the server must sign in to the engine again.
func TestALoginIsRenewedWhileTheServerRuns(t *testing.T) {
	var file string
	f := start(t, "api_renew", func(c *Config) { file = c.Projects["api_renew"].CredentialFile })
	token := f.Token(t, "alex", nil)
	f.want(200, "GET", "/v1/api_renew/note", token, "")

	administrator, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := administrator.Connect(t.Context(), "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	disconnect := func() {
		t.Helper()
		if _, err := conn.Exec(t.Context(), "SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE usename = 'gc_api_renew_api'"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1100 * time.Millisecond) // The pool checks a connection that was idle for a second.
	}
	service, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := control.New(service).RenewCredential(t.Context(), "api_renew", "api", time.Hour, file); err != nil {
			t.Fatal(err)
		}
		disconnect()
		f.want(200, "GET", "/v1/api_renew/note", token, "")
	}
	// The server uses only the file's login, so a broken file stops new connections.
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	disconnect()
	f.want(503, "GET", "/v1/api_renew/note", token, "")
}
