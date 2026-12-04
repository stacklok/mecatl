package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func get(t *testing.T, u string) (int, http.Header, []byte) {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(u)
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

	complete := `<span class="badge success">Complete</span>`
	allowed := page("operation-id=op-allowed")
	want("allowed", allowed, []string{
		"github.pull_request_read", `<span class="badge success">Allowed</span>`, complete, "Started repo-reviewer",
		"u-alice", "alice-204", "Broker session bs_1", "D1 · run R1 → run R2", "Reported by mecak8s", "gw-1",
		"Issued · the gateway served the call", f.gateway, f.allowed, f.open, "mecatl_tool_dispatch", "mecatl_id_jag",
		`href="/trail?operation-id=op-denied">Later call`, // the next call, across sessions
	}, []string{"Incomplete", "Refused call"})

	denied := page("operation-id=op-denied")
	want("denied", denied, []string{
		"github.merge_pull_request", `<span class="badge destructive">Denied</span>`, "Refused call, not reported complete",
		"Why refused", "the broker refused this call", "Not issued", f.denied,
	}, []string{complete})

	orphan := page("operation-id=op-orphan")
	want("orphan", orphan, []string{">Incomplete<", "Unknown parent", "rec_missing", "unresolved", "no record has this AuditID"}, []string{complete})

	// Data is escaped.
	bob := page("operation-id=op-bob")
	want("bob", bob, []string{"&lt;script&gt;alert(1)&lt;/script&gt;"}, []string{"<script>"})

	// Other starts render too; a gateway record leads to its decision.
	want("gateway", page("record="+f.gateway), []string{"github.pull_request_read", complete}, nil)

	for q, code := range map[string]int{"": http.StatusBadRequest, "operation-id=op-none": http.StatusNotFound, "record=rec_nope": http.StatusNotFound} {
		if status, _, _ := get(t, srv.URL+"/trail?"+q); status != code {
			t.Fatalf("trail?%s: %d, want %d", q, status, code)
		}
	}
}

func TestCallsList(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	page := func(q string) string {
		t.Helper()
		status, _, body := get(t, srv.URL+"/"+q)
		if status != http.StatusOK {
			t.Fatalf("/%s: %d %s", q, status, body)
		}
		return string(body)
	}
	rowsOf := func(body string) int { return strings.Count(body, "aria-label=\"Who made this call\">") }

	flat := page("?view=flat")
	if n := rowsOf(flat); n != 6 {
		t.Fatalf("flat lists %d calls, want 6", n)
	}
	// Newest first; the helper is named for its parent; a tool listing is
	// labelled as one.
	if strings.Index(flat, "&lt;script&gt;") > strings.Index(flat, "github.merge_pull_request") || !strings.Contains(flat, "helper of main") || !strings.Contains(flat, "Listed github tools") {
		t.Fatalf("flat = %s", flat)
	}
	if strings.Contains(flat, `class="sheet"`) {
		t.Fatal("flat opens a sheet with no call selected")
	}
	for q, want := range map[string]int{
		"decision=denied":                            1,
		"decision=success":                           5,
		"session=bs_2":                               2,
		"tool=github.merge_pull_request":             1,
		"agent=" + url.QueryEscape(spiffe("ag_rev")): 3,
		"q=op-orphan":                                1,
		"q=nothing-matches":                          0,
	} {
		if n := rowsOf(page("?view=flat&" + q)); n != want {
			t.Errorf("flat ?%s lists %d calls, want %d", q, n, want)
		}
		// The grouped view shows the same calls, tool listings folded.
		if q == "decision=success" {
			want--
		}
		if n := rowsOf(page("?" + q)); n != want {
			t.Errorf("grouped ?%s lists %d calls, want %d", q, n, want)
		}
	}
	if b := page("?q=nothing-matches"); !strings.Contains(b, "No calls match these filters.") {
		t.Errorf("no match = %s", b)
	}

	// A selected call opens its sheet; closing it keeps the filters.
	sheet := page("?decision=denied&view=flat&call=op-denied")
	for _, s := range []string{`class="sheet"`, "Refused call, not reported complete", "Started repo-reviewer", `href="/trail?operation-id=op-denied"`, `class="overlay" href="/?decision=denied&amp;view=flat"`, `<tr class="sel">`} {
		if !strings.Contains(sheet, s) {
			t.Errorf("sheet lacks %q", s)
		}
	}
	if b := page("?call=op-none"); !strings.Contains(b, "Call not found") {
		t.Errorf("unknown call = %s", b)
	}

	empty := httptest.NewServer(newServer(newStore()).routes())
	defer empty.Close()
	if status, _, body := get(t, empty.URL+"/"); status != http.StatusOK || !strings.Contains(string(body), "No calls yet.") {
		t.Fatalf("empty / = %d %s", status, body)
	}
}

