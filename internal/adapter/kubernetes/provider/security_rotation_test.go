package provider

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func TestSecurityReloadTLSWithoutPolicyGenerationChange(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	ca, cert, key := syntheticPKI(t, now)
	manifest := securityManifest{Version: 1, Generation: 1, TLS: securityTLSManifest{CertificateFile: "tls.crt", PrivateKeyFile: "tls.key", ClientCAFile: "clients.pem"}, Clients: []securityClientManifest{{URI: "spiffe://example/client", MayAttestOwner: true}}}
	writeRotationMaterial(t, dir, map[string][]byte{"tls.crt": cert, "tls.key": key, "clients.pem": ca})
	kube := fake.NewSimpleClientset()
	writeManifest(t, kube, dir, manifest)
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := manager.state.Load().snapshot
	newCA, newCert, newKey := syntheticPKI(t, now)
	writeRotationMaterial(t, dir, map[string][]byte{"tls.crt": newCert, "tls.key": newKey, "clients.pem": newCA})
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := manager.state.Load().snapshot
	if second == first || second.generation != first.generation || second.digest != first.digest || !manager.CheckReady(t.Context()) {
		t.Fatal("renewed TLS material changed policy publication or became unavailable")
	}
	writeRotationMaterial(t, dir, map[string][]byte{"tls.key": []byte("broken")})
	if err := manager.Reload(t.Context()); err == nil || manager.Ready() {
		t.Fatal("incomplete TLS rotation did not fail closed")
	}
}

func TestSecuritySnapshotExpiryBoundary(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	ca, cert, key, issued := rpcSecurityPKI(t, now, "spiffe://example/client")
	writeRotationMaterial(t, dir, map[string][]byte{"tls.crt": cert, "tls.key": key, "clients.pem": ca})
	manifest := securityManifest{Version: 1, Generation: 1, TLS: securityTLSManifest{CertificateFile: "tls.crt", PrivateKeyFile: "tls.key", ClientCAFile: "clients.pem"}, Clients: []securityClientManifest{{URI: "spiffe://example/client", MayAttestOwner: true}}}
	kube := fake.NewSimpleClientset()
	writeManifest(t, kube, dir, manifest)
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	manager.now = func() time.Time { return now }
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := manager.state.Load().snapshot
	leaf, err := x509.ParseCertificate(issued.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, delta := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		now = first.validUntil.Add(delta)
		wantReady := delta < 0
		_, tlsErr := manager.TLSConfig().GetConfigForClient(nil)
		_, _, authErr := manager.authorize(t.Context(), []*x509.Certificate{leaf})
		if manager.Ready() != wantReady || manager.CheckReady(t.Context()) != wantReady || (tlsErr == nil) != wantReady || (authErr == nil) != wantReady {
			t.Fatalf("snapshot expiry delta=%s: readiness, TLS admission, or authorization disagreed", delta)
		}
	}
	newCA, newCert, newKey := syntheticPKI(t, now)
	writeRotationMaterial(t, dir, map[string][]byte{"tls.crt": newCert, "tls.key": newKey, "clients.pem": newCA})
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := manager.state.Load().snapshot
	if !manager.Ready() || !manager.CheckReady(t.Context()) || second.generation != first.generation || second.digest != first.digest {
		t.Fatal("renewed snapshot did not recover independently of policy generation")
	}
}

