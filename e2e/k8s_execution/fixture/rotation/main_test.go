//go:build kind_execution_e2e

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func TestForwardRestoreTrustBundleSupportsFixtureClient(t *testing.T) {
	now := time.Now().UTC()
	initial := filepath.Join(t.TempDir(), "initial")
	out := filepath.Join(t.TempDir(), "rotation")
	if err := os.MkdirAll(initial, 0o700); err != nil {
		t.Fatal(err)
	}

	oldCAKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	oldCA := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fixture CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	oldCADER, err := x509.CreateCertificate(rand.Reader, oldCA, oldCA, &oldCAKey.PublicKey, oldCAKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(initial, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: oldCADER}), 0o600); err != nil {
		t.Fatal(err)
	}
	generate(initial, out)
	for _, tc := range []struct {
		file, cert, key, ca string
	}{
		{"bridge.json", "tls.crt", "tls.key", "clients.pem"},
		{"final.json", "tls.crt", "tls.key", "clients.pem"},
		{"restore-fixture-clients.json", "tls.crt", "tls.key", "clients.pem"},
	} {
		var manifest struct {
			TLS struct {
				CertificateFile, PrivateKeyFile, ClientCAFile string
			}
			Clients []struct {
				URI                string   `json:"uri"`
				ExecutionTemplates []string `json:"executionTemplates"`
			} `json:"clients"`
		}
		if err := json.Unmarshal(read(filepath.Join(out, tc.file)), &manifest); err != nil {
			t.Fatal(err)
		}
		if manifest.TLS.CertificateFile != tc.cert || manifest.TLS.PrivateKeyFile != tc.key || manifest.TLS.ClientCAFile != tc.ca {
			t.Errorf("%s must reference the projected TLS and trust paths", tc.file)
		}
		if len(manifest.Clients) == 0 ||
			manifest.Clients[0].URI != "spiffe://mecatl.test/client/mecak8s" ||
			!slices.Contains(manifest.Clients[0].ExecutionTemplates, "operator-utility") ||
			!slices.Contains(manifest.Clients[0].ExecutionTemplates, "incompatible-derivative") ||
			!slices.Contains(manifest.Clients[0].ExecutionTemplates, "python") {
			t.Errorf("%s lost a fixture derivative template grant", tc.file)
		}
		foundQualification := false
		for _, client := range manifest.Clients {
			if client.URI == "spiffe://mecatl.test/client/qualification" {
				foundQualification = true
				if !slices.Equal(client.ExecutionTemplates, []string{"go"}) {
					t.Errorf("%s must preserve exactly the qualification go template grant", tc.file)
				}
			}
		}
		if !foundQualification {
			t.Errorf("%s lost the qualification client", tc.file)
		}
	}

	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	clientTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "fixture client"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, oldCA, &clientKey.PublicKey, oldCAKey)
	if err != nil {
		t.Fatal(err)
	}
	clientCert := tls.Certificate{Certificate: [][]byte{clientDER}, PrivateKey: clientKey}
	serverCert, err := tls.LoadX509KeyPair(filepath.Join(out, "provider-new.crt"), filepath.Join(out, "provider-new.key"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile(filepath.Join(out, "client-roots.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		t.Fatal("generated forward trust bundle contained no certificates")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots})))
	healthpb.RegisterHealthServer(server, health.NewServer())
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
		<-serveDone
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, ServerName: "mecatl-execution.execution-qualification.svc.cluster.local", RootCAs: roots, Certificates: []tls.Certificate{clientCert}})))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal("forward-restored TLS gRPC handshake failed")
	}
}
