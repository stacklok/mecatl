//go:build linux

package clientauth

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// TestMain registers the Secret Service helper, so clientauth's Linux auto
// selection re-executes this binary and reaches a refused (absent) bus.
func TestLinuxAutoSelectionUsesRegisteredHelper(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "tcp:host="+host+",port="+port)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	root := filepath.Join(t.TempDir(), "root")
	sel, err := ResolveCredentialStore(t.Context(), root, CredentialStoreAuto)
	if err != nil || sel.Backend != CredentialBackendFile || !sel.NewlyPinned {
		t.Fatalf("auto selection = %#v, %v", sel, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "clientauth-credential-backend.json"))
	if err != nil || string(data) != `{"version":1,"backend":"file"}` {
		t.Fatalf("marker = %q, %v", data, err)
	}
}
