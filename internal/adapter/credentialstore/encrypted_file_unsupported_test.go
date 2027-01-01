//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package credentialstore

import (
	"errors"
	"testing"
)

func TestEncryptedFileUnsupported(t *testing.T) {
	if store, err := NewEncryptedFile("ignored", "namespace", make([]byte, 32)); store != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("NewEncryptedFile = %v, %v", store, err)
	}
	if store, err := OpenExistingEncryptedFile("ignored", "namespace", make([]byte, 32)); store != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("OpenExistingEncryptedFile = %v, %v", store, err)
	}
	var stub EncryptedFileStore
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
