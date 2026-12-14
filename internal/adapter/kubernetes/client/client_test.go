//nolint:revive // Test doubles mirror the private protocol's complete method set.
package client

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
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

const codingRevision = "v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestReloadTLSClosesStaleConnectionOnIncompleteProjectionAndRecovers(t *testing.T) {
	dir := t.TempDir()
	_, ca, caKey := fixture.Certificate(t, nil, nil, "ca", false)
	clientCert, _, clientKey := fixture.Certificate(t, ca, caKey, "client", true)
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
	newCert, _, _ := fixture.Certificate(t, ca, caKey, "client", true)
	write(files.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: newCert.Certificate[0]}))
	if err := c.ReloadTLS(); err == nil || c.conn.Load() != nil {
		t.Fatal("mismatched renewed leaf and key retained live transport")
	}
}

type exhaustedStatusBackend struct{ kubeprovider.Backend }

func (*exhaustedStatusBackend) CatalogTemplates() []*executionv1.TemplateCatalogItem {
	return nil
}

func (*exhaustedStatusBackend) ValidateTemplate(
	context.Context,
	string,
	string,
) (kubeprovider.Profile, error) {
	return kubeprovider.Profile{}, nil
}

func (*exhaustedStatusBackend) EnsurePendingOwnedRevision(
	context.Context,
	string,
	string,
	kubernetes.Owner,
	string,
	string,
	string,
	string,
	string,
	[]string,
) (kubeprovider.Allocation, error) {
	return kubeprovider.Allocation{}, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "PRIVATE-STATUS-CONFLICT"}
}

func TestEnsureTemplateConflictSurvivesHandlerAndClient(t *testing.T) {
	fx := fixture.ServeProvider(t, &exhaustedStatusBackend{}, fixture.Options{})
	defer fx.Stop()
	client, err := New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.EnsureTemplate(t.Context(), "binding", "coding", codingRevision, kubernetes.Owner{Issuer: "issuer", Subject: "alice"}, "op")
	var remote *kubernetes.Error
	if !errors.As(err, &remote) || remote.Code != kubernetes.CodeConflict || remote.Retryable || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("conflict not preserved through gRPC: %v", err)
	}
}