func TestGroupedCalls(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	_, _, b := get(t, srv.URL+"/")
	body := string(b)
	at := func(s string) int {
		t.Helper()
		i := strings.Index(body, s)
		if i < 0 {
			t.Fatalf("grouped page lacks %q:\n%s", s, body)
		}
		return i
	}
	// Sessions newest first; in each, the main agent's run, then its helper's.
	bob, alice := at(`<span class="sname">host-bob</span>`), at(`<span class="sname">host-main</span>`)
	if bob > alice || alice > at(`title="R1"`) || at(`title="R1"`) > at("started by main") {
		t.Fatalf("grouped order:\n%s", body)
	}
	// Bob's two calls to one tool were made at once, with different arguments.
	for _, s := range []string{"2 calls made at once", "different arguments", "args aaaa1111", "args bbbb2222", `class="seg"`, `<a class="on" href="/">Grouped</a>`} {
		at(s)
	}
	// Main's tool listing folds into one line; it shows as a call on request.
	at("Listed github tools at 02:00:")
	if strings.Contains(body, `<span class="tool">Listed github tools</span>`) {
		t.Fatal("listing shown as a call by default")
	}
	_, _, b = get(t, srv.URL+"/?listings=1")
	if !strings.Contains(string(b), `<span class="tool">Listed github tools</span>`) {
		t.Fatalf("listings=1:\n%s", b)
	}
	// A filter keeps only sessions with matching calls; the view switch keeps
	// the filters.
	_, _, b = get(t, srv.URL+"/?session=bs_2")
	if strings.Contains(string(b), "host-main") || !strings.Contains(string(b), `href="/?session=bs_2&amp;view=flat">Flat`) {
		t.Fatalf("session=bs_2:\n%s", b)
	}
}

func TestSessionsAndAgentsPages(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	_, _, sessions := get(t, srv.URL+"/sessions")
	for _, s := range []string{`href="/?session=bs_1"`, `href="/?session=bs_2"`, "host-main", "Interactive", "alice-204"} {
		if !strings.Contains(string(sessions), s) {
			t.Errorf("sessions page lacks %q", s)
		}
	}
	_, _, agents := get(t, srv.URL+"/agents")
	for _, s := range []string{"repo-reviewer", `href="/?agent=` + url.QueryEscape(spiffe("ag_rev")) + `"`, "<td>main</td>"} {
		if !strings.Contains(string(agents), s) {
			t.Errorf("agents page lacks %q", s)
		}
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

func TestThemeSwitch(t *testing.T) {
	f := newFixture(t)
	srv, _ := serveFixture(t, f)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	set := func(q string) *http.Response {
		t.Helper()
		resp, err := c.Get(srv.URL + "/theme?" + q)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	resp := set("mode=light&back=" + url.QueryEscape("/sessions?x=1"))
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/sessions?x=1" {
		t.Fatalf("light = %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	ck := resp.Cookies()
	if len(ck) != 1 || ck[0].Value != "light" || !ck[0].HttpOnly {
		t.Fatalf("cookie = %v", ck)
	}

	// Pages render the chosen theme; an unknown value follows the browser.
	page := func(cookie string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/agents", nil)
		req.AddCookie(&http.Cookie{Name: themeCookie, Value: cookie})
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if b := page("dark"); !strings.Contains(b, `<html lang="en" class="dark">`) || !strings.Contains(b, `back=%2fagents">System`) {
		t.Errorf("dark page head = %.200s", b)
	}
	if b := page(`x"><script>`); !strings.Contains(b, `<html lang="en"><head>`) {
		t.Errorf("unknown theme head = %.200s", b)
	}

	if ck := set("mode=system").Cookies(); len(ck) != 1 || ck[0].MaxAge >= 0 {
		t.Fatalf("system cookie = %v", ck)
	}
	for _, back := range []string{"//evil.example", "/\\evil.example", "https://evil.example", ""} {
		if loc := set("mode=dark&back=" + url.QueryEscape(back)).Header.Get("Location"); loc != "/" {
			t.Errorf("back %q went to %q", back, loc)
		}
	}
	if resp := set("mode=blue"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("mode=blue = %d", resp.StatusCode)
	}
}
