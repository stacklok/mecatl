//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package credentialbackend

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

const flockHelperRoot = "MECATL_CREDENTIALBACKEND_FLOCK_ROOT"

func TestCredentialbackendFlockHelper(t *testing.T) {
	root := os.Getenv(flockHelperRoot)
	if root == "" {
		t.Skip("helper process only")
	}
	provider, err := NewKeyringProvider(root, testConfig(newMemoryKeyring()))
	if err != nil {
		t.Fatal(err)
	}
	locked, err := provider.lock.TryLockContext(context.Background(), lockRetry)
	if err != nil || !locked {
		t.Fatalf("root lock: locked=%v err=%v", locked, err)
	}
	fmt.Fprintln(os.Stdout, "acquired")
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	_ = provider.lock.Unlock()
	fmt.Fprintln(os.Stdout, "released")
}

func TestRootFlockContendsAcrossProcessesAndProgressesAfterRelease(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(newMemoryKeyring())
	provider, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	runFlockContention(t, root, func(ctx context.Context) (func(), error) {
		locked, err := provider.lock.TryLockContext(ctx, lockRetry)
		if err != nil {
			return nil, err
		}
		if !locked {
			return nil, errors.New("root lock not acquired")
		}
		return func() { _ = provider.lock.Unlock() }, nil
	})
	// Resolve shares the same root lock as the key provider.
	runFlockContention(t, root, func(ctx context.Context) (func(), error) {
		if _, err := Resolve(ctx, root, ModeFile, cfg); err != nil {
			return nil, err
		}
		return func() {}, nil
	})
}

func runFlockContention(t *testing.T, root string, acquire func(context.Context) (func(), error)) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCredentialbackendFlockHelper$") // #nosec G204 -- fixed current test binary and fixed argument.
	cmd.Env = []string{flockHelperRoot + "=" + root, "GORACE=atexit_sleep_ms=0"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "acquired" {
		_ = cmd.Process.Kill()
		t.Fatalf("helper acquisition handshake failed: line=%q err=%v", scanner.Text(), scanner.Err())
	}

	contended, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	if unlock, err := acquire(contended); !errors.Is(err, context.DeadlineExceeded) {
		if unlock != nil {
			unlock()
		}
		_ = cmd.Process.Kill()
		t.Fatalf("cross-process contention error = %v", err)
	}
	if _, err := fmt.Fprintln(stdin, "release"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || scanner.Text() != "released" {
		_ = cmd.Process.Kill()
		t.Fatalf("helper release handshake failed: line=%q err=%v", scanner.Text(), scanner.Err())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	progress, cancelProgress := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelProgress()
	unlock, err := acquire(progress)
	if err != nil {
		t.Fatalf("lock made no progress after helper release: %v", err)
	}
	unlock()
}
