package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoreeCloud/database/internal/serve"
	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"
)

// Scopes that Identity issues for this service. The founder approved them on
// December 22, 2026.
const (
	ReadScope  = "database.rows.read"
	WriteScope = "database.rows.write"
)

const (
	maxBody        = 1 << 20
	maxAnswer      = 4 << 20
	requestTimeout = 10 * time.Second
)

type project struct {
	name    string
	clients map[string]accesstoken.CallerType
	limits  map[string]*rate.Limiter
	pool    *pgxpool.Pool
	people  people
	bulks   chan struct{}
}

// Server answers /v1/PROJECT/TABLE and /v1/PROJECT/TABLE/KEY.
type Server struct {
	verify   func(ctx context.Context, token, scope string) (accesstoken.Principal, error)
	projects map[string]*project
	log      *slog.Logger
}

// refusal is an answer that reveals nothing about the engine. Reason goes only
// to the operator's log.
type refusal struct {
	status       int
	code, reason string
}

func (r *refusal) Error() string { return r.code }

func refuse(status int, code, reason string) error { return &refusal{status, code, reason} }

// missing is one answer for a project, table or row that does not exist and for
// one that this caller may not know about.
func missing(reason string) error { return refuse(http.StatusNotFound, "not_found", reason) }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	begin := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")

	seen := &request{}
	status, body, err := s.answer(ctx, w, r, seen)
	if err != nil {
		h.Del("ETag")
	}
	reason := ""
	if err != nil {
		answer := translate(err)
		status, reason = answer.status, answer.reason
		if answer.code == accesstoken.InvalidToken || answer.code == accesstoken.InsufficientScope {
			h.Set("WWW-Authenticate", `Bearer error="`+answer.code+`"`)
		}
		// Identity's module reports its own limits as busy.
		if status == http.StatusTooManyRequests || reason == "busy" {
			h.Set("Retry-After", "1")
		}
		body, _ = json.Marshal(map[string]map[string]string{"error": {"code": answer.code}})
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
	// Never log a token, a filter, a row or a person.
	entry := []any{"method", r.Method, "project", seen.project, "table", seen.table, "client", seen.client,
		"status", status, "reason", reason, "ms", time.Since(begin).Milliseconds()}
	if seen.rows > 0 {
		entry = append(entry, "rows", seen.rows, "refused", seen.refused)
	}
	s.log.Info("request", entry...)
}

// request is what the log may name. Each part is set only once it is verified.
type request struct {
	project, table, client string
	rows, refused          int // Of a list of changes.
}

func (s *Server) answer(ctx context.Context, w http.ResponseWriter, r *http.Request, seen *request) (status int, body []byte, err error) {
	scope := WriteScope
	switch r.Method {
	case http.MethodGet:
		scope = ReadScope
	case http.MethodPost, http.MethodPatch, http.MethodDelete:
	default:
		w.Header().Set("Allow", "GET, POST, PATCH, DELETE")
		return 0, nil, refuse(http.StatusMethodNotAllowed, "method_not_allowed", "method")
	}
	token, ok := serve.Bearer(r)
	if !ok {
		return 0, nil, refuse(http.StatusUnauthorized, accesstoken.InvalidToken, "no_token")
	}
	caller, err := s.verify(ctx, token, scope)
	if err != nil {
		return 0, nil, err
	}
	seen.client = caller.ClientID

	parts := splitPath(r.URL)
	if parts == nil {
		return 0, nil, missing("path")
	}
	p := s.projects[parts[0]]
	if p == nil {
		return 0, nil, missing("project")
	}
	if kind, listed := p.clients[caller.ClientID]; !listed || kind != caller.CallerType || caller.Intermediary {
		return 0, nil, missing("client_not_allowed")
	}
	seen.project = p.name
	if !p.limits[caller.ClientID].Allow() {
		return 0, nil, refuse(http.StatusTooManyRequests, "too_many_requests", "app_limit")
	}
	c := call{caller: caller}
	if len(parts) == 3 {
		c.key, c.keyed = parts[2], true
	}
	if c.query, err = parseQuery(r.URL.RawQuery); err != nil {
		return 0, nil, err
	}
	if c.version, err = expectedVersion(r.Header.Values("If-Match"), c.keyed && (r.Method == http.MethodPatch || r.Method == http.MethodDelete)); err != nil {
		return 0, nil, err
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		if c.body, err = readObject(w, r); err != nil {
			return 0, nil, err
		}
	}
	if r.Method == http.MethodPost && !c.keyed && isList(c.body) {
		if len(c.query) > 0 {
			return 0, nil, badQuery("query_on_write")
		}
		body, err = s.bulk(ctx, p, c, parts[1], seen)
		return http.StatusOK, body, err
	}
	status, body, whole, err := p.transact(ctx, c, r.Method, parts[1], seen)
	if err != nil {
		return 0, nil, err
	}
	if whole {
		w.Header().Set("ETag", `"`+version(body)+`"`)
	}
	return status, body, nil
}

