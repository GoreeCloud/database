package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
	"github.com/jackc/pgx/v5"
)

const (
	defaultLimit = 50
	maxLimit     = 200
	maxFilters   = 10
)

var operators = map[string]string{"eq": "=", "ne": "<>", "lt": "<", "lte": "<=", "gt": ">", "gte": ">="}

type column struct {
	name, kind         string
	readable, writable bool
	key                bool
}

type table struct {
	name    string
	key     column
	columns []column
}

func (t table) sql() string  { return pgx.Identifier{"app", t.name}.Sanitize() }
func (c column) sql() string { return pgx.Identifier{c.name}.Sanitize() }

func (t table) find(name string) (column, bool) {
	i := slices.IndexFunc(t.columns, func(c column) bool { return c.name == name })
	if i < 0 {
		return column{}, false
	}
	return t.columns[i], true
}

// describeTable reads the table inside the request's own transaction. Nothing is
// cached, so a changed grant or policy applies to the next request.
//
// A table is served only if a migration granted something on it to the api role,
// row-level security is on, and one readable column is its primary key. A view
// is never served, because it can run with its owner's rights.
func describeTable(ctx context.Context, tx pgx.Tx, name string) (table, error) {
	t := table{name: name}
	var oid uint32
	var secured, deletable bool
	err := tx.QueryRow(ctx, `SELECT c.oid, relrowsecurity, has_table_privilege(c.oid, 'DELETE')
		FROM pg_class c JOIN pg_namespace n ON n.oid = relnamespace
		WHERE nspname = 'app' AND relname = $1 AND relkind IN ('r', 'p')`, name).Scan(&oid, &secured, &deletable)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, missing("table")
	}
	if err != nil {
		return t, err
	}
	rows, err := tx.Query(ctx, `SELECT attname, format_type(atttypid, -1),
			has_column_privilege(attrelid, attnum, 'SELECT'),
			has_column_privilege(attrelid, attnum, 'INSERT') OR has_column_privilege(attrelid, attnum, 'UPDATE'),
			attnum = ANY (coalesce((SELECT indkey::int2[] FROM pg_index WHERE indrelid = attrelid AND indisprimary), '{}'))
		FROM pg_attribute WHERE attrelid = $1 AND attnum > 0 AND NOT attisdropped ORDER BY attnum`, oid)
	if err != nil {
		return t, err
	}
	if t.columns, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (c column, err error) {
		return c, row.Scan(&c.name, &c.kind, &c.readable, &c.writable, &c.key)
	}); err != nil {
		return t, err
	}
	keys, granted := 0, deletable
	for _, c := range t.columns {
		granted = granted || c.readable || c.writable
		if c.key {
			t.key = c
			keys++
		}
	}
	switch {
	case !granted:
		return t, missing("not_granted")
	case !secured:
		return t, missing("row_security_off")
	case keys != 1 || !t.key.readable:
		return t, missing("no_single_readable_key")
	}
	return t, nil
}

type call struct {
	caller accesstoken.Principal
	key    string
	keyed  bool
	query  url.Values
	body   []byte
}

// principal is the stable name of a caller that policies compare.
func (c call) principal() string { return c.caller.Issuer + "#" + c.caller.Subject }

func badQuery(reason string) error {
	return refuse(http.StatusBadRequest, "invalid_query", reason)
}

func parseQuery(raw string) (url.Values, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, badQuery("format")
	}
	return values, nil
}

func (c call) run(ctx context.Context, tx pgx.Tx, method string, t table) (int, []byte, error) {
	if method != http.MethodGet && len(c.query) > 0 {
		return 0, nil, badQuery("query_on_write")
	}
	switch {
	case method == http.MethodGet && c.keyed:
		return c.get(ctx, tx, t)
	case method == http.MethodGet:
		return c.list(ctx, tx, t)
	case method == http.MethodPost && !c.keyed:
		return c.insert(ctx, tx, t)
	case method == http.MethodPatch && c.keyed:
		return c.update(ctx, tx, t)
	case method == http.MethodDelete && c.keyed:
		return c.remove(ctx, tx, t)
	}
	return 0, nil, refuse(http.StatusMethodNotAllowed, "method_not_allowed", "key")
}

