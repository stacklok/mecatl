package server_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestSetModelRacingRunStartNeverMixes runs under -race: a SetModel racing the
// start of a run on the same session either wins (the run answers on the new
// model and the new model is stored) or loses (FAILED_PRECONDITION; the run
// answers on the old model and the old one stays stored). It never leaves a run
// on one model with the other stored.
func TestSetModelRacingRunStartNeverMixes(t *testing.T) {
	ctx := context.Background()
	var setWon, runWon int
	for round := 0; round < 40; round++ {
		probe := &modelSwitchProbe{}
		svc := modelSwitchService(t, memstore.New(), probe)
		sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
		if err != nil {
			t.Fatalf("CreateSessionWithProvider: %v", err)
		}
		_ = persistedTurn(t, svc, sess.ID, "turn one")

		var (
			setErr, runErr error
			run            *agent.Run
			setDone        = make(chan struct{})
			start          = make(chan struct{})
		)
		go func() {
			defer close(setDone)
			<-start
			_, setErr = svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")})
		}()
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			<-start
			run, runErr = svc.StartRun(ctx, sess.ID, "racing prompt")
		}()
		close(start)
		<-setDone
		<-runDone
		if runErr != nil {
			t.Fatalf("round %d: StartRun = %v, want success", round, runErr)
		}
		reply := drainServerRun(run)
		svc.Persist(ctx, sess.ID)
		svc.FinishRun(sess.ID, run)

		stored := mustLoad(t, svc, sess.ID).ModelID
		req := probe.lastRequest(t)
		switch {
		case setErr == nil:
			setWon++
			if reply != "reply-gpt-5-mini/" || req.Model != "gpt-5-mini" || stored != "gpt-5-mini" {
				t.Fatalf("round %d: SetModel won but the run replied %q on %q with %q stored", round, reply, req.Model, stored)
			}
		case errors.Is(setErr, server.ErrFailedPrecondition):
			runWon++
			if reply != "reply-gpt-5/" || req.Model != "gpt-5" || stored != "gpt-5" {
				t.Fatalf("round %d: the run won but replied %q on %q with %q stored", round, reply, req.Model, stored)
			}
		default:
			t.Fatalf("round %d: SetModel = %v, want success or FAILED_PRECONDITION", round, setErr)
		}
	}
	t.Logf("SetModel won %d rounds, the run won %d", setWon, runWon)
}
