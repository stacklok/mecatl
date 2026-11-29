package apiaudit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/toolhive-core/audit"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// secret is a stand-in credential value no record may hold.
const secret = "planted-credential-value"

var owner = &session.Principal{Issuer: "https://idp.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser}

// token returns an unsigned JWT with claims, as an already-verified bearer.
func token(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(b) + "." + secret
}

// diagLog records diagnostics.
type diagLog struct {
	mu   sync.Mutex
	msgs []string
}

func (d *diagLog) Log(_ context.Context, _ port.Level, msg string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var b strings.Builder
	b.WriteString(msg)
	for _, a := range args {
		b.WriteString(" ")
		b.WriteString(strings.TrimSpace(strings.ReplaceAll(toString(a), "\n", " ")))
	}
	d.msgs = append(d.msgs, b.String())
}

func (d *diagLog) With(...any) port.Diagnostics { return d }

func (d *diagLog) all() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.msgs...)
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// lockedBuffer is a destination safe to read while the queue writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

// newRecorder returns a recorder writing through the broker's real sink.
func newRecorder(t *testing.T) (*Recorder, *lockedBuffer, *diagLog) {
	t.Helper()
	buf := &lockedBuffer{}
	diag := &diagLog{}
	r := New(auditsink.New(buf, auditsink.Origin{}), Origin{Replica: "pod-1", Deployment: "https://mecatl.example.com"}, diag)
	return r, buf, diag
}

// written closes r, so every queued event is written, and returns the lines.
func written(t *testing.T, r *Recorder, buf *lockedBuffer) []map[string]any {
	t.Helper()
	r.Close(t.Context())
	return buf.lines(t)
}

func extra(t *testing.T, line map[string]any) map[string]any {
	t.Helper()
	meta, _ := line["metadata"].(map[string]any)
	e, _ := meta["extra"].(map[string]any)
	if e == nil {
		t.Fatalf("no metadata.extra in %v", line)
	}
	return e
}

func TestAnAdmittedRequestNamesItsCallerVerified(t *testing.T) {
	r, buf, _ := newRecorder(t)
	bearer := token(t, map[string]any{"iss": "https://as1.example.com", "sub": "u-alice-91", "client_id": "mecatui"})
	id := r.APIRequest(Request{
		Transport: "grpc", Method: "/mecatl.v1.Harness/CreateSession", Peer: "10.0.0.7:5123",
		Outcome: audit.OutcomeSuccess, Owner: owner, Token: TokenIdentityOf(bearer),
	})
	lines := written(t, r, buf)
	if len(lines) != 1 {
		t.Fatalf("%d lines, want 1", len(lines))
	}
	l := lines[0]
	if l["audit_id"] != id || l["type"] != TypeAPIRequest || l["outcome"] != audit.OutcomeSuccess || l["component"] != Component {
		t.Fatalf("event = %v, want %s admitted by %s with AuditID %s", l, TypeAPIRequest, Component, id)
	}
	subjects, _ := l["subjects"].(map[string]any)
	want := map[string]string{
		"owner_iss": owner.Issuer, "owner_id": owner.Subject,
		"user_iss": "https://as1.example.com", "user_id": "u-alice-91",
		"user_client_id": "mecatui", "user_client_iss": "https://as1.example.com",
	}
	e := extra(t, l)
	provenance, _ := e[auditsink.ExtraProvenance].(map[string]any)
	for k, v := range want {
		if subjects[k] != v || provenance[k] != "verified" {
			t.Errorf("subject %s = %v (%v), want %q verified", k, subjects[k], provenance[k], v)
		}
	}
	if len(subjects) != len(want) {
		t.Errorf("subjects = %v, want only %v", subjects, want)
	}
	if e[auditsink.ExtraProfile] != auditsink.Profile || e[auditsink.ExtraClock] != Component ||
		e[auditsink.ExtraReplica] != "pod-1" || e[auditsink.ExtraDeployment] != "https://mecatl.example.com" {
		t.Errorf("extra = %v", e)
	}
	if _, ok := e[auditsink.ExtraTrustDomain]; ok {
		t.Errorf("mecak8s recorded a trust domain: %v", e)
	}
	source, _ := l["source"].(map[string]any)
	if source["type"] != audit.SourceTypeNetwork || source["value"] != "10.0.0.7:5123" {
		t.Errorf("source = %v, want the peer", source)
	}
	target, _ := l["target"].(map[string]any)
	if target["type"] != "api" || target["method"] != "/mecatl.v1.Harness/CreateSession" || len(target) != 2 {
		t.Errorf("target = %v", target)
	}
	if strings.Contains(mustJSON(t, lines), secret) {
		t.Fatal("a record holds the token")
	}
}

