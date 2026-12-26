package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
	"github.com/jackc/pgx/v5"
	"golang.org/x/time/rate"
)

func (f *fixture) list(path, token string, entries ...any) []outcome {
	f.t.Helper()
	status, _, raw := f.ask("POST", path, token, "", entries)
	var got struct{ Results []outcome }
	if status != 200 || json.Unmarshal(raw, &got) != nil || len(got.Results) != len(entries) {
		f.t.Fatalf("list: %d %s", status, raw)
	}
	return got.Results
}

type m = map[string]any

func statuses(all []outcome) string {
	var text []string
	for _, o := range all {
		text = append(text, strings.TrimSpace(fmt.Sprint(o.Status, " ", o.Code)))
	}
	return strings.Join(text, ", ")
}

func TestManyChanges(t *testing.T) {
	const project = "bulk_rules"
	f := start(t, project, nil)
	rows := "/v1/" + project + "/note"
	alex, robin := f.Token(t, "alex", nil), f.Token(t, "robin", nil)
	same := func(what string, got []outcome, want string) {
		t.Helper()
		if statuses(got) != want {
			t.Fatalf("%s: %s, want %s", what, statuses(got), want)
		}
	}
	got := f.list(rows, alex, m{"add": m{"id": 1, "title": "one"}}, m{"add": m{"id": 2, "title": "two"}}, m{"add": m{"id": 3, "title": "three"}})
	same("adding", got, "201, 201, 201")
	_, version, _ := f.ask("GET", rows+"/1", alex, "", nil)
	if got[0].Version != version || version == "" {
		t.Fatalf("the version differs from the row's own: %q %q", got[0].Version, version)
	}

	// Each kind of refusal, between changes that are saved.
	first := got[0].Version
	got = f.list(rows, alex,
		m{"change": "1", "if_match": first, "set": m{"title": "one, changed"}},
		m{"change": "1", "if_match": first, "set": m{"title": "too late"}},
		m{"add": m{"id": 2, "title": "again"}},
		m{"add": m{"title": strings.Repeat("x", 100)}},
		m{"add": m{"titel": "misspelled"}},
		m{"add": m{"hidden": "x", "title": "y"}},
		m{"change": "99", "if_match": "*", "set": m{"title": "nobody"}},
		m{"change": "x", "if_match": "*", "set": m{"title": "not a number"}},
		m{"change": "1", "if_match": "*", "set": m{}},
		m{"add": m{"id": 4, "title": "four"}},
		m{"change": "4", "expect": m{"title": "four", "done": false, "extra": nil}, "set": m{"title": "four, changed"}},
		m{"change": "4", "expect": m{"title": "four"}, "set": m{"title": "too late"}},
		m{"change": "4", "expect": m{"extra": "no JSON"}, "set": m{"title": "not a value of this column"}},
		m{"change": "4", "expect": m{"extra": "{}"}, "set": m{"title": "an empty column is not equal"}},
		m{"change": "4", "expect": m{"title": nil}, "set": m{"title": "a full column is not empty"}},
		m{"change": "4", "expect": m{"hidden": "synthetic-hidden"}, "set": m{"title": "a guess"}},
		m{"change": "4", "expect": m{"title": m{"a": 1}}, "set": m{"title": "not a value"}},
		m{"remove": "3", "expect": m{"title": "four"}},
		m{"remove": "3", "expect": m{"title": "three"}},
		m{"remove": "3", "if_match": "*"},
	)
	same("mixed", got, "200, 412 version_changed, 409 conflict, 422 invalid_value, 400 invalid_body, 403 forbidden, 404 not_found, 422 invalid_value, 400 invalid_body, "+
		"201, 200, 412 version_changed, 422 invalid_value, 412 version_changed, 412 version_changed, 400 invalid_body, 400 invalid_body, 412 version_changed, 204, 404 not_found")
	f.want(200, "GET", rows, alex, "", `"title":"one, changed"`, `"title":"two"`, `"title":"four, changed"`)
	if text := f.want(200, "GET", rows, alex, ""); strings.Contains(text, "three") || strings.Contains(text, "late") {
		t.Fatalf("something else was saved: %s", text)
	}

	// Row-level security and the record of changes work for every entry.
	same("someone else's rows", f.list(rows, robin, m{"change": "1", "if_match": "*", "set": m{"title": "stolen"}}, m{"change": "1", "expect": m{"done": false}, "set": m{"title": "stolen"}},
		m{"remove": "2", "if_match": "*"}, m{"add": m{"id": 1, "title": "mine now"}}), "404 not_found, 404 not_found, 404 not_found, 409 conflict")
	recorded := f.recorded(project)
	if want := "insert 1,insert 2,insert 3,update 1,insert 4,update 4,delete 3"; recorded != want {
		t.Fatalf("the record of changes: %s, want %s", recorded, want)
	}

	// A list that is not understood changes nothing.
	for name, body := range map[string]string{
		"empty": `[]`, "no object": `[1]`, "nothing to do": `[{}]`, "unknown word": `[{"add":{"title":"x"},"replace":true}]`, "two things": `[{"add":{"title":"x"},"remove":"1","if_match":"*"}]`,
		"add with a version": `[{"add":{"title":"x"},"if_match":"*"}]`, "remove with content": `[{"remove":"1","if_match":"*","set":{"title":"x"}}]`, "change to nothing": `[{"change":"1","if_match":"*"}]`,
		"no key": `[{"change":"","if_match":"*","set":{"title":"x"}}]`, "a number as key": `[{"change":1,"if_match":"*","set":{"title":"x"}}]`, "two bases": `[{"change":"1","if_match":"*","expect":{"id":1},"set":{"title":"x"}}]`,
		"an empty base": `[{"change":"1","expect":{},"set":{"title":"x"}}]`, "more after it": `[{"add":{"title":"x"}}] []`, "cut off": `[{"add":{"title":"x"}}`,
	} {
		if body != "[]" {
			body = `[{"add":{"id":9,"title":"must not be saved"}},` + body[1:]
		}
		if response, text := f.send("POST", rows, alex, body); response.StatusCode != 400 || text != failure("invalid_body") {
			t.Errorf("%s: %d %s", name, response.StatusCode, text)
		}
	}
	f.want(428, "POST", rows, alex, `[{"add":{"id":9,"title":"must not be saved"}},{"change":"1","set":{"title":"x"}}]`, failure("version_required"))
	f.want(428, "POST", rows, alex, `[{"remove":"1"}]`, failure("version_required"))
	f.want(400, "POST", rows, alex, `[{"change":"1","if_match":"abc","set":{"title":"x"}}]`, failure("invalid_version"))
	f.want(400, "POST", rows+"?limit=5", alex, `[{"add":{"id":9,"title":"must not be saved"}}]`, failure("invalid_query"))
	f.want(405, "POST", rows+"/1", alex, `[{"add":{"id":9,"title":"must not be saved"}}]`)
	f.want(400, "PATCH", rows+"/1", alex, `[{"add":{"id":9,"title":"must not be saved"}}]`, failure("invalid_body"))
	f.want(413, "POST", rows, alex, "["+strings.Repeat(`{"add":{"id":9,"title":"must not be saved"}},`, maxChanges)+`{"add":{"title":"x"}}]`, failure("body_too_large"))
	if response, _ := f.sendIf([]string{"*"}, "POST", rows, alex, `[{"add":{"id":9,"title":"must not be saved"}}]`); response.StatusCode != 400 {
		t.Fatalf("If-Match for a whole list: %d", response.StatusCode)
	}
	if text := f.want(200, "GET", rows, alex, ""); strings.Contains(text, "must not") {
		t.Fatalf("a refused list saved something: %s", text)
	}
	for _, table := range []string{"private", "unprotected", "keyless", "pair", "peek", "nothing"} {
		f.want(404, "POST", "/v1/"+project+"/"+table, alex, `[{"add":{"id":1}}]`, failure("not_found"))
	}
	f.want(404, "POST", "/v1/"+project+"_other/note", alex, `[{"add":{"title":"x"}}]`, failure("not_found"))
	f.want(403, "POST", rows, f.Token(t, "alex", claims{"scope": ReadScope}), `[{"add":{"title":"x"}}]`, failure("insufficient_scope"))
	f.want(401, "POST", rows, "", `[{"add":{"title":"x"}}]`, failure("invalid_token"))

	f.stop()
	if log := f.log.String(); !strings.Contains(log, `"rows":20,"refused":16`) || strings.Contains(log, "four") || strings.Contains(log, "misspelled") || strings.Contains(log, "alex") {
		t.Fatalf("the log: %s", log)
	}
}

