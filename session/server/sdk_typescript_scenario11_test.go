package server

import (
	"io/fs"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

func TestSDKReleaseManualDispatchIsDryRunOnly(t *testing.T) {
	t.Parallel()

	workflow, source := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	if !strings.Contains(source, "\n  workflow_dispatch:\n") {
		t.Fatal("SDK release workflow must expose a no-input workflow_dispatch dry run")
	}
	if got := sortedSDKScenario11Keys(workflow.Jobs); !reflect.DeepEqual(got, []string{"publish", "verify"}) {
		t.Fatalf("release jobs = %v, want exactly verify and publish", got)
	}
	verify := workflow.Jobs["verify"]
	publish := workflow.Jobs["publish"]
	if !reflect.DeepEqual(verify.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("verify permissions = %v, want contents: read only", verify.Permissions)
	}
	if !reflect.DeepEqual([]string(publish.Needs), []string{"verify"}) {
		t.Errorf("publish needs = %v, want [verify]", publish.Needs)
	}
	if publish.Environment != "npm-publish" {
		t.Errorf("publish environment = %q, want npm-publish", publish.Environment)
	}
	const publishCondition = "github.event_name == 'push' && startsWith(github.ref, 'refs/tags/sdk/typescript/v')"
	if publish.If != publishCondition {
		t.Errorf("publish if = %q, want %q", publish.If, publishCondition)
	}
	wantPublishPermissions := map[string]string{
		"contents": "read",
		"id-token": "write",
	}
	if !reflect.DeepEqual(publish.Permissions, wantPublishPermissions) {
		t.Errorf("publish permissions = %v, want %v", publish.Permissions, wantPublishPermissions)
	}

	uploads := 0
	for jobName, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
				uploads++
				if jobName != "verify" {
					t.Errorf("artifact upload is in %s, want verify", jobName)
				}
				if got := step.With["path"]; !strings.HasSuffix(got, "${{ steps.package.outputs.tarball }}") {
					t.Errorf("uploaded path = %q, want the one packed tarball", got)
				}
			}
		}
	}
	if uploads != 1 {
		t.Errorf("artifact upload count = %d, want exactly one", uploads)
	}
	if sdkScenario11StepNamed(verify, "Inspect exact packed inventory and consumers") < 0 {
		t.Error("verify does not reach the exact tarball inventory oracle")
	}

	installPattern := regexp.MustCompile(`(?m)\b(?:npm|pnpm|yarn)\s+(?:ci|install|add)\b`)
	for _, step := range publish.Steps {
		if installPattern.MatchString(step.Run) || strings.Contains(step.Run, "task sdk:") {
			t.Errorf("publish step %q installs or builds instead of consuming the artifact", step.Name)
		}
	}
}

func TestSDKTypescriptRelease_Scenario11_GenerationCleanlinessGate(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	workflow, _ := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	verify := workflow.Jobs["verify"]
	cleanIndex := sdkScenario11StepNamed(verify, "Verify generated contracts and SDK lockfile are clean")
	buildIndex := sdkScenario11RunContaining(verify, "task sdk:build")
	if cleanIndex < 0 || buildIndex < 0 || cleanIndex >= buildIndex {
		t.Fatalf("generation gate index = %d, build index = %d; generation gate must run first", cleanIndex, buildIndex)
	}
	clean := verify.Steps[cleanIndex].Run
	for _, proof := range []string{
		"task generate",
		"git diff --exit-code -- contracts/gen sdk/typescript/src/gen sdk/typescript/pnpm-lock.yaml cmd/mecatui/internal/timezones/zones.json",
		"git status --porcelain --untracked-files=all -- contracts/gen sdk/typescript/src/gen sdk/typescript/pnpm-lock.yaml cmd/mecatui/internal/timezones/zones.json",
	} {
		if !strings.Contains(clean, proof) {
			t.Errorf("generation cleanliness gate is missing %q", proof)
		}
	}

	var workspace struct {
		AllowBuilds           map[string]bool `yaml:"allowBuilds"`
		OnlyBuiltDependencies []string        `yaml:"onlyBuiltDependencies"`
	}
	readSDKScenario11YAML(t, filepath.Join(root, "sdk", "typescript", "pnpm-workspace.yaml"), &workspace)
	if !reflect.DeepEqual(workspace.AllowBuilds, map[string]bool{"esbuild": true}) {
		t.Errorf("allowBuilds = %v, want exact esbuild allowlist", workspace.AllowBuilds)
	}
	if !reflect.DeepEqual(workspace.OnlyBuiltDependencies, []string{"esbuild"}) {
		t.Errorf("onlyBuiltDependencies = %v, want exact esbuild allowlist", workspace.OnlyBuiltDependencies)
	}

	var manifest struct {
		License       string `json:"license"`
		PublishConfig struct {
			Access   *string `json:"access"`
			Registry string  `json:"registry"`
		} `json:"publishConfig"`
		Repository struct {
			Directory string `json:"directory"`
			Type      string `json:"type"`
			URL       string `json:"url"`
		} `json:"repository"`
	}
	readSDKScenario11JSON(t, filepath.Join(root, "sdk", "typescript", "package.json"), &manifest)
	if manifest.License != "Apache-2.0" || manifest.PublishConfig.Registry != "https://registry.npmjs.org" || manifest.PublishConfig.Access == nil || *manifest.PublishConfig.Access != "public" {
		t.Errorf("release metadata license/registry/access = %q/%q/%v", manifest.License, manifest.PublishConfig.Registry, manifest.PublishConfig.Access)
	}
	wantRepository := struct {
		Directory string `json:"directory"`
		Type      string `json:"type"`
		URL       string `json:"url"`
	}{"sdk/typescript", "git", "https://github.com/stacklok/mecatl.git"}
	if manifest.Repository != wantRepository {
		t.Errorf("repository = %+v, want %+v", manifest.Repository, wantRepository)
	}
	packedGate := verify.Steps[sdkScenario11StepNamed(verify, "Verify packed manifest release metadata")].Run
	for _, proof := range []string{"package/package.json", "EXPECTED_VERSION", "Apache-2.0", "publishConfig.registry", "publishConfig.access", "https://registry.npmjs.org", "public", "sdk/typescript"} {
		if !strings.Contains(packedGate, proof) {
			t.Errorf("packed manifest gate is missing %q", proof)
		}
	}

	ciWorkflow := string(readSDKScenario11File(t, filepath.Join(root, ".github", "workflows", "ci.yml")))
	if !strings.Contains(ciWorkflow, "run: task sdk:audit") {
		t.Error("SDK CI job lacks the complete dependency-closure vulnerability gate")
	}
	if sdkScenario11RunContaining(verify, "task sdk:audit") < 0 {
		t.Error("release verification does not re-run the dependency vulnerability gate")
	}
}

