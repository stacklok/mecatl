package serverintegration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/stacklok/mecatl/internal/adapter/gitenv"
	"github.com/stacklok/mecatl/internal/adapter/procgroup"
)

func TestSDKTypescriptRelease_Scenario11_TagVersionParity(t *testing.T) {
	t.Parallel()

	workflow, _ := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	verify := workflow.Jobs["verify"]
	checkout := sdkScenario11Action(verify, "actions/checkout@")
	if checkout == nil {
		t.Fatal("verify has no checkout action")
	}
	if checkout.With["ref"] != "${{ github.sha }}" || checkout.With["fetch-depth"] != "0" {
		t.Errorf("checkout inputs = %v, want immutable SHA with full ancestry", checkout.With)
	}
	identityIndex := sdkScenario11StepNamed(verify, "Validate immutable release identity")
	installIndex := sdkScenario11RunContaining(verify, "task sdk:install")
	if identityIndex < 0 || installIndex < 0 || identityIndex >= installIndex {
		t.Fatalf("identity gate index = %d, install index = %d; identity must run first", identityIndex, installIndex)
	}
	identity := verify.Steps[identityIndex].Run
	for _, proof := range []string{
		`^sdk/typescript/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`,
		`test "$release_tag" = "sdk/typescript/v${manifest_version}"`,
		`test "$(git rev-parse "${release_tag}^{commit}")" = "$GITHUB_SHA"`,
		`git merge-base --is-ancestor "$GITHUB_SHA" origin/main`,
	} {
		if !strings.Contains(identity, proof) {
			t.Errorf("identity gate is missing %q", proof)
		}
	}
	exerciseSDKScenario11IdentityGate(t, identity)
}

const (
	sdkScenario11CommandTimeout   = 30 * time.Second
	sdkScenario11CommandWaitDelay = time.Second
)

func runSDKScenario11Command(t *testing.T, timeout time.Duration, dir, name string, env []string, args ...string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(gitenv.Scrub(os.Environ()), env...)
	cmd.WaitDelay = sdkScenario11CommandWaitDelay
	procgroup.Configure(cmd)
	output, err := cmd.CombinedOutput()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return string(output), fmt.Errorf("%s %v in %s: %w\n%s", name, args, dir, ctxErr, output)
	}
	if err != nil {
		return string(output), fmt.Errorf("%s %v in %s: %w\n%s", name, args, dir, err, output)
	}
	return string(output), nil
}