func TestRefusalNeedsNotForwardedAndAConsistentCode(t *testing.T) {
	refusal := func(grpcCode codes.Code, code kubernetes.ErrorCode, forwarded bool) error {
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
	got := Refusal(refusal(codes.Unauthenticated, kubernetes.CodeUnauthenticated, false))
	if got == nil || got.Code != kubernetes.CodeUnauthenticated || !got.Retryable ||
		strings.Contains(got.Error(), "peer text") {
		t.Fatalf("refusal = %v", got)
	}
	for name, err := range map[string]error{
		"forwarded":    refusal(codes.Unauthenticated, kubernetes.CodeUnauthenticated, true),
		"inconsistent": refusal(codes.NotFound, kubernetes.CodeUnauthenticated, false),
		"unknown code": refusal(codes.Internal, "future", false),
		"plain":        errors.New("main.go: not found"),
	} {
		if got := Refusal(err); got != nil {
			t.Fatalf("%s decoded as %v", name, got)
		}
	}
}

func TestGRPCReadinessAndMTLSAreMandatory(t *testing.T) {
	notReady := fixture.Options{Ready: func() bool { return false }}
	fx := fixture.ServeProvider(t, &exhaustedStatusBackend{}, notReady)
	defer fx.Stop()
	client, err := New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.ValidateTemplate(context.Background(), "coding", codingRevision)
	var remote *kubernetes.Error
	if !errors.As(err, &remote) || remote.Code != kubernetes.CodeNotReady {
		t.Fatalf("error=%v", err)
	}
	noCert := fx.ClientTLS.Clone()
	noCert.Certificates = nil
	creds := grpc.WithTransportCredentials(credentials.NewTLS(noCert))
	conn, err := grpc.NewClient(fx.Endpoint, creds)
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
	typed := func(code kubernetes.ErrorCode, retry bool, grpcCode codes.Code) error {
		st, err := status.New(grpcCode, marker).WithDetails(&executionv1.ErrorDetail{Code: string(code), Retryable: retry})
		if err != nil {
			t.Fatal(err)
		}
		return st.Err()
	}
	multiple, err := status.New(codes.NotFound, marker).WithDetails(
		&executionv1.ErrorDetail{Code: string(kubernetes.CodeNotFound)},
		&executionv1.ErrorDetail{Code: string(kubernetes.CodePermissionDenied)},
	)
	if err != nil {
		t.Fatal(err)
	}
	cases := []error{
		errors.New(marker),
		status.Error(codes.Internal, marker),
		typed("", false, codes.Internal),
		typed(kubernetes.ErrorCode("future"), false, codes.Internal),
		typed(kubernetes.CodeNotFound, false, codes.PermissionDenied),
		typed(kubernetes.CodeNotFound, true, codes.NotFound),
		multiple.Err(),
	}
	for i, input := range cases {
		got := decodeError(context.Background(), input)
		var remote *kubernetes.Error
		if !errors.As(got, &remote) || remote.Code != kubernetes.CodeInternal || remote.Retryable || strings.Contains(got.Error(), marker) {
			t.Fatalf("case %d escaped or misclassified: %v", i, got)
		}
	}
}

func TestDecodeErrorAcceptsClosedTypedErrorAndLocalCancellation(t *testing.T) {
	st, err := status.New(codes.Unauthenticated, "peer text").WithDetails(&executionv1.ErrorDetail{Code: string(kubernetes.CodeUnauthenticated), Retryable: true})
	if err != nil {
		t.Fatal(err)
	}
	var remote *kubernetes.Error
	if got := decodeError(context.Background(), st.Err()); !errors.As(got, &remote) || remote.Code != kubernetes.CodeUnauthenticated || !remote.Retryable {
		t.Fatalf("typed error=%v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := decodeError(ctx, status.Error(codes.Canceled, "peer text")); !errors.Is(got, context.Canceled) {
		t.Fatalf("local cancellation=%v", got)
	}
	expired := expiredContext{context.Background()}
	got := decodeError(expired, status.Error(codes.DeadlineExceeded, "peer text"))
	if !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("peer-enforced deadline=%v", got)
	}
	st, err = status.New(codes.Aborted, "peer text").WithDetails(
		&executionv1.ErrorDetail{Code: string(kubernetes.CodeConflict)},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeError(expired, st.Err()); !errors.As(got, &remote) ||
		remote.Code != kubernetes.CodeConflict {
		t.Fatalf("definite answer after deadline=%v", got)
	}
}

func TestDecodeErrorKeepsExecutorReplacing(t *testing.T) {
	detail := &executionv1.ErrorDetail{
		Code:      string(kubernetes.CodeExecutorReplacing),
		Retryable: true,
	}
	st, err := status.New(codes.Unavailable, "peer text").WithDetails(detail)
	if err != nil {
		t.Fatal(err)
	}
	var remote *kubernetes.Error
	got := decodeError(context.Background(), st.Err())
	if !errors.As(got, &remote) || remote.Code != kubernetes.CodeExecutorReplacing ||
		!remote.Retryable {
		t.Fatalf("executor_replacing=%v", got)
	}
	st, err = status.New(codes.Internal, "peer text").WithDetails(detail)
	if err != nil {
		t.Fatal(err)
	}
	got = decodeError(context.Background(), st.Err())
	if !errors.As(got, &remote) || remote.Code != kubernetes.CodeInternal {
		t.Fatalf("mismatched status=%v", got)
	}
}

type expiredContext struct{ context.Context }

func (expiredContext) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Millisecond), true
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
		AdmittedCapabilities: kubernetes.TemplateCapabilities(),
	})
	if err != nil || len(got.AdmittedCapabilities) != 2 {
		t.Fatalf("ensure = %+v, %v", got, err)
	}
}
