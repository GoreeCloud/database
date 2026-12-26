package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/jackc/pgx/v5"
)

// These tests hold examples/synced-items and docs/SYNC.md to their promises.

type item struct {
	ID       string          `json:"id"`
	Position int64           `json:"position"`
	Deleted  bool            `json:"deleted"`
	Content  json.RawMessage `json:"content"`
}

// exampleSync is the migration that the guide tells people to copy.
func exampleSync(project string) (string, error) {
	raw, err := os.ReadFile("../../examples/synced-items/0001_synced_items.sql")
	return strings.ReplaceAll(string(raw), "PROJECT", project), err
}

func startSync(t *testing.T, project string) *fixture {
	f := start(t, project, func(c *Config) {
		p := c.Projects[project]
		p.RequestsPerSecond = 1000
		c.Projects[project] = p
	})
	example, err := exampleSync(project)
	if err != nil {
		t.Fatal(err)
	}
	f.migrate(strings.ReplaceAll(example+`
CREATE TABLE app.ranked (id int PRIMARY KEY, a int NOT NULL, b int NOT NULL, may_be_empty int UNIQUE, secret int NOT NULL UNIQUE, UNIQUE (a, b));
ALTER TABLE app.ranked ENABLE ROW LEVEL SECURITY;
GRANT SELECT (id, a, b, may_be_empty) ON app.ranked TO gc_PROJECT_api;`, "PROJECT", project))
	return f
}

// ask returns the status, the version and the body of one request.
func (f *fixture) ask(method, path, token, version string, body any) (int, string, []byte) {
	f.t.Helper()
	var versions []string
	if version != "" {
		versions = []string{version}
	}
	content := ""
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		content = string(raw)
	}
	response, answer := f.sendIf(versions, method, path, token, content)
	return response.StatusCode, response.Header.Get("ETag"), []byte(answer)
}

func (f *fixture) items(path, token string) []item {
	f.t.Helper()
	status, _, raw := f.ask("GET", path, token, "", nil)
	var got struct{ Rows []item }
	if status != 200 || json.Unmarshal(raw, &got) != nil {
		f.t.Fatalf("%s: %d %s", path, status, raw)
	}
	return got.Rows
}

func (f *fixture) person(name string) string { return f.Token(f.t, name, nil) }

