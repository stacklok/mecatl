package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSwitchLineageStoreRoundTrip(t *testing.T) {
	stateHome := t.TempDir()
	store := newSwitchLineageStore(fakeStateEnv(stateHome))
	if got := store.Load(); got != nil {
		t.Fatalf("Load on empty dir = %v, want nil", got)
	}

	if err := store.Record("sess-1", "sess-2"); err != nil {
		t.Fatalf("Record(1->2): %v", err)
	}
	if err := store.Record("sess-2", "sess-3"); err != nil {
		t.Fatalf("Record(2->3): %v", err)
	}

	// Ignored invalid/self links.
	if err := store.Record("sess-3", "sess-3"); err != nil {
		t.Fatalf("Record(self): %v", err)
	}
	if err := store.Record("", "sess-4"); err != nil {
		t.Fatalf("Record(empty): %v", err)
	}

	reloaded := newSwitchLineageStore(fakeStateEnv(stateHome)).Load()
	if len(reloaded) != 2 || reloaded["sess-1"] != "sess-2" || reloaded["sess-2"] != "sess-3" {
		t.Fatalf("reloaded = %v, want {sess-1:sess-2, sess-2:sess-3}", reloaded)
	}

	info, err := os.Stat(filepath.Join(stateHome, "mecatui", "session_lineage.yaml"))
	if err != nil {
		t.Fatalf("stat session_lineage.yaml: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("session_lineage.yaml perms = %o, want 0600", perm)
	}
}

func TestSwitchLineageStorePrunesOldestBeyondCap(t *testing.T) {
	stateHome := t.TempDir()
	store := newSwitchLineageStore(fakeStateEnv(stateHome))
	now := time.Unix(1_700_000_000, 0)
	store.now = func() time.Time { return now }

	total := maxSwitchLineageEntries + 5
	for i := range total {
		now = now.Add(time.Second)
		src := fmt.Sprintf("sess-%04d", i)
		dst := fmt.Sprintf("sess-%04d", i+1)
		if err := store.Record(src, dst); err != nil {
			t.Fatalf("Record(%d): %v", i, err)
		}
	}

	loaded := store.Load()
	if len(loaded) != maxSwitchLineageEntries {
		t.Fatalf("len(loaded) = %d, want %d", len(loaded), maxSwitchLineageEntries)
	}
	for i := range 5 {
		evicted := fmt.Sprintf("sess-%04d", i)
		if _, ok := loaded[evicted]; ok {
			t.Errorf("oldest entry %q should have been pruned", evicted)
		}
	}
	newest := fmt.Sprintf("sess-%04d", total-1)
	if got := loaded[newest]; got != fmt.Sprintf("sess-%04d", total) {
		t.Errorf("newest entry %q = %q, want kept", newest, got)
	}
}

func TestSwitchLineageStoreFailSoftAndSymlinkGuard(t *testing.T) {
	t.Run("corrupt yaml returns nil and recovers on write", func(t *testing.T) {
		stateHome := t.TempDir()
		p := filepath.Join(stateHome, "mecatui", "session_lineage.yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("not: [valid: yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := newSwitchLineageStore(fakeStateEnv(stateHome))
		if got := store.Load(); got != nil {
			t.Fatalf("Load on corrupt file = %v, want nil", got)
		}
		if err := store.Record("a", "b"); err != nil {
			t.Fatalf("Record after corrupt file: %v", err)
		}
		if got := store.Load(); got["a"] != "b" {
			t.Fatalf("Load after recovery = %v, want a->b", got)
		}
	})

	t.Run("unknown version returns nil and is not overwritten by Record", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "same shape v99", body: "version: 99\nsuperseded:\n  a:\n    successorId: b\n"},
			{name: "changed superseded shape v2", body: "version: 2\nsuperseded:\n  - a\n  - b\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stateHome := t.TempDir()
				p := filepath.Join(stateHome, "mecatui", "session_lineage.yaml")
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				orig := []byte(tc.body)
				if err := os.WriteFile(p, orig, 0o600); err != nil {
					t.Fatal(err)
				}
				store := newSwitchLineageStore(fakeStateEnv(stateHome))
				if got := store.Load(); got != nil {
					t.Fatalf("Load on unknown version = %v, want nil", got)
				}
				if err := store.Record("x", "y"); !errors.Is(err, errUnsupportedLineageVersion) {
					t.Fatalf("Record on unknown version err = %v, want %v", err, errUnsupportedLineageVersion)
				}
				after, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(after, orig) {
					t.Fatalf("Record clobbered unsupported-version file: got %q, want %q", after, orig)
				}
			})
		}
	})

	t.Run("unreadable file fails Record without clobbering history", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0000 file permissions")
		}
		stateHome := t.TempDir()
		store := newSwitchLineageStore(fakeStateEnv(stateHome))
		if err := store.Record("keep-1", "keep-2"); err != nil {
			t.Fatalf("seed Record: %v", err)
		}
		p := filepath.Join(stateHome, "mecatui", "session_lineage.yaml")
		if err := os.Chmod(p, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })

		if got := store.Load(); got != nil {
			t.Fatalf("Load on unreadable file = %v, want nil", got)
		}
		if err := store.Record("new-1", "new-2"); err == nil {
			t.Fatal("Record on unreadable file succeeded, want read error")
		}
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := store.Load(); len(got) != 1 || got["keep-1"] != "keep-2" {
			t.Fatalf("history after failed Record = %v, want {keep-1:keep-2}", got)
		}
	})

	t.Run("oversized file fails soft and oversized output preserves prior file", func(t *testing.T) {
		stateHome := t.TempDir()
		p := filepath.Join(stateHome, "mecatui", "session_lineage.yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		oversized := bytes.Repeat([]byte("a"), maxStateBytes+1024)
		if err := os.WriteFile(p, oversized, 0o600); err != nil {
			t.Fatal(err)
		}
		store := newSwitchLineageStore(fakeStateEnv(stateHome))
		if got := store.Load(); got != nil {
			t.Fatalf("Load on oversized file = %v, want nil", got)
		}

		// Write a valid file, then attempt to record an entry whose encoded YAML exceeds maxStateBytes.
		if err := store.Record("ok-1", "ok-2"); err != nil {
			t.Fatalf("Record(ok): %v", err)
		}
		hugeID := strings.Repeat("x", maxStateBytes)
		if err := store.Record(hugeID, "dst"); !errors.Is(err, errLineageTooLarge) {
			t.Fatalf("Record(huge) err = %v, want %v", err, errLineageTooLarge)
		}
		if got := store.Load(); got["ok-1"] != "ok-2" || len(got) != 1 {
			t.Fatalf("prior valid lineage was corrupted after oversized Record: %v", got)
		}
	})

	t.Run("symlink refused on read and write", func(t *testing.T) {
		stateHome := t.TempDir()
		target := filepath.Join(t.TempDir(), "outside.yaml")
		if err := os.WriteFile(target, []byte("version: 1\nsuperseded:\n  a:\n    successorId: b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(stateHome, "mecatui", "session_lineage.yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		store := newSwitchLineageStore(fakeStateEnv(stateHome))
		if got := store.Load(); got != nil {
			t.Fatalf("Load through symlink = %v, want nil", got)
		}
		if err := store.Record("x", "y"); err == nil {
			t.Fatal("Record through symlink succeeded, want error")
		}
	})
}

func TestSwitchLineageStoreConcurrentIndependentInstances(t *testing.T) {
	stateHome := t.TempDir()
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// Each goroutine uses an independent store instance to exercise the
			// sibling flock serialization across store handles/processes.
			store := newSwitchLineageStore(fakeStateEnv(stateHome))
			src := fmt.Sprintf("sess-src-%02d", idx)
			dst := fmt.Sprintf("sess-dst-%02d", idx)
			if err := store.Record(src, dst); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Record error: %v", err)
	}

	loaded := newSwitchLineageStore(fakeStateEnv(stateHome)).Load()
	if len(loaded) != workers {
		t.Fatalf("len(loaded) = %d, want %d (lost update under contention): %v", len(loaded), workers, loaded)
	}
	for i := range workers {
		src := fmt.Sprintf("sess-src-%02d", i)
		dst := fmt.Sprintf("sess-dst-%02d", i)
		if loaded[src] != dst {
			t.Errorf("loaded[%q] = %q, want %q", src, loaded[src], dst)
		}
	}
}