func TestARefusedRequestNamesNoOne(t *testing.T) {
	r, buf, _ := newRecorder(t)
	r.APIRequest(Request{Transport: "http", Method: "POST", Path: "/v1/sessions", Peer: "10.0.0.8:1", Outcome: audit.OutcomeDenied, Code: "bearer_rejected"})
	lines := written(t, r, buf)
	if len(lines) != 1 || lines[0]["outcome"] != audit.OutcomeDenied {
		t.Fatalf("lines = %v, want one denied request", lines)
	}
	if s, ok := lines[0]["subjects"].(map[string]any); ok && len(s) != 0 {
		t.Errorf("a refused request names %v", s)
	}
	provenance, _ := extra(t, lines[0])[auditsink.ExtraProvenance].(map[string]any)
	for _, k := range subjectKeys[TypeAPIRequest] {
		if provenance[k] != "unavailable" {
			t.Errorf("provenance %s = %v, want unavailable", k, provenance[k])
		}
	}
	target, _ := lines[0]["target"].(map[string]any)
	if target["method"] != "POST" || target["endpoint"] != "/v1/sessions" {
		t.Errorf("target = %v", target)
	}
	data, _ := lines[0]["data"].(map[string]any)
	if data["version"] != TypeAPIRequest+"/1" || data["code"] != "bearer_rejected" || data["transport"] != "http" {
		t.Errorf("data = %v", data)
	}
}

func TestOutcomesOutsideTheSetAreNotWritten(t *testing.T) {
	r, buf, diag := newRecorder(t)
	if id := r.APIRequest(Request{Outcome: audit.OutcomeFailure}); id != "" {
		t.Fatalf("APIRequest with outcome failure = %q, want no record", id)
	}
	if lines := written(t, r, buf); len(lines) != 0 {
		t.Fatalf("written %v", lines)
	}
	if msgs := diag.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "not one of") {
		t.Fatalf("diagnostics = %q, want the refused outcome reported", msgs)
	}
}

func TestAnOwnershipCheckReferencesItsRequest(t *testing.T) {
	r, buf, _ := newRecorder(t)
	req := r.APIRequest(Request{Transport: "grpc", Method: "/m", Outcome: audit.OutcomeSuccess, Owner: owner})
	ctx := WithRequest(session.WithPrincipal(t.Context(), owner), req)
	r.SessionOwnership(ctx, "sess-1", true)
	r.SessionOwnership(ctx, "sess-2", false)
	// The harness's own work serves no request: nothing is recorded.
	r.SessionOwnership(session.WithPrincipal(t.Context(), owner), "sess-3", true)
	lines := written(t, r, buf)
	if len(lines) != 3 {
		t.Fatalf("%d lines, want the request and two checks", len(lines))
	}
	for i, want := range []struct{ session, outcome string }{{"sess-1", audit.OutcomeSuccess}, {"sess-2", audit.OutcomeDenied}} {
		l := lines[i+1]
		target, _ := l["target"].(map[string]any)
		data, _ := l["data"].(map[string]any)
		subjects, _ := l["subjects"].(map[string]any)
		if l["type"] != TypeSessionOwnership || l["outcome"] != want.outcome || target["type"] != "session" || target["name"] != want.session ||
			data["api_request"] != req || subjects["owner_id"] != owner.Subject || len(subjects) != 2 {
			t.Errorf("check %d = %v, want %s %s referencing %s", i, l, want.session, want.outcome, req)
		}
	}
}

// TestTheProfileMatchesTheBrokers pins that mecak8s's events name the
// profile and its keys as the broker's sink does, so one reader reads both.
func TestTheProfileMatchesTheBrokers(t *testing.T) {
	for _, c := range [][2]string{
		{profile, auditsink.Profile}, {extraProfile, auditsink.ExtraProfile}, {extraProvenance, auditsink.ExtraProvenance},
		{extraOccurredAt, auditsink.ExtraOccurredAt}, {extraClock, auditsink.ExtraClock},
		{extraReplica, auditsink.ExtraReplica}, {extraDeployment, auditsink.ExtraDeployment},
	} {
		if c[0] != c[1] {
			t.Errorf("mecak8s writes %q where the broker writes %q", c[0], c[1])
		}
	}
}

func TestANilRecorderRecordsNothing(t *testing.T) {
	var r *Recorder
	if id := r.APIRequest(Request{Outcome: audit.OutcomeSuccess}); id != "" {
		t.Fatalf("nil recorder returned %q", id)
	}
	r.SessionOwnership(WithRequest(t.Context(), "rec_x"), "s", true)
	r.Close(t.Context())
}

