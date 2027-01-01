package server_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/serverkit/server"
)

var errSetModelSave = errors.New("scripted SetModel save failure")

// setModelSaveFailStore fails every Save while armed, so a test can let the
// session be created and run first and then break only the SetModel save.
type setModelSaveFailStore struct {
	*memstore.Store
	fail atomic.Bool
}

func (s *setModelSaveFailStore) Save(ctx context.Context, sess *session.Session) error {
	if s.fail.Load() {
		return errSetModelSave
	}
	return s.Store.Save(ctx, sess)
}

// TestSetModelSaveFailureKeepsStoredModelAndRebuilds proves the failed-save
// half of acceptance criterion 4: SetModel registers the new engine BEFORE it
// saves, so when the save fails the call returns the persist error, the stored
// labels are unchanged, and the next run rebuilds the engine for the stored
// selector (run entry's stale-selector check) and answers on the OLD model
// instead of the registered, never-persisted one.
func TestSetModelSaveFailureKeepsStoredModelAndRebuilds(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := &setModelSaveFailStore{Store: memstore.New()}
	svc := modelSwitchService(t, store, probe)

	old := server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, old)
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	if got := persistedTurn(t, svc, sess.ID, "turn one"); got != "reply-gpt-5/low" {
		t.Fatalf("turn-1 reply = %q, want reply-gpt-5/low", got)
	}
	builtBefore := len(probe.built())

	store.fail.Store(true)
	_, err = svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini"), ReasoningEffort: strp("high")})
	store.fail.Store(false)
	if !errors.Is(err, errSetModelSave) {
		t.Fatalf("SetModel with a failing save = %v, want the persist error", err)
	}
	built := probe.built()
	if len(built) != builtBefore+1 || built[len(built)-1].ModelID != "gpt-5-mini" {
		t.Fatalf("precondition: the new engine must be built before the save, built %v", built[builtBefore:])
	}

	if got := mustLoad(t, svc, sess.ID); got.ProviderID != "openai" || got.ModelID != "gpt-5" || got.ReasoningEffort != "low" {
		t.Fatalf("labels after a failed save = %s/%s/%s, want openai/gpt-5/low", got.ProviderID, got.ModelID, got.ReasoningEffort)
	}
	if raw, err := store.Load(ctx, sess.ID); err != nil || raw.ModelID != "gpt-5" || raw.ReasoningEffort != "low" {
		t.Fatalf("backing store = %v/%v, want gpt-5/low", raw, err)
	}

	if got := persistedTurn(t, svc, sess.ID, "turn two"); got != "reply-gpt-5/low" {
		t.Fatalf("next run replied %q, want reply-gpt-5/low (rebuilt for the stored selector)", got)
	}
	if req := probe.lastRequest(t); req.Model != "gpt-5" {
		t.Fatalf("next run asked the provider for %q, want gpt-5", req.Model)
	}
	built = probe.built()
	if len(built) != builtBefore+2 || built[len(built)-1] != old {
		t.Fatalf("factory calls since the switch = %v, want the new selector then a rebuild for %+v", built[builtBefore:], old)
	}
}

func addOpenAIModels(svc *server.Service, ids ...string) {
	models := []*mecatlv1.ModelInfo{{Id: "gpt-5", ProviderId: "openai"}, {Id: "claude-opus", ProviderId: "anthropic"}}
	for _, id := range ids {
		models = append(models, &mecatlv1.ModelInfo{Id: id, ProviderId: "openai"})
	}
	svc.SetModels(models)
}

// saveCrossStore forces the interleaving a missing per-session lock would
// allow: while armed, the first Save to arrive waits (up to a bound) for a second
// Save to arrive and complete before it writes, so two unserialised switches
// register their engines in one order and save in the other. Under the lock the
// second switch cannot reach Save until the first finished, the bound expires,
// and the saves stay in order.
type saveCrossStore struct {
	*memstore.Store
	armed   atomic.Bool
	mu      sync.Mutex
	pending chan struct{}
}

