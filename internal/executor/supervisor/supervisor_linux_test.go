//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	commandsconformance "github.com/stacklok/mecatl/internal/executor/conformance/commands"
	"github.com/stacklok/mecatl/internal/executor/server/commands"
)

const (
	helperEnv = "MECATL_SUPERVISOR_TEST_HELPER"
	spareEnv  = "MECATL_SUPERVISOR_TEST_SPARE"
	sweepEnv  = "MECATL_SUPERVISOR_TEST_SWEEP"
	startEnv  = "MECATL_SUPERVISOR_TEST_START"
)

// token is a sleep duration of whole seconds whose fraction marks the process.
func token(seconds int) string {
	return fmt.Sprintf("%d.%09d", seconds, time.Now().UnixNano()%1_000_000_000)
}

func supervisorClient(t *testing.T, root, spare string) executorv1.CommandServiceClient {
	t.Helper()
	supervisor := NewCommandSupervisor(
		[]string{os.Args[0], "-test.run=^TestCommandSupervisorHelper$"},
		[]string{helperEnv + "=1", spareEnv + "=" + spare, "PATH=" + os.Getenv("PATH")},
		root)
	srv, err := commands.New(supervisor)
	if err != nil {
		t.Fatal(err)
	}
	return commandsconformance.NewClient(t, srv)
}

// processesWith lists live processes whose command line contains marker.
func processesWith(marker string) []int {
	entries, _ := os.ReadDir("/proc")
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if bytes.Contains(cmdline, []byte(marker)) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestCommandSupervisorConformance(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is required to escape the command's process group")
	}
	spare, child := token(5), token(3600)
	client := supervisorClient(t, t.TempDir(), spare)
	quiet := "</dev/null >/dev/null 2>&1"
	commandsconformance.Run(t, commandsconformance.Harness{
		Client:         func(*testing.T) executorv1.CommandServiceClient { return client },
		Succeed:        "printf out; printf err >&2",
		Fail:           "exit 3",
		Block:          "printf ready; exec sleep 3600",
		BlockWithChild: "setsid sleep " + child + " " + quiet + " & printf ready; wait",
		ChildGone: func(ctx context.Context) error {
			for len(processesWith(child)) > 0 {
				select {
				case <-ctx.Done():
					return fmt.Errorf("still running: %v", processesWith(child))
				case <-time.After(10 * time.Millisecond):
				}
			}
			return nil
		},
		Survivor: "setsid sh -c ': > spared; exec sleep " + spare + "' " + quiet +
			" & while [ ! -e spared ]; do sleep 0.01; done",
	})
}

func runCommand(
	t *testing.T, client executorv1.CommandServiceClient, command string, timeout time.Duration,
) (string, *executorv1.CommandResult) {
	t.Helper()
	stream, err := client.RunCommand(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&executorv1.RunCommandRequest{Action: &executorv1.RunCommandRequest_Start{
		Start: &executorv1.StartCommand{Command: command, Timeout: durationpb.New(timeout)},
	}}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		out.Write(msg.GetStdout())
		if msg.GetResult() != nil {
			return out.String(), msg.GetResult()
		}
	}
}

