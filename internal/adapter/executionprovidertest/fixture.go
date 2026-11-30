// Package executionprovidertest serves a real execution-provider handler over
// mTLS for execution client tests.
package executionprovidertest

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/stacklok/mecatl/environment/executionclient/executionclienttest"
	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
	executionv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/execution/v1"
	"github.com/stacklok/mecatl/internal/adapter/executioncontroller"
)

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
	_, ca, caKey := executionclienttest.Certificate(t, nil, nil, "ca", false)
	serverCert, _, _ := executionclienttest.Certificate(t, ca, caKey, "example.test", false)
	clientCert, _, _ := executionclienttest.Certificate(t, ca, caKey, "client", true)
	policy := executioncontroller.ClientPolicy{
		MayAttestOwner:     true,
		ExecutionTemplates: []string{"coding"},
	}
	h := executioncontroller.NewHandler(
		executioncontroller.HandlerConfig{
			Clients: map[string]executioncontroller.ClientPolicy{
				executionclienttest.ClientIdentity: policy,
			},
			Ready: ready,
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