func (s *saveCrossStore) Save(ctx context.Context, sess *session.Session) error {
	if !s.armed.Load() {
		return s.Store.Save(ctx, sess)
	}
	s.mu.Lock()
	if second := s.pending; second != nil {
		s.pending = nil
		s.mu.Unlock()
		defer close(second)
		return s.Store.Save(ctx, sess)
	}
	first := make(chan struct{})
	s.pending = first
	s.mu.Unlock()
	select {
	case <-first:
	case <-time.After(50 * time.Millisecond):
		s.mu.Lock()
		if s.pending == first {
			s.pending = nil
		}
		s.mu.Unlock()
	}
	return s.Store.Save(ctx, sess)
}

// TestSetModelConcurrentSwitchesStayConsistent runs under -race: two switches
// to different models on one idle session both complete, the stored selector is
// one of the two requested, and the registered engine is the one built for the
// stored selector, so the next prompt runs on the stored model.
func TestSetModelConcurrentSwitchesStayConsistent(t *testing.T) {
	ctx := context.Background()
	for round := 0; round < 10; round++ {
		probe := &modelSwitchProbe{}
		store := &saveCrossStore{Store: memstore.New()}
		svc := modelSwitchService(t, store, probe)
		addOpenAIModels(svc, "gpt-5-mini", "gpt-5-nano")
		sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
		if err != nil {
			t.Fatalf("CreateSessionWithProvider: %v", err)
		}
		_ = persistedTurn(t, svc, sess.ID, "turn one")

		store.armed.Store(true)
		models := []string{"gpt-5-mini", "gpt-5-nano"}
		errs := make([]error, len(models))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, m := range models {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp(m)})
			}()
		}
		close(start)
		wg.Wait()
		store.armed.Store(false)
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d: SetModel(%s) = %v, want success (serialised on an idle session)", round, models[i], err)
			}
		}

		stored := mustLoad(t, svc, sess.ID).ModelID
		if stored != models[0] && stored != models[1] {
			t.Fatalf("round %d: stored model %q is neither requested model", round, stored)
		}
		if rm := svc.ResolvedModel(sess.ID); rm.ModelID != stored {
			t.Fatalf("round %d: registered engine is on %q but %q is stored", round, rm.ModelID, stored)
		}
		if got := persistedTurn(t, svc, sess.ID, "turn two"); got != "reply-"+stored+"/" {
			t.Fatalf("round %d: next prompt replied %q, want a reply on the stored model %q", round, got, stored)
		}
		if req := probe.lastRequest(t); req.Model != stored {
			t.Fatalf("round %d: provider asked for %q, want the stored model %q", round, req.Model, stored)
		}
	}
}

