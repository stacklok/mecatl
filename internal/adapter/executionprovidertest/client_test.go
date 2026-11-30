package executionprovidertest_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/stacklok/mecatl/environment/executionclient"
	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
	executionv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/execution/v1"
	"github.com/stacklok/mecatl/internal/adapter/executioncontroller"
	"github.com/stacklok/mecatl/internal/adapter/executionprovidertest"
)

const codingRevision = "v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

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
	return executioncontroller.Allocation{}, &executionenv.Error{
		Code:    executionenv.CodeConflict,
		Message: "PRIVATE-STATUS-CONFLICT",
	}
}

func TestEnsureTemplateConflictSurvivesHandlerAndClient(t *testing.T) {
	fx := executionprovidertest.StartFixture(t, &exhaustedStatusBackend{}, nil)
	defer fx.Stop()
	client, err := executionclient.New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	owner := executionenv.Owner{Issuer: "issuer", Subject: "alice"}
	_, err = client.EnsureTemplate(
		t.Context(),
		"binding",
		"coding",
		codingRevision,
		owner,
		"op",
	)
	var remote *executionenv.Error
	if !errors.As(err, &remote) || remote.Code != executionenv.CodeConflict || remote.Retryable ||
		strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("conflict not preserved through gRPC: %v", err)
	}
}

func TestCheckExecutorServicesRequiresFileAndCommandServices(t *testing.T) {
	for name, services := range map[string]bool{"current": true, "older provider": false} {
		t.Run(name, func(t *testing.T) {
			fx := executionprovidertest.StartProvider(
				t,
				&exhaustedStatusBackend{},
				nil,
				services,
				nil,
			)
			t.Cleanup(fx.Stop)
			client, err := executionclient.New(fx.Endpoint, fx.ClientTLS)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			err = client.CheckExecutorServices(t.Context())
			if services && err != nil {
				t.Fatalf("preflight = %v", err)
			}
			if !services && !errors.Is(err, executionclient.ErrExecutorServicesMissing) {
				t.Fatalf("preflight against an older provider = %v", err)
			}
		})
	}
}

func TestGRPCReadinessAndMTLSAreMandatory(t *testing.T) {
	notReady := func() bool { return false }
	fx := executionprovidertest.StartFixture(t, &exhaustedStatusBackend{}, notReady)
	defer fx.Stop()
	client, err := executionclient.New(fx.Endpoint, fx.ClientTLS)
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
	req := &executionv1.ValidateTemplateRequest{
		Template: &executionv1.TemplateSelector{Id: "coding", Revision: codingRevision},
	}
	_, err = executionv1.NewExecutionProviderServiceClient(conn).ValidateTemplate(ctx, req)
	if err == nil {
		t.Fatal("server accepted client without certificate")
	}
}
