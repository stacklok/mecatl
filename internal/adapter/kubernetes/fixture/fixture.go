// Package fixture serves an execution provider over mTLS on a loopback port,
// for tests of its clients.
package fixture

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/url"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

// clientIdentity is the SPIFFE ID of client certificates. ServeProvider lets it
// attest owners for the "coding" template.
const clientIdentity = "spiffe://example.test/mecak8s"

// Certificate issues a P-256 certificate signed by parent, or a self-signed CA
// when parent is nil. Client certificates carry clientIdentity; server
// certificates name localhost or example.test.
func Certificate(
	t testing.TB,
	parent *x509.Certificate,
	parentKey *ecdsa.PrivateKey,
	serverName string,
	client bool,
) (tls.Certificate, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: serverName},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		IsCA:                  parent == nil,
		BasicConstraintsValid: true,
	}
	if client {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		u, _ := url.Parse(clientIdentity)
		tmpl.URIs = []*url.URL{u}
	} else if parent != nil {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		if serverName == "localhost" {
			tmpl.DNSNames = []string{"localhost"}
		} else {
			tmpl.DNSNames = []string{"example.test"}
		}
	}
	issuer, signer := tmpl, key
	if parent != nil {
		issuer, signer = parent, parentKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, parsed, key
}

// Server is a provider at Endpoint that accepts ClientTLS.
type Server struct {
	Endpoint  string
	ClientTLS *tls.Config
	Stop      func()
}

// Serve serves the services register adds behind mTLS.
func Serve(t testing.TB, register func(*grpc.Server)) Server {
	t.Helper()
	_, ca, caKey := Certificate(t, nil, nil, "ca", false)
	serverCert, _, _ := Certificate(t, ca, caKey, "example.test", false)
	clientCert, _, _ := Certificate(t, ca, caKey, "client", true)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(kubeprovider.TLSConfig(serverCert, pool))),
		grpc.MaxRecvMsgSize(kubernetes.MaxMessageBytes),
		grpc.MaxSendMsgSize(kubernetes.MaxMessageBytes),
	)
	register(s)
	go func() { _ = s.Serve(ln) }()
	return Server{
		Endpoint: ln.Addr().String(),
		ClientTLS: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			RootCAs:      pool,
			Certificates: []tls.Certificate{clientCert},
			ServerName:   "example.test",
		},
		Stop: func() { s.Stop(); _ = ln.Close() },
	}
}

// Options configures ServeProvider.
type Options struct {
	Ready func() bool
	// Executor receives file and command calls; nil refuses them.
	Executor grpc.ClientConnInterface
	// NoExecutorServices omits the executor services, as older providers do.
	NoExecutorServices bool
	// Wrap, if set, intercepts the provider API.
	Wrap func(executionv1.ExecutionProviderServiceServer) executionv1.ExecutionProviderServiceServer
}

// ServeProvider serves the provider handler over backend.
func ServeProvider(t testing.TB, backend kubeprovider.Backend, opts Options) Server {
	t.Helper()
	config := kubeprovider.HandlerConfig{
		Clients: map[string]kubeprovider.ClientPolicy{
			clientIdentity: {MayAttestOwner: true, ExecutionTemplates: []string{"coding"}},
		},
		Ready: opts.Ready,
	}
	h := kubeprovider.NewHandler(config, backend)
	register := func(s *grpc.Server) {
		var api executionv1.ExecutionProviderServiceServer = h
		if opts.Wrap != nil {
			api = opts.Wrap(api)
		}
		executionv1.RegisterExecutionProviderServiceServer(s, api)
		if opts.NoExecutorServices {
			return
		}
		connect := func(kubeprovider.ExecutorPin) (grpc.ClientConnInterface, func(), error) {
			if opts.Executor == nil {
				return nil, nil, errors.New("no executor")
			}
			return opts.Executor, func() {}, nil
		}
		kubeprovider.RegisterExecutorServices(s, h, connect)
	}
	return Serve(t, register)
}

// ServeExecutor serves register's services in memory, as one executor Pod would.
func ServeExecutor(t testing.TB, register func(*grpc.Server)) grpc.ClientConnInterface {
	t.Helper()
	gs := grpc.NewServer()
	register(gs)
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(
		"passthrough:///executor",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