// answerColumns lists the readable columns, or the subset asked for.
func (t table) answerColumns(selection string) (string, error) {
	var names []string
	if selection == "" {
		for _, c := range t.columns {
			if c.readable {
				names = append(names, c.sql())
			}
		}
		return strings.Join(names, ", "), nil
	}
	for name := range strings.SplitSeq(selection, ",") {
		c, ok := t.find(name)
		if !ok || !c.readable || slices.Contains(names, c.sql()) {
			return "", badQuery("select")
		}
		names = append(names, c.sql())
	}
	return strings.Join(names, ", "), nil
}

// parameter is a value that PostgreSQL converts. It is never part of the SQL.
func parameter(n int, c column) string { return fmt.Sprintf("CAST($%d::text AS %s)", n, c.kind) }

// single returns parameters that may each appear once, and refuses all others
// except filter where allowed.
func (c call) single(filters bool, names ...string) (map[string]string, error) {
	found := map[string]string{}
	for name, values := range c.query {
		if filters && name == "filter" {
			continue
		}
		if !slices.Contains(names, name) || len(values) != 1 || values[0] == "" {
			return nil, badQuery("parameter")
		}
		found[name] = values[0]
	}
	return found, nil
}

func (c call) get(ctx context.Context, tx pgx.Tx, t table) (int, []byte, error) {
	query, err := c.single(false, "select")
	if err != nil {
		return 0, nil, err
	}
	names, err := t.answerColumns(query["select"])
	if err != nil {
		return 0, nil, err
	}
	var row string
	err = tx.QueryRow(ctx, "SELECT row_to_json(r)::text FROM (SELECT "+names+" FROM "+t.sql()+" WHERE "+t.key.sql()+" = "+parameter(1, t.key)+") r", c.key).Scan(&row)
	return bounded(http.StatusOK, row, err)
}

func (c call) list(ctx context.Context, tx pgx.Tx, t table) (int, []byte, error) {
	query, err := c.single(true, "select", "order", "limit", "after")
	if err != nil {
		return 0, nil, err
	}
	names, err := t.answerColumns(query["select"])
	if err != nil {
		return 0, nil, err
	}
	limit := defaultLimit
	if v, ok := query["limit"]; ok {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxLimit {
			return 0, nil, badQuery("limit")
		}
	}
	direction, beyond := "ASC", ">"
	switch query["order"] {
	case "", "asc":
	case "desc":
		direction, beyond = "DESC", "<"
	default:
		return 0, nil, badQuery("order")
	}
	var where []string
	var values []any
	if v, ok := query["after"]; ok {
		values = append(values, v)
		where = append(where, t.key.sql()+" "+beyond+" "+parameter(1, t.key))
	}
	if len(c.query["filter"]) > maxFilters {
		return 0, nil, badQuery("filter")
	}
	for _, f := range c.query["filter"] {
		parts := strings.SplitN(f, ".", 3)
		if len(parts) != 3 {
			return 0, nil, badQuery("filter")
		}
		col, ok := t.find(parts[0])
		if !ok || !col.readable {
			return 0, nil, badQuery("filter")
		}
		switch operator := operators[parts[1]]; {
		case operator != "":
			values = append(values, parts[2])
			where = append(where, col.sql()+" "+operator+" "+parameter(len(values), col))
		case parts[1] == "is" && parts[2] == "null":
			where = append(where, col.sql()+" IS NULL")
		case parts[1] == "is" && parts[2] == "notnull":
			where = append(where, col.sql()+" IS NOT NULL")
		default:
			return 0, nil, badQuery("filter")
		}
	}
	sql := "SELECT " + names + " FROM " + t.sql()
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += fmt.Sprintf(" ORDER BY %s %s LIMIT %d", t.key.sql(), direction, limit)
	var rows string
	err = tx.QueryRow(ctx, `SELECT '{"rows":' || coalesce(json_agg(r)::text, '[]') || '}' FROM (`+sql+") r", values...).Scan(&rows)
	return bounded(http.StatusOK, rows, err)
}

