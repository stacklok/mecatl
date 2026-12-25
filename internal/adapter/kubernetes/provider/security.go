package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/informers"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const (
	securityManifestVersion = 1
	maxSecurityClients      = 256
	securityManifestDataKey = "manifest.json"
	// SecurityGenerationAnnotation carries the generation for admission policy,
	// which cannot parse the manifest JSON.
	SecurityGenerationAnnotation = "execution.mecatl.dev/security-generation"
)

type securityClientManifest struct {
	URI                string   `json:"uri"`
	MayAttestOwner     bool     `json:"mayAttestOwner"`
	Administrator      bool     `json:"administrator"`
	AdministratorFor   []string `json:"administratorFor,omitempty"`
	ExecutionTemplates []string `json:"executionTemplates,omitempty"`
}

type securityTLSManifest struct {
	CertificateFile string `json:"certificateFile"`
	PrivateKeyFile  string `json:"privateKeyFile"`
	ClientCAFile    string `json:"clientCAFile"`
}

type securityManifest struct {
	Version    int                      `json:"version"`
	Generation uint64                   `json:"generation"`
	TLS        securityTLSManifest      `json:"tls"`
	Clients    []securityClientManifest `json:"clients"`
}

type securitySnapshot struct {
	generation uint64
	digest     string
	tlsConfig  *tls.Config
	clientCAs  *x509.CertPool
	clients    map[string]ClientPolicy
	validUntil time.Time
}

type securityFloor struct {
	generation uint64
	digest     string
}

type securityState struct {
	snapshot *securitySnapshot
}

// SecurityManager publishes one immutable security snapshot built from the
// manifest ConfigMap, read through the API, and projected TLS files. The API
// manifest takes effect only once its projected copy is byte-identical.
type SecurityManager struct {
	keyDirectory, namespace, configMap string
	kube                               clientset.Interface
	now                                func() time.Time
	readFile                           func(*os.Root, string) ([]byte, error)
	diagnostics                        port.Diagnostics
	state                              atomic.Pointer[securityState]
	floor                              atomic.Pointer[securityFloor]
}

// NewSecurityManager constructs a fail-closed security material reloader.
func NewSecurityManager(
	keyDirectory string,
	namespace string,
	configMap string,
	kube clientset.Interface,
) *SecurityManager {
	return &SecurityManager{
		keyDirectory: keyDirectory,
		namespace:    namespace,
		configMap:    configMap,
		kube:         kube,
		now:          func() time.Time { return time.Now().UTC() },
		readFile:     readRootFile,
		diagnostics:  port.NopDiagnostics{},
	}
}

// WithDiagnostics sets the sink for manifest watch failures.
func (m *SecurityManager) WithDiagnostics(d port.Diagnostics) *SecurityManager {
	if d != nil {
		m.diagnostics = d
	}
	return m
}

// Ready reports whether the current snapshot is authoritative and unexpired.
func (m *SecurityManager) Ready() bool {
	state := m.state.Load()
	return state != nil && snapshotValidAt(state.snapshot, m.now())
}

// CheckReady verifies that the loaded snapshot still matches the live manifest.
func (m *SecurityManager) CheckReady(ctx context.Context) bool {
	_, err := m.authoritative(ctx)
	return err == nil
}

// Reload atomically validates and publishes a complete security snapshot.
func (m *SecurityManager) Reload(ctx context.Context) error {
	observed := m.state.Load()
	candidate, err := m.load(ctx)
	if err == nil {
		err = m.raiseFloor(candidate)
	}
	if err != nil {
		m.invalidateObservedUnlessReplaced(ctx, observed)
		return err
	}
	for {
		current := m.state.Load()
		if current != nil && current.snapshot.generation > candidate.generation {
			return errors.New("security manifest generation rollback rejected")
		}
		if m.state.CompareAndSwap(current, &securityState{snapshot: candidate}) {
			return nil
		}
	}
}

// raiseFloor rejects a generation below, or different content at, the highest
// generation this process has accepted, even after its snapshot was invalidated.
func (m *SecurityManager) raiseFloor(s *securitySnapshot) error {
	for {
		floor := m.floor.Load()
		if floor != nil && s.generation < floor.generation {
			return errors.New("security manifest generation rollback rejected")
		}
		if floor != nil && s.generation == floor.generation {
			if s.digest != floor.digest {
				return errors.New("security generation authority drift rejected")
			}
			return nil
		}
		next := &securityFloor{generation: s.generation, digest: s.digest}
		if m.floor.CompareAndSwap(floor, next) {
			return nil
		}
	}
}

