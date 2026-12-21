package serverintegration

import (
	"path/filepath"
	"regexp"
	"testing"
)

func TestSDKServerDiscovery_Scenario4_ConstantRegistryParity(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	typescript := readParitySource(t, filepath.Join(root, "sdk", "typescript", "src", "server.ts"))
	deploymentSource := readParitySource(t, filepath.Join(root, "cmd", "mecated", "deploymentid.go"))
	typescriptDeploymentLimit := singleSourceValue(
		t,
		typescript,
		regexp.MustCompile(`(?m)^const MAX_DEPLOYMENT_ID_BYTES = ([0-9]+);$`),
		"TypeScript deployment byte limit",
	)
	goDeploymentLimit := singleSourceValue(
		t,
		deploymentSource,
		regexp.MustCompile(`(?m)^const maxDeploymentIDLen = ([0-9]+)$`),
		"Go deployment byte limit",
	)
	if typescriptDeploymentLimit != goDeploymentLimit {
		t.Fatalf("TypeScript deployment byte limit = %s, want Go maxDeploymentIDLen %s", typescriptDeploymentLimit, goDeploymentLimit)
	}

	typedFeatures := sourceCaptureSet(
		t,
		sourceBetween(t, typescript, "export const ServerFeature = {", "} as const;"),
		regexp.MustCompile(`(?m)^  [A-Za-z][A-Za-z0-9]*: "([a-z0-9_]+)",$`),
		"TypeScript server features",
	)
	// The server's feature registry, pinned by the serverkit/server test of the same name.
	wireFeatures := sdkParityGolden(t, "features.golden")
	assertParitySets(t, "Go/TypeScript server-feature registry", wireFeatures, typedFeatures)

	typedPostures := sourceCaptureSet(
		t,
		sourceBetween(t, typescript, "export const ServerPosture = {", "} as const;"),
		regexp.MustCompile(`(?m)^  [A-Za-z][A-Za-z0-9]*: "([a-z]+)",$`),
		"TypeScript server postures",
	)
	postureSource := readParitySource(t, filepath.Join(root, "internal", "app", "posture.go"))
	wirePostures := sourceCaptureSet(
		t,
		sourceBetween(t, postureSource, "func (p Posture) String() string {", "\n}"),
		regexp.MustCompile(`return "([a-z]+)"`),
		"Go server postures",
	)
	assertParitySets(t, "Go/TypeScript server-posture registry", wirePostures, typedPostures)
}