func TestCallerChosenTargetsAreBounded(t *testing.T) {
	r, buf, _ := newRecorder(t)
	r.APIRequest(Request{Transport: "http", Method: "GET", Path: "/" + strings.Repeat("é", 600) + "\xff", Outcome: audit.OutcomeDenied, Code: "bearer_rejected"})
	lines := written(t, r, buf)
	target, _ := lines[0]["target"].(map[string]any)
	path, _ := target["endpoint"].(string)
	if len(path) > maxTargetBytes+len("…") || !strings.HasSuffix(path, "…") || strings.Contains(path, "�") {
		t.Fatalf("path of %d bytes = %q, want at most %d, cut on a rune", len(path), path, maxTargetBytes)
	}
}

func TestTokenIdentityOfReadsOnlyAJWT(t *testing.T) {
	got := TokenIdentityOf(token(t, map[string]any{"iss": "i", "sub": "s", "client_id": 7}))
	if got != (TokenIdentity{Issuer: "i", Subject: "s"}) {
		t.Fatalf("TokenIdentityOf = %+v, want a non-string client_id left out", got)
	}
	for _, opaque := range []string{"", "opaque-token", "a.b", "a.!!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("[]")) + ".c"} {
		if got := TokenIdentityOf(opaque); got != (TokenIdentity{}) {
			t.Errorf("TokenIdentityOf(%q) = %+v, want zero", opaque, got)
		}
	}
}

// blockingWriter holds every write until release is closed.
type blockingWriter struct {
	release chan struct{}
	mu      sync.Mutex
	n       int
}

func (w *blockingWriter) AppendEvent(ctx context.Context, _ *audit.AuditEvent) error {
	select {
	case <-w.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	w.mu.Lock()
	w.n++
	w.mu.Unlock()
	return nil
}

func TestARequestNeverWaitsOnTheDestination(t *testing.T) {
	w := &blockingWriter{release: make(chan struct{})}
	diag := &diagLog{}
	r := New(w, Origin{}, diag)
	done := make(chan struct{})
	go func() {
		// One being written, maxQueued waiting, and one dropped.
		for range maxQueued + 2 {
			r.APIRequest(Request{Outcome: audit.OutcomeSuccess})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("recording waited on a stalled destination")
	}
	if msgs := diag.all(); len(msgs) < 1 || !strings.Contains(msgs[len(msgs)-1], errQueueFull.Error()) {
		t.Fatalf("diagnostics = %q, want the dropped event reported", msgs)
	}
	close(w.release)
	r.Close(t.Context())
	if w.n < maxQueued {
		t.Fatalf("%d written, want the queued ones", w.n)
	}
}

func TestCloseReportsWhatItCouldNotWrite(t *testing.T) {
	w := &blockingWriter{release: make(chan struct{})}
	diag := &diagLog{}
	r := New(w, Origin{}, diag)
	r.APIRequest(Request{Outcome: audit.OutcomeSuccess})
	r.APIRequest(Request{Outcome: audit.OutcomeSuccess})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.Close(ctx)
	close(w.release)
	if msgs := diag.all(); !strings.Contains(strings.Join(msgs, "\n"), errQueueClosed.Error()) {
		t.Fatalf("diagnostics = %q, want the unwritten event reported", msgs)
	}
	r.APIRequest(Request{Outcome: audit.OutcomeSuccess})
	if msgs := diag.all(); !strings.Contains(msgs[len(msgs)-1], errQueueClosed.Error()) {
		t.Fatalf("an event after Close = %q, want reported", msgs[len(msgs)-1])
	}
}

// failingWriter refuses every event.
type failingWriter struct{}

func (failingWriter) AppendEvent(context.Context, *audit.AuditEvent) error {
	return errors.New("disk full")
}

func TestAFailedWriteIsReportedWithoutItsContent(t *testing.T) {
	diag := &diagLog{}
	r := New(failingWriter{}, Origin{}, diag)
	id := r.APIRequest(Request{Transport: "http", Method: "GET", Path: "/v1/sessions/private-title", Outcome: audit.OutcomeSuccess, Owner: owner})
	r.Close(t.Context())
	msgs := strings.Join(diag.all(), "\n")
	if !strings.Contains(msgs, id) || !strings.Contains(msgs, "disk full") {
		t.Fatalf("diagnostics = %q, want the failed write reported by AuditID", msgs)
	}
	if strings.Contains(msgs, "private-title") || strings.Contains(msgs, owner.Subject) {
		t.Fatalf("diagnostics = %q hold the event's content", msgs)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