func exerciseSDKScenario11IdentityGate(t *testing.T, script string) {
	t.Helper()

	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		runArgs := append([]string{"-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false"}, args...)
		output, err := runSDKScenario11Command(t, sdkScenario11CommandTimeout, repo, "git", nil, runArgs...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(output)
	}
	runGit("init", "--initial-branch=main")
	runGit("config", "user.name", "Scenario 11 fixture")
	runGit("config", "user.email", "scenario11@example.invalid")
	manifestPath := filepath.Join(repo, "sdk", "typescript", "package.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		t.Fatalf("create fixture package directory: %v", err)
	}
	writeManifest := func(version string) {
		t.Helper()
		contents := []byte(`{"version":"` + version + `"}` + "\n")
		if err := os.WriteFile(manifestPath, contents, 0o644); err != nil {
			t.Fatalf("write fixture manifest: %v", err)
		}
	}
	writeManifest("0.0.1")
	runGit("add", "sdk/typescript/package.json")
	runGit("commit", "--no-gpg-sign", "--no-verify", "-m", "fixture main")
	mainSHA := runGit("rev-parse", "HEAD")
	runGit("update-ref", "refs/remotes/origin/main", mainSHA)
	runGit("tag", "--no-sign", "sdk/typescript/v0.0.1", mainSHA)
	runGit("tag", "--no-sign", "sdk/typescript/v0.0.9", mainSHA)

	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("create fixture bin directory: %v", err)
	}
	fakeNode := filepath.Join(binDir, "node")
	if err := os.WriteFile(fakeNode, []byte("#!/bin/sh\nprintf '%s\\n' \"$NODE_MANIFEST_VERSION\"\n"), 0o755); err != nil {
		t.Fatalf("write fake node: %v", err)
	}

	runIdentity := func(name, eventName, ref, sha, manifestVersion string, wantSuccess bool) {
		t.Helper()
		outputFile := filepath.Join(t.TempDir(), "github-output")
		output, err := runSDKScenario11Command(t, sdkScenario11CommandTimeout, repo, "bash", []string{
			"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"EVENT_NAME=" + eventName,
			"GITHUB_REF=" + ref,
			"GITHUB_SHA=" + sha,
			"GITHUB_OUTPUT=" + outputFile,
			"NODE_MANIFEST_VERSION=" + manifestVersion,
		}, "-c", script)
		if wantSuccess && err != nil {
			t.Fatalf("%s: identity gate failed: %v", name, err)
		}
		if !wantSuccess && err == nil {
			t.Fatalf("%s: identity gate unexpectedly succeeded\n%s", name, output)
		}
		if !wantSuccess {
			return
		}
		got := strings.TrimSpace(string(readSDKScenario11File(t, outputFile)))
		if want := "version=" + manifestVersion; got != want {
			t.Fatalf("%s: identity output = %q, want %q", name, got, want)
		}
	}

	runIdentity("valid release", "push", "refs/tags/sdk/typescript/v0.0.1", mainSHA, "0.0.1", true)
	runIdentity("prerelease tag", "push", "refs/tags/sdk/typescript/v0.0.1-rc.1", mainSHA, "0.0.1", false)
	runIdentity("tag/version mismatch", "push", "refs/tags/sdk/typescript/v0.0.9", mainSHA, "0.0.1", false)

	writeManifest("0.0.2")
	runGit("add", "sdk/typescript/package.json")
	runGit("commit", "--no-gpg-sign", "--no-verify", "-m", "fixture unmerged release")
	unmergedSHA := runGit("rev-parse", "HEAD")
	runGit("tag", "--no-sign", "sdk/typescript/v0.0.2", unmergedSHA)
	runIdentity("checkout SHA mismatch", "workflow_dispatch", "refs/heads/fixture", mainSHA, "0.0.1", false)
	runGit("checkout", "--detach", mainSHA)
	runIdentity("tag commit mismatch", "push", "refs/tags/sdk/typescript/v0.0.2", mainSHA, "0.0.2", false)
	runGit("checkout", "--detach", unmergedSHA)
	runIdentity("unmerged release", "push", "refs/tags/sdk/typescript/v0.0.2", unmergedSHA, "0.0.2", false)
	runIdentity("manual dry run", "workflow_dispatch", "refs/heads/fixture", unmergedSHA, "0.0.2", true)
}

func TestSDKTypescriptRelease_Scenario11_HostileAmbientGitConfigIsIgnored(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "helper-invoked")
	helper := filepath.Join(t.TempDir(), "hostile-helper")
	helperBody := "#!/bin/sh\nprintf '%s\\n' \"$0 $*\" >> \"$SCENARIO11_HELPER_MARKER\"\nexit 1\n"
	if err := os.WriteFile(helper, []byte(helperBody), 0o755); err != nil {
		t.Fatalf("write hostile helper: %v", err)
	}
	hooksDir := t.TempDir()
	for _, hook := range []string{"pre-commit", "post-checkout"} {
		if err := os.WriteFile(filepath.Join(hooksDir, hook), []byte(helperBody), 0o755); err != nil {
			t.Fatalf("write hostile %s hook: %v", hook, err)
		}
	}
	globalConfig := filepath.Join(t.TempDir(), "hostile-gitconfig")
	config := "[commit]\n\tgpgSign = true\n[tag]\n\tgpgSign = true\n[gpg]\n\tprogram = " + helper + "\n[core]\n\teditor = " + helper + "\n\thooksPath = " + hooksDir + "\n"
	if err := os.WriteFile(globalConfig, []byte(config), 0o600); err != nil {
		t.Fatalf("write hostile global git config: %v", err)
	}

	t.Setenv("SCENARIO11_HELPER_MARKER", marker)
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_COUNT", "3")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	t.Setenv("GIT_CONFIG_KEY_1", "tag.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_1", "true")
	t.Setenv("GIT_CONFIG_KEY_2", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_2", hooksDir)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "not-a-repository"))
	t.Setenv("GIT_EDITOR", helper)
	t.Setenv("GIT_SEQUENCE_EDITOR", helper)

	workflow, _ := readSDKScenario11Workflow(t, sdkScenario11ReleaseWorkflow(t))
	verify := workflow.Jobs["verify"]
	identityIndex := sdkScenario11StepNamed(verify, "Validate immutable release identity")
	if identityIndex < 0 {
		t.Fatal("verify has no immutable release identity step")
	}
	exerciseSDKScenario11IdentityGate(t, verify.Steps[identityIndex].Run)
	if invocation, err := os.ReadFile(marker); err == nil {
		t.Fatalf("hostile ambient git helper was invoked: %s", invocation)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read hostile helper marker: %v", err)
	}
}

