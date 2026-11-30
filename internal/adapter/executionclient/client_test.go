package executionclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/internal/adapter/executionclient/executionclienttest"
	"github.com/stacklok/mecatl/internal/adapter/executioncontroller"
	"github.com/stacklok/mecatl/internal/executionenv"
)

const codingRevision = "v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestReloadTLSClosesStaleConnectionOnIncompleteProjectionAndRecovers(t *testing.T) {
	dir := t.TempDir()
	_, ca, caKey := executionclienttest.Certificate(t, nil, nil, "ca", false)
	clientCert, _, clientKey := executionclienttest.Certificate(t, ca, caKey, "client", true)
	files := TLSFiles{CA: filepath.Join(dir, "ca.pem"), Cert: filepath.Join(dir, "tls.crt"), Key: filepath.Join(dir, "tls.key")}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(files.CA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}))
	write(files.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Certificate[0]}))
	keyDER, err := x509.MarshalECPrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	write(files.Key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	c, err := NewWithTLSFiles("localhost:8443", files)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	original := c.conn.Load()
	if err := c.ReloadTLS(); err != nil || c.conn.Load() != original {
		t.Fatalf("unchanged projection replaced transport: %v", err)
	}
	write(files.Key, []byte("incomplete"))
	if err := c.ReloadTLS(); err == nil || c.conn.Load() != nil {
		t.Fatal("partial certificate/key projection retained live transport")
	}
	if err := c.Invoke(t.Context(), "/test", nil, nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("stale transport remained callable: %v", err)
	}
	write(files.Key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err := c.ReloadTLS(); err != nil || c.conn.Load() == nil || c.conn.Load() == original {
		t.Fatalf("valid projection did not restore fresh transport: %v", err)
	}
	newCert, _, _ := executionclienttest.Certificate(t, ca, caKey, "client", true)
	write(files.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: newCert.Certificate[0]}))
	if err := c.ReloadTLS(); err == nil || c.conn.Load() != nil {
		t.Fatal("mismatched renewed leaf and key retained live transport")
	}
}

// exhaustedStatusBackend refuses every template allocation as a conflict.
type exhaustedStatusBackend struct{ executioncontroller.Backend }

func (*exhaustedStatusBackend) CatalogTemplates() []*executionv1.TemplateCatalogItem { return nil }

func (*exhaustedStatusBackend) ValidateTemplate(
	context.Context,
	string,
	string,
) (executioncontroller.Profile, error) {
	return executioncontroller.Profile{}, nil
}

func (*exhaustedStatusBackend) EnsurePendingOwnedRevision(
	context.Context,
	string,
	string,
	executionenv.Owner,
	string,
	string,
	string,
	string,
	string,
	[]string,
) (executioncontroller.Allocation, error) {
	return executioncontroller.Allocation{}, &executionenv.Error{Code: executionenv.CodeConflict, Message: "PRIVATE-STATUS-CONFLICT"}
}

func TestEnsureTemplateConflictSurvivesHandlerAndClient(t *testing.T) {
	fx := executionclienttest.StartFixture(t, &exhaustedStatusBackend{}, nil)
	defer fx.Stop()
	client, err := New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.EnsureTemplate(t.Context(), "binding", "coding", codingRevision, executionenv.Owner{Issuer: "issuer", Subject: "alice"}, "op")
	var remote *executionenv.Error
	if !errors.As(err, &remote) || remote.Code != executionenv.CodeConflict || remote.Retryable || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("conflict not preserved through gRPC: %v", err)
	}
}

func TestCheckExecutorServicesRequiresFileAndCommandServices(t *testing.T) {
	for name, services := range map[string]bool{"current": true, "older provider": false} {
		t.Run(name, func(t *testing.T) {
			fx := executionclienttest.StartProvider(
				t,
				&exhaustedStatusBackend{},
				nil,
				services,
				nil,
			)
			t.Cleanup(fx.Stop)
			client, err := New(fx.Endpoint, fx.ClientTLS)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			err = client.CheckExecutorServices(t.Context())
			if services && err != nil {
				t.Fatalf("preflight = %v", err)
			}
			if !services && !errors.Is(err, ErrExecutorServicesMissing) {
				t.Fatalf("preflight against an older provider = %v", err)
			}
		})
	}
}

func TestRefusalNeedsNotForwardedAndAConsistentCode(t *testing.T) {
	refusal := func(grpcCode codes.Code, code executionenv.ErrorCode, forwarded bool) error {
		details := []protoadapt.MessageV1{
			&executionv1.ErrorDetail{Code: string(code), Retryable: true},
		}
		if !forwarded {
			details = append(details, &executorv1.ErrorDetail{
				Reason: executorv1.ErrorReason_ERROR_REASON_NOT_FORWARDED,
			})
		}
		st, err := status.New(grpcCode, "peer text").WithDetails(details...)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Errorf("main.go: %w", st.Err())
	}
	got := Refusal(refusal(codes.Unauthenticated, executionenv.CodeUnauthenticated, false))
	if got == nil || got.Code != executionenv.CodeUnauthenticated || !got.Retryable ||
		strings.Contains(got.Error(), "peer text") {
		t.Fatalf("refusal = %v", got)
	}
	for name, err := range map[string]error{
		"forwarded":    refusal(codes.Unauthenticated, executionenv.CodeUnauthenticated, true),
		"inconsistent": refusal(codes.NotFound, executionenv.CodeUnauthenticated, false),
		"unknown code": refusal(codes.Internal, "future", false),
		"plain":        errors.New("main.go: not found"),
	} {
		if got := Refusal(err); got != nil {
			t.Fatalf("%s decoded as %v", name, got)
		}
	}
}