func TestSDKTrustedPublishingNoStoredCredentials(t *testing.T) {
	t.Parallel()

	workflow, source := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	if !reflect.DeepEqual(workflow.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("workflow permissions = %v, want contents: read only", workflow.Permissions)
	}
	publish := workflow.Jobs["publish"]
	wantPublishPermissions := map[string]string{
		"contents": "read",
		"id-token": "write",
	}
	if !reflect.DeepEqual(publish.Permissions, wantPublishPermissions) {
		t.Errorf("publish permissions = %v, want %v", publish.Permissions, wantPublishPermissions)
	}
	idTokenJobs := 0
	for jobName, job := range workflow.Jobs {
		if _, ok := job.Permissions["id-token"]; ok {
			idTokenJobs++
			if jobName != "publish" || job.Permissions["id-token"] != "write" {
				t.Errorf("unexpected id-token permission on %s: %q", jobName, job.Permissions["id-token"])
			}
		}
		if jobName != "publish" && !reflect.DeepEqual(job.Permissions, map[string]string{"contents": "read"}) {
			t.Errorf("non-publish job %s permissions = %v, want contents: read only", jobName, job.Permissions)
		}
	}
	if idTokenJobs != 1 {
		t.Errorf("id-token job count = %d, want exactly one", idTokenJobs)
	}
	if _, ok := publish.Env["NODE_AUTH_TOKEN"]; ok {
		t.Errorf("publish must not set NODE_AUTH_TOKEN, got %q", publish.Env["NODE_AUTH_TOKEN"])
	}
	if secretReferences := regexp.MustCompile(`secrets\.[A-Za-z_][A-Za-z0-9_]*`).FindAllString(source, -1); len(secretReferences) != 0 {
		t.Errorf("secret references = %v, want none", secretReferences)
	}
	for _, forbidden := range []string{
		"NPM_TOKEN", "_authToken", "npm_config_", "contents: write",
		"pull-requests:", "issues:", "--provenance", ".npmrc", "--access",
		"packages: write", "attestations: write", "actions/attest-build-provenance@",
		"gh attestation", "npm.pkg.github.com", "NODE_AUTH_TOKEN",
	} {
		if strings.Contains(source, forbidden) {
			t.Errorf("release workflow contains forbidden credential/authority text %q", forbidden)
		}
	}
	if regexp.MustCompile(`(?m)^\s*npm publish(?:\s|$)`).MatchString(source) {
		t.Error("release workflow grants direct npm publish authority instead of staging")
	}

	for jobName, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if step.Uses != "" && !regexp.MustCompile(`@[0-9a-f]{40}$`).MatchString(step.Uses) {
				t.Errorf("%s action is not SHA-pinned: %s", jobName, step.Uses)
			}
		}
	}
	downloadIndex := sdkScenario11ActionIndex(publish, "actions/download-artifact@")
	integrityIndex := sdkScenario11StepNamed(publish, "Re-verify downloaded tarball integrity")
	stageIndex := sdkScenario11StepNamed(publish, "Stage downloaded tarball")
	summaryIndex := sdkScenario11StepNamed(publish, "Record staged artifact and approval instructions")
	if downloadIndex < 0 || integrityIndex <= downloadIndex || stageIndex <= integrityIndex ||
		summaryIndex <= stageIndex {
		t.Fatalf("download/integrity/stage/summary ordering = %d/%d/%d/%d",
			downloadIndex, integrityIndex, stageIndex, summaryIndex)
	}
	if sdkScenario11ActionIndex(publish, "actions/attest-build-provenance@") >= 0 {
		t.Error("staging must not mint a separate GitHub artifact attestation")
	}
	stage := publish.Steps[stageIndex]
	if stage.ID != "stage" {
		t.Errorf("stage step id = %q, want stage", stage.ID)
	}
	for _, proof := range []string{
		`npm stage publish "./${TARBALL}" --json`, "@stacklok-oss/mecatl-sdk",
		"candidate.name", "candidate.version", "candidate.integrity", "candidate.stageId",
		"EXPECTED_INTEGRITY", "GITHUB_OUTPUT",
	} {
		if !strings.Contains(stage.Run, proof) {
			t.Errorf("staged candidate gate is missing %q", proof)
		}
	}
	summary := publish.Steps[summaryIndex]
	if summary.Env["INTEGRITY"] != "${{ needs.verify.outputs.integrity }}" ||
		summary.Env["STAGE_ID"] != "${{ steps.stage.outputs.stage_id }}" ||
		!strings.Contains(summary.Run, "$GITHUB_STEP_SUMMARY") ||
		!strings.Contains(summary.Run, "2FA") ||
		!strings.Contains(summary.Run, "npm stage view") ||
		!strings.Contains(summary.Run, "npm stage download") ||
		!strings.Contains(summary.Run, "npm view") ||
		!strings.Contains(summary.Run, "dist.integrity") ||
		!strings.Contains(summary.Run, "dist.attestations") {
		t.Error("stage summary does not record candidate evidence, approval, and post-approval verification")
	}
	setupNode := sdkScenario11Action(publish, "actions/setup-node@")
	if setupNode == nil || setupNode.With["node-version"] != "26.13.1" {
		t.Errorf("publish Node setup = %v, want exact Node 26.13.1", setupNode)
	}
	if _, ok := setupNode.With["registry-url"]; ok {
		t.Errorf("publish must not set registry-url, got %v", setupNode.With)
	}
	floorRun := publish.Steps[sdkScenario11StepNamed(publish, "Assert npm toolchain floors")].Run
	if !strings.Contains(floorRun, "22.14.0") || !strings.Contains(floorRun, `test "$(npm --version)" = "11.20.0"`) {
		t.Error("staging does not assert the Node and npm stage publishing floors")
	}
	packRun := workflow.Jobs["verify"].Steps[sdkScenario11StepNamed(workflow.Jobs["verify"], "Pack SDK and record integrity")].Run
	if !strings.Contains(packRun, `stacklok-oss-mecatl-sdk-${VERSION}.tgz`) {
		t.Error("verify does not assert the scoped public tarball basename")
	}
}

