package main

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

//go:embed templates/*.html
var templateFS embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"prov":     provClass,
	"outcome":  outcomeClass,
	"trailURL": trailURL,
}).ParseFS(templateFS, "templates/*.html"))

type server struct {
	st *store
}

func newServer(st *store) *server { return &server{st: st} }

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /api/sessions", s.sessions)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/lineage", s.lineage)
	mux.HandleFunc("GET /trail", s.trail)
	mux.HandleFunc("GET /{$}", s.index)
	return mux
}

func (s *server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if !s.st.isReady() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready: the first poll has not completed\n"))
		return
	}
	_, _ = w.Write([]byte("ok"))
}

func (s *server) sessions(w http.ResponseWriter, _ *http.Request) {
	s.st.mu.Lock()
	out := s.st.current().sessions
	s.st.mu.Unlock()
	writeJSON(w, http.StatusOK, nonNil(out))
}

// noFilter reports whether a session or outcome value means no filter, as a
// dashboard variable's "All" sends it.
func noFilter(v string) bool {
	switch v {
	case "", "All", "all", "$__all", "*":
		return true
	}
	return false
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	session, outcome := q.Get("session"), q.Get("outcome")
	from, errFrom := epochMillis(q.Get("from"))
	to, errTo := epochMillis(q.Get("to"))
	if errFrom != nil || errTo != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from and to are epoch milliseconds"})
		return
	}
	s.st.mu.Lock()
	rows := s.st.current().rows
	s.st.mu.Unlock()
	out := []row{}
	for _, rw := range rows {
		switch {
		case !noFilter(session) && rw.SessionID != session:
		case !noFilter(outcome) && rw.Outcome != outcome:
		case !from.IsZero() && rw.rec.LoggedAt.Before(from):
		case !to.IsZero() && rw.rec.LoggedAt.After(to):
		default:
			out = append(out, rw)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func epochMillis(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms), nil
}

// startOf returns the walk start the query names.
func startOf(q url.Values) lineage.Start {
	return lineage.Start{
		Record: q.Get("record"), OperationID: q.Get("operation-id"),
		GatewayTokenJTI: q.Get("gateway-token-jti"), Agent: q.Get("agent"),
	}
}

func (s *server) lineage(w http.ResponseWriter, r *http.Request) {
	start := startOf(r.URL.Query())
	if err := start.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.st.mu.Lock()
	trail, err := s.st.index.Trace(start)
	s.st.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	// As `mecak8s lineage` prints it.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(trail); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(buf.Bytes())
}

func (s *server) trail(w http.ResponseWriter, r *http.Request) {
	start := startOf(r.URL.Query())
	s.st.mu.Lock()
	h := s.headerOf(cmp.Or(start.OperationID, start.Record, start.GatewayTokenJTI, start.Agent))
	var p *trailPage
	err := start.Validate()
	if err == nil {
		p, err = s.st.trailPage(start)
	}
	s.st.mu.Unlock()
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case start.Validate() != nil:
			status = http.StatusBadRequest
		case errors.Is(err, lineage.ErrStart), errors.Is(err, errNoOperation):
			status = http.StatusNotFound
		}
		render(w, status, "error.html", errorPage{header: h, Message: err.Error()})
		return
	}
	p.header = h
	render(w, http.StatusOK, "trail.html", p)
}

// index redirects to the latest call's lineage, or lists the sessions.
func (s *server) index(w http.ResponseWriter, r *http.Request) {
	s.st.mu.Lock()
	v := s.st.current()
	latest := ""
	for _, rw := range v.rows {
		if rw.Type == typeDecision && rw.OperationID != "" {
			latest = rw.OperationID
			break
		}
	}
	p := indexPage{header: s.headerOf(""), Sessions: v.sessions}
	s.st.mu.Unlock()
	if latest != "" {
		http.Redirect(w, r, trailURL(latest), http.StatusFound)
		return
	}
	render(w, http.StatusOK, "index.html", p)
}

// header is what every page's top bar shows.
type header struct {
	Source, Query     string
	Records, Unparsed int
}

type indexPage struct {
	header
	Sessions []sessionRow
}

type errorPage struct {
	header
	Message string
}

// headerOf returns the top bar for query. The caller holds s.st.mu.
func (s *server) headerOf(query string) header {
	return header{Source: s.st.source, Query: query, Records: len(s.st.current().rows), Unparsed: s.st.unparsed}
}

func render(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, "template: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func trailURL(op string) string { return "/trail?operation-id=" + url.QueryEscape(op) }

// provClass is the badge class of a provenance mark.
func provClass(p string) string {
	switch {
	case p == "verified" || p == "credential-verified":
		return "ver"
	case strings.HasPrefix(p, "reported:"):
		return "rep"
	default:
		return "grey"
	}
}

// outcomeClass is the badge class of an outcome.
func outcomeClass(o string) string {
	switch o {
	case "success":
		return "ok"
	case "denied", "error", "failure":
		return "den"
	default:
		return "grey"
	}
}
