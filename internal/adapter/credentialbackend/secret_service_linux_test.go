//go:build linux

package credentialbackend

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func detectorNamespace() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS, UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}, GidMappingsEnableSetgroups: false}
}

// exitChrootUnsupported signals the parent that the sandbox's own namespace
// grants full capabilities but the runner's LSM/kernel policy still denies
// chroot(2) inside it (observed on GH-hosted ubuntu-24.04 runners) - a
// fixture-unsupported environment, distinct from a real detection failure.
const exitChrootUnsupported = 83

func TestSecretServiceDiscoveryChild(_ *testing.T) {
	root := os.Getenv("MECATL_TEST_DISCOVERY_ROOT")
	if root == "" {
		return
	}
	// godbus discovers /run/user/<uid>, ignoring XDG_RUNTIME_DIR. Isolate that
	// actual path rather than accidentally inspecting the operator's session bus.
	if _, err := user.Current(); err != nil {
		os.Exit(82)
	}
	if err := syscall.Chroot(root); err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL) {
			os.Exit(exitChrootUnsupported)
		}
		os.Exit(82)
	}
	if os.Chdir("/") != nil {
		os.Exit(82)
	}
	os.Exit(secretServiceHelper(context.Background()))
}

func TestHeadlessCredentialStorage_Scenario1_LinuxDiscoveryBudget(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	probe := exec.Command(executable, "-test.run=^TestSecretServiceDiscoveryChild$")
	probe.Env = []string{"GORACE=atexit_sleep_ms=0"}
	probe.SysProcAttr = detectorNamespace()
	if err := probe.Run(); err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL) {
			t.Skip("kernel disables isolated user/mount namespaces required for /run/user fixture")
		}
		t.Fatal(err)
	}
	for _, stalled := range []bool{false, true} {
		t.Run(fmt.Sprint(stalled), func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "run", "user", "0")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if stalled {
				fifo := filepath.Join(dir, "dbus-session")
				if err := syscall.Mkfifo(fifo, 0600); err != nil {
					t.Fatal(err)
				}
				// An open writer with no bytes makes the real discovery ReadFile block.
				keeper, err := os.OpenFile(fifo, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = keeper.Close() }()
			}
			var cmd *exec.Cmd
			state, err := runSecretServiceDetector(t.Context(), 500*time.Millisecond, func(ctx context.Context, executable string) *exec.Cmd {
				cmd = exec.CommandContext(ctx, executable, "-test.run=^TestSecretServiceDiscoveryChild$")
				cmd.Env = []string{"MECATL_TEST_DISCOVERY_ROOT=" + root, "GORACE=atexit_sleep_ms=0"}
				cmd.SysProcAttr = detectorNamespace()
				return cmd
			})
			if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == exitChrootUnsupported {
				t.Skip("kernel/LSM policy denies chroot(2) inside an unprivileged user+mount namespace on this runner")
			}
			if err != nil || state != secretServiceAbsent || cmd.ProcessState == nil {
				t.Fatalf("discovery state=%v err=%v", state, err)
			}
			status := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if stalled && (!status.Signaled() || status.Signal() != syscall.SIGKILL) {
				t.Fatal("discovery did not reach killed blocking read")
			}
			if !stalled && cmd.ProcessState.ExitCode() != 81 {
				t.Fatal("no-address result was not explicit absence")
			}
		})
	}
}

func TestHeadlessCredentialStorage_Scenario1_LinuxDialBudget(t *testing.T) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	bound, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	address := fmt.Sprintf("127.0.0.1:%d", bound.(*syscall.SockaddrInet4).Port)
	saturated := false
	for range 8 {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err != nil {
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Fatal(err)
			}
			saturated = true
			break
		}
		defer func() { _ = conn.Close() }()
	}
	if !saturated {
		t.Fatal("could not saturate private listener backlog")
	}
	var cmd *exec.Cmd
	state, err := runSecretServiceDetector(t.Context(), 500*time.Millisecond, func(ctx context.Context, executable string) *exec.Cmd {
		cmd = busChildCommand(ctx, executable, fmt.Sprintf("tcp:host=127.0.0.1,port=%d", bound.(*syscall.SockaddrInet4).Port), t.TempDir())
		return cmd
	})
	if err != nil || state != secretServiceAbsent || cmd.ProcessState == nil {
		t.Fatalf("dial state=%v err=%v", state, err)
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatal("dial stall was not killed and reaped")
	}
}

// withDetectionBudget widens the production 500ms budget so race-instrumented
// helper startup cannot turn a non-timeout case into a deadline kill.
func withDetectionBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	old := detectionBudget
	detectionBudget = budget
	t.Cleanup(func() { detectionBudget = old })
}

func closedTCPAddress(t *testing.T) string {
	t.Helper()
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
	return "tcp:host=" + host + ",port=" + port
}

