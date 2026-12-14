package apiaudit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/toolhive-core/audit"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

var owner = &session.Principal{Issuer: "https://idp.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser}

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
	id := r.APIRequest(Request{
		Transport: "grpc", Method: "/mecatl.v1.Harness/CreateSession", Peer: "10.0.0.7:5123",
		Outcome: audit.OutcomeSuccess, Owner: owner,
		Token: TokenIdentity{Issuer: "https://as1.example.com", Subject: "u-alice-91", ClientID: "mecatui", ID: "at-1"},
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
	data, _ := l["data"].(map[string]any)
	ref, _ := data["access_token"].(map[string]any)
	if ref["iss"] != "https://as1.example.com" || ref["jti"] != "at-1" || len(ref) != 2 {
		t.Errorf("data.access_token = %v, want the token's (iss, jti)", data["access_token"])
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
	ctx := server.WithAuditRequest(session.WithPrincipal(t.Context(), owner), req)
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
		if l["type"] != TypeSessionOwnershipCheck || l["outcome"] != want.outcome || target["type"] != "session" || target["name"] != want.session ||
			data["api_request"] != req || subjects["owner_id"] != owner.Subject || len(subjects) != 2 {
			t.Errorf("check %d = %v, want %s %s referencing %s", i, l, want.session, want.outcome, req)
		}
	}
}

// TestADeletionNamesItsSessionAndCause pins that a deleted host session is
// recorded with its incarnation, kind, and cause, and with the API request
// that deleted it when one did; a sweep's delete serves no request.
func TestADeletionNamesItsSessionAndCause(t *testing.T) {
	r, buf, _ := newRecorder(t)
	req := r.APIRequest(Request{Transport: "http", Method: "POST", Outcome: audit.OutcomeSuccess, Owner: owner})
	r.SessionDeleted(server.WithAuditRequest(t.Context(), req), SessionDeletion{
		HostSessionID: "sess-1", Incarnation: "inc-1", Kind: "main", Owner: owner, Cause: DeletionOwner,
	})
	r.SessionDeleted(t.Context(), SessionDeletion{
		HostSessionID: "sched--1", Incarnation: "inc-2", Kind: "scheduled", Owner: owner, Cause: DeletionRetention, RetentionReason: "age",
	})
	lines := written(t, r, buf)
	if len(lines) != 3 {
		t.Fatalf("%d lines, want the request and two deletions", len(lines))
	}
	for i, want := range []map[string]any{
		{"version": TypeSessionDeleted + "/1", "incarnation": "inc-1", "kind": "main", "cause": DeletionOwner, "api_request": req},
		{"version": TypeSessionDeleted + "/1", "incarnation": "inc-2", "kind": "scheduled", "cause": DeletionRetention, "retention_reason": "age"},
	} {
		l := lines[i+1]
		target, _ := l["target"].(map[string]any)
		data, _ := l["data"].(map[string]any)
		subjects, _ := l["subjects"].(map[string]any)
		name := []string{"sess-1", "sched--1"}[i]
		// The owner comes from the stored session, not a token verified for
		// the deletion.
		if mark := extra(t, l)[auditsink.ExtraProvenance].(map[string]any)["owner_id"]; mark != string(ib.ProvenanceReportedByMecak8s) {
			t.Errorf("deletion %d owner provenance %v, want reported:mecak8s", i, mark)
		}
		if l["type"] != TypeSessionDeleted || l["outcome"] != audit.OutcomeSuccess || target["type"] != "session" || target["name"] != name ||
			subjects["owner_id"] != owner.Subject || len(data) != len(want) {
			t.Errorf("deletion %d = %v", i, l)
		}
		for k, v := range want {
			if data[k] != v {
				t.Errorf("deletion %d data[%s] = %v, want %v", i, k, data[k], v)
			}
		}
	}
}

func TestANilRecorderRecordsNothing(t *testing.T) {
	var r *Recorder
	if id := r.APIRequest(Request{Outcome: audit.OutcomeSuccess}); id != "" {
		t.Fatalf("nil recorder returned %q", id)
	}
	r.SessionOwnership(server.WithAuditRequest(t.Context(), "rec_x"), "s", true)
	r.SessionDeleted(t.Context(), SessionDeletion{HostSessionID: "s", Cause: DeletionOwner})
	r.Close(t.Context())
}

func TestCallerChosenTargetsAreBounded(t *testing.T) {
	r, buf, _ := newRecorder(t)
	r.APIRequest(Request{Transport: "http", Method: "GET", Path: "/" + strings.Repeat("é", 600) + "\xff", Outcome: audit.OutcomeDenied, Code: "bearer_rejected"})
	lines := written(t, r, buf)
	target, _ := lines[0]["target"].(map[string]any)
	path, _ := target["endpoint"].(string)
	if len(path) > maxTargetBytes || !strings.HasSuffix(path, cutMark) || strings.Contains(path, "�") {
		t.Fatalf("path of %d bytes = %q, want at most %d, cut on a rune", len(path), path, maxTargetBytes)
	}
}

// blockingWriter holds every write until release is closed; entered is
// closed when the first write starts.
type blockingWriter struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once
	mu      sync.Mutex
	n       int
}

func newBlockingWriter() *blockingWriter {
	return &blockingWriter{release: make(chan struct{}), entered: make(chan struct{})}
}

func (w *blockingWriter) AppendEvent(ctx context.Context, _ *audit.AuditEvent) error {
	w.once.Do(func() { close(w.entered) })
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
	w := newBlockingWriter()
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

// TestRefusalsCannotCrowdOutAdmittedRequests pins that requests refused
// before anyone was verified fill only part of the queue: once they reach
// it, an admitted request and an ownership check are still queued.
func TestRefusalsCannotCrowdOutAdmittedRequests(t *testing.T) {
	w := newBlockingWriter()
	diag := &diagLog{}
	r := New(w, Origin{}, diag)
	// One being written, then the refusal share full, then one dropped.
	r.APIRequest(Request{Outcome: audit.OutcomeDenied, Code: "bearer_rejected"})
	<-w.entered
	for range maxQueued - admittedReserve + 1 {
		r.APIRequest(Request{Outcome: audit.OutcomeDenied, Code: "bearer_rejected"})
	}
	msgs := diag.all()
	if len(msgs) != 1 || !strings.Contains(msgs[0], errQueueFull.Error()) {
		t.Fatalf("diagnostics = %q, want one refusal dropped", msgs)
	}
	admitted := r.APIRequest(Request{Outcome: audit.OutcomeSuccess, Owner: owner})
	r.SessionOwnership(session.WithPrincipal(server.WithAuditRequest(t.Context(), admitted), owner), "sess-1", true)
	if msgs := diag.all(); len(msgs) != 1 {
		t.Fatalf("diagnostics = %q, want the admitted request and its check queued", msgs)
	}
	close(w.release)
	r.Close(t.Context())
	if w.n != maxQueued-admittedReserve+3 {
		t.Fatalf("%d written, want every refusal but the dropped one, and both admitted events", w.n)
	}
}

// TestCloseReportsWhatItCouldNotWrite pins that Close reports both the
// events still queued and the one being written when it gives up.
func TestCloseReportsWhatItCouldNotWrite(t *testing.T) {
	w := newBlockingWriter()
	diag := &diagLog{}
	r := New(w, Origin{}, diag)
	writing := r.APIRequest(Request{Outcome: audit.OutcomeSuccess})
	<-w.entered
	queued := r.APIRequest(Request{Outcome: audit.OutcomeSuccess})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.Close(ctx)
	close(w.release)
	msgs := diag.all()
	if len(msgs) != 2 ||
		!strings.Contains(msgs[0], queued) || !strings.Contains(msgs[0], errQueueClosed.Error()) ||
		!strings.Contains(msgs[1], writing) || !strings.Contains(msgs[1], errInFlightAtClose.Error()) {
		t.Fatalf("diagnostics = %q, want the queued event and the one being written reported", msgs)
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

// profileSubjects is every Subjects key the audit profile defines.
var profileSubjects = []string{
	ib.SubjectUserIssuer, ib.SubjectUserID, ib.SubjectOwnerIssuer, ib.SubjectOwnerID,
	ib.SubjectUserClientID, ib.SubjectUserClientIssuer, ib.SubjectWorkloadIssuer, ib.SubjectWorkloadSubject,
	ib.SubjectAgentSPIFFEID, ib.SubjectAgentActorID, ib.SubjectAgentInstanceRef,
	ib.SubjectRunOwnerIssuer, ib.SubjectRunOwnerID,
}

// TestEventsUseOnlyTheProfilesSubjectKeys stands in for the sink's profile
// checks, which AppendEvent does not run: each event's Subjects and
// provenance use only keys of its type that the profile defines, every key
// of the type carries a mark, and a mark is verified or unavailable.
func TestEventsUseOnlyTheProfilesSubjectKeys(t *testing.T) {
	for typ, keys := range subjectKeys {
		for _, k := range keys {
			if !slices.Contains(profileSubjects, k) {
				t.Errorf("%s records subject %q, which the profile does not define", typ, k)
			}
		}
	}
	r, buf, _ := newRecorder(t)
	admitted := r.APIRequest(Request{
		Transport: "grpc", Method: "/m", Outcome: audit.OutcomeSuccess, Owner: owner,
		Token: TokenIdentity{Issuer: "https://as1.example.com", Subject: "u-1", ClientID: "mecatui", ID: "at-1"},
	})
	r.APIRequest(Request{Transport: "http", Method: "GET", Outcome: audit.OutcomeDenied, Code: "bearer_rejected"})
	r.SessionOwnership(session.WithPrincipal(server.WithAuditRequest(t.Context(), admitted), owner), "sess-1", false)
	r.SessionDeleted(t.Context(), SessionDeletion{HostSessionID: "sess-1", Cause: DeletionRetention})
	lines := written(t, r, buf)
	if len(lines) != 4 {
		t.Fatalf("%d lines, want 4", len(lines))
	}
	for _, l := range lines {
		typ, _ := l["type"].(string)
		keys := subjectKeys[typ]
		subjects, _ := l["subjects"].(map[string]any)
		for k := range subjects {
			if !slices.Contains(keys, k) {
				t.Errorf("%s carries subject %q outside its keys %v", typ, k, keys)
			}
		}
		provenance, _ := extra(t, l)[auditsink.ExtraProvenance].(map[string]any)
		if len(provenance) != len(keys) {
			t.Errorf("%s provenance %v, want a mark for each of %v", typ, provenance, keys)
		}
		for _, k := range keys {
			mark := provenance[k]
			_, present := subjects[k]
			wantPresent := string(ib.ProvenanceVerified)
			if storedSubjects[typ] {
				wantPresent = string(ib.ProvenanceReportedByMecak8s)
			}
			if (present && mark != wantPresent) || (!present && mark != string(ib.ProvenanceUnavailable)) {
				t.Errorf("%s subject %q present=%v marked %v", typ, k, present, mark)
			}
		}
	}
}