// transact runs one request, or one change of a list, in its own transaction.
func (p *project) transact(ctx context.Context, c call, method, name string, seen *request) (status int, body []byte, whole bool, err error) {
	mode := pgx.ReadWrite
	if method == http.MethodGet {
		mode = pgx.ReadOnly
	}
	err = pgx.BeginTxFunc(ctx, p.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: mode}, func(tx pgx.Tx) error {
		// These settings end with the transaction, so a pooled connection never
		// carries one caller into the next request. An issuer has no '#'.
		if _, err := tx.Exec(ctx, `SELECT set_config('gc.caller', $1, true), set_config('gc.client', $2, true),
			set_config('gc.caller_type', $3, true), set_config('statement_timeout', '5s', true)`,
			c.principal(), c.caller.ClientID, string(c.caller.CallerType)); err != nil {
			return err
		}
		t, err := describeTable(ctx, tx, name)
		if err != nil {
			return err
		}
		seen.table = t.name
		status, body, whole, err = c.run(ctx, tx, method, t)
		return err
	})
	return status, body, whole, err
}

// splitPath returns project, table and an optional key, or nil. It splits before
// decoding, so a key may hold an encoded slash.
func splitPath(u *url.URL) []string {
	path, versioned := strings.CutPrefix(u.EscapedPath(), "/v1/")
	parts := strings.Split(path, "/")
	if !versioned || len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	for i, part := range parts {
		value, err := url.PathUnescape(part)
		if err != nil || value == "" {
			return nil
		}
		parts[i] = value
	}
	return parts
}

// expectedVersion reads If-Match. A change must name the version it is based on,
// or "*" to replace whatever is there on purpose.
func expectedVersion(headers []string, required bool) (string, error) {
	if len(headers) == 0 {
		if required {
			return "", refuse(http.StatusPreconditionRequired, "version_required", "no_if_match")
		}
		return "", nil
	}
	if !required || len(headers) > 1 {
		return "", refuse(http.StatusBadRequest, "invalid_version", "if_match")
	}
	return parseVersion(headers[0])
}

func parseVersion(text string) (string, error) {
	if text == "*" {
		return "*", nil
	}
	tag, opened := strings.CutPrefix(text, `"`)
	tag, closed := strings.CutSuffix(tag, `"`)
	if !opened || !closed || len(tag) != 2*sha256.Size || strings.Trim(tag, "0123456789abcdef") != "" {
		return "", refuse(http.StatusBadRequest, "invalid_version", "if_match")
	}
	return tag, nil
}

func readObject(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
		return nil, refuse(http.StatusUnsupportedMediaType, "unsupported_media_type", "content_type")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		return nil, refuse(http.StatusRequestEntityTooLarge, "body_too_large", "body")
	}
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "invalid_body", "body")
	}
	return raw, nil
}

// translate turns any failure into a fixed answer. An unknown failure becomes
// 500 or 503, never an acceptance and never engine text.
func translate(err error) *refusal {
	var known *refusal
	if errors.As(err, &known) {
		return known
	}
	var denied *accesstoken.Denied
	if errors.As(err, &denied) {
		return &refusal{denied.Status(), denied.Code, denied.Reason}
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return &refusal{http.StatusServiceUnavailable, accesstoken.Unavailable, "engine_or_timeout"}
	}
	class := pg.Code[:min(2, len(pg.Code))]
	switch {
	case pg.Code == "42501":
		return &refusal{http.StatusForbidden, "forbidden", pg.Code}
	case pg.Code == "42883": // The column's type has no such comparison.
		return &refusal{http.StatusBadRequest, "invalid_query", pg.Code}
	case pg.Code == "23505", pg.Code == "23503", pg.Code == "23P01":
		return &refusal{http.StatusConflict, "conflict", pg.Code}
	case class == "22", class == "23", pg.Code == "428C9":
		return &refusal{http.StatusUnprocessableEntity, "invalid_value", pg.Code}
	case class == "40", class == "53", class == "57", pg.Code == "55P03":
		return &refusal{http.StatusServiceUnavailable, accesstoken.Unavailable, pg.Code}
	}
	return &refusal{http.StatusInternalServerError, "internal", pg.Code}
}
