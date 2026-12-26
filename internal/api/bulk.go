package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	maxChanges = 200 // In one request.
	// One person or service may change this many rows of a project each second in
	// lists of changes. A burst may be twice that.
	personRows = 200
	// Rows cost an application less than requests, because Identity is asked once.
	rowsPerRequest = 10
	// Lists that are saved at the same time in one project. Each holds one of the
	// connections, and the others stay free for everyone else.
	bulkAtOnce = 3
	maxPeople  = 10000
)

// entry is one change of a list: a row to add, to change or to remove.
type entry struct {
	Add    json.RawMessage            `json:"add"`
	Change *string                    `json:"change"`
	Remove *string                    `json:"remove"`
	Set    json.RawMessage            `json:"set"`
	Match  *string                    `json:"if_match"`
	Expect map[string]json.RawMessage `json:"expect"`
}

// outcome answers one entry, with the status that the same request would get alone.
type outcome struct {
	Status  int    `json:"status"`
	Version string `json:"version,omitempty"`
	Code    string `json:"code,omitempty"`
}

func isList(body []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("["))
}

// changes reads the whole list before anything is saved. An entry that is not
// understood refuses the list, so nobody has to guess which half was saved.
func (c call) changes() ([]call, []string, error) {
	bad := func(reason string) ([]call, []string, error) {
		return nil, nil, refuse(http.StatusBadRequest, "invalid_body", reason)
	}
	var list []entry
	decoder := json.NewDecoder(bytes.NewReader(c.body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&list); err != nil {
		return bad("list")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return bad("after_list")
	}
	if len(list) == 0 {
		return bad("empty_list")
	}
	if len(list) > maxChanges {
		return nil, nil, refuse(http.StatusRequestEntityTooLarge, "body_too_large", "changes")
	}
	calls, methods := make([]call, len(list)), make([]string, len(list))
	for i, e := range list {
		one := call{caller: c.caller}
		based := e.Match != nil || e.Expect != nil
		switch {
		case e.Add != nil && e.Change == nil && e.Remove == nil && e.Set == nil && !based:
			methods[i], one.body = http.MethodPost, e.Add
		case e.Change != nil && e.Add == nil && e.Remove == nil && e.Set != nil:
			methods[i], one.body, one.key, one.keyed = http.MethodPatch, e.Set, *e.Change, true
		case e.Remove != nil && e.Add == nil && e.Change == nil && e.Set == nil:
			methods[i], one.key, one.keyed = http.MethodDelete, *e.Remove, true
		default:
			return bad("entry")
		}
		if one.keyed {
			switch {
			case one.key == "" || e.Match != nil && e.Expect != nil || e.Expect != nil && len(e.Expect) == 0:
				return bad("entry")
			case e.Match != nil:
				var err error
				if one.version, err = parseVersion(*e.Match); err != nil {
					return nil, nil, err
				}
			case e.Expect != nil:
				one.expect = e.Expect
			default:
				return nil, nil, refuse(http.StatusPreconditionRequired, "version_required", "entry")
			}
		}
		calls[i] = one
	}
	return calls, methods, nil
}

// bulk saves a list of changes, one after the other, each in a transaction of its
// own. So one refused change does not undo or stop the others, no lock is held
// for the length of the list, and a list that was interrupted is saved up to
// that point. The answer has one outcome for each change, in the same order.
func (s *Server) bulk(ctx context.Context, p *project, c call, table string, seen *request) ([]byte, error) {
	calls, methods, err := c.changes()
	if err != nil {
		return nil, err
	}
	select {
	case p.bulks <- struct{}{}:
		defer func() { <-p.bulks }()
	default:
		return nil, refuse(http.StatusTooManyRequests, "too_many_requests", "lists_at_once")
	}
	if !p.people.allow(c.principal(), len(calls)) {
		return nil, refuse(http.StatusTooManyRequests, "too_many_requests", "row_limit")
	}
	app := p.limits[c.caller.ClientID]
	if !app.AllowN(time.Now(), min(len(calls)/rowsPerRequest, app.Burst())) {
		return nil, refuse(http.StatusTooManyRequests, "too_many_requests", "app_limit")
	}
	outcomes := make([]outcome, len(calls))
	for i, one := range calls {
		status, body, whole, err := p.transact(ctx, one, methods[i], table, seen)
		if err == nil {
			outcomes[i] = outcome{Status: status}
			if whole { // With quotes, so that it can go straight into if_match.
				outcomes[i].Version = `"` + version(body) + `"`
			}
			continue
		}
		answer := translate(err)
		// The table itself is not there for this caller, so no change can succeed.
		if i == 0 && seen.table == "" {
			return nil, err
		}
		outcomes[i] = outcome{Status: answer.status, Code: answer.code}
		seen.refused++
		if answer.status == http.StatusServiceUnavailable {
			// The engine has a problem or the time is up. What follows was not tried.
			for n := i + 1; n < len(calls); n++ {
				outcomes[n] = outcomes[i]
				seen.refused++
			}
			break
		}
	}
	seen.rows = len(calls)
	return json.Marshal(map[string][]outcome{"results": outcomes})
}

// people limits rows for each person or service. It is kept in memory.
type people struct {
	mu   sync.Mutex
	each map[string]*rate.Limiter
}

func (p *people) allow(who string, rows int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.each[who]
	if l == nil {
		if len(p.each) >= maxPeople {
			for name, idle := range p.each { // A full allowance is the same as none kept.
				if idle.Tokens() >= 2*personRows {
					delete(p.each, name)
				}
			}
			if len(p.each) >= maxPeople {
				return false
			}
		}
		l = rate.NewLimiter(personRows, 2*personRows)
		p.each[who] = l
	}
	return l.AllowN(time.Now(), rows)
}

// scalar turns a JSON value into the text that PostgreSQL converts. Null has none.
func scalar(raw json.RawMessage) (text string, null, ok bool) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0 || raw[0] == '{' || raw[0] == '[':
		return "", false, false
	case string(raw) == "null":
		return "", true, true
	case raw[0] == '"':
		return text, false, json.Unmarshal(raw, &text) == nil
	}
	return string(raw), false, true
}

// expected is true while the row still has the values that the caller named.
func (c call) expected(t table, values []any) (string, []any, error) {
	var where []string
	names := make([]string, 0, len(c.expect))
	for name := range c.expect {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		col, ok := t.find(name)
		text, null, fits := scalar(c.expect[name])
		if !ok || !col.readable || !fits {
			return "", nil, refuse(http.StatusBadRequest, "invalid_body", "expect")
		}
		if null {
			where = append(where, changing+"."+col.sql()+" IS NULL")
			continue
		}
		values = append(values, text)
		where = append(where, changing+"."+col.sql()+" = "+parameter(len(values), col))
	}
	return strings.Join(where, " AND "), values, nil
}