// Run reloads security material whenever the manifest ConfigMap changes and
// every interval, for TLS renewal, until ctx is cancelled.
func (m *SecurityManager) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	interval = min(interval, time.Minute)
	changed := make(chan struct{}, 1)
	m.watchManifest(ctx, changed)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-changed:
		}
		_ = m.Reload(ctx)
	}
}

func (m *SecurityManager) watchManifest(ctx context.Context, changed chan<- struct{}) {
	if m.kube == nil {
		return
	}
	factory := informers.NewSharedInformerFactoryWithOptions(
		m.kube,
		0,
		informers.WithNamespace(m.namespace),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector(
				"metadata.name",
				m.configMap,
			).String()
		}),
	)
	informer := factory.Core().V1().ConfigMaps().Informer()
	if m.notifyOnChange(ctx, informer, changed) {
		factory.Start(ctx.Done())
	}
}

func (m *SecurityManager) notifyOnChange(
	ctx context.Context,
	informer cache.SharedIndexInformer,
	changed chan<- struct{},
) bool {
	notify := func(any) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, next any) { notify(next) },
		DeleteFunc: notify,
	})
	if err != nil {
		m.diagnostics.Log(
			ctx,
			port.LevelWarn,
			"security manifest watch unavailable; reloading on interval only",
			"error",
			err,
		)
		return false
	}
	return true
}

