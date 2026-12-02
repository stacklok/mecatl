package auditsink_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// openAndRecord opens the audit file at path as a new process does, writes
// recs to it, and closes it.
func openAndRecord(t *testing.T, path string, recs ...ib.Record) {
	t.Helper()
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{})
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
	if _, err := auditsink.OpenFile(t.TempDir(), auditsink.FileOptions{}); !errors.Is(err, auditsink.ErrNotRegularFile) {
		t.Fatalf("OpenFile(directory) = %v, want ErrNotRegularFile", err)
	}
	if _, err := os.Stat(os.DevNull); err == nil {
		if _, err := auditsink.OpenFile(os.DevNull, auditsink.FileOptions{}); !errors.Is(err, auditsink.ErrNotRegularFile) {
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

// decisionWithID is the sample decision with AuditID id.
func decisionWithID(id string) *ib.DecisionRecord {
	d := decision()
	d.AuditID = id
	return d
}

// recordSize is the size of one sample decision as the sink writes it.
func recordSize(t *testing.T) int64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), "size.jsonl")
	openAndRecord(t, path, decisionWithID("rec_size_000"))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// auditFiles returns the audit file at path and its rotated files, the
// rotated ones oldest first and the file at path last.
func auditFiles(t *testing.T, path string) []string {
	t.Helper()
	ext := filepath.Ext(path)
	rotated, err := filepath.Glob(strings.TrimSuffix(path, ext) + "-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T*" + ext)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(rotated)
	return append(rotated, path)
}

// wantWholeRecords checks that every line of every file is one whole JSON
// record, and returns the audit IDs in the order they were written.
func wantWholeRecords(t *testing.T, files []string) []string {
	t.Helper()
	var ids []string
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == 0 {
			continue
		}
		for _, line := range fileLines(t, file) {
			ids = append(ids, auditIDOf(t, line))
		}
	}
	return ids
}

// TestRecordsAreWholeAcrossRotations pins that a File rotates at its size
// limit between records: every record, waited for or not, is written once
// and whole, in one file, and no file grows past the limit.
func TestRecordsAreWholeAcrossRotations(t *testing.T) {
	size := recordSize(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	maxSize := 3*size + size/2
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{MaxSize: maxSize})
	if err != nil {
		t.Fatal(err)
	}
	s := auditsink.New(f, origin)
	var want []string
	for i := range 20 {
		id := fmt.Sprintf("rec_rot_%03d", i)
		want = append(want, id)
		if i%5 == 4 {
			// An event nothing waits for rotates the file the same way.
			ev, err := auditsink.Event(decisionWithID(id), origin)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.AppendEvent(t.Context(), ev); err != nil {
				t.Fatal(err)
			}
			continue
		}
		record(t, s, decisionWithID(id))
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	files := auditFiles(t, path)
	// Three records fit under the limit and a fourth would not, so each
	// rotated file holds three and the file at the path the last two.
	if len(files) != 7 {
		t.Fatalf("%d files, want the 20 records in 7", len(files))
	}
	for i, file := range files {
		wantRecords := 3
		if i == len(files)-1 {
			wantRecords = 2
		}
		if got := wantWholeRecords(t, []string{file}); len(got) != wantRecords {
			t.Errorf("%s holds %d records, want %d", file, len(got), wantRecords)
		}
	}
	if got := wantWholeRecords(t, files); !slices.Equal(got, want) {
		t.Fatalf("records across the files = %v, want %v once each, in order", got, want)
	}
}

// TestConcurrentRecordsAreWholeAcrossRotations pins that records written
// concurrently while the file rotates are each written once and whole.
func TestConcurrentRecordsAreWholeAcrossRotations(t *testing.T) {
	size := recordSize(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{MaxSize: 4 * size})
	if err != nil {
		t.Fatal(err)
	}
	s := auditsink.New(f, origin)
	const writers, each = 8, 12
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				rec := decisionWithID(fmt.Sprintf("rec_w%d_%03d", w, i))
				if w%2 == 1 {
					// Events nothing waits for, as mecak8s's own, interleave.
					ev, err := auditsink.Event(rec, origin)
					if err == nil {
						err = s.AppendEvent(context.Background(), ev)
					}
					if err != nil {
						t.Errorf("AppendEvent: %v", err)
					}
					continue
				}
				if err := s.Record(context.Background(), rec); err != nil {
					t.Errorf("Record: %v", err)
				}
			}
		})
	}
	wg.Wait()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	files := auditFiles(t, path)
	if len(files) < writers*each/4 {
		t.Fatalf("%d files, want the file rotated at every fourth record or so", len(files))
	}
	for _, file := range files {
		if info, err := os.Stat(file); err != nil || info.Size() > 4*size {
			t.Errorf("%s: %v, size past the limit", file, err)
		}
	}
	got := wantWholeRecords(t, files)
	slices.Sort(got)
	if len(got) != writers*each || len(slices.Compact(got)) != writers*each {
		t.Fatalf("%d records across %d files, want %d, each once", len(got), len(files), writers*each)
	}
}

