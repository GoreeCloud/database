package engine

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string, mode os.FileMode) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	secret := write(t, filepath.Join(dir, "pw"), "synthetic\n", 0o600)
	body := func(env, host string) string {
		return `{"environment":"` + env + `","host":"` + host + `","port":5432,"user":"gc_provisioner","password_file":"` + secret + `"}`
	}
	good := write(t, filepath.Join(dir, "good"), body(SyntheticDevelopment, "/run/socket"), 0o600)
	c, err := LoadConfig(good)
	if err != nil || c.password != "synthetic" {
		t.Fatalf("valid configuration refused: %v", err)
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		if _, err := LoadConfig(write(t, filepath.Join(dir, "loop"), body(SyntheticDevelopment, host), 0o600)); err != nil {
			t.Errorf("loopback %s refused: %v", host, err)
		}
	}
	for name, text := range map[string]string{
		"production":    body("production", "/run/socket"),
		"no-env":        body("", "/run/socket"),
		"remote":        body(SyntheticDevelopment, "192.0.2.10"),
		"hostname":      body(SyntheticDevelopment, "localhost"),
		"relative":      body(SyntheticDevelopment, "run/socket"),
		"unknown-field": strings.Replace(body(SyntheticDevelopment, "/run/socket"), `"port"`, `"dsn":"x","port"`, 1),
		"trailing":      body(SyntheticDevelopment, "/run/socket") + "{}",
		"empty":         "",
		"oversized":     body(SyntheticDevelopment, "/run/socket") + strings.Repeat(" ", maxConfigBytes),
	} {
		if _, err := LoadConfig(write(t, filepath.Join(dir, "bad"), text, 0o600)); err == nil {
			t.Errorf("accepted %s configuration", name)
		}
	}
	if _, err := LoadConfig(write(t, filepath.Join(dir, "shared"), body(SyntheticDevelopment, "/run/socket"), 0o640)); err == nil {
		t.Error("accepted a group-readable configuration")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(link); err == nil {
		t.Error("followed a symbolic link")
	}
	if _, err := LoadConfig(dir); err == nil {
		t.Error("accepted a directory")
	}
	write(t, secret, "\n", 0o600)
	if _, err := LoadConfig(good); err == nil {
		t.Error("accepted an empty password")
	}
}

func TestPreflightProblems(t *testing.T) {
	good := Report{ServerVersion: MinimumVersion, CreateRole: true, CreateDatabase: true, PasswordEncryption: "scram-sha-256"}
	if p := good.problems(); len(p) != 0 {
		t.Fatalf("qualified engine refused: %v", p)
	}
	for name, change := range map[string]func(*Report){
		"vulnerable minor": func(r *Report) { r.ServerVersion = 180006 },
		"older major":      func(r *Report) { r.ServerVersion = 170012 },
		"unqualified next": func(r *Report) { r.ServerVersion = 190001 },
		"superuser":        func(r *Report) { r.Superuser = true },
		"bypass rls":       func(r *Report) { r.BypassRLS = true },
		"replication":      func(r *Report) { r.Replication = true },
		"no createrole":    func(r *Report) { r.CreateRole = false },
		"no createdb":      func(r *Report) { r.CreateDatabase = false },
		"md5":              func(r *Report) { r.PasswordEncryption = "md5" },
		"values in log":    func(r *Report) { r.LogsValues = true },
		"open database":    func(r *Report) { r.OpenDatabases = []string{"postgres"} },
	} {
		r := good
		change(&r)
		if len(r.problems()) != 1 {
			t.Errorf("%s: want exactly one problem, got %v", name, r.problems())
		}
	}
}

// The exchange is the published example in RFC 7677 section 3.
func TestVerifierMatchesRFC7677(t *testing.T) {
	salt, _ := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	_, server, err := scramKeys("pencil", salt, 4096)
	if err != nil {
		t.Fatal(err)
	}
	const nonce = "rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0"
	message := "n=user,r=rOprNGfwEbeRWgbNEkqO,r=" + nonce + ",s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096,c=biws,r=" + nonce
	if got := base64.StdEncoding.EncodeToString(mac(server, message)); got != "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Fatalf("server signature mismatch: %s", got)
	}
}

func TestVerifierInput(t *testing.T) {
	for _, bad := range []string{"", "has space", "tab\t", "é"} {
		if _, err := Verifier(bad); err == nil {
			t.Errorf("accepted password %q", bad)
		}
	}
	a, _ := Verifier("same")
	b, _ := Verifier("same")
	if a == b || !strings.HasPrefix(a, "SCRAM-SHA-256$4096:") || strings.Contains(a, "same") {
		t.Error("verifier must be salted and must not contain the password")
	}
	if p := NewPassword(); len(p) != 43 || p == NewPassword() {
		t.Error("generated password has an unexpected form")
	}
}
