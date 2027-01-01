//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package credentialstore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPlainFileStrictRecordsAndVersions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "credentials")
	s, err := NewPlainFile(root, "plain")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key := []byte("key")
	first, err := s.Put(t.Context(), key, []byte("fixture-value"), nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.nsPath, s.recordNames(key).data)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("fixture-value")) {
		t.Fatal("record is not plaintext")
	}
	for _, mutate := range []func([]byte) []byte{
		func(b []byte) []byte { b[8]++; return b },
		func(b []byte) []byte { b[9]++; return b },
		func(b []byte) []byte { return b[:len(b)-1] },
		func(b []byte) []byte { return append(b, 0) },
	} {
		if _, _, err := openPlainRecord(s.namespace, key, mutate(bytes.Clone(data))); !errors.Is(err, ErrCorrupt) {
			t.Fatal("malformed record accepted")
		}
	}
	changed := bytes.Clone(data)
	changed[plainHeaderBytes] ^= 1
	_, version, err := openPlainRecord(s.namespace, key, changed)
	if err != nil || version.Equal(first.Version) {
		t.Fatal("generation not covered by version")
	}
	changed = bytes.Clone(data)
	changed[len(changed)-1] ^= 1
	_, version, err = openPlainRecord(s.namespace, key, changed)
	if err != nil || version.Equal(first.Version) {
		t.Fatal("value not covered by version")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExistingPlainFile(root, "plain")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.Get(t.Context(), key)
	if err != nil || !got.Version.Equal(first.Version) {
		t.Fatal("existing opener lost persisted version")
	}
}

func TestHeadlessCredentialStorage_Scenario3_PrivateFilesystemBoundary(t *testing.T) {
	for _, kind := range []string{"unsafe-root", "symlink-root", "unsafe-namespace", "symlink-namespace", "hardlink-record", "symlink-record", "unsafe-record", "unsafe-lock", "fifo-record", "hardlink-lock", "symlink-lock"} {
		t.Run(kind, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "store")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "unsafe-root":
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
			case "symlink-root":
				root = filepath.Join(parent, "alias")
				if err := os.Symlink(filepath.Join(parent, "store"), root); err != nil {
					t.Fatal(err)
				}
			case "unsafe-namespace":
				if err := os.Mkdir(filepath.Join(root, plainDirectory), 0755); err != nil {
					t.Fatal(err)
				}
			case "symlink-namespace":
				if err := os.Symlink(parent, filepath.Join(root, plainDirectory)); err != nil {
					t.Fatal(err)
				}
			}
			s, err := NewPlainFile(root, "plain")
			switch kind {
			case "unsafe-root", "symlink-root", "unsafe-namespace", "symlink-namespace":
				if err == nil {
					_ = s.Close()
					t.Fatal("unsafe boundary accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			key := []byte("key")
			rec, err := s.Put(t.Context(), key, []byte("fixture"), nil)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(s.nsPath, s.recordNames(key).data)
			switch kind {
			case "hardlink-record":
				err = os.Link(name, filepath.Join(parent, "link"))
			case "symlink-record":
				old := filepath.Join(parent, "old")
				if err = os.Rename(name, old); err == nil {
					err = os.Symlink(old, name)
				}
			case "fifo-record":
				if err = os.Rename(name, filepath.Join(parent, "saved-record")); err == nil {
					err = syscall.Mkfifo(name, 0600)
				}
			case "hardlink-lock":
				err = os.Link(filepath.Join(s.nsPath, s.recordNames(key).lock), filepath.Join(parent, "lock-alias"))
			case "symlink-lock":
				lock := filepath.Join(s.nsPath, s.recordNames(key).lock)
				saved := filepath.Join(parent, "saved-lock")
				if err = os.Rename(lock, saved); err == nil {
					err = os.Symlink(saved, lock)
				}
			case "unsafe-record":
				err = os.Chmod(name, 0644)
			case "unsafe-lock":
				err = os.Chmod(filepath.Join(s.nsPath, s.recordNames(key).lock), 0644)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(t.Context(), key); !errors.Is(err, ErrUnavailable) {
				t.Fatal("unsafe read accepted")
			}
			if _, err := s.Put(t.Context(), key, []byte("replacement"), &rec.Version); !errors.Is(err, ErrUnavailable) {
				t.Fatal("unsafe replacement accepted")
			}
			if err := s.Delete(t.Context(), key, rec.Version); !errors.Is(err, ErrUnavailable) {
				t.Fatal("unsafe delete accepted")
			}
		})
	}
}

type plainOwnerInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i plainOwnerInfo) Sys() any { return &i.stat }

func TestPlainFileRejectsForeignOwner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	store, err := NewPlainFile(root, "plain")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	key := []byte("key")
	if _, err := store.Put(t.Context(), key, []byte("fixture"), nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root, store.nsPath, filepath.Join(store.nsPath, store.recordNames(key).data), filepath.Join(store.nsPath, store.recordNames(key).lock)} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		stat := *info.Sys().(*syscall.Stat_t)
		stat.Uid++
		foreign := plainOwnerInfo{info, stat}
		if info.IsDir() {
			err = validatePrivateDirInfo(foreign)
		} else {
			err = validatePrivateFileInfo(foreign)
		}
		if err == nil {
			t.Fatal("foreign owner admitted")
		}
	}
}

func TestPlainFileExistingDoesNotCreate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	if s, err := OpenExistingPlainFile(root, "plain"); err == nil {
		_ = s.Close()
		t.Fatal("missing root accepted")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("existing opener created root")
	}
}

func TestPlainFileInDirIsolationAndValidation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "credentials")
	s, err := NewPlainFileInDir(root, "chatgpt-plaintext", "mecatl/chatgpt/siwc/v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(canonicalRoot, "chatgpt-plaintext"); s.nsPath != want {
		t.Fatalf("nsPath = %q, want %q", s.nsPath, want)
	}
	key := []byte("oaiapp_123")
	written, err := s.Put(t.Context(), key, []byte("secret-bundle"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, plainDirectory)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default plainDirectory unexpectedly created: %v", err)
	}
	reopened, err := OpenExistingPlainFileInDir(root, "chatgpt-plaintext", "mecatl/chatgpt/siwc/v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Value, []byte("secret-bundle")) || !got.Version.Equal(written.Version) {
		t.Fatalf("reopened record mismatch: got %q", got.Value)
	}

	invalidDirs := []string{
		"",
		"../x",
		"a/b",
		`a\b`,
		".",
		"..",
		".hidden",
		"-leading-dash",
		"_leading_under",
		"ns-v1-foo",
		"ns-v1-",
		"UpperCase",
		"with space",
		"with\tcontrol",
		"with\x00null",
		strings.Repeat("a", maxPlainDirBytes+1),
	}
	for _, dir := range invalidDirs {
		t.Run("invalid_"+dir, func(t *testing.T) {
			missingRoot := filepath.Join(t.TempDir(), "should-not-exist")
			for _, open := range []func(string, string, string) (*PlainFileStore, error){
				NewPlainFileInDir,
				OpenExistingPlainFileInDir,
			} {
				store, err := open(missingRoot, dir, "plain")
				if store != nil {
					_ = store.Close()
				}
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("dir %q: err = %v, want ErrUnavailable", dir, err)
				}
				if _, statErr := os.Lstat(missingRoot); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("dir %q: root created on invalid dirName", dir)
				}
			}
		})
	}
}
