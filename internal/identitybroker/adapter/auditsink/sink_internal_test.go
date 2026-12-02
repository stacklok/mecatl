package auditsink

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// userMarked is a decision whose user_id carries provenance p. The broker
// never builds one with an unverified user_id, so the sink's refusal is
// exercised with a record that overrides its subjects.
type userMarked struct {
	*ib.DecisionRecord
	p ib.SubjectProvenance
}

func (r userMarked) Subjects() ib.Subjects {
	s := r.DecisionRecord.Subjects()
	s[ib.SubjectUserID] = ib.Subject{Value: "u-alice", Provenance: r.p}
	return s
}

// TestAnUnverifiedUserIDIsNotWritten pins that a record whose user_id the
// broker did not verify, directly or from a retained record, is refused
// with nothing written: an unverified identity never appears as user_id.
func TestAnUnverifiedUserIDIsNotWritten(t *testing.T) {
	for _, p := range []ib.SubjectProvenance{ib.ProvenanceReportedByMecak8s, ib.ProvenanceCredentialVerified} {
		t.Run(string(p), func(t *testing.T) {
			var buf bytes.Buffer
			err := New(&buf, Origin{}).Record(t.Context(), userMarked{decisionForTest(), p})
			if !errors.Is(err, ErrNotWritten) || !strings.Contains(err.Error(), "user_id marked") {
				t.Fatalf("Record with user_id marked %q = %v, want ErrNotWritten for the user_id", p, err)
			}
			if buf.Len() != 0 {
				t.Fatalf("the refused record was written: %s", buf.String())
			}
		})
	}
	// Positive control: the same override with a verified mark passes the
	// subject check.
	for _, p := range []ib.SubjectProvenance{ib.ProvenanceVerified, "record:rec_open"} {
		if _, _, err := subjectsOf(userMarked{decisionForTest(), p}, profiles[ib.TypeToolDecision]); err != nil {
			t.Errorf("subjectsOf with user_id marked %q = %v, want accepted", p, err)
		}
	}
}

// TestALoggerThatWritesNothingIsReported pins that a record the logger did
// not write at all, as when its handler failed to encode it, is not
// accepted.
func TestALoggerThatWritesNothingIsReported(t *testing.T) {
	d := &destination{w: &bytes.Buffer{}}
	if err := d.write(func() {}, true); !errors.Is(err, errNothingWritten) {
		t.Fatalf("write that logged nothing = %v, want errNothingWritten", err)
	}
}

// tearingWriter writes half of its first write and fails it, then accepts
// every write.
type tearingWriter struct {
	bytes.Buffer
	tore bool
}

func (w *tearingWriter) Write(p []byte) (int, error) {
	if !w.tore {
		w.tore = true
		n, _ := w.Buffer.Write(p[:len(p)/2])
		return n, errors.New("disk full")
	}
	return w.Buffer.Write(p)
}

// TestARecordAfterATornWriteStartsANewLine pins that a write failing part
// way does not swallow the next record, such as the refusal that supersedes
// the failed one: that record starts on a line of its own.
func TestARecordAfterATornWriteStartsANewLine(t *testing.T) {
	w := &tearingWriter{}
	s := New(w, Origin{})
	if err := s.Record(t.Context(), decisionForTest()); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("torn write = %v, want ErrNotWritten", err)
	}
	refusal := decisionForTest()
	refusal.AuditID, refusal.Supersedes, refusal.Outcome = "rec_refusal", "rec_d", ib.OutcomeError
	if err := s.Record(t.Context(), refusal); err != nil {
		t.Fatalf("record after the torn write: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(w.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines, want the partial line and the refusal: %q", len(lines), w.String())
	}
	var ev struct {
		AuditID string `json:"audit_id"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &ev); err != nil || ev.AuditID != "rec_refusal" {
		t.Fatalf("second line %q = %+v, %v, want the whole refusal", lines[1], ev, err)
	}
	if err := s.Record(t.Context(), decisionForTest()); err != nil || strings.Contains(w.String(), "\n\n") {
		t.Fatalf("a record after a whole one = %v, output %q, want no empty line", err, w.String())
	}
}

// newlineOnlyWriter fails its first write after writing only its first
// byte, then accepts every write.
type newlineOnlyWriter struct {
	bytes.Buffer
	failed bool
}

func (w *newlineOnlyWriter) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		n, _ := w.Buffer.Write(p[:1])
		return n, errors.New("disk full")
	}
	return w.Buffer.Write(p)
}

// TestAWriteThatEndsOnlyTheTornLineAddsNoBlankLine pins that a write after
// a torn one that fails having written only its leading newline leaves the
// partial line ended, so the next record follows with no empty line.
func TestAWriteThatEndsOnlyTheTornLineAddsNoBlankLine(t *testing.T) {
	w := &newlineOnlyWriter{}
	d := &destination{w: w, torn: true}
	if _, err := w.WriteString(`{"partial`); err != nil {
		t.Fatal(err)
	}
	if n, err := d.Write([]byte("{}\n")); n != 0 || err == nil || d.torn {
		t.Fatalf("Write = %d, %v, torn %v; want 0, an error, and the line ended", n, err, d.torn)
	}
	if _, err := d.Write([]byte("{}\n")); err != nil || w.String() != "{\"partial\n{}\n" {
		t.Fatalf("next Write = %v, destination %q; want the record on the line after the partial one", err, w.String())
	}
	// A write that writes nothing leaves the line torn.
	d = &destination{w: emptyFailingWriter{}, torn: true}
	if _, err := d.Write([]byte("{}\n")); err == nil || !d.torn {
		t.Fatalf("Write that wrote nothing = %v, torn %v; want an error and the line still torn", err, d.torn)
	}
}

// TestAFullDiskAtRestartFailsOnlyTheFirstRecord pins that a file an earlier
// process left in the middle of a line opens even when the disk is still
// full: the first record fails having written nothing, and the next one,
// once there is space, ends the partial line and stays whole.
func TestAFullDiskAtRestartFailsOnlyTheFirstRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	const fragment = `{"audit_id":"rec_torn"`
	if err := os.WriteFile(path, []byte(fragment), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(path, FileOptions{})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer func() { _ = f.Close() }()
	s := New(&fullOnce{File: f}, Origin{})
	if err := s.Record(t.Context(), decisionForTest()); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("record on a full disk = %v, want ErrNotWritten", err)
	}
	if err := s.Record(t.Context(), decisionForTest()); err != nil {
		t.Fatalf("record once there is space: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 2 || lines[0] != fragment || !json.Valid([]byte(lines[1])) {
		t.Fatalf("audit file = %q, want the fragment as it was and the record on its own line", b)
	}
}

// fullOnce is a File whose first prepared write fails having written
// nothing, as on a full disk.
type fullOnce struct {
	*File
	failed bool
}

func (w *fullOnce) writePrepared(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("disk full")
	}
	return w.File.writePrepared(p)
}

// emptyFailingWriter fails every write having written nothing.
type emptyFailingWriter struct{}

func (emptyFailingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }
