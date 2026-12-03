package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

var discard = slog.New(slog.DiscardHandler)

// serveFixture serves f's records, as after a first poll.
func serveFixture(t *testing.T, f *fixture) (*httptest.Server, *store) {
	t.Helper()
	st := newStore()
	st.source = "test"
	st.addObject("audit-standard", "records/ns/rel/2026/12/02/020000-a.jsonl", f.buf.Bytes())
	st.setReady()
	srv := httptest.NewServer(newServer(st).routes())
	t.Cleanup(srv.Close)
	return srv, st
}

func get(t *testing.T, url string) (int, http.Header, []byte) {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func events(t *testing.T, srv *httptest.Server, query string) []map[string]any {
	t.Helper()
	status, _, body := get(t, srv.URL+"/api/events?"+query)
	if status != http.StatusOK {
		t.Fatalf("events?%s: %d %s", query, status, body)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func byAuditID(rows []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, r := range rows {
		out[r["audit_id"].(string)] = r
	}
	return out
}

var rowKeys = []string{
	"audit_id", "logged_at", "type", "outcome", "component", "user_id", "owner_id", "agent_actor_id", "agent_spiffe_id",
	"definition", "tool", "server", "operation_id", "run", "session_id", "bucket", "summary",
}

func TestEventsRowsHaveEveryKeyNewestFirst(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	rows := events(t, srv, "")
	if len(rows) < 15 {
		t.Fatalf("got %d rows, want every record", len(rows))
	}
	for _, r := range rows {
		var keys []string
		for k, v := range r {
			if _, ok := v.(string); !ok {
				t.Fatalf("row %v: %s is %T, want a string", r["audit_id"], k, v)
			}
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := slices.Sorted(slices.Values(rowKeys))
		if !slices.Equal(keys, want) {
			t.Fatalf("row keys = %v, want %v", keys, want)
		}
	}
	for i := 1; i < len(rows); i++ {
		if rows[i-1]["logged_at"].(string) < rows[i]["logged_at"].(string) {
			t.Fatalf("rows are not newest first at %d: %v then %v", i, rows[i-1]["logged_at"], rows[i]["logged_at"])
		}
	}
	dec := byAuditID(rows)[f.denied]
	if dec["summary"] != "repo-reviewer was refused github.merge_pull_request (denied)" || dec["definition"] != "repo-reviewer" ||
		dec["run"] != "R2" || dec["operation_id"] != "op-denied" || dec["user_id"] != "u-alice" || dec["bucket"] != "audit-standard" {
		t.Fatalf("denied decision row = %v", dec)
	}
}

func TestEventsAttributeAndFilterBySession(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	all := byAuditID(events(t, srv, "session=All"))
	if len(all) != len(byAuditID(events(t, srv, ""))) {
		t.Fatal("session=All filtered rows")
	}
	// The gateway record names no session: the walk from it reaches bs_1.
	// The ownership check names host session host-main, which bs_1 opened.
	for _, id := range []string{f.gateway, f.allowed, f.denied, f.reviewerReg, f.d1, f.ownership} {
		if got := all[id]["session_id"]; got != "bs_1" {
			t.Fatalf("record %s (%s) session_id = %q, want bs_1", id, all[id]["type"], got)
		}
	}
	if gw := all[f.gateway]; gw["agent_spiffe_id"] != spiffe("ag_rev") || gw["definition"] != "repo-reviewer" || gw["tool"] != "github.pull_request_read" {
		t.Fatalf("gateway row = %v", gw)
	}
	for _, r := range all {
		if r["type"] == "mecatl_tool_dispatch" || r["type"] == "mecatl_tool_outcome" || r["type"] == "mecatl_id_jag" {
			if r["session_id"] != "bs_1" || r["operation_id"] != "op-allowed" {
				t.Fatalf("per-call row = %v, want bs_1 and op-allowed", r)
			}
		}
	}
	if all["rec_k8s_api"]["session_id"] != "" {
		t.Fatalf("API request attributed to %q, want none", all["rec_k8s_api"]["session_id"])
	}

	bs1 := byAuditID(events(t, srv, "session=bs_1"))
	if _, ok := bs1[f.bobDecision]; ok || bs1[f.gateway] == nil || bs1[f.ownership] == nil {
		t.Fatalf("session=bs_1 rows wrong: has bob %v, gateway %v", ok, bs1[f.gateway] != nil)
	}
	for _, r := range bs1 {
		if r["session_id"] != "bs_1" {
			t.Fatalf("session=bs_1 returned %v", r)
		}
	}
	denied := events(t, srv, "outcome=denied")
	if len(denied) != 1 || denied[0]["audit_id"] != f.denied {
		t.Fatalf("outcome=denied = %v", denied)
	}
	// from and to bound logged_at, inclusive: the denied decision's instant.
	at, err := time.Parse(time.RFC3339, all[f.denied]["logged_at"].(string))
	if err != nil {
		t.Fatal(err)
	}
	ms := strconv.FormatInt(at.UnixMilli(), 10)
	if got := events(t, srv, "from="+ms+"&to="+ms); len(got) != 1 || got[0]["audit_id"] != f.denied {
		t.Fatalf("from=to=%s = %v", ms, got)
	}
	if status, _, _ := get(t, srv.URL+"/api/events?from=yesterday"); status != http.StatusBadRequest {
		t.Fatalf("bad from: %d, want 400", status)
	}
}

func TestSessionsNewestFirst(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	_, _, body := get(t, srv.URL+"/api/sessions")
	var got []map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["session_id"] != "bs_2" || got[1]["session_id"] != "bs_1" {
		t.Fatalf("sessions = %v", got)
	}
	s := got[1]
	if s["host_session_id"] != "host-main" || s["user_id"] != "u-alice" || s["owner_id"] != "alice-204" || s["opened_at"] == "" || s["records"].(float64) < 10 {
		t.Fatalf("bs_1 = %v", s)
	}
}

func TestLineageIsTheWalkersTrail(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	status, _, body := get(t, srv.URL+"/api/lineage?operation-id=op-allowed")
	if status != http.StatusOK {
		t.Fatalf("lineage: %d %s", status, body)
	}
	x := lineage.NewIndex()
	if err := x.Read(bytes.NewReader(f.buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	want, err := x.Trace(lineage.Start{OperationID: "op-allowed"})
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.MarshalIndent(want, "", "  ")
	if string(body) != string(wantJSON)+"\n" {
		t.Fatalf("trail =\n%s\nwant\n%s", body, wantJSON)
	}
	if !want.Complete || want.Decision != f.allowed {
		t.Fatalf("fixture trail = %+v, want complete from %s", want, f.allowed)
	}
	for q, code := range map[string]int{
		"":                          http.StatusBadRequest,
		"record=a&operation-id=b":   http.StatusBadRequest,
		"record=rec_nope":           http.StatusNotFound,
		"gateway-token-jti=gw-1":    http.StatusOK,
		"record=" + f.gateway:       http.StatusOK,
		"agent=" + spiffe("ag_rev"): http.StatusOK,
	} {
		if status, _, body := get(t, srv.URL+"/api/lineage?"+q); status != code {
			t.Fatalf("lineage?%s: %d %s, want %d", q, status, body, code)
		}
	}
}

func TestTrailPages(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	page := func(q string) string {
		t.Helper()
		status, h, body := get(t, srv.URL+"/trail?"+q)
		if status != http.StatusOK {
			t.Fatalf("trail?%s: %d %s", q, status, body)
		}
		if !strings.HasPrefix(h.Get("Content-Type"), "text/html") || h.Get("Content-Security-Policy") == "" {
			t.Fatalf("trail?%s headers = %v", q, h)
		}
		return string(body)
	}
	want := func(name, body string, has []string, not []string) {
		t.Helper()
		for _, s := range has {
			if !strings.Contains(body, s) {
				t.Errorf("%s page lacks %q", name, s)
			}
		}
		for _, s := range not {
			if strings.Contains(body, s) {
				t.Errorf("%s page has %q", name, s)
			}
		}
	}

	allowed := page("operation-id=op-allowed")
	want("allowed", allowed, []string{
		"github.pull_request_read", "ALLOWED by broker", "Chain complete", "repo-reviewer", "acting agent", "root agent",
		"u-alice", "Broker session bs_1", "delegation D1", "run R1 → run R2", "reported:mecak8s", "gateway token gw-1",
		f.gateway, f.allowed, f.open, "mecatl_tool_dispatch", "mecatl_id_jag", "op-denied", // the session's other call, left
	}, []string{"Chain incomplete", "Call refused"})

	denied := page("operation-id=op-denied")
	want("denied", denied, []string{
		"github.merge_pull_request", "DENIED by broker", "Call refused", "reason: denied", "no gateway token referenced",
		"No ID-JAG, dispatch, outcome, or gateway record names this operation.", f.denied,
	}, []string{"Chain complete"})

	orphan := page("operation-id=op-orphan")
	want("orphan", orphan, []string{"Chain incomplete", "rec_missing", "unresolved", "no record has this AuditID"}, []string{"Chain complete"})

	// Data is escaped.
	bob := page("operation-id=op-bob")
	want("bob", bob, []string{"&lt;script&gt;alert(1)&lt;/script&gt;"}, []string{"<script>"})

	// Other starts render too; a gateway record leads to its decision.
	want("gateway", page("record="+f.gateway), []string{"ALLOWED by broker", "Chain complete"}, nil)

	for q, code := range map[string]int{"": http.StatusBadRequest, "operation-id=op-none": http.StatusNotFound, "record=rec_nope": http.StatusNotFound} {
		if status, _, _ := get(t, srv.URL+"/trail?"+q); status != code {
			t.Fatalf("trail?%s: %d, want %d", q, status, code)
		}
	}
}

func TestIndexRedirectsToTheLatestCall(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	status, h, _ := get(t, srv.URL+"/")
	if status != http.StatusFound || h.Get("Location") != "/trail?operation-id=op-bob" {
		t.Fatalf("/ = %d to %q", status, h.Get("Location"))
	}
	empty := httptest.NewServer(newServer(newStore()).routes())
	defer empty.Close()
	if status, _, body := get(t, empty.URL+"/"); status != http.StatusOK || !strings.Contains(string(body), "No sessions yet") {
		t.Fatalf("empty / = %d %s", status, body)
	}
}

func TestHealthzWaitsForTheFirstPoll(t *testing.T) {
	st := newStore()
	srv := httptest.NewServer(newServer(st).routes())
	defer srv.Close()
	if status, _, _ := get(t, srv.URL+"/healthz"); status != http.StatusServiceUnavailable {
		t.Fatalf("healthz before poll = %d, want 503", status)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polled := make(chan struct{})
	go pollLoop(ctx, func(context.Context) error { close(polled); return nil }, 0, st, discard)
	<-polled
	deadline := time.Now().Add(5 * time.Second)
	for !st.isReady() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if status, _, body := get(t, srv.URL+"/healthz"); status != http.StatusOK || string(body) != "ok" {
		t.Fatalf("healthz after poll = %d %q", status, body)
	}
}
