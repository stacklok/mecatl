package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

// The session-lease client must not run on client-go's default rate limits
// (5 QPS, burst 10): one Lease per running session, created at run start,
// renewed every LeaseTTL/3 and released at run end, exhausts them at about 20
// concurrent starts and fails further runs with "acquire session lease".
func TestK8sLeaseRESTConfigRaisesClientRateLimits(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:6443
users:
- name: test
  user:
    token: test-token
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Force the out-of-cluster path even when the test itself runs in a pod, and
	// keep the operator's ~/.kube/config out of the loading rules.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("KUBECONFIG", kubeconfig)

	cfg, err := k8sLeaseRESTConfig()
	if err != nil {
		t.Fatalf("k8sLeaseRESTConfig: %v", err)
	}
	if cfg.QPS != k8sLeaseClientQPS || cfg.Burst != k8sLeaseClientBurst {
		t.Fatalf("QPS/Burst = %v/%d, want %v/%d", cfg.QPS, cfg.Burst, float32(k8sLeaseClientQPS), k8sLeaseClientBurst)
	}
	if cfg.QPS <= rest.DefaultQPS || cfg.Burst <= rest.DefaultBurst {
		t.Fatalf("QPS/Burst = %v/%d, must exceed client-go defaults %v/%d", cfg.QPS, cfg.Burst, rest.DefaultQPS, rest.DefaultBurst)
	}

	// A full per-replica session registry (the server's default cap of 1024 live
	// sessions) must be able to acquire at once without waiting on the limiter,
	// and renewing it at the default 30s TTL (every TTL/3) must leave most of the
	// steady-state rate for acquire and release churn.
	const maxLiveSessions = 1024
	if cfg.Burst < maxLiveSessions {
		t.Fatalf("Burst %d is below a full registry of %d simultaneous acquires", cfg.Burst, maxLiveSessions)
	}
	renewInterval := 30 * time.Second / 3
	renewalsPerSecond := float64(maxLiveSessions) / renewInterval.Seconds()
	if float64(cfg.QPS) < 4*renewalsPerSecond {
		t.Fatalf("QPS %v leaves too little headroom over %.1f lease renewals/s", cfg.QPS, renewalsPerSecond)
	}
}