func TestSDKReleaseTagTriggerIsolation(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	sdkWorkflow, _ := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	rootWorkflow, _ := readSDKScenario11Workflow(t, filepath.Join(root, ".github", "workflows", "release.yml"))
	if !reflect.DeepEqual(sdkWorkflow.On.Push.Tags, []string{"sdk/typescript/v*"}) {
		t.Fatalf("SDK push tags = %v, want exact path-qualified pattern", sdkWorkflow.On.Push.Tags)
	}
	if !reflect.DeepEqual(rootWorkflow.On.Push.Tags, []string{"v*"}) {
		t.Fatalf("root push tags = %v, want exact root pattern", rootWorkflow.On.Push.Tags)
	}
	for _, pattern := range append(append([]string{}, sdkWorkflow.On.Push.Tags...), rootWorkflow.On.Push.Tags...) {
		if strings.Contains(pattern, "**") {
			t.Errorf("tag pattern %q uses recursive globbing", pattern)
		}
	}

	tests := []struct {
		tag       string
		sdk, root bool
	}{
		{"sdk/typescript/v0.0.1", true, false},
		{"v0.0.1", false, true},
		{"sdk/typescript/v9.9.9", true, false},
		{"v1.2.3", false, true},
	}
	for _, test := range tests {
		if got := githubSingleStarTagMatch(t, sdkWorkflow.On.Push.Tags[0], test.tag); got != test.sdk {
			t.Errorf("SDK matcher(%q) = %v, want %v", test.tag, got, test.sdk)
		}
		if got := githubSingleStarTagMatch(t, rootWorkflow.On.Push.Tags[0], test.tag); got != test.root {
			t.Errorf("root matcher(%q) = %v, want %v", test.tag, got, test.root)
		}
	}
}