func TestGRPCReadinessAndMTLSAreMandatory(t *testing.T) {
	notReady := func() bool { return false }
	fx := executionclienttest.StartFixture(t, &exhaustedStatusBackend{}, notReady)
	defer fx.Stop()
	client, err := New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.ValidateTemplate(context.Background(), "coding", codingRevision)
	var remote *executionenv.Error
	if !errors.As(err, &remote) || remote.Code != executionenv.CodeNotReady {
		t.Fatalf("error=%v", err)
	}
	noCert := fx.ClientTLS.Clone()
	noCert.Certificates = nil
	conn, err := grpc.NewClient(
		fx.Endpoint,
		grpc.WithTransportCredentials(credentials.NewTLS(noCert)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := executionv1.NewExecutionProviderServiceClient(conn).ValidateTemplate(ctx, &executionv1.ValidateTemplateRequest{Template: &executionv1.TemplateSelector{Id: "coding", Revision: codingRevision}}); err == nil {
		t.Fatal("server accepted client without certificate")
	}
}

func TestDecodeErrorRejectsUntrustedOrContradictoryMetadata(t *testing.T) {
	const marker = "/var/run/secrets/provider-key"
	typed := func(code executionenv.ErrorCode, retry bool, grpcCode codes.Code) error {
		st, err := status.New(grpcCode, marker).WithDetails(&executionv1.ErrorDetail{Code: string(code), Retryable: retry})
		if err != nil {
			t.Fatal(err)
		}
		return st.Err()
	}
	multiple, err := status.New(codes.NotFound, marker).WithDetails(
		&executionv1.ErrorDetail{Code: string(executionenv.CodeNotFound)},
		&executionv1.ErrorDetail{Code: string(executionenv.CodePermissionDenied)},
	)
	if err != nil {
		t.Fatal(err)
	}
	cases := []error{
		errors.New(marker),
		status.Error(codes.Internal, marker),
		typed("", false, codes.Internal),
		typed(executionenv.ErrorCode("future"), false, codes.Internal),
		typed(executionenv.CodeNotFound, false, codes.PermissionDenied),
		typed(executionenv.CodeNotFound, true, codes.NotFound),
		multiple.Err(),
	}
	for i, input := range cases {
		got := decodeError(context.Background(), input)
		var remote *executionenv.Error
		if !errors.As(got, &remote) || remote.Code != executionenv.CodeInternal || remote.Retryable || strings.Contains(got.Error(), marker) {
			t.Fatalf("case %d escaped or misclassified: %v", i, got)
		}
	}
}

func TestDecodeErrorAcceptsClosedTypedErrorAndLocalCancellation(t *testing.T) {
	st, err := status.New(codes.Unauthenticated, "peer text").WithDetails(&executionv1.ErrorDetail{Code: string(executionenv.CodeUnauthenticated), Retryable: true})
	if err != nil {
		t.Fatal(err)
	}
	var remote *executionenv.Error
	if got := decodeError(context.Background(), st.Err()); !errors.As(got, &remote) || remote.Code != executionenv.CodeUnauthenticated || !remote.Retryable {
		t.Fatalf("typed error=%v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := decodeError(ctx, status.Error(codes.Canceled, "peer text")); !errors.Is(got, context.Canceled) {
		t.Fatalf("local cancellation=%v", got)
	}
}

func TestEndpointRejectsHTTPAndAlternateResolvers(t *testing.T) {
	cfg := &tls.Config{RootCAs: x509.NewCertPool(), Certificates: []tls.Certificate{{Certificate: [][]byte{{1}}}}}
	for _, endpoint := range []string{"https://provider:8443", "dns:///provider:8443", "provider"} {
		if c, err := New(endpoint, cfg); err == nil {
			c.Close()
			t.Fatalf("accepted %q", endpoint)
		}
	}
}

func TestEnsureRefusesMissingAdmittedSet(t *testing.T) {
	missing := &executionv1.EnsureEnvironmentResponse{
		Environment: &executionv1.EnvironmentRef{Id: "env", Revision: "rev"},
		Ready:       true,
	}
	if _, err := ensureFromProto(missing); err == nil {
		t.Fatal("ensure without an admitted set was accepted")
	}
	got, err := ensureFromProto(&executionv1.EnsureEnvironmentResponse{
		AdmittedCapabilities: executionenv.TemplateCapabilities(),
	})
	if err != nil || len(got.AdmittedCapabilities) != 2 {
		t.Fatalf("ensure = %+v, %v", got, err)
	}
}
