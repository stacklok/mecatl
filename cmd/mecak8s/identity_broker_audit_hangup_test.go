//go:build unix

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// TestSIGHUPReopensTheAuditFile pins that after a tool renames the identity
// broker's audit file and sends SIGHUP, the next record starts a new file
// at the configured path, and that a SIGHUP before the broker is built, as
// during startup, is taken without ending the process.
func TestSIGHUPReopensTheAuditFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	bind, stop := auditReopenOnHangup(config{identityBrokerAuditFile: path})
	defer stop()
	hangup := func() {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	// Before bind: taken, and nothing to reopen yet. A SIGHUP not taken
	// would end the test binary.
	hangup()

	f, err := auditsink.OpenFile(path, auditsink.FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	reopened := make(chan struct{}, 1)
	bind(func() {
		f.Reopen()
		reopened <- struct{}{}
	})
	if _, err := f.Write([]byte("{\"n\":1}\n")); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "audit.jsonl.1")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	hangup()
	select {
	case <-reopened:
	case <-time.After(10 * time.Second):
		t.Fatal("SIGHUP did not reopen the audit file")
	}
	if _, err := f.Write([]byte("{\"n\":2}\n")); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{moved: "{\"n\":1}\n", path: "{\"n\":2}\n"} {
		if b, err := os.ReadFile(file); err != nil || !bytes.Equal(b, []byte(want)) {
			t.Errorf("%s = %q, %v; want %q", file, b, err, want)
		}
	}
}