// TLSConfig returns a dynamic TLS configuration backed by the current snapshot.
func (m *SecurityManager) TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		state := m.state.Load()
		if state == nil || !snapshotValidAt(state.snapshot, m.now()) {
			return nil, errors.New("security material is not ready")
		}
		return state.snapshot.tlsConfig.Clone(), nil
	}}
}
func (m *SecurityManager) authorize(ctx context.Context, chain []*x509.Certificate) (string, ClientPolicy, error) {
	if len(chain) == 0 || chain[0] == nil {
		return "", ClientPolicy{}, errors.New("client certificate is unavailable")
	}
	now := m.now()
	s, err := m.authoritativeAt(ctx, now)
	if err != nil {
		return "", ClientPolicy{}, err
	}
	intermediates := x509.NewCertPool()
	for _, cert := range chain[1:] {
		if cert != nil {
			intermediates.AddCert(cert)
		}
	}
	opts := x509.VerifyOptions{Roots: s.clientCAs, Intermediates: intermediates, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	leaf := chain[0]
	if _, err := leaf.Verify(opts); err != nil {
		return "", ClientPolicy{}, err
	}
	id, err := kubernetes.ClientIdentity(leaf)
	if err != nil {
		return "", ClientPolicy{}, err
	}
	policy, ok := s.clients[id]
	if !ok {
		return "", ClientPolicy{}, errors.New("client is not authorized")
	}
	return id, policy, nil
}

func (m *SecurityManager) authoritative(ctx context.Context) (*securitySnapshot, error) {
	return m.authoritativeAt(ctx, m.now())
}

var errAuthorityUnavailable = errors.New("security authority is unavailable")

type authorityRead struct{ snapshot *securitySnapshot }

func authorityUnavailable(err error) error {
	if err == nil {
		return errAuthorityUnavailable
	}
	return fmt.Errorf("%w: %v", errAuthorityUnavailable, err)
}

func (m *SecurityManager) authoritativeAt(ctx context.Context, now time.Time) (*securitySnapshot, error) {
	state := m.state.Load()
	if state == nil || !snapshotValidAt(state.snapshot, now) || m.kube == nil {
		return nil, authorityUnavailable(nil)
	}
	_, err := recheckRead(ctx, authorityRead{state.snapshot}, func() (struct{}, error) {
		return struct{}{}, m.verifyAuthority(ctx, state.snapshot)
	})
	if err != nil {
		m.state.CompareAndSwap(state, nil)
		return nil, authorityUnavailable(err)
	}
	return state.snapshot, nil
}

func (m *SecurityManager) verifyAuthority(ctx context.Context, snapshot *securitySnapshot) error {
	if snapshot == nil {
		return errors.New("security material is not ready")
	}
	mf, _, err := m.fetchManifest(ctx)
	if err != nil {
		return err
	}
	digest, err := authorityDigest(mf)
	if err != nil {
		return err
	}
	if mf.Generation != snapshot.generation || digest != snapshot.digest {
		return errors.New("loaded security generation is not authoritative")
	}
	return nil
}

func (m *SecurityManager) invalidateObservedUnlessReplaced(ctx context.Context, observed *securityState) {
	if m.state.CompareAndSwap(observed, nil) {
		return
	}
	current := m.state.Load()
	if current != nil && m.verifyAuthority(ctx, current.snapshot) != nil {
		m.state.CompareAndSwap(current, nil)
	}
}

func snapshotValidAt(s *securitySnapshot, now time.Time) bool {
	return s != nil && now.Before(s.validUntil)
}

func (m *SecurityManager) load(ctx context.Context) (*securitySnapshot, error) {
	mf, raw, err := m.fetchManifest(ctx)
	if err != nil {
		return nil, err
	}
	clients, err := clientPolicies(mf.Clients)
	if err != nil {
		return nil, err
	}
	digest, err := authorityDigest(mf)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(m.keyDirectory)
	if err != nil {
		return nil, fmt.Errorf("open security directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	// A projected volume switches all files via ..data, not the opened mount
	// root; failed reads count too, as Kubernetes removes the old generation.
	for range 3 {
		before, err := projectedGeneration(root)
		if err != nil {
			return nil, err
		}
		tlsConfig, clientCAs, validUntil, loadErr := m.loadProjected(root, raw, mf.TLS)
		after, err := projectedGeneration(root)
		if err != nil {
			return nil, err
		}
		if before != after {
			continue
		}
		if loadErr != nil {
			return nil, loadErr
		}
		return &securitySnapshot{
			generation: mf.Generation,
			digest:     digest,
			tlsConfig:  tlsConfig,
			clientCAs:  clientCAs,
			clients:    clients,
			validUntil: validUntil,
		}, nil
	}
	return nil, errors.New("security projection changed during load")
}

var errProjectionBehind = errors.New("projected security manifest does not match the API manifest")

func (m *SecurityManager) loadProjected(
	root *os.Root,
	manifest []byte,
	files securityTLSManifest,
) (*tls.Config, *x509.CertPool, time.Time, error) {
	projected, err := m.readFile(root, securityManifestDataKey)
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("read projected security manifest: %w", err)
	}
	if !bytes.Equal(projected, manifest) {
		return nil, nil, time.Time{}, errProjectionBehind
	}
	return m.loadTLS(root, files)
}

func projectedGeneration(root *os.Root) (string, error) {
	generation, err := root.Readlink("..data")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return generation, nil
}

func (m *SecurityManager) fetchManifest(ctx context.Context) (securityManifest, []byte, error) {
	if m.kube == nil || m.configMap == "" {
		return securityManifest{}, nil, errors.New("security manifest ConfigMap is required")
	}
	cms := m.kube.CoreV1().ConfigMaps(m.namespace)
	cm, err := cms.Get(ctx, m.configMap, metav1.GetOptions{})
	if err != nil {
		return securityManifest{}, nil, fmt.Errorf("read security manifest: %w", err)
	}
	raw := []byte(cm.Data[securityManifestDataKey])
	mf, err := decodeManifest(raw)
	if err != nil {
		return securityManifest{}, nil, err
	}
	generation := strconv.FormatUint(mf.Generation, 10)
	if cm.Annotations[SecurityGenerationAnnotation] != generation {
		return securityManifest{}, nil, errors.New(
			"security manifest generation annotation does not match its manifest",
		)
	}
	return mf, raw, nil
}

func decodeManifest(raw []byte) (securityManifest, error) {
	var mf securityManifest
	if err := kubernetes.DecodeStrict(raw, &mf); err != nil {
		return securityManifest{}, fmt.Errorf("decode security manifest: %w", err)
	}
	if mf.Version != securityManifestVersion || mf.Generation == 0 || mf.Generation > math.MaxInt64 || len(mf.Clients) == 0 || len(mf.Clients) > maxSecurityClients {
		return securityManifest{}, errors.New("security manifest identity or bounds are invalid")
	}
	return mf, nil
}

func (m *SecurityManager) loadTLS(root *os.Root, manifest securityTLSManifest) (*tls.Config, *x509.CertPool, time.Time, error) {
	certPEM, err := m.readFile(root, manifest.CertificateFile)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	keyPEM, err := m.readFile(root, manifest.PrivateKeyFile)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	serverCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("load TLS identity: %w", err)
	}
	leaf, err := x509.ParseCertificate(serverCert.Certificate[0])
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	now := m.now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) || !hasUsage(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		return nil, nil, time.Time{}, errors.New("server certificate is not currently valid for server authentication")
	}
	serverCert.Leaf = leaf
	caPEM, err := m.readFile(root, manifest.ClientCAFile)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	pool := x509.NewCertPool()
	if _, err := appendCAs(pool, caPEM); err != nil {
		return nil, nil, time.Time{}, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequireAnyClientCert}
	return cfg, pool, leaf.NotAfter, nil
}

