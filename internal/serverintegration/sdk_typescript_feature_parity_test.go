package serverintegration

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/serverkit/server"
)

// The TypeScript halves of the server's SDK parity checks. The serverkit module pins
// its registries into goldens under serverkit/server/testdata/sdkparity (the tests
// of the same names there fail when a registry and its golden disagree); these
// tests compare the goldens with the SDK sources in the checkout.

// sdkParityGolden reads one serverkit/server/testdata/sdkparity golden as a set.
func sdkParityGolden(t *testing.T, name string) map[string]struct{} {
	t.Helper()
	path := filepath.Join(repoRoot(t), "serverkit", "server", "testdata", "sdkparity", name)
	values := make(map[string]struct{})
	for _, line := range strings.Split(strings.TrimSuffix(readParitySource(t, path), "\n"), "\n") {
		if line == "" {
			t.Fatalf("%s has an empty line", path)
		}
		values[line] = struct{}{}
	}
	return values
}

func TestSDKServerFeatureVocabularyParity(t *testing.T) {
	path := filepath.Join(filepath.Dir(sdkTypescriptEventParityPaths(t).manifest), "server.ts")
	source := sourceBetween(t, readParitySource(t, path),
		"// BEGIN MECATL_SERVER_FEATURES", "// END MECATL_SERVER_FEATURES")
	typed := make(map[string]struct{})
	for _, match := range regexp.MustCompile(`(?m)^  [A-Za-z]+: "([a-z0-9_]+)",$`).FindAllStringSubmatch(source, -1) {
		if _, duplicate := typed[match[1]]; duplicate {
			t.Fatalf("duplicate SDK feature %q", match[1])
		}
		typed[match[1]] = struct{}{}
	}
	wire := sdkParityGolden(t, "features.golden")
	if missing, extra := setDifference(wire, typed), setDifference(typed, wire); len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("Go/TypeScript feature drift: missing=%v extra=%v", missing, extra)
	}
}

func TestSDKRunControls_Scenario1_FeatureRegistryParity(t *testing.T) {
	typed, err := os.ReadFile(filepath.Join(repoRoot(t), "sdk", "typescript", "src", "server.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(typed, []byte(`PromptFreeControls: "`+server.FeaturePromptFreeControls+`"`)) {
		t.Fatalf("TypeScript ServerFeature is missing %s", server.FeaturePromptFreeControls)
	}
}
