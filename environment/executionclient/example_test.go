package executionclient_test

import (
	"context"
	"log"

	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/environment/executionclient"
	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
)

// A host outside Mecatl ensures an environment, claims a run and runs tools
// against the provider's executor.
func Example() {
	ctx := context.Background()
	client, err := executionclient.NewWithTLSFiles(
		"execution-provider.example.svc:8443",
		executionclient.TLSFiles{CA: "ca.crt", Cert: "tls.crt", Key: "tls.key"},
	)
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
	owner := executionenv.Owner{Issuer: "https://idp.example", Subject: "alice"}
	ensured, err := client.EnsureTemplate(ctx, "binding", "coding", "v1", owner, "op-ensure")
	if err != nil {
		log.Fatal(err)
	}
	attached, err := client.Attach(ctx, executionenv.AttachEnvironmentRequest{
		Context: executionenv.RequestContext{
			Environment: ensured.Environment,
			Owner:       owner,
			BindingID:   "binding",
		},
		Purpose: executionenv.PurposeSession,
	})
	if err != nil {
		log.Fatal(err)
	}
	req := executionenv.RunClaimRequest{
		Environment: attached.Environment,
		Owner:       owner,
		BindingID:   "binding",
		RunID:       "run",
		OperationID: "op-run",
		TTL:         executionenv.DefaultRunTTL,
	}
	claim, err := client.AcquireRun(ctx, req)
	if err != nil {
		log.Fatal(err)
	}
	req.ClaimID, req.Epoch, req.GrantGeneration = claim.ClaimID, claim.Epoch, claim.GrantGeneration
	current := func(context.Context) (executionenv.RequestContext, error) {
		return executionenv.RequestContext{
			Environment:     claim.Environment,
			Owner:           owner,
			BindingID:       claim.BindingID,
			RunID:           claim.RunID,
			ClaimID:         claim.ClaimID,
			Epoch:           claim.Epoch,
			GrantGeneration: claim.GrantGeneration,
		}, nil
	}
	env, err := tool.NewEnvironment(
		session.EnvironmentRef{
			Kind:     "kubernetes",
			ID:       claim.Environment.ID,
			Revision: claim.Environment.Revision,
		},
		client.RunWorkspace(current),
		memledger.New(),
		client.RunCommands(current),
	)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := env.Workspace().Read(ctx, "README.md"); err != nil {
		log.Print(err)
	}
	if _, err := client.RenewRun(ctx, req); err != nil {
		log.Print(err)
	}
	if err := client.ReleaseRun(ctx, req); err != nil {
		log.Print(err)
	}
}