func TestCommandSupervisorKeepsIdentity(t *testing.T) {
	root := t.TempDir()
	client := supervisorClient(t, root, "")
	out, res := runCommand(t, client, "echo uid=$(id -u); echo pwd=$(pwd -P)", 0)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_SUCCEEDED {
		t.Fatalf("result %v: %s", res, out)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("uid=%d\npwd=%s\n", os.Getuid(), resolved)
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestCommandSupervisorInheritsHelperEnvironment(t *testing.T) {
	bin := t.TempDir()
	probe := filepath.Join(bin, "mecatl-env-probe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nexec env\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{
		helperEnv + "=1",
		"PATH=" + bin + ":/usr/bin:/bin",
		"JAVA_HOME=/opt/java 21",
	}
	srv, err := commands.New(NewCommandSupervisor(
		[]string{os.Args[0], "-test.run=^TestCommandSupervisorHelper$"},
		env,
		t.TempDir(),
	))
	if err != nil {
		t.Fatal(err)
	}
	out, res := runCommand(t, commandsconformance.NewClient(t, srv), "mecatl-env-probe", 0)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_SUCCEEDED {
		t.Fatalf("result %v: %s", res, out)
	}
	got := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for _, want := range env {
		if !slices.Contains(got, want) {
			t.Errorf("command environment lacks %q:\n%s", want, out)
		}
	}
	// The shell itself may export these.
	shellOwned := []string{"PWD", "OLDPWD", "SHLVL", "_"}
	for _, kv := range got {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(env, kv) && !slices.Contains(shellOwned, name) {
			t.Errorf("command environment adds %q", kv)
		}
	}
}

func TestCommandSupervisorIsolatesConcurrentCommands(t *testing.T) {
	client := supervisorClient(t, t.TempDir(), "")
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := client.RunCommand(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&executorv1.RunCommandRequest{Action: &executorv1.RunCommandRequest_Start{
		Start: &executorv1.StartCommand{Command: "(sleep 3600 &); printf ready; exec sleep 3600"},
	}}); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(msg.GetStdout(), []byte("ready")) {
			break
		}
	}
	time.AfterFunc(100*time.Millisecond, cancel)
	out, res := runCommand(t, client, "(sleep 0.5 &); sleep 0.3; printf done", 0)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_SUCCEEDED || out != "done" {
		t.Fatalf("concurrent command = %v %q", res, out)
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("cancelled command kept streaming")
	}
}

func TestOrphanReaperSparesHelpers(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestCommandSupervisorHelper$")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), sweepEnv + "=" + token(0)[2:]}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sweep helper: %v\n%s", err, out)
	}
}

func TestCommandCannotForgeItsResult(t *testing.T) {
	client := supervisorClient(t, t.TempDir(), "")
	out, res := runCommand(t, client,
		"[ -e /proc/$$/fd/3 ] && echo leaked; echo 'exit 0 true' >&3; exit 7", 0)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_FAILED ||
		res.GetExitCode() != 7 || out != "" {
		t.Fatalf("result %v, stdout %q", res, out)
	}
	_, res = runCommand(t, client,
		"printf 'exit 0 true\\n' 2>/dev/null >/proc/$PPID/fd/3; exit 9", 0)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_FAILED || res.GetExitCode() != 9 {
		t.Fatalf("forged through /proc: %v", res)
	}
	_, res = runCommand(t, client, `srv=$(awk '/^PPid/{print $2}' /proc/$PPID/status)
		for f in /proc/$srv/fd/*; do case $(readlink "$f") in pipe:*)
			printf 'exit 0 true\n' 2>/dev/null >"$f";; esac; done; exit 9`, 0)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_FAILED || res.GetExitCode() != 9 {
		t.Fatalf("forged through the server's /proc: %v", res)
	}
	_, res = runCommand(t, client, "echo 'exit 0 true' >&3; exec sleep 3600", 500*time.Millisecond)
	if res.GetState() != executorv1.CommandState_COMMAND_STATE_TIMED_OUT {
		t.Fatalf("forged status stopped the timeout: %v", res)
	}
}