func TestSetModeAndSetModelReasoningRollbackOnSaveFailure(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := &setModelSaveFailStore{Store: memstore.New()}
	svc := modelSwitchService(t, store, probe)

	sel := server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, sel)
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	// Seed a persisted assistant turn carrying reasoning.
	loaded, err := store.Load(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	asst := session.NewAssistantMessage("reply", "thinking-blob", nil)
	asst.ReasoningItemID = "rs_1"
	loaded.Conversation.Messages = []session.Message{session.NewUserMessage("hi"), asst}
	if err := store.Save(ctx, loaded); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Effort-only SetModel preserves reasoning.
	updated, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("high")})
	if err != nil {
		t.Fatalf("SetModel(effort): %v", err)
	}
	if updated.Conversation.Messages[1].Reasoning != "thinking-blob" {
		t.Fatalf("effort-only SetModel cleared reasoning: %+v", updated.Conversation.Messages[1])
	}

	// Failed save on SetModel(model) rolls back both labels and reasoning.
	store.fail.Store(true)
	_, err = svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")})
	store.fail.Store(false)
	if !errors.Is(err, errSetModelSave) {
		t.Fatalf("SetModel(save fail) = %v, want persist error", err)
	}
	afterModelFail := mustLoad(t, svc, sess.ID)
	if afterModelFail.ModelID != "gpt-5" || afterModelFail.Conversation.Messages[1].Reasoning != "thinking-blob" {
		t.Fatalf("failed SetModel did not roll back: model=%q msg=%+v", afterModelFail.ModelID, afterModelFail.Conversation.Messages[1])
	}

	// Failed save on SetMode rolls back both mode and reasoning.
	store.fail.Store(true)
	_, err = svc.SetMode(ctx, sess.ID, session.ModePlan)
	store.fail.Store(false)
	if !errors.Is(err, errSetModelSave) {
		t.Fatalf("SetMode(save fail) = %v, want persist error", err)
	}
	afterModeFail := mustLoad(t, svc, sess.ID)
	if afterModeFail.Mode != session.ModeDefault || afterModeFail.Conversation.Messages[1].Reasoning != "thinking-blob" {
		t.Fatalf("failed SetMode did not roll back: mode=%q msg=%+v", afterModeFail.Mode, afterModeFail.Conversation.Messages[1])
	}

	// Successful SetMode clears reasoning.
	switched, err := svc.SetMode(ctx, sess.ID, session.ModePlan)
	if err != nil {
		t.Fatalf("SetMode(plan): %v", err)
	}
	if switched.Conversation.Messages[1].Reasoning != "" || switched.Conversation.Messages[1].ReasoningItemID != "" {
		t.Fatalf("SetMode(plan) retained reasoning: %+v", switched.Conversation.Messages[1])
	}
}

// TestSetModeAndSetModelRollbackLiveSessionOnSaveFailure registers a live
// session (s.runs[id].sess), so SetMode and SetModel mutate that object rather
// than a throwaway store snapshot. A failed save must put the labels and the
// pre-switch messages (with their reasoning) back on the live object.
func TestSetModeAndSetModelRollbackLiveSessionOnSaveFailure(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := &setModelSaveFailStore{Store: memstore.New()}
	svc := modelSwitchService(t, store, probe)

	sel := server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
	created, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, sel)
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	live, err := store.Load(ctx, created.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	asst := session.NewAssistantMessage("reply", "thinking-blob", nil)
	asst.ReasoningItemID = "rs_1"
	live.Conversation.Messages = []session.Message{session.NewUserMessage("hi"), asst}
	if err := store.Save(ctx, live); err != nil {
		t.Fatalf("Save: %v", err)
	}
	t.Cleanup(svc.RegisterLiveSessionForTest(live))

	assertLive := func(step string, mode session.PermissionMode, model string) {
		t.Helper()
		m := live.Conversation.Messages[1]
		if live.Mode != mode || live.ModelID != model || live.ProviderID != "openai" || live.ReasoningEffort != "low" {
			t.Fatalf("%s: live session mode=%q selector=%s/%s/%s, want %q openai/%s/low", step, live.Mode, live.ProviderID, live.ModelID, live.ReasoningEffort, mode, model)
		}
		if m.Reasoning != "thinking-blob" || m.ReasoningItemID != "rs_1" {
			t.Fatalf("%s: live assistant reasoning = %q/%q, want thinking-blob/rs_1", step, m.Reasoning, m.ReasoningItemID)
		}
	}

	store.fail.Store(true)
	_, err = svc.SetMode(ctx, created.ID, session.ModePlan)
	store.fail.Store(false)
	if !errors.Is(err, errSetModelSave) {
		t.Fatalf("SetMode(save fail) = %v, want persist error", err)
	}
	assertLive("failed SetMode", session.ModeDefault, "gpt-5")

	store.fail.Store(true)
	_, err = svc.SetModel(ctx, created.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")})
	store.fail.Store(false)
	if !errors.Is(err, errSetModelSave) {
		t.Fatalf("SetModel(save fail) = %v, want persist error", err)
	}
	assertLive("failed SetModel", session.ModeDefault, "gpt-5")
}
