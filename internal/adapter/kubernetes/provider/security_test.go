package provider

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func TestSecurityPolicyAuthorityRevokesExistingClient(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	ca, server, key, client := rpcSecurityPKI(t, now, "spiffe://example/client")
	writeRotationMaterial(t, dir, map[string][]byte{"server.crt": server, "server.key": key, "clients.pem": ca})
	manifest := securityManifest{Version: 1, Generation: 1, TLS: securityTLSManifest{CertificateFile: "server.crt", PrivateKeyFile: "server.key", ClientCAFile: "clients.pem"}, Clients: []securityClientManifest{{URI: "spiffe://example/client", MayAttestOwner: true, ExecutionTemplates: []string{"go"}}}}
	kube := fake.NewSimpleClientset()
	writeManifest(t, kube, dir, manifest)
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(client.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if id, policy, err := manager.authorize(t.Context(), []*x509.Certificate{leaf}); err != nil || id != manifest.Clients[0].URI || !policy.MayAttestOwner {
		t.Fatalf("authorized client denied: %q %+v %v", id, policy, err)
	}
	manifest.Generation++
	manifest.Clients[0].MayAttestOwner = false
	manifest.Clients[0].ExecutionTemplates = nil
	writeManifest(t, kube, dir, manifest)
	_, _, err = manager.authorize(t.Context(), []*x509.Certificate{leaf})
	if !errors.Is(err, errAuthorityUnavailable) {
		t.Fatalf("superseded client policy accepted before reload: %v", err)
	}
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, policy, err := manager.authorize(t.Context(), []*x509.Certificate{leaf}); err != nil || policy.MayAttestOwner {
		t.Fatalf("new policy not applied: %+v %v", policy, err)
	}
	manifest.Generation--
	writeManifest(t, kube, dir, manifest)
	if err := manager.Reload(t.Context()); err == nil || manager.Ready() {
		t.Fatal("policy generation rollback accepted")
	}
	manifest.Generation++
	manifest.Clients[0].Administrator = true
	writeManifest(t, kube, dir, manifest)
	if err := manager.Reload(t.Context()); err == nil || manager.Ready() {
		t.Fatal("different policy at an accepted generation was accepted")
	}
}

func TestSecurityManifestAnnotationMustMatchGeneration(t *testing.T) {
	dir := t.TempDir()
	ca, server, key := syntheticPKI(t, time.Now().UTC())
	writeRotationMaterial(t, dir, map[string][]byte{
		"server.crt":  server,
		"server.key":  key,
		"clients.pem": ca,
	})
	manifest := serverSecurityManifest(2)
	kube := fake.NewSimpleClientset()
	writeManifest(t, kube, dir, manifest)
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, annotation := range []string{"", "1", "3", "02"} {
		setManifestAnnotation(t, kube, annotation)
		if manager.CheckReady(t.Context()) {
			t.Fatalf("annotation %q accepted for generation 2", annotation)
		}
		if err := manager.Reload(t.Context()); err == nil {
			t.Fatalf("reload accepted annotation %q for generation 2", annotation)
		}
	}
	setManifestAnnotation(t, kube, "2")
	if err := manager.Reload(t.Context()); err != nil || !manager.CheckReady(t.Context()) {
		t.Fatalf("matching annotation rejected: %v", err)
	}
}

func TestSecurityManifestUnreadableIsRetryable(t *testing.T) {
	dir := t.TempDir()
	ca, server, key := syntheticPKI(t, time.Now().UTC())
	writeRotationMaterial(t, dir, map[string][]byte{
		"server.crt":  server,
		"server.key":  key,
		"clients.pem": ca,
	})
	manifest := serverSecurityManifest(1)
	kube := fake.NewSimpleClientset()
	writeManifest(t, kube, dir, manifest)
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	_, err := manager.authoritative(t.Context())
	if !errors.Is(err, errAuthorityUnavailable) {
		t.Fatalf("unreadable manifest = %v, want errAuthorityUnavailable", err)
	}
	if got := securityAuthorizationError(err); providerCode(got) != kubernetes.CodeNotReady {
		t.Fatalf("unreadable manifest maps to %v, want retryable not ready", got)
	}
}

func TestSecurityRunReloadsOnManifestChange(t *testing.T) {
	dir := t.TempDir()
	ca, server, key := syntheticPKI(t, time.Now().UTC())
	writeRotationMaterial(t, dir, map[string][]byte{
		"server.crt":  server,
		"server.key":  key,
		"clients.pem": ca,
	})
	manifest := serverSecurityManifest(1)
	kube := fake.NewSimpleClientset()
	writeManifest(t, kube, dir, manifest)
	selectors := make(chan string, 4)
	observe := func(a k8stesting.Action) (bool, watch.Interface, error) {
		select {
		case selectors <- a.(k8stesting.WatchAction).GetWatchRestrictions().Fields.String():
		default:
		}
		return false, nil, nil
	}
	kube.PrependWatchReactor("configmaps", observe)
	manager := NewSecurityManager(dir, "ns", testSecurityManifestConfigMap, kube)
	if err := manager.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { manager.Run(ctx, time.Minute); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case got := <-selectors:
		if want := "metadata.name=" + testSecurityManifestConfigMap; got != want {
			t.Fatalf("manifest watch selector = %q, want %q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("manifest watch did not start")
	}
	manifest.Generation++
	writeManifest(t, kube, dir, manifest)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if state := manager.state.Load(); state != nil && state.snapshot.generation == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("manifest change did not trigger a reload before the reload interval")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSecurityManifestWatchFailureIsReported(t *testing.T) {
	diag := &recordedDiagnostics{}
	manager := NewSecurityManager(t.TempDir(), "ns", testSecurityManifestConfigMap, nil).
		WithDiagnostics(diag)
	stopped := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).
		Core().V1().ConfigMaps().Informer()
	stop := make(chan struct{})
	close(stop)
	stopped.Run(stop)
	if manager.notifyOnChange(t.Context(), stopped, make(chan struct{}, 1)) {
		t.Fatal("handler registered on a stopped informer")
	}
	if len(diag.records) != 1 || !strings.Contains(diag.records[0], "watch unavailable") {
		t.Fatalf("diagnostics = %v", diag.records)
	}
	live := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).
		Core().V1().ConfigMaps().Informer()
	registered := manager.notifyOnChange(t.Context(), live, make(chan struct{}, 1))
	if !registered || len(diag.records) != 1 {
		t.Fatalf("live informer rejected: %v", diag.records)
	}
}

func TestSecurityManifestRejectsOldSigningFields(t *testing.T) {
	raw := `{"version":1,"generation":1,"issuer":"old","tls":{},` +
		`"clients":[{"uri":"spiffe://example/client"}]}`
	if _, err := decodeManifest([]byte(raw)); err == nil {
		t.Fatal("old signing-key configuration was accepted")
	}
}

func TestAuthorityDigestIgnoresTLSButBindsClientPermissions(t *testing.T) {
	manifest := securityManifest{Version: 1, Generation: 1, Clients: []securityClientManifest{{URI: "spiffe://example/client", MayAttestOwner: true}}}
	before, err := authorityDigest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifest.TLS.CertificateFile = "rotated.crt"
	after, err := authorityDigest(manifest)
	if err != nil || before != after {
		t.Fatal("TLS identity pinned to client authorization policy")
	}
	manifest.Clients[0].MayAttestOwner = false
	after, err = authorityDigest(manifest)
	if err != nil || before == after {
		t.Fatal("client permission not bound to policy")
	}
}

const testSecurityManifestConfigMap = "security-manifest"

func serverSecurityManifest(generation uint64) securityManifest {
	return securityManifest{
		Version:    1,
		Generation: generation,
		TLS: securityTLSManifest{
			CertificateFile: "server.crt",
			PrivateKeyFile:  "server.key",
			ClientCAFile:    "clients.pem",
		},
		Clients: []securityClientManifest{{URI: "spiffe://example/client"}},
	}
}

func writeManifest(t *testing.T, kube clientset.Interface, dir string, manifest securityManifest) {
	t.Helper()
	if err := putManifest(t.Context(), kube, dir, manifest); err != nil {
		t.Fatal(err)
	}
}

// putManifest projects the copy before the API write, as a kubelet that has
// caught up would leave it.
func putManifest(
	ctx context.Context,
	kube clientset.Interface,
	dir string,
	manifest securityManifest,
) error {
	b, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	staged := filepath.Join(dir, ".manifest.json.tmp")
	if err := os.WriteFile(staged, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(staged, filepath.Join(dir, securityManifestDataKey)); err != nil {
		return err
	}
	return putAPIManifest(ctx, kube, manifest)
}

func putAPIManifest(
	ctx context.Context,
	kube clientset.Interface,
	manifest securityManifest,
) error {
	b, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testSecurityManifestConfigMap,
			Namespace: "ns",
			Annotations: map[string]string{
				SecurityGenerationAnnotation: strconv.FormatUint(manifest.Generation, 10),
			},
		},
		Data: map[string]string{securityManifestDataKey: string(b)},
	}
	cms := kube.CoreV1().ConfigMaps("ns")
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, cm, metav1.CreateOptions{})
	}
	return err
}