func TestHeadlessCredentialStorage_Scenario1_LinuxAutoSelectionRealBus(t *testing.T) {
	withDetectionBudget(t, 5*time.Second)
	for _, mode := range []string{"present", "absent", "denied", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			address, done := fixtureBus(t, mode)
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			cfg := testConfig(nil)
			root := filepath.Join(t.TempDir(), "root")
			selection, err := Resolve(t.Context(), root, ModeAuto, cfg)
			if fixtureErr := <-done; fixtureErr != nil {
				t.Fatal(fixtureErr)
			}
			if mode == "denied" || mode == "malformed" {
				if !errors.Is(err, ErrSecretServiceDetection) {
					t.Fatalf("detection failure selected a backend: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, cfg.MarkerFile)); !os.IsNotExist(err) {
					t.Fatal("failed detection wrote pin")
				}
				return
			}
			expected := BackendFile
			if mode == "present" {
				expected = BackendKeyring
			}
			if err != nil || selection.Backend != expected || !selection.NewlyPinned {
				t.Fatalf("unexpected selection: %#v %v", selection, err)
			}
			pinned, err := Resolve(t.Context(), root, ModeAuto, cfg)
			if err != nil || pinned.Backend != expected || pinned.NewlyPinned {
				t.Fatal("pin not reused without detection")
			}
		})
	}
}

func TestResolveAndOpenLinuxAutoMatrix(t *testing.T) {
	withDetectionBudget(t, 5*time.Second)
	for _, tc := range []struct {
		name, bus string
		keyring   Keyring
		want      Backend
		wantErr   error
	}{
		{name: "absent", bus: "absent", want: BackendFile},
		{name: "ENOENT", want: BackendFile},
		{name: "ECONNREFUSED", want: BackendFile},
		{name: "timeout", bus: "Hello", want: BackendFile},
		{name: "denied", bus: "denied", wantErr: ErrSecretServiceDetection},
		{name: "malformed", bus: "malformed", wantErr: ErrSecretServiceDetection},
		{name: "present", bus: "present", keyring: newMemoryKeyring(), want: BackendKeyring},
		{name: "present-locked", bus: "present", keyring: &failingKeyring{}, wantErr: ErrKeyUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var done <-chan error
			switch tc.name {
			case "ENOENT":
				// Short and uncreatable: temp paths may exceed the sun_path limit.
				t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/proc/mecatl-missing-session-bus")
			case "ECONNREFUSED":
				t.Setenv("DBUS_SESSION_BUS_ADDRESS", closedTCPAddress(t))
			case "timeout":
				// The production budget, so the deadline kill is what selects file.
				withDetectionBudget(t, 500*time.Millisecond)
				address, _ := fixtureBus(t, tc.bus)
				t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
			default:
				var address string
				address, done = fixtureBus(t, tc.bus)
				t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
			}
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			keys := tc.keyring
			if keys == nil {
				keys = &failingKeyring{}
			}
			cfg := chatgptConfig(keys)
			root := filepath.Join(t.TempDir(), "root")
			store, sel, err := ResolveAndOpen(t.Context(), root, ModeAuto, cfg)
			if done != nil {
				if fixtureErr := <-done; fixtureErr != nil {
					t.Fatal(fixtureErr)
				}
			}
			marker := filepath.Join(root, cfg.MarkerFile)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if _, statErr := os.Lstat(marker); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatal("failed selection wrote marker")
				}
				store, sel, err = ResolveAndOpen(t.Context(), root, ModeFile, cfg)
				if err != nil || sel.Backend != BackendFile || !sel.NewlyPinned {
					t.Fatalf("explicit file retry = %#v, %v", sel, err)
				}
				_ = store.Close()
				return
			}
			if err != nil || sel.Backend != tc.want || !sel.NewlyPinned {
				t.Fatalf("selection = %#v, %v", sel, err)
			}
			_ = store.Close()
			if _, err := os.Lstat(marker); err != nil {
				t.Fatal("selection not pinned")
			}
			if tc.want == BackendFile && keys.(*failingKeyring).count() != 0 {
				t.Fatal("file selection contacted keyring")
			}
		})
	}
}

func TestUnregisteredHelperFailsClosedWithoutSpawning(t *testing.T) {
	withHelperUnregistered(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "tcp:host="+host+",port="+port)
	cfg := chatgptConfig(&failingKeyring{})
	root := filepath.Join(t.TempDir(), "root")
	if _, err := Resolve(t.Context(), root, ModeAuto, cfg); !errors.Is(err, ErrSecretServiceDetection) {
		t.Fatalf("Resolve = %v", err)
	}
	if _, _, err := ResolveAndOpen(t.Context(), root, ModeAuto, cfg); !errors.Is(err, ErrSecretServiceDetection) {
		t.Fatalf("ResolveAndOpen = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, cfg.MarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unregistered detection wrote marker")
	}
	// A spawned helper would have dialed the bus.
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := listener.Accept(); err == nil {
		_ = conn.Close()
		t.Fatal("unregistered binary spawned the detection helper")
	}
}

func TestSecretServiceEarlyPrivateInvocation(t *testing.T) {
	address, done := fixtureBus(t, "present")
	var cmd *exec.Cmd
	state, err := runSecretServiceDetector(t.Context(), 500*time.Millisecond, func(ctx context.Context, executable string) *exec.Cmd {
		cmd = exec.CommandContext(ctx, executable, secretServiceHelperArg)
		cmd.Env = []string{"DBUS_SESSION_BUS_ADDRESS=" + address, "GORACE=atexit_sleep_ms=0"}
		return cmd
	})
	if fixtureErr := <-done; fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	if err != nil || state != secretServicePresent || cmd.ProcessState == nil {
		t.Fatalf("private invocation state=%v err=%v", state, err)
	}
}
