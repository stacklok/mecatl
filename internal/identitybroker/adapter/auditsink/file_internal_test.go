package auditsink

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestARotationAfterATornWriteStartsTheNewFileWithARecord pins that a
// record the sink would start on a new line, after a torn write, starts a
// rotated-to file with the record itself rather than an empty line.
func TestARotationAfterATornWriteStartsTheNewFileWithARecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := OpenFile(path, FileOptions{MaxSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := New(f, Origin{})
	if err := s.Record(t.Context(), decisionForTest()); err != nil {
		t.Fatal(err)
	}
	// As after a write cut short in the file about to be rotated.
	s.dest.torn = true
	if err := s.Record(t.Context(), decisionForTest()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || b[0] != '{' || strings.Count(string(b), "\n") != 1 {
		t.Fatalf("rotated-to file %.40q, want the record alone, starting the file", b)
	}
}

// TestARotationNeverReplacesARotatedFile pins that two rotations named for
// the same millisecond keep both rotated files, the later one named a
// millisecond on.
func TestARotationNeverReplacesARotatedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	at := time.Date(2026, 12, 2, 10, 7, 18, 123_000_000, time.UTC)
	f, err := OpenFile(path, FileOptions{MaxSize: 1, now: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, line := range []string{"{\"n\":1}\n", "{\"n\":2}\n", "{\"n\":3}\n"} {
		if _, err := f.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{
		"audit-2026-12-02T10-07-18.123.jsonl": "{\"n\":1}\n",
		"audit-2026-12-02T10-07-18.124.jsonl": "{\"n\":2}\n",
		"audit.jsonl":                         "{\"n\":3}\n",
	} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
	backups, err := f.backups()
	if err != nil || len(backups) != 2 || filepath.Base(backups[0]) != "audit-2026-12-02T10-07-18.123.jsonl" {
		t.Fatalf("backups = %v, %v; want both, oldest first", backups, err)
	}
}

// TestRotatedNamesKeepTheirOrderWhenTheClockStepsBack pins that a rotation
// after the clock stepped back is named after every earlier rotated file,
// so deleting the oldest beyond MaxBackups never deletes the newest.
func TestRotatedNamesKeepTheirOrderWhenTheClockStepsBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	at := time.Date(2026, 12, 2, 10, 7, 18, 0, time.UTC)
	f, err := OpenFile(path, FileOptions{MaxSize: 1, MaxBackups: 1, now: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for i, line := range []string{"{\"n\":1}\n", "{\"n\":2}\n", "{\"n\":3}\n"} {
		if i == 2 {
			at = at.Add(-time.Hour)
		}
		if _, err := f.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	backups, err := f.backups()
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, %v; want one", backups, err)
	}
	if b, err := os.ReadFile(backups[0]); err != nil || string(b) != "{\"n\":2}\n" {
		t.Fatalf("kept rotated file %s = %q, %v; want the newest", backups[0], b, err)
	}
}

// TestAPrunedFileThatCannotBeDeletedIsReportedAndRetried pins that a
// rotated file beyond MaxBackups that cannot be deleted is reported, does
// not fail the record, and is deleted after the next rotation.
func TestAPrunedFileThatCannotBeDeletedIsReportedAndRetried(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	var reported []error
	failing := true
	f, err := OpenFile(path, FileOptions{MaxSize: 1, MaxBackups: 1, Report: func(err error) { reported = append(reported, err) },
		remove: func(name string) error {
			if failing {
				return errors.New("device busy")
			}
			return os.Remove(name)
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, line := range []string{"{\"n\":1}\n", "{\"n\":2}\n", "{\"n\":3}\n"} {
		if _, err := f.Write([]byte(line)); err != nil {
			t.Fatalf("Write with a rotated file that cannot be deleted = %v, want the record written", err)
		}
	}
	if len(reported) == 0 {
		t.Fatal("a rotated file that could not be deleted was not reported")
	}
	if backups, _ := f.backups(); len(backups) != 2 {
		t.Fatalf("backups = %v, want both kept while deleting fails", backups)
	}
	failing = false
	if _, err := f.Write([]byte("{\"n\":4}\n")); err != nil {
		t.Fatal(err)
	}
	if backups, _ := f.backups(); len(backups) != 1 {
		t.Fatalf("backups = %v, want only the newest after the next rotation", backups)
	}
}

// TestAReopenAfterARenameDoesNotRotateTheNewFile pins that when a reopen and
// a rotation are both due, as after an external tool renamed a full file,
// the reopen comes first and the new, empty file takes the record.
func TestAReopenAfterARenameDoesNotRotateTheNewFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	f, err := OpenFile(path, FileOptions{MaxSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write([]byte("{\"n\":\"full\"}\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	f.Reopen()
	if _, err := f.Write([]byte("{\"n\":2}\n")); err != nil {
		t.Fatal(err)
	}
	if backups, _ := f.backups(); len(backups) != 0 {
		t.Fatalf("backups = %v, want the reopened file not rotated", backups)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "{\"n\":2}\n" {
		t.Fatalf("file at the path = %q, %v; want the record", b, err)
	}
}

// TestAReopenBetweenPrepareAndWriteWaitsForTheNextRecord pins that a
// reopen asked for after a Sink readied the file for a record, as a SIGHUP
// can be, takes effect at the next record: the record the Sink composed for
// the file it readied, which may end that file's partial line, lands there.
func TestAReopenBetweenPrepareAndWriteWaitsForTheNextRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	f, err := OpenFile(path, FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write([]byte("{\"n\":1}\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.beforeWrite(8); err != nil {
		t.Fatal(err)
	}
	f.Reopen()
	if _, err := f.writePrepared([]byte("{\"n\":2}\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("{\"n\":3}\n")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{path + ".1": "{\"n\":1}\n{\"n\":2}\n", path: "{\"n\":3}\n"} {
		if b, err := os.ReadFile(name); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
}

// TestAFailedDirectorySyncIsRetried pins that a file created when its
// directory could not be synced is not left behind for the next start to
// take as synced, and that a rotation whose directory sync failed fails its
// record and syncs again at the next one.
func TestAFailedDirectorySyncIsRetried(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	syncs, fail := 0, true
	opts := FileOptions{syncDir: func(string) error {
		syncs++
		if fail {
			return errors.New("sync failed")
		}
		return nil
	}}
	if _, err := OpenFile(path, opts); err == nil {
		t.Fatal("OpenFile with a failing directory sync succeeded")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file created before the failed sync = %v, want it removed", err)
	}

	fail, opts.MaxSize = false, 1
	f, err := OpenFile(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if syncs != 2 {
		t.Fatalf("%d directory syncs, want the failed one and the one creating the file again", syncs)
	}
	s := New(f, Origin{})
	if err := s.Record(t.Context(), decisionForTest()); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := s.Record(t.Context(), decisionForTest()); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("record whose rotation could not sync the directory = %v, want ErrNotWritten", err)
	}
	fail, before := false, syncs
	if err := s.Record(t.Context(), decisionForTest()); err != nil {
		t.Fatal(err)
	}
	if syncs == before {
		t.Fatal("the next record's rotation did not sync the directory again")
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Count(string(b), "\n") != 1 {
		t.Fatalf("file at the path = %q, %v; want the last record alone", b, err)
	}
}
