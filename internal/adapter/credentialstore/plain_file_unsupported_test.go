//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package credentialstore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPlainFileUnsupportedFailsBeforeMutation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	for _, open := range []func() (*PlainFileStore, error){
		func() (*PlainFileStore, error) { return NewPlainFile(root, "plain") },
		func() (*PlainFileStore, error) { return OpenExistingPlainFile(root, "plain") },
		func() (*PlainFileStore, error) { return NewPlainFileInDir(root, "chatgpt-plaintext", "plain") },
		func() (*PlainFileStore, error) { return OpenExistingPlainFileInDir(root, "chatgpt-plaintext", "plain") },
	} {
		store, err := open()
		if store != nil || !errors.Is(err, ErrUnavailable) {
			t.Fatal("unsupported platform admitted store")
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatal("unsupported platform mutated filesystem")
		}
	}
	var stub PlainFileStore
	ctx := t.Context()
	if _, err := stub.Get(ctx, []byte("k")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Get = %v, want ErrUnavailable", err)
	}
	if _, err := stub.Put(ctx, []byte("k"), []byte("v"), nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Put = %v, want ErrUnavailable", err)
	}
	if err := stub.Delete(ctx, []byte("k"), Version{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Delete = %v, want ErrUnavailable", err)
	}
	if _, err := stub.ReplaceCorrupt(ctx, []byte("k"), []byte("v")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ReplaceCorrupt = %v, want ErrUnavailable", err)
	}
	if err := stub.DeleteCorrupt(ctx, []byte("k")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("DeleteCorrupt = %v, want ErrUnavailable", err)
	}
	if err := stub.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if caps := stub.Capabilities(); caps != (Capabilities{}) {
		t.Fatalf("Capabilities = %+v, want zero", caps)
	}
}
