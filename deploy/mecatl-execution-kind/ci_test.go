package executionkind_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/stacklok/mecatl/internal/adapter/procgroup"
)

// TestMain canonicalizes TMPDIR and shims GNU timeout and stat -c, as the scripts target Linux CI.
func TestMain(m *testing.M) {
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("TMPDIR", tmp)
	shims, err := os.MkdirTemp("", "executionkind-shims-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := exec.LookPath("timeout"); err != nil {
		writeShim(shims, "timeout", "#!/bin/sh\n"+
			"while [ \"$#\" -gt 0 ]; do case \"$1\" in -*) shift ;; *) break ;; esac; done\n"+
			"shift\nexec \"$@\"\n")
	}
	if exec.Command("stat", "-c", "%a", ".").Run() != nil {
		if stat, err := exec.LookPath("stat"); err == nil {
			writeShim(shims, "stat", "#!/bin/sh\n"+
				"[ \"$1\" = -c ] || exec "+stat+" \"$@\"\n"+
				"format=$(printf '%s' \"$2\" | sed 's/%a/%Lp/g; s/%s/%z/g')\n"+
				"shift 2\nexec "+stat+" -f \"$format\" \"$@\"\n")
		}
	}
	os.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := m.Run()
	os.RemoveAll(shims)
	os.Exit(code)
}