func appendCAs(pool *x509.CertPool, pemBytes []byte) ([]string, error) {
	var fingerprints []string
	for len(bytes.TrimSpace(pemBytes)) != 0 {
		block, rest := pem.Decode(pemBytes)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("client CA bundle is invalid")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA {
			return nil, errors.New("client CA bundle contains an invalid CA certificate")
		}
		pool.AddCert(cert)
		sum := sha256.Sum256(cert.Raw)
		fingerprints = append(fingerprints, hex.EncodeToString(sum[:]))
		pemBytes = rest
	}
	if len(fingerprints) == 0 {
		return nil, errors.New("client CA bundle has no certificates")
	}
	slices.Sort(fingerprints)
	return fingerprints, nil
}

//nolint:gocyclo // One manifest entry must be fully validated before authorization is published.
func clientPolicies(entries []securityClientManifest) (map[string]ClientPolicy, error) {
	clients := make(map[string]ClientPolicy, len(entries))
	for _, entry := range entries {
		uri, err := url.Parse(entry.URI)
		if err != nil {
			return nil, errors.New("client URI is invalid")
		}
		canonical, err := kubernetes.ClientIdentity(&x509.Certificate{URIs: []*url.URL{uri}})
		if err != nil || canonical != entry.URI {
			return nil, errors.New("client URI is not canonical")
		}
		if _, exists := clients[entry.URI]; exists {
			return nil, errors.New("client URI is duplicated")
		}
		if len(entry.AdministratorFor) > maxSecurityClients || len(entry.AdministratorFor) > 0 && !entry.Administrator {
			return nil, errors.New("administrator scope requires administrator authority and at most 256 creators")
		}
		scope := slices.Clone(entry.AdministratorFor)
		slices.Sort(scope)
		for i, creator := range scope {
			uri, err := url.Parse(creator)
			if err != nil || strings.ContainsAny(creator, "*?") || strings.ContainsAny(uri.Path, "*?") {
				return nil, errors.New("administrator creator URI is invalid")
			}
			canonical, err := kubernetes.ClientIdentity(&x509.Certificate{URIs: []*url.URL{uri}})
			if err != nil || canonical != creator || i > 0 && scope[i-1] == creator {
				return nil, errors.New("administrator creator URI is not canonical or is duplicated")
			}
		}
		allowed := slices.Clone(entry.ExecutionTemplates)
		if len(allowed) > 64 || len(allowed) > 0 && !entry.MayAttestOwner {
			return nil, errors.New("execution templates require owner attestation and at most 64 IDs")
		}
		slices.Sort(allowed)
		for i, id := range allowed {
			if len(validation.IsDNS1123Label(id)) != 0 || i > 0 && id == allowed[i-1] {
				return nil, errors.New("invalid or duplicate execution template ID")
			}
		}
		clients[entry.URI] = ClientPolicy{MayAttestOwner: entry.MayAttestOwner, Administrator: entry.Administrator, AdministratorFor: scope, ExecutionTemplates: allowed}
	}
	return clients, nil
}

func authorityDigest(mf securityManifest) (string, error) {
	clients := slices.Clone(mf.Clients)
	for i := range clients {
		clients[i].AdministratorFor = slices.Clone(clients[i].AdministratorFor)
		slices.Sort(clients[i].AdministratorFor)
		clients[i].ExecutionTemplates = slices.Clone(clients[i].ExecutionTemplates)
		slices.Sort(clients[i].ExecutionTemplates)
	}
	slices.SortFunc(clients, func(a, b securityClientManifest) int { return strings.Compare(a.URI, b.URI) })
	raw, err := json.Marshal(struct {
		Version    int
		Generation uint64
		Clients    []securityClientManifest
	}{mf.Version, mf.Generation, clients})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func readRootFile(root *os.Root, name string) ([]byte, error) {
	if !validBaseName(name) {
		return nil, errors.New("security filename must be a basename")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	b, readErr := io.ReadAll(io.LimitReader(f, 1<<20))
	return b, errors.Join(readErr, f.Close())
}
func validBaseName(v string) bool { return v != "" && filepath.Base(v) == v && v != "." && v != ".." }
func hasUsage(usages []x509.ExtKeyUsage, wanted x509.ExtKeyUsage) bool {
	for _, u := range usages {
		if u == wanted || u == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}
