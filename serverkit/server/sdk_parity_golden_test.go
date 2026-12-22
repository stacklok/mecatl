package server

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// updateSDKParity rewrites the SDK parity goldens from the registries.
var updateSDKParity = flag.Bool("update", false, "rewrite testdata/sdkparity/*.golden from the server registries")

// The TypeScript SDK lives outside this module, so the parity checks are split in
// two. The tests here pin the server's registries into goldens under
// testdata/sdkparity; the tests of the same names in internal/serverintegration
// compare those goldens with the SDK sources in the checkout. A registry change
// fails here until the golden is rewritten (go test ./server -run SDK -update
// from serverkit/, or go test ./serverkit/server -run SDK -update from the
// repository root), and the rewritten golden fails there until the SDK follows.

// sdkParityWireErrorCodes is every error code either transport can carry.
func sdkParityWireErrorCodes() []string {
	codes := []string{genericErrorEntry.Code}
	for _, entry := range errorRegistry {
		codes = append(codes, entry.Code)
	}
	for _, entry := range httpStatusEntries {
		codes = append(codes, entry.Code)
	}
	slices.Sort(codes)
	return slices.Compact(codes)
}

func TestSDKTypescriptCore_Scenario3_ErrorCodeParity(t *testing.T) {
	t.Parallel()
	assertSDKParityGolden(t, "error_codes.golden", sdkParityWireErrorCodes())
}

func TestSDKServerDiscovery_Scenario4_ConstantRegistryParity(t *testing.T) {
	t.Parallel()
	assertSDKParityGolden(t, "features.golden", allFeatures)
}

func TestSDKServerFeatureVocabularyParity(t *testing.T) {
	assertSDKParityGolden(t, "features.golden", allFeatures)
}

// assertSDKParityGolden compares want, one value per line, with the named golden,
// or rewrites the golden under -update.
func assertSDKParityGolden(t *testing.T, name string, want []string) {
	t.Helper()
	path := filepath.Join("testdata", "sdkparity", name)
	content := strings.Join(want, "\n") + "\n"
	if *updateSDKParity {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s (rewrite it with -update): %v", path, err)
	}
	if string(got) != content {
		t.Fatalf("%s is stale; rewrite it with `go test ./serverkit/server -run SDK -update` from the repository root (or ./server from serverkit/) and update the TypeScript SDK to match:\ngot:\n%s\nwant:\n%s", path, got, content)
	}
}