func writeShim(dir, name, body string) {
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type workflowStep struct {
	ID      string            `yaml:"id"`
	Timeout int               `yaml:"timeout-minutes"`
	Run     string            `yaml:"run"`
	If      string            `yaml:"if"`
	Env     map[string]string `yaml:"env"`
	With    map[string]any    `yaml:"with"`
}

func nativeSteps(t *testing.T) map[string]workflowStep {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/e2e-live.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			If      string         `yaml:"if"`
			Steps   []workflowStep `yaml:"steps"`
			Timeout int            `yaml:"timeout-minutes"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["native-execution-live"]
	if strings.Join(strings.Fields(job.If), " ") != "github.repository == 'stacklok/mecatl' && github.event_name == 'workflow_dispatch' && inputs.native_execution" || job.Timeout != 160 {
		t.Fatal("native job must remain explicitly dispatched, repo-gated, and bounded")
	}
	steps := make(map[string]workflowStep)
	total := 0
	for _, step := range job.Steps {
		if step.Timeout <= 0 {
			t.Fatal("every native step needs an explicit ceiling")
		}
		total += step.Timeout
		if step.ID != "" {
			steps[step.ID] = step
		}
		if strings.Contains(step.Run, "${{") {
			t.Fatal("workflow expressions must cross into shell through env")
		}
		if step.With["cache"] == true {
			t.Fatal("native credential job must not save a cache")
		}
	}
	if total > job.Timeout-2 || steps["cleanup"].Timeout < 10 {
		t.Fatal("stage ceilings must reserve cleanup and job overhead")
	}
	for _, id := range []string{"live", "cleanup"} {
		step := steps[id]
		if step.Env["MECATL_EXECUTION_QUAL_STATE"] != "${{ steps.production.outputs.state }}" || step.Env["NATIVE_CLUSTER"] != "${{ steps.production.outputs.cluster }}" || strings.Contains(step.Run, "/current") {
			t.Fatal("downstream ownership must use production outputs, never current")
		}
	}
	if steps["production"].Timeout != 100 || steps["production"].Env["MECATL_EXECUTION_QUAL_NATURAL_EXPIRY"] != "0" || !strings.Contains(steps["production"].Run, "timeout --kill-after=15s 98m task e2e:k8s:execution:production") {
		t.Fatal("native coding must use bounded production qualification without natural expiry")
	}
	if steps["production"].Env["MECATL_EXECUTION_QUAL_CI"] != "0" || len(steps["credential"].Env) != 1 || steps["credential"].Env["OPENROUTER_API_KEY"] != "${{ secrets.OPENROUTER_API_KEY }}" {
		t.Fatal("production retention or step-scoped credential wiring drifted")
	}
	if steps["credential"].If != "success() && steps.production.outcome == 'success' && steps.production.outputs.handoff_complete == '1' && steps.validation.outcome == 'success'" || steps["live"].If != "success() && steps.production.outcome == 'success' && steps.production.outputs.handoff_complete == '1' && steps.credential.outcome == 'success'" || steps["cleanup"].If != "always() && steps.prepare.outcome == 'success'" {
		t.Fatal("qualification must depend on actual production success and always clean up")
	}
	validation := steps["validation"]
	if validation.Timeout != 2 || validation.If != "success() && steps.production.outcome == 'success' && steps.production.outputs.handoff_complete == '1'" || validation.Run != "timeout --kill-after=5s 105s ./deploy/mecatl-execution-kind/live.sh --verify-handoff" {
		t.Fatal("private file staging requires bounded secret-free handoff verification")
	}
	for _, key := range []string{"MECATL_EXECUTION_LIVE_QUALIFIED", "MECATL_EXECUTION_QUAL_STATE", "MECATL_EXECUTION_HANDOFF_CLUSTER", "MECATL_EXECUTION_HANDOFF_COMPLETE", "MECATL_EXECUTION_HANDOFF_DIGEST", "MECATL_EXECUTION_HANDOFF_SHA", "MECATL_EXECUTION_HANDOFF_RUN_ID", "MECATL_EXECUTION_HANDOFF_RUN_ATTEMPT"} {
		if validation.Env[key] != steps["live"].Env[key] {
			t.Fatalf("validation/live identity mismatch: %s", key)
		}
	}
	if len(validation.Env) != 8 {
		t.Fatal("secret-free validation must not receive a credential")
	}
	return steps
}

func writeFixture(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func runStep(t *testing.T, root, script string, env ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script)
	cmd.Dir = root
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + root}, env...)
	procgroup.Configure(cmd)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if cmd.Process != nil {
		_ = procgroup.Kill(cmd.Process.Pid)
	}
	return out, err
}

func TestNativeHandoffSelectorsAndCleanEnvironment(t *testing.T) {
	steps := nativeSteps(t)
	if steps["production"].Env["MECATL_EXECUTION_QUAL_HANDOFF"] != "1" || steps["production"].Env["MECATL_EXECUTION_HANDOFF_SHA"] != "${{ github.sha }}" || steps["live"].Env["MECATL_EXECUTION_LIVE_QUALIFIED"] != "1" {
		t.Fatal("native job did not explicitly request/consume qualification")
	}
	for _, key := range []string{"COMPLETE", "DIGEST", "SHA", "RUN_ID", "RUN_ATTEMPT"} {
		if steps["live"].Env["MECATL_EXECUTION_HANDOFF_"+key] != "${{ steps.production.outputs.handoff_"+strings.ToLower(key)+" }}" {
			t.Fatalf("missing step-output binding: %s", key)
		}
	}
	preflight := scriptRange(t, "run.sh", "#!/bin/sh", "\nrun_id=")
	helper, err := os.ReadFile("handoff.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"", "default", "selector", "profile", "resume", "delete", "not-ci", "sha", "run", "attempt", "output", "dirty"} {
		t.Run("fault="+fault, func(t *testing.T) {
			root := t.TempDir()
			scripts := filepath.Join(root, "deploy/mecatl-execution-kind")
			bin := filepath.Join(root, "bin")
			for _, dir := range []string{scripts, bin} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			writeFixture(t, filepath.Join(scripts, "handoff.sh"), string(helper), 0o600)
			writeFixture(t, filepath.Join(scripts, "run.sh"), preflight+"\nprintf 'admitted\\n'\n", 0o700)
			writeFixture(t, filepath.Join(bin, "docker"), "#!/bin/sh\nexit 99\n", 0o700)
			sha := strings.Repeat("a", 40)
			git := "#!/bin/sh\nset -eu\ntest -z \"${OPENROUTER_API_KEY+x}\"\ncase \"$1\" in rev-parse) printf '%s\\n' '" + sha + "' ;; diff) exit "
			if fault == "dirty" {
				git += "1"
			} else {
				git += "0"
			}
			writeFixture(t, filepath.Join(bin, "git"), git+" ;; *) exit 99 ;; esac\n", 0o700)
			selector, profile, resume, ci, actions, run, attempt, output := "1", "production", "", "0", "true", "123", "2", filepath.Join(root, "output")
			switch fault {
			case "default":
				selector = "0"
				actions = ""
			case "selector":
				selector = "$(touch injected)"
			case "profile":
				profile = "development"
			case "resume":
				resume = "owned"
			case "delete":
				ci = "1"
			case "not-ci":
				actions = ""
			case "sha":
				sha = strings.Repeat("b", 40)
			case "run":
				run = "1:2"
			case "attempt":
				attempt = ""
			case "output":
				output = ""
			}
			out, err := runStep(t, root, "sh ./deploy/mecatl-execution-kind/run.sh", "PATH="+bin+":"+os.Getenv("PATH"), "CONTAINER_ENGINE=docker", "MECATL_EXECUTION_QUAL_HANDOFF="+selector, "MECATL_EXECUTION_QUAL_PROFILE="+profile, "MECATL_EXECUTION_QUAL_RESUME_STATE="+resume, "MECATL_EXECUTION_QUAL_CI="+ci, "GITHUB_ACTIONS="+actions, "GITHUB_RUN_ID="+run, "GITHUB_RUN_ATTEMPT="+attempt, "GITHUB_SHA="+sha, "MECATL_EXECUTION_HANDOFF_SHA="+sha, "GITHUB_OUTPUT="+output, "MECATL_EXECUTION_QUAL_OUTPUT="+filepath.Join(root, "output"), "OPENROUTER_API_KEY=PRIVATE-SENTINEL")
			want := fault == "" || fault == "default"
			if (err == nil) != want || strings.Contains(string(out), "PRIVATE-SENTINEL") || (strings.Contains(string(out), "admitted") != want) {
				t.Fatalf("producer preflight: %v: %s", err, out)
			}
			if _, err := os.Stat(filepath.Join(root, "injected")); !os.IsNotExist(err) {
				t.Fatal("handoff selector executed")
			}
			if _, err := os.Stat(filepath.Join(root, "output")); !os.IsNotExist(err) {
				t.Fatal("preflight published a proof")
			}
		})
	}
}

func TestNativeWorkflowCommitAndCredentialBoundary(t *testing.T) {
	steps := nativeSteps(t)
	for _, expected := range []string{"", "reviewed", "wrong", "$(touch injected)"} {
		t.Run("sha="+expected, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, filepath.Join(bin, "git"), "#!/bin/sh\nprintf 'reviewed\\n'\n", 0o700)
			dir := filepath.Join(root, ".scratch", "ci")
			out, err := runStep(t, root, steps["prepare"].Run, "PATH="+bin+":"+os.Getenv("PATH"), "NATIVE_CI_DIR="+dir, "EVENT_SHA=reviewed", "EXPECTED_SHA="+expected, "GITHUB_STEP_SUMMARY="+filepath.Join(root, "summary"))
			wantOK := expected == "" || expected == "reviewed"
			if (err == nil) != wantOK {
				t.Fatalf("SHA gate: %v: %s", err, out)
			}
			if _, err := os.Stat(filepath.Join(root, "injected")); !os.IsNotExist(err) {
				t.Fatal("expected SHA was executed")
			}
			if !wantOK {
				return
			}
			info, err := os.Stat(dir)
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Fatal("CI directory is not private")
			}
			if _, err := runStep(t, root, steps["credential"].Run, "NATIVE_CI_DIR="+dir, "OPENROUTER_API_KEY="); err == nil {
				t.Fatal("missing credential skipped successfully")
			}
			const fake = "synthetic-offline-key"
			out, err = runStep(t, root, steps["credential"].Run+"\ntest -z \"${OPENROUTER_API_KEY+x}\"", "NATIVE_CI_DIR="+dir, "OPENROUTER_API_KEY="+fake)
			if err != nil || strings.Contains(string(out), fake) {
				t.Fatal("credential staging failed or disclosed synthetic credential")
			}
			info, err = os.Stat(filepath.Join(dir, "provider-key"))
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatal("credential file is not private")
			}
			if _, err := runStep(t, root, steps["credential"].Run, "NATIVE_CI_DIR="+dir, "OPENROUTER_API_KEY=replacement"); err == nil {
				t.Fatal("credential staging overwrote existing file")
			}
			data, err := os.ReadFile(filepath.Join(dir, "provider-key"))
			if err != nil || string(data) != fake {
				t.Fatal("existing synthetic credential changed")
			}
		})
	}
}

func TestNativeWorkflowCleanupOwnership(t *testing.T) {
	steps := nativeSteps(t)
	for _, fault := range []string{"", "owner", "context", "label", "duplicate", "symlink", "delete", "list", "switched-pointer", "captured-cluster", "missing-kubeconfig", "missing-ownership", "missing-output", "partial-with-kubeconfig", "collector-error", "collector-timeout", "collector-error-delete", "collector-timeout-delete", "live-failed", "live-failed-preserved"} {
		t.Run("fault="+fault, func(t *testing.T) {
			collectorFails := strings.HasPrefix(fault, "collector-")
			root := t.TempDir()
			state := filepath.Join(root, ".scratch", "k8s-execution", "owned")
			dir := filepath.Join(root, ".scratch", "ci")
			bin := filepath.Join(root, "bin")
			for _, path := range []string{state, dir, bin} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const cluster = "mecatl-execution-qual-offline"
			context := "kind-" + cluster
			owner := "fixture"
			if fault == "owner" {
				owner = "someone-else"
			}
			if fault == "context" {
				context = "ambient"
			}
			kubeconfig := filepath.Join(state, "kubeconfig")
			if fault != "missing-kubeconfig" {
				writeFixture(t, kubeconfig, "synthetic", 0o600)
			}
			ownership := "cluster=" + cluster + "\ncontext=" + context + "\nowner=" + owner + "\nruntime=docker\nprofile=production\nnamespace=execution-qualification\nkubeconfig=" + kubeconfig + "\n"
			if fault == "duplicate" {
				ownership += "owner=fixture\n"
			}
			if fault != "missing-ownership" {
				writeFixture(t, filepath.Join(state, "ownership"), ownership, 0o600)
			}
			pointer := filepath.Join(filepath.Dir(state), "current")
			writeFixture(t, pointer, state+"\n", 0o600)
			if fault == "switched-pointer" {
				foreign := filepath.Join(filepath.Dir(state), "foreign")
				if err := os.Mkdir(foreign, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(foreign, "ownership"), strings.ReplaceAll(ownership, cluster, "mecatl-execution-qual-foreign"), 0o600)
				writeFixture(t, pointer, foreign+"\n", 0o600)
			}
			capturedState, capturedCluster := state, cluster
			if fault == "symlink" {
				capturedState = filepath.Join(filepath.Dir(state), "alias")
				if err := os.Symlink(state, capturedState); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "captured-cluster" {
				capturedCluster = "mecatl-execution-qual-other"
			}
			if fault == "missing-output" {
				capturedState, capturedCluster = "", ""
			}
			writeFixture(t, filepath.Join(dir, "provider-key"), "synthetic", 0o600)
			writeFixture(t, filepath.Join(state, "live-summary.json"), "{}\n", 0o600)
			writeFixture(t, filepath.Join(bin, "kubectl"), "#!/bin/sh\nprintf '%s\\n' 'kind-"+cluster+"'\n", 0o700)
			writeFixture(t, filepath.Join(bin, "docker"), "#!/bin/sh\nif [ \"$FAULT\" = label ]; then exit 1; fi\nprintf '%s\\n' '"+cluster+"'\n", 0o700)
			writeFixture(t, filepath.Join(bin, "kind"), "#!/bin/sh\nif [ \"$1\" = delete ]; then\n  test \"$*\" = 'delete cluster --name "+cluster+"' || exit 1\n  printf '%s\\n' \"$*\" >> \"$MARKER.attempt\"\n  case \"$FAULT\" in delete|collector-*-delete) exit 1 ;; esac\n  printf deleted > \"$MARKER\"\nelse\n  test \"$FAULT\" != list || exit 1\nfi\n", 0o700)
			marker := filepath.Join(root, "deleted")
			if fault == "delete" || fault == "list" || fault == "partial-with-kubeconfig" || collectorFails || fault == "live-failed" {
				scripts := filepath.Join(root, "deploy/mecatl-execution-kind")
				if err := os.MkdirAll(scripts, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(scripts, "collect-failure.sh"), "#!/bin/sh\ntest ! -e \"$MARKER.attempt\" || exit 1\nprintf collected > \"$MARKER.collection\"\ncase \"$FAULT\" in collector-error*) exit 17 ;; collector-timeout*) exit 124 ;; esac\nprintf '{\"kind\":\"collection\"}\\n' > \"$3\"\n", 0o700)
			}
			outcome := "success"
			if strings.HasPrefix(fault, "missing-") || fault == "partial-with-kubeconfig" || fault == "delete" || fault == "list" || collectorFails {
				outcome = "failure"
			}
			liveOutcome := "success"
			if strings.HasPrefix(fault, "live-failed") {
				liveOutcome = "failure"
			}
			if fault == "live-failed-preserved" {
				writeFixture(t, filepath.Join(state, "live-diagnostics.jsonl"), "{\"kind\":\"create_stage\",\"stage\":\"bind_ensure\"}\n", 0o600)
				writeFixture(t, filepath.Join(state, "live-diagnostics.status"), "complete\n", 0o600)
			}
			out, err := runStep(t, root, steps["cleanup"].Run, "PATH="+bin+":"+os.Getenv("PATH"), "NATIVE_CI_DIR="+dir, "GITHUB_WORKSPACE="+root, "USER=fixture", "PRODUCTION_OUTCOME="+outcome, "LIVE_OUTCOME="+liveOutcome, "MECATL_EXECUTION_QUAL_STATE="+capturedState, "NATIVE_CLUSTER="+capturedCluster, "FAULT="+fault, "MARKER="+marker)
			wantOK := fault == "" || fault == "switched-pointer" || fault == "partial-with-kubeconfig" || fault == "collector-error" || fault == "collector-timeout" || strings.HasPrefix(fault, "live-failed")
			if fault == "live-failed-preserved" {
				data, err := os.ReadFile(filepath.Join(dir, "live-diagnostics.jsonl"))
				if err != nil || !strings.Contains(string(data), "bind_ensure") {
					t.Fatal("pre-restoration real evidence lost")
				}
				if _, err := os.Stat(filepath.Join(dir, "production-diagnostics.jsonl")); !os.IsNotExist(err) {
					t.Fatal("mock fallback should not replace complete real evidence")
				}
			}
			if collectorFails {
				if !strings.Contains(string(out), "::warning::Bounded production diagnostics incomplete") {
					t.Fatal("collector failure must warn")
				}
				if data, err := os.ReadFile(marker + ".collection"); err != nil || string(data) != "collected" {
					t.Fatal("collector must run before deletion")
				}
				if data, err := os.ReadFile(marker + ".attempt"); err != nil || string(data) != "delete cluster --name "+cluster+"\n" {
					t.Fatal("collector failure must not skip exact owned-cluster deletion")
				}
			}
			if (err == nil) != wantOK {
				t.Fatalf("cleanup result: %v: %s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "provider-key")); !os.IsNotExist(err) {
				t.Fatal("CI credential was not removed independently")
			}
			if fault == "delete" || fault == "list" || fault == "partial-with-kubeconfig" || fault == "live-failed" {
				if data, err := os.ReadFile(filepath.Join(dir, "production-diagnostics.jsonl")); err != nil || !strings.Contains(string(data), "collection") {
					t.Fatal("failure evidence must be captured before cleanup, even when cleanup fails")
				}
			}
			_, deleted := os.Stat(marker)
			if (deleted == nil) != (wantOK || fault == "list") {
				t.Fatal("wrong cluster deletion decision")
			}
		})
	}
}

func TestPulledBasesAreTheirPinsByDigest(t *testing.T) {
	for _, tc := range []struct{ helper, source, prefix, repository string }{
		{
			"pull_go_base", "build/execution-executor/Dockerfile",
			"ARG GO_IMAGE=docker.io/library/golang:", "docker.io/library/golang",
		},
		{
			"pull_default_environment", "deploy/execution-templates/recipes.example.yaml",
			"image: ghcr.io/stacklok/brood-box/base:", "ghcr.io/stacklok/brood-box/base",
		},
	} {
		source, err := os.ReadFile("../../" + tc.source)
		if err != nil {
			t.Fatal(err)
		}
		_, pin, _ := strings.Cut(string(source), tc.prefix)
		_, pin, _ = strings.Cut(pin, "@")
		pin, _, _ = strings.Cut(pin, "\n")
		if !strings.HasPrefix(pin, "sha256:") || len(pin) != 71 {
			t.Fatalf("%s pin = %q", tc.source, pin)
		}
		testPullPin(t, tc.helper, tc.source, source, tc.repository+"@"+pin)
	}
}

func testPullPin(t *testing.T, helperName, path string, source []byte, want string) {
	helper, err := os.ReadFile("images.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, runtime := range []string{"docker", "podman"} {
		for _, present := range []bool{false, true} {
			name := fmt.Sprintf("%s/%s/present=%t", helperName, runtime, present)
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(root, path), string(source), 0o600)
				calls := filepath.Join(root, "calls")
				writeFixture(t, filepath.Join(root, runtime), `#!/bin/sh
printf '%s\n' "$*" >> "$CALLS"
case "$*" in
  "image inspect $WANT") test "$PRESENT" = true ;;
  "pull $WANT"|"tag $WANT localhost/base:e2e") ;;
  *) exit 1 ;;
esac
`, 0o700)
				out, err := runStep(
					t,
					root,
					string(helper)+"\n"+helperName+" localhost/base:e2e",
					"PATH="+root+":"+os.Getenv("PATH"),
					"runtime="+runtime,
					"root="+root,
					"CALLS="+calls,
					"WANT="+want,
					fmt.Sprintf("PRESENT=%t", present),
				)
				if err != nil || strings.TrimSpace(string(out)) != want {
					t.Fatalf("pulled base: %v: %s", err, out)
				}
				log, err := os.ReadFile(calls)
				if err != nil {
					t.Fatal(err)
				}
				if pulled := strings.Contains(string(log), "pull "); pulled == present {
					t.Fatalf("pull when present=%t: %s", present, log)
				}
			})
		}
	}
}