// TestRotatedFilesAreKeptUnlessMaxBackupsIsSet pins that rotation deletes
// no rotated file by default, and with MaxBackups deletes only the oldest
// beyond it, never a sibling file that only shares the name's start.
func TestRotatedFilesAreKeptUnlessMaxBackupsIsSet(t *testing.T) {
	size := recordSize(t)
	for _, backups := range []int{0, 2} {
		t.Run(fmt.Sprintf("max backups %d", backups), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "audit.jsonl")
			siblings := []string{filepath.Join(dir, "audit-gateway.jsonl"), filepath.Join(dir, "audit-notes.jsonl"), filepath.Join(dir, "audit-2026.jsonl")}
			for _, sib := range siblings {
				if err := os.WriteFile(sib, []byte("{}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f, err := auditsink.OpenFile(path, auditsink.FileOptions{MaxSize: size, MaxBackups: backups})
			if err != nil {
				t.Fatal(err)
			}
			s := auditsink.New(f, origin)
			const n = 6
			for i := range n {
				record(t, s, decisionWithID(fmt.Sprintf("rec_keep_%03d", i)))
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			files := auditFiles(t, path)
			got := wantWholeRecords(t, files)
			switch backups {
			case 0:
				// One record per file: every rotated file is still there.
				if len(files) != n {
					t.Fatalf("%d files, want all %d kept", len(files), n)
				}
			default:
				// The newest records, in the newest rotated files and the file.
				want := []string{"rec_keep_003", "rec_keep_004", "rec_keep_005"}
				if len(files) != backups+1 || !slices.Equal(got, want) {
					t.Fatalf("%d files holding %v, want %d rotated files and the file holding %v", len(files), got, backups, want)
				}
			}
			for _, sib := range siblings {
				if _, err := os.Stat(sib); err != nil {
					t.Errorf("sibling %s: %v, want it untouched", sib, err)
				}
			}
		})
	}
}

// TestAFailedRotationFailsTheRecord pins that a rotation that cannot rename
// the file fails the record that started it as not written, with the file
// unchanged, and that the next record once it can rotates and is written.
func TestAFailedRotationFailsTheRecord(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this process cannot write to")
	}
	size := recordSize(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{MaxSize: size})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := auditsink.New(f, origin)
	record(t, s, decisionWithID("rec_before"))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for range 2 {
		if err := s.Record(t.Context(), decisionWithID("rec_refused")); !errors.Is(err, auditsink.ErrNotWritten) {
			t.Fatalf("Record when the file cannot rotate = %v, want ErrNotWritten", err)
		}
	}
	if got := wantWholeRecords(t, auditFiles(t, path)); !slices.Equal(got, []string{"rec_before"}) {
		t.Fatalf("records = %v, want only the one before the failed rotation", got)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record(t, s, decisionWithID("rec_after"))
	files := auditFiles(t, path)
	if got := wantWholeRecords(t, files); len(files) != 2 || !slices.Equal(got, []string{"rec_before", "rec_after"}) {
		t.Fatalf("%d files holding %v, want the rotated file and the new one", len(files), got)
	}
}

// TestReopenStartsTheFileAtItsPath pins that after an external tool renames
// the file, Reopen has the next record start a new file at the path, and
// that reopening a file left mid-line ends that line first.
func TestReopenStartsTheFileAtItsPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := auditsink.New(f, origin)
	record(t, s, decisionWithID("rec_before"))
	moved := filepath.Join(dir, "audit.jsonl.1")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	f.Reopen()
	record(t, s, decisionWithID("rec_after"))
	if got := wantWholeRecords(t, []string{moved}); !slices.Equal(got, []string{"rec_before"}) {
		t.Fatalf("renamed file = %v, want the record before the reopen", got)
	}
	if got := wantWholeRecords(t, []string{path}); !slices.Equal(got, []string{"rec_after"}) {
		t.Fatalf("file at the path = %v, want the record after the reopen", got)
	}

	// Reopening the same file after another writer left a partial line.
	const fragment = `{"audit_id":"rec_torn"`
	other, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.WriteString(fragment); err != nil {
		t.Fatal(err)
	}
	_ = other.Close()
	f.Reopen()
	record(t, s, decisionWithID("rec_next"))
	got := fileLines(t, path)
	if len(got) != 3 || got[1] != fragment || auditIDOf(t, got[2]) != "rec_next" {
		t.Fatalf("file at the path has %d lines, want the record, the fragment as it was, and the next record", len(got))
	}
}

// TestAClosedFileTakesNoRecord pins that a record after Close fails as not
// written.
func TestAClosedFileTakesNoRecord(t *testing.T) {
	f, err := auditsink.OpenFile(filepath.Join(t.TempDir(), "audit.jsonl"), auditsink.FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s := auditsink.New(f, origin)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(t.Context(), decision()); !errors.Is(err, auditsink.ErrNotWritten) {
		t.Fatalf("Record after Close = %v, want ErrNotWritten", err)
	}
}

// TestAFailedReopenFailsTheRecord pins that when the file cannot be opened
// again at its path, the record fails as not written, nothing is written
// anywhere, and the next record once it can opens the file there.
func TestAFailedReopenFailsTheRecord(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this process cannot write to")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := auditsink.New(f, origin)
	record(t, s, decisionWithID("rec_before"))
	moved := filepath.Join(dir, "audit.jsonl.1")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	f.Reopen()
	for range 2 {
		if err := s.Record(t.Context(), decisionWithID("rec_refused")); !errors.Is(err, auditsink.ErrNotWritten) {
			t.Fatalf("Record when the file cannot be opened = %v, want ErrNotWritten", err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record(t, s, decisionWithID("rec_after"))
	if got := wantWholeRecords(t, []string{moved}); !slices.Equal(got, []string{"rec_before"}) {
		t.Fatalf("renamed file = %v, want only the record before the reopen", got)
	}
	if got := wantWholeRecords(t, []string{path}); !slices.Equal(got, []string{"rec_after"}) {
		t.Fatalf("file at the path = %v, want the record after the failed reopen", got)
	}
}

// TestAFileOverTheLimitRotatesAtTheFirstRecord pins that a file already
// past the size limit when opened, as when rotation is turned on for an
// existing file, rotates before its first record, and that a record larger
// than the limit is written whole in a file of its own.
func TestAFileOverTheLimitRotatesAtTheFirstRecord(t *testing.T) {
	size := recordSize(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	old := strings.Repeat("{\"old\":true}\n", 10)
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{MaxSize: size / 2})
	if err != nil {
		t.Fatal(err)
	}
	s := auditsink.New(f, origin)
	record(t, s, decisionWithID("rec_first"))
	record(t, s, decisionWithID("rec_second"))
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	files := auditFiles(t, path)
	if len(files) != 3 {
		t.Fatalf("%d files, want the old file and one per record", len(files))
	}
	if b, err := os.ReadFile(files[0]); err != nil || string(b) != old {
		t.Fatalf("first rotated file = %q, %v; want the old file as it was", b, err)
	}
	if got := wantWholeRecords(t, files[1:]); !slices.Equal(got, []string{"rec_first", "rec_second"}) {
		t.Fatalf("records = %v, want each whole in a file of its own", got)
	}
}

// TestCloseDuringRecordsFailsTheRestAsNotWritten pins that closing the file
// while records are written and the file rotates fails the records after
// it as not written and leaves every written one whole.
func TestCloseDuringRecordsFailsTheRestAsNotWritten(t *testing.T) {
	size := recordSize(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := auditsink.OpenFile(path, auditsink.FileOptions{MaxSize: 2 * size})
	if err != nil {
		t.Fatal(err)
	}
	s := auditsink.New(f, origin)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range 20 {
				err := s.Record(context.Background(), decisionWithID(fmt.Sprintf("rec_c%d_%03d", w, i)))
				if err != nil && !errors.Is(err, auditsink.ErrNotWritten) {
					t.Errorf("Record = %v, want nil or ErrNotWritten", err)
				}
			}
		})
	}
	wg.Go(func() { _ = f.Close() })
	wg.Wait()
	if err := s.Record(t.Context(), decision()); !errors.Is(err, auditsink.ErrNotWritten) {
		t.Fatalf("Record after Close = %v, want ErrNotWritten", err)
	}
	wantWholeRecords(t, auditFiles(t, path))
}
