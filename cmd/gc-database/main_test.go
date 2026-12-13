package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRun(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := run([]string{"plan", "notes"}, &out, &stderr); code != 0 {
		t.Fatal(code, stderr.String())
	}
	var data map[string]any
	if err := json.Unmarshal(out.Bytes(), &data); err != nil || data["mode"] != "offline-preview" {
		t.Fatal(out.String(), err)
	}
}
func TestRejectedCommands(t *testing.T) {
	for _, args := range [][]string{nil, {"apply", "notes"}, {"plan", "bad;name"}, {"plan", "notes", "extra"}} {
		var out, stderr bytes.Buffer
		if code := run(args, &out, &stderr); code != 2 || out.Len() != 0 {
			t.Fatalf("unexpected response for %v", args)
		}
	}
}