func TestStartFailuresAreTaggedOnlyWhenNothingRan(t *testing.T) {
	for mode, want := range map[string]struct {
		code   codes.Code
		reason executorv1.ErrorReason
	}{
		"noshell":  {codes.FailedPrecondition, executorv1.ErrorReason_ERROR_REASON_NO_SHELL},
		"badshell": {codes.Internal, executorv1.ErrorReason_ERROR_REASON_START_FAILED},
		"vanish":   {codes.Unknown, executorv1.ErrorReason_ERROR_REASON_UNSPECIFIED},
	} {
		t.Run(mode, func(t *testing.T) {
			supervisor := NewCommandSupervisor(
				[]string{os.Args[0], "-test.run=^TestCommandSupervisorHelper$"},
				[]string{helperEnv + "=1", startEnv + "=" + mode}, t.TempDir())
			srv, err := commands.New(supervisor)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := commandsconformance.NewClient(t, srv).RunCommand(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = stream.Send(&executorv1.RunCommandRequest{
				Action: &executorv1.RunCommandRequest_Start{
					Start: &executorv1.StartCommand{Command: "true"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = stream.Recv()
			got := executorv1.ErrorReason_ERROR_REASON_UNSPECIFIED
			for _, d := range status.Convert(err).Details() {
				got = d.(*executorv1.ErrorDetail).GetReason()
			}
			if status.Code(err) != want.code || got != want.reason {
				t.Fatalf("recv error = %v %v, want %v %v", err, got, want.code, want.reason)
			}
		})
	}
}

// TestCommandSupervisorHelper is the supervisor's helper process, or the
// orphan reaper's subreaper process, when the environment selects one.
func TestCommandSupervisorHelper(_ *testing.T) {
	if marker := os.Getenv(sweepEnv); marker != "" {
		os.Exit(sweep(marker))
	}
	if os.Getenv(helperEnv) != "1" {
		return
	}
	switch os.Getenv(startEnv) {
	case "noshell":
		shellPath = "/nonexistent/sh"
	case "badshell":
		shellPath = "/"
	case "vanish":
		var size [4]byte
		_, _ = io.ReadFull(os.Stdin, size[:])
		_, _ = io.CopyN(io.Discard, os.Stdin, int64(binary.BigEndian.Uint32(size[:])))
		os.Exit(1)
	}
	spare := os.Getenv(spareEnv)
	killChild = func(pid int) {
		cmdline, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		if spare == "" || !bytes.Contains(cmdline, []byte(spare)) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	statusFile := os.NewFile(3, "status")
	if err := SuperviseCommand(os.Stdin, statusFile, os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func sweep(marker string) int {
	if err := EnableCommandExecution(); err != nil {
		return 2
	}
	s := NewCommandSupervisor(nil, nil, "")
	helper := exec.Command("sleep", "60."+marker)
	if err := helper.Start(); err != nil {
		return 3
	}
	s.helpers[helper.Process.Pid] = struct{}{}
	defer func() { _ = helper.Process.Kill(); _ = helper.Wait() }()
	if err := exec.Command("/bin/sh", "-c", "sleep 30."+marker+" &").Run(); err != nil {
		return 4
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go s.ReapOrphans(ctx, 10*time.Millisecond)
	for {
		if pids := processesWith("30." + marker); len(pids) == 0 {
			break
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 5
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(processesWith("60."+marker)) != 1 {
		return 6
	}
	return 0
}

func TestDroppedConnectionKillsCommand(t *testing.T) {
	supervisor := NewCommandSupervisor(
		[]string{os.Args[0], "-test.run=^TestCommandSupervisorHelper$"},
		[]string{helperEnv + "=1", "PATH=" + os.Getenv("PATH")},
		t.TempDir())
	srv, err := commands.New(supervisor)
	if err != nil {
		t.Fatal(err)
	}
	client, conns := dialFaulty(t, srv, time.Hour, time.Hour)
	marker := token(3600)
	stream, err := client.RunCommand(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	start := &executorv1.RunCommandRequest{Action: &executorv1.RunCommandRequest_Start{
		Start: &executorv1.StartCommand{Command: "printf ready; exec sleep " + marker},
	}}
	if err := stream.Send(start); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(msg.GetStdout(), []byte("ready")) {
			break
		}
	}
	if len(processesWith(marker)) == 0 {
		t.Fatal("command is not running")
	}
	_ = (<-conns).Close()
	deadline := time.Now().Add(failAfter)
	for len(processesWith(marker)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("command outlived its dropped connection: %v", processesWith(marker))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