func bounded(status int, row string, err error) (int, []byte, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, missing("row")
	}
	if err != nil {
		return 0, nil, err
	}
	if len(row) > maxAnswer {
		return 0, nil, refuse(http.StatusRequestEntityTooLarge, "answer_too_large", "answer")
	}
	return status, []byte(row), nil
}

// fields returns the columns that the body names. An unknown name is refused, so
// a misspelled field is never lost silently.
func (c call) fields(t table, update bool) (string, error) {
	bad := func(reason string) (string, error) {
		return "", refuse(http.StatusBadRequest, "invalid_body", reason)
	}
	var body map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(c.body))
	if decoder.Decode(&body) != nil || body == nil || decoder.More() {
		return bad("not_one_object")
	}
	var names []string
	for name := range body {
		col, ok := t.find(name)
		if !ok || update && col.key {
			return bad("field")
		}
		names = append(names, col.sql())
	}
	if update && len(names) == 0 {
		return bad("nothing_to_change")
	}
	slices.Sort(names)
	return strings.Join(names, ", "), nil
}

func (c call) insert(ctx context.Context, tx pgx.Tx, t table) (int, []byte, error) {
	names, err := c.fields(t, false)
	if err != nil {
		return 0, nil, err
	}
	answer, _ := t.answerColumns("")
	if names == "" {
		return c.change(ctx, tx, t, http.StatusCreated, "insert", "INSERT INTO "+t.sql()+" DEFAULT VALUES RETURNING "+answer)
	}
	return c.change(ctx, tx, t, http.StatusCreated, "insert",
		fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM jsonb_populate_record(NULL::%s, $1::text::jsonb) RETURNING %s", t.sql(), names, names, t.sql(), answer),
		string(c.body))
}

func (c call) update(ctx context.Context, tx pgx.Tx, t table) (int, []byte, error) {
	names, err := c.fields(t, true)
	if err != nil {
		return 0, nil, err
	}
	answer, _ := t.answerColumns("")
	return c.change(ctx, tx, t, http.StatusOK, "update",
		fmt.Sprintf("UPDATE %s SET (%s) = (SELECT %s FROM jsonb_populate_record(NULL::%s, $1::text::jsonb)) WHERE %s = %s RETURNING %s",
			t.sql(), names, names, t.sql(), t.key.sql(), parameter(2, t.key), answer),
		string(c.body), c.key)
}

func (c call) remove(ctx context.Context, tx pgx.Tx, t table) (int, []byte, error) {
	status, _, err := c.change(ctx, tx, t, http.StatusNoContent, "delete",
		"DELETE FROM "+t.sql()+" WHERE "+t.key.sql()+" = "+parameter(1, t.key)+" RETURNING "+t.key.sql(), c.key)
	return status, nil, err
}

// change runs one write and records who made it in the same transaction.
func (c call) change(ctx context.Context, tx pgx.Tx, t table, status int, action, sql string, values ...any) (int, []byte, error) {
	var row, key string
	err := tx.QueryRow(ctx, "WITH r AS ("+sql+") SELECT row_to_json(r)::text, r."+t.key.sql()+"::text FROM r", values...).Scan(&row, &key)
	status, body, err := bounded(status, row, err)
	if err != nil {
		return 0, nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO gc_meta.change (caller, client, action, relation, row_key) VALUES ($1, $2, $3, $4, $5)`,
		c.principal(), c.caller.ClientID, action, t.name, key)
	return status, body, err
}