func sdkScenario11ReleaseWorkflow(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), ".github", "workflows", "release-sdk-typescript.yml")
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

type sdkScenario11Workflow struct {
	On struct {
		Push struct {
			Branches []string `yaml:"branches"`
			Paths    []string `yaml:"paths"`
			Tags     []string `yaml:"tags"`
		} `yaml:"push"`
	} `yaml:"on"`
	Permissions map[string]string           `yaml:"permissions"`
	Concurrency sdkScenario11Concurrency    `yaml:"concurrency"`
	Jobs        map[string]sdkScenario11Job `yaml:"jobs"`
}

type sdkScenario11Concurrency struct {
	Group            string `yaml:"group"`
	CancelInProgress *bool  `yaml:"cancel-in-progress"`
}

type sdkScenario11Job struct {
	Env            map[string]string   `yaml:"env"`
	Environment    string              `yaml:"environment"`
	If             string              `yaml:"if"`
	Needs          sdkScenario11Needs  `yaml:"needs"`
	Outputs        map[string]string   `yaml:"outputs"`
	Permissions    map[string]string   `yaml:"permissions"`
	RunsOn         string              `yaml:"runs-on"`
	Steps          []sdkScenario11Step `yaml:"steps"`
	TimeoutMinutes int                 `yaml:"timeout-minutes"`
}

// sdkScenario11Needs models a job's `needs:`, which GitHub accepts as either a single job id
// or a sequence of them. Typing it as a bare string parses the SDK release workflow but fails
// outright on release.yml's `needs: [guard, publish-mecak8s]`.
type sdkScenario11Needs []string

func (n *sdkScenario11Needs) UnmarshalYAML(b []byte) error {
	var one string
	if err := yaml.Unmarshal(b, &one); err == nil {
		*n = sdkScenario11Needs{one}
		return nil
	}
	var many []string
	if err := yaml.Unmarshal(b, &many); err != nil {
		return err
	}
	*n = many
	return nil
}

type sdkScenario11Step struct {
	Env  map[string]string `yaml:"env"`
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
}

func readSDKScenario11Workflow(t *testing.T, file string) (sdkScenario11Workflow, string) {
	t.Helper()
	source := string(readSDKScenario11File(t, file))
	var workflow sdkScenario11Workflow
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		t.Fatalf("parse workflow %s: %v", file, err)
	}
	return workflow, source
}

func readSDKScenario11File(t *testing.T, file string) []byte {
	t.Helper()
	contents, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return contents
}

func sdkScenario11StepNamed(job sdkScenario11Job, name string) int {
	for i, step := range job.Steps {
		if step.Name == name {
			return i
		}
	}
	return -1
}

func sdkScenario11ActionIndex(job sdkScenario11Job, prefix string) int {
	for i, step := range job.Steps {
		if strings.HasPrefix(step.Uses, prefix) {
			return i
		}
	}
	return -1
}