func TestSyncedItems(t *testing.T) {
	const project = "sync_rules"
	f := startSync(t, project)
	rows := "/v1/" + project + "/item"
	alex, robin := f.person("alex"), f.person("robin")
	add := func(token, id, text string) (string, item) {
		t.Helper()
		status, version, raw := f.ask("POST", rows, token, "", map[string]any{"id": id, "content": map[string]string{"text": text}})
		var got item
		if status != 201 || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("add: %d %s", status, raw)
		}
		return version, got
	}
	want := func(what string, status int, method, path, token, version string, body any) []byte {
		t.Helper()
		got, _, raw := f.ask(method, path, token, version, body)
		if got != status {
			t.Fatalf("%s: %d %s, want %d", what, got, raw, status)
		}
		return raw
	}
	first, second, theirs := operation(), operation(), operation()
	v1, a := add(alex, first, "one")
	_, b := add(alex, second, "two")
	_, c := add(robin, theirs, "robin's")
	if a.Position != 1 || b.Position != 2 || c.Position != 1 {
		t.Fatalf("each person's changes are counted alone: %d %d %d", a.Position, b.Position, c.Position)
	}
	feed := rows + "?order=position&filter=position.gt."
	want("a change", 200, "PATCH", rows+"/"+first, alex, v1, map[string]any{"content": map[string]string{"text": "one, changed"}})
	if got := f.items(feed+"0", alex); len(got) != 2 || got[0].ID != second || got[1].ID != first || got[1].Position != 3 {
		t.Fatalf("the list is in the order of the last changes, each item once: %+v", got)
	}
	if got := f.items(feed+"2", alex); len(got) != 1 || got[0].ID != first {
		t.Fatalf("only what is new: %+v", got)
	}
	if got := f.items(rows+"?order=position.desc&limit=1", alex); len(got) != 1 || got[0].Position != 3 {
		t.Fatalf("the newest first: %+v", got)
	}
	if got := f.items(feed+"0", robin); len(got) != 1 || got[0].ID != theirs {
		t.Fatalf("robin sees something of alex: %+v", got)
	}

	want("an old version", 412, "PATCH", rows+"/"+first, alex, v1, map[string]any{"content": map[string]string{"text": "too late"}})
	want("the same ID again", 409, "POST", rows, alex, "", map[string]any{"id": first, "content": map[string]string{"text": "again"}})
	want("someone else's ID", 409, "POST", rows, robin, "", map[string]any{"id": first, "content": map[string]string{"text": "mine now"}})
	if got := f.items(feed+"0", robin); got[0].Position != 1 {
		t.Fatalf("a refused change used up a number: %+v", got)
	}
	_, d := add(robin, operation(), "second")
	if d.Position != 2 {
		t.Fatalf("a refused change left a gap: %d", d.Position)
	}
	want("someone else's item", 404, "PATCH", rows+"/"+first, robin, "*", map[string]any{"content": map[string]string{"text": "stolen"}})
	want("another owner", 403, "POST", rows, alex, "", map[string]any{"id": operation(), "owner": "x", "content": map[string]string{}})
	want("a number of one's own", 403, "PATCH", rows+"/"+first, alex, "*", map[string]any{"position": 99})
	want("no content", 422, "POST", rows, alex, "", map[string]any{"id": operation()})
	want("too much content", 422, "POST", rows, alex, "", map[string]any{"id": operation(), "content": strings.Repeat("x", 900_001)})
	want("the counters", 404, "GET", "/v1/"+project+"/sync_owner", alex, "", nil)
	want("another epoch", 403, "PATCH", "/v1/"+project+"/sync_state/1", alex, "*", map[string]any{"epoch": operation()})

	// Deleting keeps a marker without content, and nothing brings the item back.
	raw := want("deleting", 200, "PATCH", rows+"/"+first, alex, "*", map[string]any{"deleted": true})
	if strings.Contains(string(raw), "changed") {
		t.Fatalf("the marker still has content: %s", raw)
	}
	want("removing the row", 403, "DELETE", rows+"/"+first, alex, "*", nil)
	want("bringing it back", 422, "PATCH", rows+"/"+first, alex, "*", map[string]any{"deleted": false, "content": map[string]string{"text": "back"}})
	want("bringing it back under its ID", 409, "POST", rows, alex, "", map[string]any{"id": first, "content": map[string]string{"text": "back"}})
	if got := f.items(feed+"3", alex); len(got) != 1 || !got[0].Deleted || string(got[0].Content) != "null" {
		t.Fatalf("other devices do not hear of it: %+v", got)
	}

	for _, order := range []string{"content", "deleted", "owner", "nothing", "position.asc", "position.sideways", "position,id", "id", "id.desc", "position.desc.desc", ".desc"} {
		want("order="+order, 400, "GET", rows+"?order="+order, alex, "", nil)
	}
	want("a column with its own unique index", 200, "GET", "/v1/"+project+"/ranked?order=b", alex, "", nil)
	for _, order := range []string{"a", "may_be_empty", "secret"} {
		want("order="+order, 400, "GET", "/v1/"+project+"/ranked?order="+order, alex, "", nil)
	}
	want("a key with another order", 400, "GET", rows+"?order=position&after="+first, alex, "", nil)
	want("two orders", 400, "GET", rows+"?order=position&order=asc", alex, "", nil)
}