func (f *fixture) superuser(project string) *pgx.Conn {
	f.t.Helper()
	c, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if err != nil {
		f.t.Fatal(err)
	}
	conn, err := c.Connect(f.t.Context(), "gc_"+project)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// recorded lists what the record of changes says, in order.
func (f *fixture) recorded(project string) string {
	f.t.Helper()
	conn := f.superuser(project)
	var text string
	if err := conn.QueryRow(f.t.Context(), `SELECT string_agg(action || ' ' || row_key, ',' ORDER BY id) FROM gc_meta.change`).Scan(&text); err != nil {
		f.t.Fatal(err)
	}
	return text
}

func TestListsAreLimitedByRows(t *testing.T) {
	const project = "bulk_limits"
	f := start(t, project, func(c *Config) {
		p := c.Projects[project]
		p.RequestsPerSecond, p.Clients = 1000, map[string]accesstoken.CallerType{"notes-app": accesstoken.Person}
		c.Projects[project] = p
	})
	f.strict = true
	rows := "/v1/" + project + "/note"
	full := make([]any, maxChanges)
	for i := range full {
		full[i] = m{"add": m{"title": "synthetic"}}
	}
	alex, robin := f.Token(t, "alex", nil), f.Token(t, "robin", nil)
	begin, saved, held := time.Now(), 0, 0
	for saved < 6*maxChanges {
		raw, _ := json.Marshal(full)
		response, text := f.once(nil, "POST", rows, alex, string(raw))
		switch {
		case response.StatusCode == 200:
			saved += maxChanges
		case response.StatusCode == 429 && response.Header.Get("Retry-After") == "1" && text == failure("too_many_requests"):
			held++
			// Someone else still gets an answer at once.
			f.want(200, "GET", rows, robin, "")
			time.Sleep(250 * time.Millisecond)
		default:
			t.Fatalf("%d %s", response.StatusCode, text)
		}
	}
	// 400 at once, and the other 800 at 200 each second.
	if took := time.Since(begin); held == 0 || took < 3500*time.Millisecond {
		t.Fatalf("%d rows in %s, held back %d times", saved, took, held)
	}
	if response, _ := f.once(nil, "POST", rows, robin, `[{"add":{"title":"synthetic"}}]`); response.StatusCode != 200 {
		t.Fatalf("robin pays for alex: %d", response.StatusCode)
	}

	// The memory for people has an end, and a full allowance is forgotten first.
	p := people{each: map[string]*rate.Limiter{}}
	for n := range maxPeople {
		if !p.allow(fmt.Sprint("idle-", n), 0) {
			t.Fatal("refused too early")
		}
	}
	if !p.allow("busy", 10) || len(p.each) != 1 {
		t.Fatalf("idle people were not forgotten: %d", len(p.each))
	}
	for n := range maxPeople - 1 {
		p.allow(fmt.Sprint("busy-", n), 2*personRows)
	}
	if p.allow("one more", 1) {
		t.Fatal("the memory grows without end")
	}
}

func TestListsCostTheApplicationToo(t *testing.T) {
	const name = "bulk_apps"
	f := start(t, name, func(c *Config) {
		p := c.Projects[name]
		p.RequestsPerSecond = 10 // So 30 at once.
		c.Projects[name] = p
	})
	f.strict = true
	rows := "/v1/" + name + "/note"
	full := make([]any, maxChanges) // Costs as much as 20 requests, and the request itself.
	for i := range full {
		full[i] = m{"add": m{"title": "synthetic"}}
	}
	raw, _ := json.Marshal(full)
	if response, text := f.once(nil, "POST", rows, f.Token(t, "alex", nil), string(raw)); response.StatusCode != 200 {
		t.Fatalf("the first: %d %s", response.StatusCode, text)
	}
	if response, text := f.once(nil, "POST", rows, f.Token(t, "robin", nil), string(raw)); response.StatusCode != 429 || text != failure("too_many_requests") {
		t.Fatalf("an application gets around its limit with lists: %d %s", response.StatusCode, text)
	}

	// Lists cannot take every connection of a project.
	busy := &project{bulks: make(chan struct{}, 1), people: people{each: map[string]*rate.Limiter{}}}
	busy.bulks <- struct{}{}
	_, err := (&Server{}).bulk(t.Context(), busy, call{body: []byte(`[{"add":{"title":"x"}}]`)}, "note", &request{})
	var refused *refusal
	if !errors.As(err, &refused) || refused.reason != "lists_at_once" || refused.status != 429 || bulkAtOnce > poolSize/2 {
		t.Fatalf("too many lists at once: %v", err)
	}
}

// An engine that stops in the middle leaves a list that is saved up to there.
func TestAListStopsWithTheEngine(t *testing.T) {
	const project = "bulk_stop"
	f := start(t, project, nil)
	conn := f.superuser(project)
	if _, err := conn.Exec(t.Context(), `CREATE FUNCTION app.trouble() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.title = 'trouble' THEN RAISE EXCEPTION 'synthetic' USING ERRCODE = '57014'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER trouble BEFORE INSERT ON app.note FOR EACH ROW EXECUTE FUNCTION app.trouble()`); err != nil {
		t.Fatal(err)
	}
	alex := f.Token(t, "alex", nil)
	rows := "/v1/" + project + "/note"
	got := f.list(rows, alex, m{"add": m{"id": 1, "title": "one"}}, m{"add": m{"id": 2, "title": "trouble"}}, m{"add": m{"id": 3, "title": "three"}})
	if statuses(got) != "201, 503 temporarily_unavailable, 503 temporarily_unavailable" {
		t.Fatalf("outcomes: %s", statuses(got))
	}
	if text := f.want(200, "GET", rows, alex, "", `"one"`); strings.Contains(text, "three") {
		t.Fatalf("it went on: %s", text)
	}
	if response, text := f.send(http.MethodPost, rows, alex, `[{"add":{"id":3,"title":"three"}}]`); response.StatusCode != 200 || !strings.Contains(text, "201") {
		t.Fatalf("repeating the rest: %d %s", response.StatusCode, text)
	}
}
