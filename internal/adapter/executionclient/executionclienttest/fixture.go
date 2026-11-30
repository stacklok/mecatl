// Package executionclienttest serves a real execution-provider handler over mTLS
// for execution client tests.
package executionclienttest

import (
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

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/internal/adapter/executioncontroller"
	"github.com/stacklok/mecatl/internal/executionenv"
)

// ClientIdentity is the SPIFFE ID of client certificates; the fixture trusts it
// to attest owners for the "coding" template.
const ClientIdentity = "spiffe://example.test/mecak8s"

// Certificate issues a P-256 certificate signed by parent, or a self-signed CA
// when parent is nil. A client certificate carries ClientIdentity; a server
// certificate is valid for localhost or example.test.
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
		u, _ := url.Parse(ClientIdentity)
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

// Fixture is a running provider and the client TLS configuration it trusts.
type Fixture struct {
	Endpoint  string
	ClientTLS *tls.Config
	Stop      func()
}

// StartFixture serves the provider; file and command calls reach executor, if given.
func StartFixture(
	t testing.TB,
	backend executioncontroller.Backend,
	ready func() bool,
	executor ...grpc.ClientConnInterface,
) Fixture {
	t.Helper()
	var conn grpc.ClientConnInterface
	if len(executor) > 0 {
		conn = executor[0]
	}
	return StartProvider(t, backend, ready, true, conn)
}

// StartProvider serves the provider, registering the executor services only
// when executorServices is set.
func StartProvider(
	t testing.TB,
	backend executioncontroller.Backend,
	ready func() bool,
	executorServices bool,
	executor grpc.ClientConnInterface,
) Fixture {
	t.Helper()
	_, ca, caKey := Certificate(t, nil, nil, "ca", false)
	serverCert, _, _ := Certificate(t, ca, caKey, "example.test", false)
	clientCert, _, _ := Certificate(t, ca, caKey, "client", true)
	policy := executioncontroller.ClientPolicy{
		MayAttestOwner:     true,
		ExecutionTemplates: []string{"coding"},
	}
	h := executioncontroller.NewHandler(
		executioncontroller.HandlerConfig{
			Clients: map[string]executioncontroller.ClientPolicy{ClientIdentity: policy},
			Ready:   ready,
		},
		backend,
	)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(executioncontroller.TLSConfig(serverCert, pool))),
		grpc.MaxRecvMsgSize(executionenv.MaxMessageBytes),
		grpc.MaxSendMsgSize(executionenv.MaxMessageBytes),
	)
	executionv1.RegisterExecutionProviderServiceServer(s, h)
	if executorServices {
		connect := func(executioncontroller.ExecutorPin) (grpc.ClientConnInterface, func(), error) {
			if executor == nil {
				return nil, nil, errors.New("no executor")
			}
			return executor, func() {}, nil
		}
		executioncontroller.RegisterExecutorServices(s, h, connect)
	}
	go func() { _ = s.Serve(ln) }()
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return Fixture{
		Endpoint: ln.Addr().String(),
		ClientTLS: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			RootCAs:      roots,
			Certificates: []tls.Certificate{clientCert},
			ServerName:   "example.test",
		},
		Stop: func() { s.Stop(); _ = ln.Close() },
	}
}
