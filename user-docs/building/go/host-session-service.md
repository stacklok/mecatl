---
slug: /building/host-session-service
sidebar_position: 4.5
title: Host the session service
description:
  Serve the Harness API over gRPC and HTTP from your own Go service with the
  serverkit module.
---

# Host the session service

The serverkit module, `github.com/stacklok/mecatl/serverkit`, is the session service
that `mecated` and `mecak8s` run, published so your own Go program can serve the
Harness API over gRPC and HTTP/SSE. Use it when you need that API with your own
engine, storage, authentication, and deployment. To run the agent loop in
process without a network API, [embed the engine](embed-engine.md) instead. To
call a server that someone else runs, see
[Connect with gRPC or HTTP](/building/grpc-http.md).

The module is experimental. Its versions are `serverkit/v0.x` tags, and any minor
release can change the Go API; the
[changelog](https://github.com/stacklok/mecatl/blob/main/serverkit/CHANGELOG.md)
says which. The
[serverkit module compatibility policy](https://github.com/stacklok/mecatl/blob/main/serverkit/COMPATIBILITY.md)
states what a host can rely on and how the Harness API is versioned.

## Prerequisites

You need Go 1.27.3 or later and a working engine setup from
[Embed the engine directly](embed-engine.md). The module builds no engines for
you: your program builds them from the `engine` module and hands them to the
service.

## Install the module

```sh
go get github.com/stacklok/mecatl/serverkit@latest
```

Go adds the `engine` and `contracts` versions the module was released with. Pin
the session version in your `go.mod`, because a minor release can break your
build. The module does not depend on the Mecatl root module.

## Start a minimal host

This program serves both transports on loopback. It is a trimmed copy of the
[reference host](https://github.com/stacklok/mecatl/blob/main/serverkit/testdata/consumer/main.go)
that the Mecatl CI builds and runs. Replace `mockllm` with your model provider
and `memstore` with a durable store, and give the placement provider your real
workspaces.

```go
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

const (
	workspaceRoot = "/ws"
	providerID    = "<PROVIDER_ID>"
	modelID       = "<MODEL_ID>"
)

// placement binds every session to one in-memory workspace.
type placement struct{}

func (placement) Bind(_ context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	if req.Selector.Kind == server.PlacementSelectorNoFS {
		return server.PlacementBinding{}, server.ErrInvalidPlacementSelection
	}
	return bind(session.EnvironmentRef{Kind: session.EnvKindLocal, ID: workspaceRoot, Revision: "v1"})
}

// Reattach resolves a saved session's placement again. A real provider
// authorizes the caller and resolves only references it issued.
func (placement) Reattach(_ context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	return bind(req.Ref)
}

func bind(ref session.EnvironmentRef) (server.PlacementBinding, error) {
	env, err := tool.NewEnvironment(ref, memfs.NewWorkspace(ref.ID), memledger.New(), nil)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	return server.PlacementBinding{Ref: ref, Environment: env}, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store := memstore.New()
	engine := agent.NewEngine(agent.Deps{
		LLM:         mockllm.New(mockllm.TextTurn("hello from the host")),
		Catalog:     tool.NewCatalog(),
		Policy:      permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:       modelID,
		Store:       store,
		Interactive: true,
	})
	svc, err := server.NewService(server.Config{
		Engine:               engine,
		Store:                store,
		PlacementProvider:    placement{},
		PlacementScope:       server.PlacementScope("<SCOPE>"),
		SharedEngineRoot:     workspaceRoot,
		DefaultLimits:        session.Limits{MaxTurns: 20},
		DefaultCapabilities:  port.ProviderCapabilities{},
		DefaultResolvedModel: server.ResolvedModel{ProviderID: providerID, ModelID: modelID},
	})
	if err != nil {
		log.Fatal(err)
	}

	gs := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(gs, server.NewHarnessServer(svc))
	grpcLis, err := net.Listen("tcp", "127.0.0.1:9090")
	if err != nil {
		log.Fatal(err)
	}
	go func() { _ = gs.Serve(grpcLis) }()
	hs := &http.Server{Addr: "127.0.0.1:8080", Handler: server.NewHTTPHandler(svc), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Print(err)
		}
	}()

	<-ctx.Done()
	drainCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := svc.GracefulDrain(drainCtx); err != nil {
		log.Print(err)
	}
	svc.Close()
	gs.GracefulStop()
	_ = hs.Shutdown(drainCtx)
}
```

`NewService` returns an error wrapping `server.ErrConfig` when a required field
is missing. The fields the program sets are the ones every host needs:

|Field|What to set|
|-|-|
|`Engine`|The shared engine, used by every session placed at `SharedEngineRoot` on the default model.|
|`Store`|The `port.SessionStore` the engine also writes to. The service never closes it.|
|`PlacementProvider`|`Bind` gives a new session its environment. `Reattach` resolves a saved session's exact environment on every prompt and reload.|
|`PlacementScope`|A non-empty name for your deployment, passed to every `Bind`.|
|`SharedEngineRoot`|The workspace root the shared engine was built for. A session placed elsewhere needs `SessionEngine`, so leaving this empty sends every create through `SessionEngine`.|
|`DefaultLimits`|Stop limits for a session created without its own. The zero value disables every stop condition.|
|`DefaultResolvedModel`, `DefaultCapabilities`|What the shared engine runs. The service reports these values and never recomputes them.|

Every other field of `server.Config` is optional. Its zero value turns its
feature off, and `GetCompatibilityInfo` reports the feature as off. The Go
documentation of each field on
[pkg.go.dev](https://pkg.go.dev/github.com/stacklok/mecatl/serverkit/server#Config)
says what it enables.

## Build an engine per session

Set `SessionEngine` when sessions need their own engine: a model other than the
default, a placement root other than `SharedEngineRoot`, or client MCP servers.
Without it, the service refuses those creates, refuses `SetModel` with
`FailedPrecondition`, and does not advertise model switching.

The factory returns a `server.SessionEngineResult` with a non-nil `Engine`, the
`ProviderID`, `ModelID`, and `Capabilities` that engine runs, and `BuiltForMode`
set to the permission mode it received. The service calls the result's `Close`
when it releases the engine. When neither `Models` nor `ModelInventory` lists a
model for the session's provider, `SetModel` passes any model ID to your
factory, so the factory decides which models exist.

## Secure the listeners

Without authentication, any client that reaches a listener can create sessions
and run tools in your placements, so the program above binds loopback only. To
accept other clients, authenticate every request with `server.NewAuthenticator`
and wrap both transports:

```go
auth := server.NewAuthenticator(server.SecurityConfig{Validator: validator})
defer auth.Close()
gs := grpc.NewServer(
	grpc.UnaryInterceptor(auth.UnaryInterceptor()),
	grpc.StreamInterceptor(auth.StreamInterceptor()),
)
hs := &http.Server{Handler: auth.Middleware(server.NewHTTPHandler(svc))}
```

`validator` is your `server.PrincipalValidator`, which verifies a bearer token,
for example an OIDC token, and returns the caller. For a single shared token,
set `SecurityConfig.AuthToken` instead.

With a validator, set `OwnershipEnforced` so each session belongs to the
verified caller and other callers cannot see it. The store must create sessions
atomically: `NewService` refuses a store that cannot, and the service refuses a
create that arrives without a verified caller.

## Persist sessions across replicas

Pass a durable store and set `EventLog` so clients can replay a session's
events. [SessionStore and EventLog](extension-points/session-store.md)
describes the supplied JSONL and Redis adapters, which implement both. To run more than one
replica against the same store, set `SessionLease` with a unique `LeaseOwner`
per process, so that one process at a time drives each session. See
[SessionLease](extension-points/session-lease.md).

## Shut down

Shut down in the order the program above uses. `GracefulDrain` stops accepting
new runs and settles the runs this process owns. `Close` releases per-session
engines. Then stop the gRPC and HTTP servers, and close your store and event log
last, because the service never closes them.
