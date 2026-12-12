//go:build kind_execution_e2e

package k8s_execution_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func TestKindExecutionThirdPartyEnvironmentImage(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	client, _ := productionClient(t, ctx, state, kubeconfig)
	alice := aliceFixtureToken(t, ctx, state, kubeconfig)
	agent := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer agent.stop()
	owner := kubernetes.Owner{
		Issuer:  "https://oidc-issuer.execution-qualification.svc.cluster.local:8443",
		Subject: "alice",
	}
	revision := kindTemplateRevision(t, ctx, client, "python")
	session := createSessionTemplate(t, ctx, agent.addr, alice, "python", revision)
	ref := environmentForBinding(t, ctx, kubeconfig, session)
	ready := waitReady(t, ctx, client, owner, session, ref)
	want := fixtureValue(t, filepath.Join(state, "images", "proof"), "python")
	if got := executorPod(t, ctx, kubeconfig, ref.ID).Spec.Containers[0].Image; got != want {
		t.Fatalf("executor container image=%q, want the unmodified python image %q", got, want)
	}
	runID := fmt.Sprintf("python-%d", time.Now().UnixNano())
	rc, release := acquireRun(t, ctx, client, owner, session, ready, runID)
	defer release()

	script := "import getpass, os\n" +
		"open('greeting.txt', 'w').write(f'hello {getpass.getuser()} in {os.getcwd()}\\n')\n" +
		"print('hello')\n"
	if _, err := client.Workspace(rc).CreateFile(ctx, "hello.py", []byte(script)); err != nil {
		t.Fatal("write hello.py through Files:", remoteErrorCode(err))
	}
	ran, err := runCommand(ctx, client, rc, "python hello.py", time.Minute)
	if err != nil || ran.ExitCode != 0 || ran.Stdout != "hello\n" {
		t.Fatalf(
			"python hello.py: exit=%d stdout=%q stderr=%q code=%s",
			ran.ExitCode,
			ran.Stdout,
			ran.Stderr,
			remoteErrorCode(err),
		)
	}
	greeting, err := client.Workspace(rc).Read(ctx, "greeting.txt")
	if err != nil || string(greeting) != "hello nonroot in /workspace\n" {
		t.Fatalf("file written by the script: %q code=%s", greeting, remoteErrorCode(err))
	}

	mounts, err := runCommand(ctx, client, rc, "cat /proc/mounts", 30*time.Second)
	if err != nil || mounts.ExitCode != 0 {
		t.Fatalf("read /proc/mounts: exit=%d code=%s", mounts.ExitCode, remoteErrorCode(err))
	}
	var options [][]string
	for line := range strings.SplitSeq(mounts.Stdout, "\n") {
		if fields := strings.Fields(line); len(fields) >= 4 && fields[1] == "/.mecatl" {
			options = append(options, strings.Split(fields[3], ","))
		}
	}
	if len(options) != 1 || !slices.Contains(options[0], "ro") ||
		slices.Contains(options[0], "noexec") {
		t.Fatalf("/.mecatl mount options=%q, want one ro mount without noexec", options)
	}

	imagePath := fixtureValue(t, filepath.Join(state, "images", "python"), "path")
	identity := `printf '%s\n' "$PATH" "$HOME"; id -u`
	got, err := runCommand(ctx, client, rc, identity, 30*time.Second)
	wantIdentity := imagePath + "\n/workspace\n65532\n"
	if err != nil || got.ExitCode != 0 || got.Stdout != wantIdentity {
		t.Fatalf(
			"command environment=%q exit=%d code=%s, want %q",
			got.Stdout,
			got.ExitCode,
			remoteErrorCode(err),
			wantIdentity,
		)
	}
}

// fixtureValue reads one key=value line that run.sh wrote under the fixture state.
func fixtureValue(t *testing.T, path, key string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture record %s: %v", filepath.Base(path), err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, key+"="); ok && value != "" {
			return value
		}
	}
	t.Fatalf("fixture record %s has no %s", filepath.Base(path), key)
	return ""
}
