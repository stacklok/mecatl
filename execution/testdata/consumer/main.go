// Command consumer is a host that .github/scripts/consumer-check.py builds.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/execution"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	files := execution.TLSFiles{CA: "ca.crt", Cert: "tls.crt", Key: "tls.key"}
	client, err := execution.NewWithTLSFiles("provider:7443", files)
	if err != nil {
		return err
	}
	defer client.Close()
	go client.RunTLSReload(ctx, time.Minute)
	err = client.CheckExecutorServices(ctx)
	if errors.Is(err, execution.ErrExecutorServicesMissing) {
		return err
	}
	owner := execution.Owner{Issuer: "issuer", Subject: "subject"}
	var ensured execution.EnsureEnvironmentResponse
	ensured, err = client.EnsureTemplate(
		ctx,
		"binding",
		"coding",
		"revision",
		owner,
		"operation",
		execution.CapabilityFilesystem,
	)
	if reason, ok := execution.AdmissionRefusal(err); ok {
		return errors.New(reason)
	}
	if err != nil {
		return err
	}
	var env execution.EnvironmentRef = ensured.Environment
	ref := execution.ReferenceRequest{
		Environment: env,
		Owner:       owner,
		BindingID:   "binding",
		OperationID: "operation",
	}
	if err = os.WriteFile("chat", []byte(env.ID), 0o600); err != nil {
		return errors.Join(err, client.AbortReference(ctx, ref))
	}
	if err = client.CommitReference(ctx, ref); err != nil {
		return err
	}
	var rc execution.RequestContext
	attach := execution.AttachEnvironmentRequest{Purpose: execution.PurposeSession, Context: rc}
	var attached execution.AttachEnvironmentResponse
	if attached, err = client.Attach(ctx, attach); err != nil {
		return err
	}
	req := execution.RunClaimRequest{
		Environment: env,
		Owner:       owner,
		TTL:         execution.DefaultRunTTL,
	}
	var claim execution.RunClaim
	if claim, err = client.AcquireRun(ctx, req); err != nil {
		return err
	}
	if claim, err = client.RenewRun(ctx, req); err != nil {
		return err
	}
	var current execution.RequestContextFunc = func(context.Context) (
		execution.RequestContext,
		error,
	) {
		return rc, nil
	}
	environment, err := tool.NewEnvironment(
		session.EnvironmentRef{Kind: "kubernetes", ID: attached.Environment.ID},
		client.Workspace(current),
		memledger.New(),
		client.Commands(current),
	)
	if err != nil {
		return err
	}
	_, err = environment.CommandRunner().Run(ctx, "true")
	var refusal *execution.Error
	if refusal = execution.Refusal(err); refusal != nil {
		var code execution.ErrorCode = refusal.Code
		if code == execution.CodeNotFound {
			return refusal
		}
	}
	if errors.Is(err, execution.ErrOutcomeUnknown) {
		return err
	}
	_ = claim.ExpiresAt
	return client.ReleaseRun(ctx, req)
}
