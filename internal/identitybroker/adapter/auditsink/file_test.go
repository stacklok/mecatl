package auditsink_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// openAndRecord opens the audit file at path as a new process does, writes
// recs to it, and closes it.
func openAndRecord(t *testing.T, path string, recs ...ib.Record) {
	t.Helper()
	f, err := auditsink.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	s := auditsink.New(f, origin)
	for _, rec := range recs {
		record(t, s, rec)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// fileLines returns the lines of the audit file at path, without the
// newline that ends the last one.
func fileLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		t.Fatalf("audit file %q does not end in a newline", b)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// auditIDOf decodes line as one audit event and returns its audit_id.
func auditIDOf(t *testing.T, line string) string {
	t.Helper()
	var ev struct {
		AuditID string `json:"audit_id"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("line %q is not one JSON record: %v", line, err)
	}
	return ev.AuditID
}

// TestARestartAfterATornWriteStartsANewLine pins that a process opening an
// audit file an earlier process left in the middle of a line writes its
// first record on a new line, and leaves the fragment as it is.
func TestARestartAfterATornWriteStartsANewLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	openAndRecord(t, path, decision())
	// The earlier process stopped part way through its next record.
	const fragment = `{"audit_id":"rec_torn","type":"tool.dec`
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(fragment); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	after := decision()
	after.AuditID = "rec_after_restart"
	next := decision()
	next.AuditID = "rec_next"
	openAndRecord(t, path, after, next)

	got := fileLines(t, path)
	if len(got) != 4 || got[1] != fragment {
		t.Fatalf("audit file has %d lines, want 4: the first record, the fragment as it was, and two records; line 2 starts %.80q", len(got), got[min(1, len(got)-1)])
	}
	for i, want := range map[int]string{0: "rec_decision", 2: "rec_after_restart", 3: "rec_next"} {
		if id := auditIDOf(t, got[i]); id != want {
			t.Errorf("line %d audit_id = %q, want %q", i, id, want)
		}
	}
}

// TestOpeningAnAuditFileWritesNothing pins that opening a file an earlier
// process left in the middle of a line leaves it as it is until a record is
// written: the newline that ends the partial line comes with that record.
func TestOpeningAnAuditFileWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	const fragment = `{"audit_id":"rec_torn"`
	if err := os.WriteFile(path, []byte(fragment), 0o600); err != nil {
		t.Fatal(err)
	}
	openAndRecord(t, path)
	if b, err := os.ReadFile(path); err != nil || string(b) != fragment {
		t.Fatalf("audit file = %q, %v; want the fragment unchanged", b, err)
	}
}

// TestARestartAfterAWholeRecordAddsNoBlankLine pins that reopening a file
// that ends in a newline, or is empty, adds no blank line.
func TestARestartAfterAWholeRecordAddsNoBlankLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	openAndRecord(t, path, decision())
	openAndRecord(t, path, dispatch())
	got := fileLines(t, path)
	if len(got) != 2 {
		t.Fatalf("audit file lines = %q, want two records and no blank line", got)
	}
	if auditIDOf(t, got[0]) != "rec_decision" || auditIDOf(t, got[1]) != "rec_"+ib.TypeToolDispatch {
		t.Fatalf("audit file lines = %q, want the decision then the dispatch", got)
	}
}

// TestAnAuditFileIsCreatedPrivate pins that a new audit file is readable
// only by its owner.
func TestAnAuditFileIsCreatedPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	openAndRecord(t, path)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("audit file mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
}

// TestAnAuditFileMustBeRegular pins that a directory or device is refused
// when it is opened, rather than failing every record.
func TestAnAuditFileMustBeRegular(t *testing.T) {
	if _, err := auditsink.OpenFile(t.TempDir()); !errors.Is(err, auditsink.ErrNotRegularFile) {
		t.Fatalf("OpenFile(directory) = %v, want ErrNotRegularFile", err)
	}
	if _, err := os.Stat(os.DevNull); err == nil {
		if _, err := auditsink.OpenFile(os.DevNull); !errors.Is(err, auditsink.ErrNotRegularFile) {
			t.Fatalf("OpenFile(%s) = %v, want ErrNotRegularFile", os.DevNull, err)
		}
	}
}

// TestAWriteOnlyAuditFileOpens pins that an audit file the process may
// append to but not read still opens and takes records, and that a partial
// line it cannot see is still ended before the next record.
func TestAWriteOnlyAuditFileOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	const fragment = `{"audit_id":"rec_torn"`
	if err := os.WriteFile(path, []byte(fragment), 0o200); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path); err == nil {
		_ = f.Close()
		t.Skip("a write-only file is readable here, as for root")
	}
	openAndRecord(t, path, decision())
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileLines(t, path)
	if len(got) != 2 || got[0] != fragment || auditIDOf(t, got[1]) != "rec_decision" {
		t.Fatalf("audit file has %d lines, want the fragment as it was and the record", len(got))
	}
}
