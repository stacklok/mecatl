// Package chatgpttest provides offline Sign in with ChatGPT fixtures:
// PlantRegistration for tests that only need the filesystem-only inspection
// seam, and Harness, a fake OpenAI backend driving the real login, logout,
// and token flows.
package chatgpttest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
)

// PlantRegistration writes an active, plan-enabled registrations.json under
// root so chatgpt.HasRegistration reports true. It stores no credentials: a
// command-root test may observe whether the root is consulted, never a token.
func PlantRegistration(t testing.TB, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// MkdirAll leaves pre-existing parents and is subject to umask.
	if err := os.Chmod(root, 0o700); err != nil { // #nosec G302 -- owner-only directory, not a file.
		t.Fatal(err)
	}
	body := `{"version":1,"active_client_id":"oaiapp_test","registrations":{"oaiapp_test":` +
		`{"client_id":"oaiapp_test","issuer":"` + chatgpt.Issuer + `","subject":"sub-test","email":"",` +
		`"plan_usage_enabled":true,"signed_out":false,"updated_at":"` + time.Unix(1_700_000_000, 0).UTC().Format(time.RFC3339) + `"}}}`
	if err := os.WriteFile(filepath.Join(root, "registrations.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := chatgpt.HasRegistration(root); err != nil || !ok {
		t.Fatalf("planted registration not recognized: ok=%v err=%v", ok, err)
	}
}
