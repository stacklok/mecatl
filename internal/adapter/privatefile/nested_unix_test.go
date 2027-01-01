//go:build linux || darwin

package privatefile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func nestedMutate([]byte) ([]byte, bool, error) { return []byte("new\n"), false, nil }

func mustMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
	}
}

func TestUpdateNestedCreatesEveryMissingLevelPrivately(t *testing.T) {
	base := t.TempDir()
	profile := filepath.Join(base, "mecatl", "profiles", "fresh")
	path := filepath.Join(profile, "settings.yaml")

	state, err := UpdateNested(t.Context(), path, path, 1024, nestedMutate)
	if state != CommitDurable || err != nil {
		t.Fatalf("UpdateNested = %s, %v", state, err)
	}
	for _, dir := range []string{filepath.Join(base, "mecatl"), filepath.Join(base, "mecatl", "profiles"), profile} {
		mustMode(t, dir, 0o700)
	}
	mustMode(t, path, 0o600)

	// An existing private chain is reused.
	if state, err = UpdateNested(t.Context(), path, path, 1024, nestedMutate); err != nil || state != CommitDurable {
		t.Fatalf("second UpdateNested = %s, %v", state, err)
	}
}

func TestUpdateNestedRejectsOtherPaths(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "a", "b", "settings.yaml")
	other := filepath.Join(base, "x", "y", "settings.yaml")
	// Only the named conventional target may create parents.
	if state, err := UpdateNested(t.Context(), other, path, 1024, nestedMutate); state != CommitNotApplied || err == nil {
		t.Fatalf("non-conventional path created parents: %s, %v", state, err)
	}
	if state, err := UpdateNested(t.Context(), path, "", 1024, nestedMutate); state != CommitNotApplied || err == nil {
		t.Fatalf("empty conventional path created parents: %s, %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(base, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected update left directories behind")
	}
}

func TestUpdateNestedRejectsSymlinkedComponents(t *testing.T) {
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		link string // relative path of the planted symlink
		to   string
	}{
		{"dangling intermediate level", "mecatl/profiles", filepath.Join(outside, "gone")},
		{"dangling profile directory", "mecatl/profiles/fresh", filepath.Join(outside, "gone")},
		{"profile directory aliasing a private directory", "mecatl/profiles/fresh", outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			if err := os.MkdirAll(filepath.Join(base, filepath.Dir(tc.link)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.to, filepath.Join(base, tc.link)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(base, "mecatl", "profiles", "fresh", "settings.yaml")
			if state, err := UpdateNested(t.Context(), path, path, 1024, nestedMutate); state != CommitNotApplied || err == nil {
				t.Fatalf("UpdateNested through symlink = %s, %v", state, err)
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("write escaped through symlink: %v %v", entries, err)
			}
		})
	}

	t.Run("symlinked target", func(t *testing.T) {
		base := t.TempDir()
		profile := filepath.Join(base, "mecatl", "profiles", "fresh")
		path := filepath.Join(profile, "settings.yaml")
		if _, err := UpdateNested(t.Context(), path, path, 1024, nestedMutate); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(profile, "real.yaml")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if state, err := UpdateNested(t.Context(), path, path, 1024, nestedMutate); state != CommitNotApplied || err == nil {
			t.Fatalf("UpdateNested through symlinked target = %s, %v", state, err)
		}
	})
}