func setManifestAnnotation(t *testing.T, kube clientset.Interface, generation string) {
	t.Helper()
	cms := kube.CoreV1().ConfigMaps("ns")
	cm, err := cms.Get(t.Context(), testSecurityManifestConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cm.Annotations = map[string]string{SecurityGenerationAnnotation: generation}
	if _, err := cms.Update(t.Context(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func syntheticPKI(t *testing.T, now time.Time) ([]byte, []byte, []byte) {
	ca, cert, key, _ := rpcSecurityPKI(t, now, "spiffe://example/client")
	return ca, cert, key
}

func rpcSecurityPKI(t *testing.T, now time.Time, clientURI string) ([]byte, []byte, []byte, tls.Certificate) {
	t.Helper()
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(101), Subject: pkix.Name{CommonName: "root"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(serial int64, uriText string, usage x509.ExtKeyUsage, dns string) ([]byte, ed25519.PrivateKey) {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		if uriText != "" {
			uri, parseErr := url.Parse(uriText)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			tmpl.URIs = []*url.URL{uri}
		}
		if dns != "" {
			tmpl.DNSNames = []string{dns}
		}
		der, issueErr := x509.CreateCertificate(rand.Reader, tmpl, ca, pub, caKey)
		if issueErr != nil {
			t.Fatal(issueErr)
		}
		return der, key
	}
	serverDER, serverKey := issue(102, "spiffe://example/provider", x509.ExtKeyUsageServerAuth, "provider.test")
	clientDER, clientKey := issue(103, clientURI, x509.ExtKeyUsageClientAuth, "")
	serverKeyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: serverKeyDER}), tls.Certificate{Certificate: [][]byte{clientDER}, PrivateKey: clientKey}
}