func TestSecurityProjectedSwitch(t *testing.T) {
	for _, mode := range []string{
		"renewal",
		"stable mismatched key",
		"switch to mismatched key",
		"continuous switches",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				now := time.Now().UTC()
				ca, cert, key, _ := rpcSecurityPKI(t, now, "spiffe://example/client")
				_, nextCert, nextKey := syntheticPKI(t, now)
				manifest := securityManifest{Version: 1, Generation: 1, TLS: securityTLSManifest{CertificateFile: "tls.crt", PrivateKeyFile: "tls.key", ClientCAFile: "clients.pem"}, Clients: []securityClientManifest{{URI: "spiffe://example/client", MayAttestOwner: true, ExecutionTemplates: []string{"go"}}}}
				for _, generation := range []string{"..first", "..second"} {
					if err := os.Mkdir(filepath.Join(dir, generation), 0700); err != nil {
						t.Fatal(err)
					}
					writeRotationMaterial(t, filepath.Join(dir, generation), map[string][]byte{"tls.crt": cert, "tls.key": key, "clients.pem": ca})
				}
				writeRotationMaterial(t, filepath.Join(dir, "..second"), map[string][]byte{"tls.crt": nextCert, "tls.key": nextKey})
				for _, name := range []string{"tls.crt", "tls.key", "clients.pem"} {
					if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
						t.Fatal(err)
					}
				}
				switchSecurityProjection(t, dir, "..first")
				kube := fake.NewSimpleClientset()
				writeManifest(t, kube, dir, manifest)
				manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
				if err := manager.Reload(t.Context()); err != nil {
					t.Fatal(err)
				}
				reads := 0
				manager.readFile = func(root *os.Root, name string) ([]byte, error) {
					data, err := readRootFile(root, name)
					if name == "tls.crt" {
						reads++
						if mode == "continuous switches" {
							switchSecurityProjection(t, dir, []string{"..first", "..second"}[reads%2])
						} else if reads == 1 && mode != "stable mismatched key" {
							switchSecurityProjection(t, dir, "..second")
						}
					}
					return data, err
				}
				invalid := mode != "renewal"
				switch mode {
				case "stable mismatched key":
					writeRotationMaterial(t, filepath.Join(dir, "..first"), map[string][]byte{"tls.key": nextKey})
				case "switch to mismatched key":
					writeRotationMaterial(t, filepath.Join(dir, "..second"), map[string][]byte{"tls.key": key})
				}
				err := manager.Reload(t.Context())
				if invalid {
					if err == nil || manager.Ready() || manager.CheckReady(t.Context()) {
						t.Fatal("invalid projection retained authority")
					}
				} else {
					if err != nil || !manager.CheckReady(t.Context()) {
						t.Fatalf("coherent reload failed: %v", err)
					}
					snapshot := manager.state.Load().snapshot
					pair, err := tls.X509KeyPair(nextCert, nextKey)
					if err != nil || !bytes.Equal(snapshot.tlsConfig.Certificates[0].Certificate[0], pair.Certificate[0]) {
						t.Fatal("reload did not publish the current TLS generation")
					}
				}
				wantReads := 2
				switch mode {
				case "stable mismatched key":
					wantReads = 1
				case "continuous switches":
					wantReads = 3
				}
				if reads != wantReads {
					t.Fatalf("candidate attempts = %d, want %d", reads, wantReads)
				}
			})
		})
	}
}

func TestSecurityManifestWaitsForProjectedTLS(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	oldCA, oldCert, oldKey, client := rpcSecurityPKI(t, now, "spiffe://example/client")
	newCA, newCert, newKey := syntheticPKI(t, now)
	previous, next := serverSecurityManifest(1), serverSecurityManifest(2)
	project := func(generation string, manifest securityManifest, ca, cert, key []byte) {
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, generation), 0o700); err != nil {
			t.Fatal(err)
		}
		writeRotationMaterial(t, filepath.Join(dir, generation), map[string][]byte{
			"server.crt":            cert,
			"server.key":            key,
			"clients.pem":           ca,
			securityManifestDataKey: raw,
		})
		switchSecurityProjection(t, dir, generation)
	}
	project("..1", previous, oldCA, oldCert, oldKey)
	projected := []string{"server.crt", "server.key", "clients.pem", securityManifestDataKey}
	for _, name := range projected {
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	kube := fake.NewSimpleClientset()
	if err := putAPIManifest(t.Context(), kube, previous); err != nil {
		t.Fatal(err)
	}
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(client.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	chain := []*x509.Certificate{leaf}
	if _, _, err := manager.authorize(t.Context(), chain); err != nil {
		t.Fatalf("generation 1 client refused: %v", err)
	}

	if err := putAPIManifest(t.Context(), kube, next); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reload(t.Context()); !errors.Is(err, errProjectionBehind) {
		t.Fatalf("generation 2 activated with generation 1 files: %v", err)
	}
	if manager.Ready() || manager.CheckReady(t.Context()) {
		t.Fatal("replica ready while its projection lags the API manifest")
	}
	_, _, err = manager.authorize(t.Context(), chain)
	if providerCode(securityAuthorizationError(err)) != kubernetes.CodeNotReady {
		t.Fatalf("removed client CA during lag = %v, want retryable not ready", err)
	}

	project("..2", next, newCA, newCert, newKey)
	if err := manager.Reload(t.Context()); err != nil || !manager.CheckReady(t.Context()) {
		t.Fatalf("matching projection not activated: %v", err)
	}
	_, _, err = manager.authorize(t.Context(), chain)
	if err == nil || errors.Is(err, errAuthorityUnavailable) {
		t.Fatalf("removed client CA = %v, want verification failure", err)
	}
}

func TestSecurityTLSReadsStayRootConfined(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeRotationMaterial(t, outside, map[string][]byte{"tls.key": []byte("outside sentinel")})
	if err := os.Symlink(filepath.Join(outside, "tls.key"), filepath.Join(dir, "escape.key")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..data", "tls.key"), filepath.Join(dir, "tls.key")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"../tls.key", filepath.Join(outside, "tls.key"), "nested/tls.key", ".", "..", "escape.key", "tls.key"} {
		if _, err := readRootFile(root, name); err == nil {
			t.Errorf("security read accepted an escaping or non-basename path: %q", name)
		}
	}
}

func switchSecurityProjection(t *testing.T, dir, generation string) {
	t.Helper()
	if err := os.Symlink(generation, filepath.Join(dir, "..data_tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

func writeRotationMaterial(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
