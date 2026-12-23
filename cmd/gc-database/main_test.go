package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testID = "00000000-0000-4000-8000-0000000000c1"

func call(t *testing.T, args ...string) (int, map[string]any, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := run(t.Context(), args, &out, &stderr)
	var data map[string]any
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &data); err != nil {
			t.Fatalf("%v: output is not JSON: %s", args, out.String())
		}
	}
	return code, data, stderr.String()
}

func TestPlanIsOffline(t *testing.T) {
	code, data, stderr := call(t, "plan", "notes")
	if code != exitOK || data["mode"] != "offline-preview" {
		t.Fatal(code, data, stderr)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		nil, {"apply", "notes"}, {"plan"}, {"plan", "bad;name"}, {"plan", "control"}, {"plan", "notes", "extra"},
		{"provision", "notes"},
		{"provision", "--engine", "x", "notes"},
		{"provision", "--engine", "x", "--operation", testID},
		{"provision", "--engine", "x", "--operation", testID, "bad;name"},
		{"provision", "--engine", "x", "--operation", testID, "a", "b"},
		{"provision", "--engine", "x", "--dsn", "postgres://x", "notes"},
		{"init", "--engine", "x", "extra"},
		{"serve"}, {"serve", "--config"}, {"serve", "--listen", "0.0.0.0:80"}, {"serve-admin"}, {"serve-admin", "--listen", "0.0.0.0:80"},
		{"migrate", "--engine", "x", "--operation", testID, "notes"},
		{"issue", "--engine", "x", "--role", "app", "notes"},
		{"rollback", "--engine", "x", "--operation", testID, "notes"},
		{"rollback", "--engine", "x", "--operation", testID, "--confirm", "other", "notes"},
	} {
		if code, data, _ := call(t, args...); code != exitUsage || data != nil {
			t.Errorf("%v: code %d, output %v", args, code, data)
		}
	}
}

func TestMissingEngineFailsClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "none.json")
	if code, data, _ := call(t, "preflight", "--engine", missing); code != exitRefused || data != nil {
		t.Errorf("code %d, output %v", code, data)
	}
}

func TestLifecycleOnEngine(t *testing.T) {
	engine := os.Getenv("GC_DATABASE_TEST_ENGINE")
	if engine == "" {
		t.Skip("no disposable engine; run scripts/engine-test.sh")
	}
	file, dir := filepath.Join(t.TempDir(), "app.json"), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_check.sql"), []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		want int
		args []string
	}{
		{exitOK, []string{"preflight", "--engine", engine}},
		{exitOK, []string{"init", "--engine", engine}},
		{exitOK, []string{"provision", "--engine", engine, "--operation", testID, "cli_demo"}},
		{exitOK, []string{"status", "--engine", engine, "--operation", testID}},
		{exitOK, []string{"verify", "--engine", engine, "cli_demo"}},
		{exitOK, []string{"migrate", "--engine", engine, "--operation", testID[:35] + "3", "--dir", dir, "cli_demo"}},
		{exitRefused, []string{"migrate", "--engine", engine, "--operation", testID, "--dir", dir, "cli_demo"}},
		{exitFailure, []string{"migrate", "--engine", engine, "--operation", testID[:35] + "4", "--dir", t.TempDir(), "cli_demo"}},
		{exitOK, []string{"issue", "--engine", engine, "--role", "app", "--output", file, "cli_demo"}},
		{exitFailure, []string{"issue", "--engine", engine, "--role", "owner", "--output", file + "2", "cli_demo"}},
		{exitOK, []string{"revoke", "--engine", engine, "--role", "app", "cli_demo"}},
		{exitRefused, []string{"verify", "--engine", engine, "absent"}},
		{exitRefused, []string{"rollback", "--engine", engine, "--operation", testID, "--confirm", "cli_demo", "cli_demo"}},
		{exitOK, []string{"rollback", "--engine", engine, "--operation", testID[:35] + "2", "--confirm", "cli_demo", "cli_demo"}},
	} {
		code, data, stderr := call(t, s.args...)
		if code != s.want {
			t.Fatalf("%v: want %d, got %d: %s", s.args, s.want, code, stderr)
		}
		if raw, _ := json.Marshal(data); strings.Contains(strings.ToLower(string(raw)), `"password"`) {
			t.Errorf("%v printed a password field", s.args)
		}
	}
	var out, stderr bytes.Buffer
	if code := run(t.Context(), []string{"history", "--engine", engine, "cli_demo"}, &out, &stderr); code != exitRefused {
		t.Errorf("history of a removed project: code %d", code)
	}
	code, _, _ := call(t, "preflight", "--engine", os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if code != exitRefused {
		t.Errorf("superuser engine definition: code %d", code)
	}
}