func TestSDKTypescriptRelease_Scenario11_WorkflowBounding(t *testing.T) {
	t.Parallel()

	workflow, source := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	if workflow.Concurrency.Group != "release-sdk-typescript-${{ github.ref }}" {
		t.Errorf("concurrency group = %q", workflow.Concurrency.Group)
	}
	if workflow.Concurrency.CancelInProgress == nil || *workflow.Concurrency.CancelInProgress {
		t.Error("release concurrency must declare cancel-in-progress: false")
	}
	for name, job := range workflow.Jobs {
		if job.RunsOn != "ubuntu-24.04" {
			t.Errorf("job %s runs-on = %q, want ubuntu-24.04", name, job.RunsOn)
		}
		if job.TimeoutMinutes <= 0 {
			t.Errorf("job %s lacks a positive timeout-minutes", name)
		}
	}
	if strings.Contains(source, "ubuntu-latest") {
		t.Error("release workflow must never use ubuntu-latest")
	}
}

func TestSDKTypescriptRelease_Scenario11_PackedLicenseProvenance(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	workflow, _ := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	verify := workflow.Jobs["verify"]
	inventoryIndex := sdkScenario11StepNamed(verify, "Inspect exact packed inventory and consumers")
	provenanceIndex := sdkScenario11StepNamed(verify, "Verify packed license provenance")
	uploadIndex := sdkScenario11ActionIndex(verify, "actions/upload-artifact@")
	if inventoryIndex < 0 || provenanceIndex <= inventoryIndex || uploadIndex <= provenanceIndex {
		t.Fatalf("inventory/provenance/upload ordering = %d/%d/%d", inventoryIndex, provenanceIndex, uploadIndex)
	}
	provenance := verify.Steps[provenanceIndex].Run
	for _, proof := range []string{
		"git grep -n 'SPDX-License-Identifier:'",
		"contracts/proto/mecatl/v1",
		"sdk/typescript/src",
		"SPDX-License-Identifier: Apache-2.0",
	} {
		if !strings.Contains(provenance, proof) {
			t.Errorf("license provenance gate is missing %q", proof)
		}
	}

	var blockers []string
	collect := func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || (filepath.Ext(file) != ".ts" && filepath.Ext(file) != ".proto") {
			return nil
		}
		contents := string(readSDKScenario11File(t, file))
		for _, line := range strings.Split(contents, "\n") {
			if strings.Contains(line, "SPDX-License-Identifier:") && !strings.Contains(line, "SPDX-License-Identifier: Apache-2.0") {
				rel, relErr := filepath.Rel(root, file)
				if relErr != nil {
					t.Fatalf("relativize blocker: %v", relErr)
				}
				blockers = append(blockers, filepath.ToSlash(rel))
			}
		}
		return nil
	}
	for _, sourceRoot := range []string{
		filepath.Join(root, "contracts", "proto", "mecatl", "v1"),
		filepath.Join(root, "sdk", "typescript", "src", "gen"),
	} {
		if err := filepath.WalkDir(sourceRoot, collect); err != nil {
			t.Fatalf("walk provenance root %s: %v", sourceRoot, err)
		}
	}
	sort.Strings(blockers)
	if len(blockers) != 0 {
		t.Errorf("non-Apache packed provenance blockers = %v, want none", blockers)
	}
}

// path.Match models GitHub's load-bearing tag rule here: a single '*' does not
// consume '/', while literal slash-separated path segments must match exactly.
func githubSingleStarTagMatch(t *testing.T, pattern, tag string) bool {
	t.Helper()
	matched, err := path.Match(pattern, tag)
	if err != nil {
		t.Fatalf("invalid tag pattern %q: %v", pattern, err)
	}
	return matched
}

func sdkScenario11ReleaseWorkflow(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), ".github", "workflows", "release-sdk-typescript.yml")
}

func readSDKScenario11YAML(t *testing.T, file string, target any) {
	t.Helper()
	if err := yaml.Unmarshal(readSDKScenario11File(t, file), target); err != nil {
		t.Fatalf("parse YAML %s: %v", file, err)
	}
}

func sortedSDKScenario11Keys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sdkScenario11RunContaining(job sdkScenario11Job, fragment string) int {
	for i, step := range job.Steps {
		if strings.Contains(step.Run, fragment) {
			return i
		}
	}
	return -1
}

func sdkScenario11Action(job sdkScenario11Job, prefix string) *sdkScenario11Step {
	index := sdkScenario11ActionIndex(job, prefix)
	if index < 0 {
		return nil
	}
	return &job.Steps[index]
}