// Nobody may see change 2 while change 1 is still being saved: a device would
// remember 2 and never ask for 1 again.
func TestNoChangeIsSkipped(t *testing.T) {
	const project = "sync_order"
	f := startSync(t, project)
	rows := "/v1/" + project + "/item"
	alex, robin := f.person("alex"), f.person("robin")
	slow, err := f.api.config.ConnectAs(t.Context(), f.api.database, f.api.User, f.api.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close(context.Background())
	tx, err := slow.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT set_config('gc.caller', $1, true)`, f.Name()+"#alex"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `INSERT INTO app.item (id, content) VALUES ($1, '{}')`, operation()); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		status, _, _ := f.ask("POST", rows, alex, "", map[string]any{"id": operation(), "content": map[string]string{}})
		done <- status
	}()
	// Someone else does not wait for alex.
	if status, _, raw := f.ask("POST", rows, robin, "", map[string]any{"id": operation(), "content": map[string]string{}}); status != 201 {
		t.Fatalf("robin waits for alex: %d %s", status, raw)
	}
	select {
	case status := <-done:
		t.Fatalf("a later change was saved first: %d", status)
	case <-time.After(700 * time.Millisecond):
	}
	if got := f.items(rows+"?order=position", alex); len(got) != 0 {
		t.Fatalf("an unfinished change shows: %+v", got)
	}
	if err := tx.Commit(t.Context()); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatal(err)
	}
	if status := <-done; status != 201 {
		t.Fatalf("the waiting change was lost: %d", status)
	}
	if got := f.items(rows+"?order=position", alex); len(got) != 2 || got[0].Position != 1 || got[1].Position != 2 {
		t.Fatalf("the order: %+v", got)
	}
}

// device follows docs/SYNC.md. It keeps everything, and edits while it is offline.
type device struct {
	f        *fixture
	name     string
	token    string
	project  string
	random   *rand.Rand
	epoch    string
	last     int64
	known    map[string]item   // As the server had it when this device last heard of it.
	waiting  map[string]change // What the server does not have yet.
	lost     int               // Answers that never arrived.
	conflict int
	lists    int // How often it sent everything in one request.
}

// change remembers the position that it is based on, 0 for a new item. The newest
// known position is not good enough: hearing of someone else's change does not
// put that change into the text that is waiting here.
type change struct {
	base int64
	text string
	gone bool
}

type text struct{ Text string }

func read(raw json.RawMessage) string {
	var t text
	if err := json.Unmarshal(raw, &t); err != nil {
		panic(err)
	}
	return t.Text
}

func newDevice(f *fixture, project, name string, seed uint64) *device {
	return &device{f: f, name: name, token: f.person("alex"), project: project, random: rand.New(rand.NewPCG(seed, uint64(len(name)*1000+int(name[len(name)-1])))),
		known: map[string]item{}, waiting: map[string]change{}}
}

func (d *device) path(table string) string { return "/v1/" + d.project + "/" + table }

func (d *device) get(id string) (string, item) {
	status, version, raw := d.f.ask("GET", d.path("item")+"/"+id, d.token, "", nil)
	var got item
	if status != 200 || json.Unmarshal(raw, &got) != nil {
		panic(fmt.Sprintf("an item disappeared: %d %s", status, raw))
	}
	return version, got
}

func (d *device) edit(id, word string) {
	c, waiting := d.waiting[id]
	if had, ok := d.known[id]; !waiting && ok {
		c = change{base: had.Position, text: read(had.Content)}
	}
	c.text = strings.TrimSpace(c.text + " " + word)
	d.waiting[id] = c
}

// here lists the items that this device shows, oldest first.
func (d *device) here() []string {
	var ids []string
	for id, had := range d.known {
		if !had.Deleted && !d.waiting[id].gone {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return int(d.known[a].Position - d.known[b].Position) })
	return ids
}

func (d *device) pull() {
	status, _, raw := d.f.ask("GET", d.path("sync_state")+"/1", d.token, "", nil)
	var state struct{ Epoch string }
	if status != 200 || json.Unmarshal(raw, &state) != nil {
		panic(fmt.Sprint(status, string(raw)))
	}
	if d.epoch != "" && state.Epoch != d.epoch {
		// The server came back from a backup. Offer everything again, and forget its numbers.
		for id, c := range d.waiting {
			c.base = 0
			d.waiting[id] = c
		}
		for id, had := range d.known {
			if _, ok := d.waiting[id]; ok {
				continue
			}
			if had.Deleted {
				d.waiting[id] = change{gone: true}
			} else {
				d.waiting[id] = change{text: read(had.Content)}
			}
		}
		d.last, d.known = 0, map[string]item{}
	}
	d.epoch = state.Epoch
	for {
		page := d.f.items(fmt.Sprintf("%s?order=position&limit=7&filter=position.gt.%d", d.path("item"), d.last), d.token)
		for _, got := range page {
			d.known[got.ID], d.last = got, got.Position
		}
		if len(page) < 7 {
			return
		}
	}
}

// push offers what was written here. It is safe to repeat after any interruption.
func (d *device) push() {
	if len(d.waiting) > 0 && d.random.IntN(2) == 0 {
		d.pushAll()
		return
	}
	for id, mine := range maps.Clone(d.waiting) {
		status := http.StatusConflict
		switch {
		case mine.gone: // Deleting wins, whatever the item says now.
			if status, _, _ = d.f.ask("PATCH", d.path("item")+"/"+id, d.token, "*", map[string]any{"deleted": true}); status == 404 || status == 422 {
				status = 200 // It is not there, or was deleted before.
			}
		case mine.base == 0:
			status, _, _ = d.f.ask("POST", d.path("item"), d.token, "", map[string]any{"id": id, "content": text{mine.text}})
		default:
			if version, now := d.get(id); now.Position == mine.base {
				status, _, _ = d.f.ask("PATCH", d.path("item")+"/"+id, d.token, version, map[string]any{"content": text{mine.text}})
			}
		}
		if d.random.IntN(4) == 0 { // The connection broke. Did it work? The device cannot know.
			d.lost++
			continue
		}
		d.settled(id, mine, status)
	}
}

// pushAll sends the same changes in one request. The base goes into expect, so no
// item has to be read first.
func (d *device) pushAll() {
	d.lists++
	ids := slices.Sorted(maps.Keys(d.waiting))
	ids = ids[:min(len(ids), maxChanges)]
	var list []map[string]any
	for _, id := range ids {
		switch mine := d.waiting[id]; {
		case mine.gone:
			list = append(list, map[string]any{"change": id, "if_match": "*", "set": map[string]any{"deleted": true}})
		case mine.base == 0:
			list = append(list, map[string]any{"add": map[string]any{"id": id, "content": text{mine.text}}})
		default:
			list = append(list, map[string]any{"change": id, "expect": map[string]any{"position": mine.base}, "set": map[string]any{"content": text{mine.text}}})
		}
	}
	status, _, raw := d.f.ask("POST", d.path("item"), d.token, "", list)
	if d.random.IntN(4) == 0 {
		d.lost++
		return
	}
	var got struct{ Results []outcome }
	if status != 200 || json.Unmarshal(raw, &got) != nil || len(got.Results) != len(ids) {
		panic(fmt.Sprintf("the list: %d %s", status, raw))
	}
	for i, id := range ids {
		status, mine := got.Results[i].Status, d.waiting[id]
		if mine.gone && (status == 404 || status == 422) {
			status = 200
		}
		d.settled(id, mine, status)
	}
}

func (d *device) settled(id string, mine change, status int) {
	delete(d.waiting, id)
	if status == 200 || status == 201 {
		return
	}
	if status != 409 && status != 412 {
		panic(fmt.Sprintf("refused: %d", status))
	}
	if _, now := d.get(id); now.Deleted || read(now.Content) != mine.text { // Otherwise it had worked after all.
		// Both wrote. Keep the other version, and save this one as an item of its own.
		d.conflict++
		d.waiting[operation()] = change{text: mine.text}
	}
}

func together(devices []*device, do func(*device)) {
	var wait sync.WaitGroup
	for _, d := range devices {
		wait.Go(func() { do(d) })
	}
	wait.Wait()
}

// settle brings everyone online, and then compares every device with the server.
func settle(t *testing.T, devices []*device) string {
	t.Helper()
	for range 80 {
		waiting := 0
		for _, d := range devices {
			d.push()
			d.pull()
			waiting += len(d.waiting)
		}
		if waiting == 0 {
			break
		}
	}
	server, all := map[string]item{}, ""
	for after := ""; ; {
		page := devices[0].f.items(devices[0].path("item")+"?limit=200"+after, devices[0].token)
		for _, got := range page {
			server[got.ID] = got
			if !got.Deleted {
				all += read(got.Content) + "\n"
			}
			after = "&after=" + got.ID
		}
		if len(page) < 200 {
			break
		}
	}
	for _, d := range devices {
		d.pull()
		if len(d.waiting) > 0 || len(d.known) != len(server) {
			t.Fatalf("%s has %d items and %d waiting, the server %d", d.name, len(d.known), len(d.waiting), len(server))
		}
		for id, got := range d.known {
			if got.Position != server[id].Position || got.Deleted != server[id].Deleted || string(got.Content) != string(server[id].Content) {
				t.Fatalf("%s: %s is different: %+v %+v", d.name, id, got, server[id])
			}
		}
	}
	return all
}

func seeded(t *testing.T) uint64 {
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	return seed
}

func TestDevicesEndUpTheSame(t *testing.T) {
	const project = "sync_devices"
	f, seed := startSync(t, project), seeded(t)
	devices := []*device{newDevice(f, project, "d0", seed), newDevice(f, project, "d1", seed), newDevice(f, project, "d2", seed)}
	var mu sync.Mutex
	var written []string
	together(devices, func(d *device) {
		for round := range 25 {
			for range d.random.IntN(4) {
				word := fmt.Sprintf("%s-%d-%d", d.name, round, d.random.IntN(1_000_000))
				id := operation()
				if ids := d.here(); len(ids) > 0 && d.random.IntN(3) > 0 { // Two devices often pick the same item.
					id = ids[d.random.IntN(min(len(ids), 5))]
				}
				d.edit(id, word)
				mu.Lock()
				written = append(written, word)
				mu.Unlock()
			}
			switch d.random.IntN(4) {
			case 0: // Offline.
			case 1:
				d.pull()
			case 2:
				d.push()
			default:
				d.push()
				d.pull()
			}
		}
	})
	all := settle(t, devices)
	for _, word := range written {
		if !strings.Contains(all, word) {
			t.Fatalf("%q was written and is gone", word)
		}
	}
	lost, conflicts, lists := 0, 0, 0
	for _, d := range devices {
		lost, conflicts, lists = lost+d.lost, conflicts+d.conflict, lists+d.lists
	}
	if lost == 0 || conflicts == 0 || lists == 0 {
		t.Fatalf("this run tested too little: %d lost answers, %d conflicts, %d lists", lost, conflicts, lists)
	}
	t.Logf("%d words, %d items, %d lost answers, %d conflicts, %d lists", len(written), len(devices[0].known), lost, conflicts, lists)
}

func TestDevicesAfterADeletionAndARestore(t *testing.T) {
	const project = "sync_restore"
	f, seed := startSync(t, project), seeded(t)
	home, phone := newDevice(f, project, "d1", seed), newDevice(f, project, "d2", seed)
	both := []*device{home, phone}
	kept, gone, lateGone := operation(), operation(), operation()
	home.edit(kept, "kept")
	home.edit(gone, "secret-one")
	home.edit(lateGone, "secret-two")
	settle(t, both)

	// One deletes while the other, offline, writes in the same item. The words are
	// saved as a new item, and the deleted one stays deleted.
	home.waiting[gone] = change{gone: true}
	phone.edit(gone, "rescued")
	if all := settle(t, both); !strings.Contains(all, "rescued") || !home.known[gone].Deleted || strings.Contains(string(home.known[gone].Content), "secret") {
		t.Fatalf("after the deletion: %s", all)
	}

	// The backup is made here. What follows is lost on the server.
	super, err := engine.LoadConfig(os.Getenv("GC_DATABASE_TEST_SUPERUSER"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := super.Connect(t.Context(), "gc_"+project)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	run := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	run(`CREATE SCHEMA saved; CREATE TABLE saved.item AS TABLE app.item; CREATE TABLE saved.owner AS TABLE app.sync_owner`)
	home.edit(kept, "after-the-backup")
	home.edit(operation(), "new-after-the-backup")
	home.waiting[lateGone] = change{gone: true}
	settle(t, both)
	phone.edit(kept, "written-offline")
	run(`ALTER TABLE app.item DISABLE TRIGGER number_item; TRUNCATE app.item, app.sync_owner;
		INSERT INTO app.item TABLE saved.item; INSERT INTO app.sync_owner TABLE saved.owner;
		ALTER TABLE app.item ENABLE TRIGGER number_item; UPDATE app.sync_state SET epoch = gen_random_uuid()`)
	together(both, (*device).pull)
	all := settle(t, both)
	for _, word := range []string{"kept", "rescued", "after-the-backup", "new-after-the-backup", "written-offline"} {
		if !strings.Contains(all, word) {
			t.Fatalf("%q is gone after the restore: %s", word, all)
		}
	}
	if !phone.known[lateGone].Deleted {
		t.Fatal("the restore brought a deleted item back")
	}
}
