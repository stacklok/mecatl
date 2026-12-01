//go:build kind_e2e

package k8se2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// suiteCtx is the suite-lifetime context CancelSuite cancels in AfterSuite.
// It parents every kubectl/kind/ko command (via SuiteCtx) so a suite abort
// tears down long-running port-forwards and waits.
var suiteCtx, suiteCancel = context.WithCancel(context.Background())

// SuiteCtx returns a context cancelled when the ginkgo suite exits. It is
// the parent for all kubectl/kind/ko commands so a suite abort tears them down.
func SuiteCtx() context.Context { return suiteCtx }

// CancelSuite cancels SuiteCtx, stopping any in-flight port-forward or
// kubectl command. Each suite calls it first in its AfterSuite.
func CancelSuite() { suiteCancel() }

// ShortCtx returns a context with a per-call timeout, parented at the suite
// context. It is the per-spec command/HTTP timeout helper.
func ShortCtx(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(suiteCtx, timeout)
}

// BoundedDrainWriter captures the first Limit bytes written to it and
// drains the rest, so a child process never blocks on a full pipe.
type BoundedDrainWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	Limit int
}

func (w *BoundedDrainWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	remaining := w.Limit - w.buf.Len()
	if remaining > len(p) {
		remaining = len(p)
	}
	if remaining > 0 {
		_, _ = w.buf.Write(p[:remaining])
	}
	return len(p), nil // keep draining the child even after the capture fills.
}

func (w *BoundedDrainWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// BoundedCommandOutput runs a command and returns at most limit bytes of its
// combined output, draining the rest.
func BoundedCommandOutput(ctx context.Context, limit int, name string, args ...string) ([]byte, error) {
	captured := &BoundedDrainWriter{Limit: limit}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = captured
	cmd.Stderr = captured
	err := cmd.Run()
	return []byte(captured.String()), err
}

// RunCmd runs a command under the suite context and fails the spec on a non-zero
// exit, attaching combined output. It is the loud variant for commands whose
// failure is fatal to the spec.
func RunCmd(ctx context.Context, name string, args ...string) string {
	ginkgo.GinkgoHelper()
	out, err := BoundedCommandOutput(ctx, 1<<20, name, args...)
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(),
		"%s %s failed\n--- output ---\n%s", name, strings.Join(args, " "), out)
	return string(out)
}

// RunCmdQuiet runs a command and returns its combined output WITHOUT failing on
// a non-zero exit. It is the probe variant — used in Eventually loops where a
// transient failure (pod not yet ready) is expected and retried.
func RunCmdQuiet(name string, args ...string) string {
	out, _ := BoundedCommandOutput(SuiteCtx(), 1<<20, name, args...)
	return string(out)
}

// RepoRoot returns the repository root directory so ko/kubectl commands that
// reference relative paths (./cmd/mecak8s, deploy/helm/mecak8s/) resolve correctly
// regardless of the Go test's working directory.
func RepoRoot() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "." // fallback: the test's CWD (usually the repo root anyway)
	}
	return strings.TrimSpace(string(out))
}

// FormatBody clamps a response body for an assertion message.
func FormatBody(b []byte) string {
	if len(b) > 1024 {
		return string(b[:1024]) + "…(truncated)"
	}
	return string(b)
}

// KubectlApplyStdin applies a manifest from stdin.
func KubectlApplyStdin(ctx context.Context, manifest []byte) {
	ginkgo.GinkgoHelper()
	apply := exec.CommandContext(ctx, "kubectl", "apply", "-f", "-")
	apply.Stdin = strings.NewReader(string(manifest))
	out, err := apply.CombinedOutput()
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(),
		"kubectl apply (stdin) failed\n--- output ---\n%s", out)
}

// PortForwardResourceIn forwards a free loopback port to targetPort of
// resource in namespace, and returns the address and a function that stops
// the forward.
func PortForwardResourceIn(namespace, resource string, targetPort int) (addr string, stop func()) {
	ginkgo.GinkgoHelper()
	port := FreeLocalPort()
	ctx, cancel := context.WithCancel(SuiteCtx())
	cmd := exec.CommandContext(ctx, "kubectl", "port-forward",
		"-n", namespace,
		resource,
		fmt.Sprintf("%d:%d", port, targetPort))
	// port-forward writes progress to stderr; capture it for failure diagnosis.
	var buf syncWriter
	cmd.Stderr = &buf
	gomega.ExpectWithOffset(1, cmd.Start()).To(gomega.Succeed(),
		"start kubectl port-forward for %s", resource)

	addr = fmt.Sprintf("127.0.0.1:%d", port)
	// Wait for the forward to be accepting connections before returning, so the
	// caller's first HTTP request does not race the tunnel setup.
	gomega.Eventually(func() bool {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 30*time.Second, 500*time.Millisecond).Should(gomega.BeTrue(),
		"port-forward to pod %s never accepted on %s\n--- port-forward stderr ---\n%s",
		resource, addr, buf.String())

	return addr, func() {
		cancel()
		_ = cmd.Wait()
	}
}

// syncWriter is a thread-safe bytes.Buffer suitable for an exec Cmd's Stderr
// capture (port-forward writes from its own goroutine).
type syncWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (g *syncWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.Write(p)
}

func (g *syncWriter) String() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.String()
}

// FreeLocalPort returns a free loopback TCP port. It binds :0, reads the
// assigned port, and closes — the standard ephemeral-port probe. The bind→close
// →hand-to-port-forward window is racy in principle against other processes
// (loopback-private in practice; FlakeAttempts covers the rare collision).
func FreeLocalPort() int {
	ginkgo.GinkgoHelper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(), "bind free local port")
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}
