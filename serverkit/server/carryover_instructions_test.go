package server

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

type multiEnvPlacementProvider struct {
	defaultRef session.EnvironmentRef
	bySelector map[string]session.EnvironmentRef
}

func (*multiEnvPlacementProvider) makeBinding(ref session.EnvironmentRef) PlacementBinding {
	return PlacementBinding{
		Ref:            ref,
		Environment:    tool.MustEnvironment(ref, memfs.NewWorkspace("/owned"), memledger.New(), nil),
		GovernanceRoot: "/owned",
		Close:          func() error { return nil },
		Rollback:       func() error { return nil },
		Commit:         func(context.Context) error { return nil },
	}
}

func (p *multiEnvPlacementProvider) Bind(_ context.Context, req PlacementBindRequest) (PlacementBinding, error) {
	if ref, ok := p.bySelector[req.Selector.ID]; ok {
		return p.makeBinding(ref), nil
	}
	return p.makeBinding(p.defaultRef), nil
}

func (p *multiEnvPlacementProvider) Reattach(_ context.Context, req PlacementReattachRequest) (PlacementBinding, error) {
	if req.Ref == p.defaultRef {
		return p.makeBinding(req.Ref), nil
	}
	for _, ref := range p.bySelector {
		if req.Ref == ref {
			return p.makeBinding(ref), nil
		}
	}
	return PlacementBinding{}, ErrPlacementNotFound
}

func seedSourceWithPersistedInstructions(t *testing.T, store *memstore.Store, id session.SessionID, envRef session.EnvironmentRef) {
	t.Helper()
	sess := session.New(id, session.ModeDefault, envRef, session.Limits{MaxTurns: 10}, time.Unix(0, 0))
	if err := sess.RecordPrincipalPromptWithParts("first task", nil, nil); err != nil {
		t.Fatalf("RecordPrincipalPromptWithParts: %v", err)
	}
	if err := sess.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn 1: %v", err)
	}
	if err := sess.RecordAssistant(session.Message{
		Role:            session.RoleAssistant,
		Text:            "reading engine/a.go",
		Reasoning:       "EARLY-REASONING",
		ReasoningItemID: "rs_early",
		ProviderPhase:   "commentary",
		ToolCalls: []session.ToolCall{{
			ID:     "c1",
			Name:   "Read",
			Args:   json.RawMessage(`{"path":"engine/a.go"}`),
			ItemID: "fc_1",
		}},
	}); err != nil {
		t.Fatalf("RecordAssistant 1: %v", err)
	}
	if err := sess.RecordToolResults([]session.ToolResult{{CallID: "c1", Content: "ok"}}); err != nil {
		t.Fatalf("RecordToolResults 1: %v", err)
	}
	if err := sess.RecordHarnessInstruction(
		`<project-instructions path="engine/AGENTS.md" scope="engine">WS-A-ENGINE-RULES</project-instructions>`,
		session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: "root:shared", Directory: "engine", Scope: "engine"},
			File:           "engine/AGENTS.md",
			Bytes:          17,
		},
	); err != nil {
		t.Fatalf("RecordHarnessInstruction scope: %v", err)
	}
	if err := sess.RecordHarnessInstruction(
		"Project instructions: further scopes omitted (content budget exhausted).",
		session.InstructionMeta{NoticeKind: session.InstructionNoticeContentBudget},
	); err != nil {
		t.Fatalf("RecordHarnessInstruction notice: %v", err)
	}
	if err := sess.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn 2: %v", err)
	}
	if err := sess.RecordAssistant(session.Message{
		Role:            session.RoleAssistant,
		Text:            "done",
		Reasoning:       "LATE-REASONING",
		ReasoningItemID: "rs_late",
		ProviderPhase:   "final_answer",
	}); err != nil {
		t.Fatalf("RecordAssistant 2: %v", err)
	}
	if err := sess.Complete(); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	sess.RestoreInitialContext(sourceInitialContext())
	sess.ReplaceInstructionSnapshot(sourceInstructionSnapshot())
	if err := store.Save(t.Context(), sess); err != nil {
		t.Fatalf("Save source: %v", err)
	}
}

func sourceInitialContext() session.InitialContext {
	return session.InitialContext{
		Assembled:       true,
		ProjectAdmitted: true,
		Fragments: []session.InitialContextFragment{
			{Text: "WS-A-ROOT-PROJECT", Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceProject}, TrustTier: session.InstructionTrustTierProject, HasGuidance: true},
			{Text: "WS-A-RULES", Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceRules}, TrustTier: session.InstructionTrustTierProject, HasGuidance: true},
			{Text: "WS-A-MEMORY-INDEX", Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceMemory}, TrustTier: session.InstructionTrustTierUser, HasGuidance: true},
		},
	}
}

func sourceInstructionSnapshot() session.InstructionSnapshot {
	return session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{"engine": {}, "docs": {}},
		Entries: map[session.InstructionKey]session.InstructionEntry{
			{SourceID: "root:shared", Directory: ".", Scope: "."}:           {File: "AGENTS.md", Examined: true, Bytes: 17},
			{SourceID: "root:shared", Directory: "engine", Scope: "engine"}: {File: "engine/AGENTS.md", Examined: true, Bytes: 17},
			{SourceID: "root:shared", Directory: "docs", Scope: "docs"}:     {Examined: true},
		},
		DiscoveryExhausted: true,
		ReplaceWinner:      "root:shared",
	}
}

func TestCarryoverAndForkStripProjectInstructionsAcrossEnvironments(t *testing.T) {
	ctx := t.Context()
	envA := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws-a", Revision: "v1"}
	envB := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws-b", Revision: "v1"}

	store := memstore.New()
	provider := &multiEnvPlacementProvider{
		defaultRef: envA,
		bySelector: map[string]session.EnvironmentRef{"ws-a": envA, "ws-b": envB},
	}
	newService := func(t *testing.T) *Service {
		t.Helper()
		svc, err := NewService(Config{
			Engine:               repairEngine(),
			Store:                store,
			PlacementProvider:    provider,
			PlacementScope:       "test",
			SharedEngineRoot:     "/owned",
			DefaultResolvedModel: ResolvedModel{ProviderID: "openai", ModelID: "gpt-4o"},
			Now:                  func() time.Time { return time.Unix(0, 0) },
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		t.Cleanup(svc.Close)
		return svc
	}
	svc := newService(t)

	seedSourceWithPersistedInstructions(t, store, "src", envA)

	assertPreserved := func(t *testing.T, got *session.Session) {
		t.Helper()
		if ic := got.InitialContext(); !reflect.DeepEqual(ic, sourceInitialContext()) {
			t.Fatalf("same-env copy InitialContext = %+v, want the source's", ic)
		}
		if snap := got.InstructionSnapshot(); !reflect.DeepEqual(snap, sourceInstructionSnapshot()) {
			t.Fatalf("same-env copy InstructionSnapshot = %+v, want the source's", snap)
		}
		msgs := got.Conversation.Messages
		var sawScope, sawNotice, sawEarly, sawLate bool
		for _, m := range msgs {
			if strings.Contains(m.Text, "WS-A-ENGINE-RULES") && m.Instruction != nil && !m.Instruction.IsNotice() {
				sawScope = true
			}
			if m.Instruction != nil && m.Instruction.NoticeKind == session.InstructionNoticeContentBudget {
				sawNotice = true
			}
			if m.Reasoning == "EARLY-REASONING" && m.ReasoningItemID == "rs_early" {
				sawEarly = true
			}
			if m.Reasoning == "LATE-REASONING" && m.ReasoningItemID == "rs_late" {
				sawLate = true
			}
		}
		if !sawScope || !sawNotice || !sawEarly || !sawLate {
			t.Fatalf("same-env copy lost expected state: scope=%v notice=%v early=%v late=%v", sawScope, sawNotice, sawEarly, sawLate)
		}
	}

	assertStripped := func(t *testing.T, got *session.Session) {
		t.Helper()
		// The target workspace must assemble its own turn-0 context (project,
		// rules, memory-index) and discovery state: nothing from ws-a leaks.
		if ic := got.InitialContext(); ic.Assembled || len(ic.Fragments) != 0 || ic.ProjectAdmitted {
			t.Fatalf("cross-env copy kept InitialContext: %+v", ic)
		}
		if snap := got.InstructionSnapshot(); len(snap.Entries) != 0 || len(snap.VisitedScopes) != 0 || snap.DiscoveryExhausted || snap.ReplaceWinner != "" {
			t.Fatalf("cross-env copy kept InstructionSnapshot: %+v", snap)
		}
		msgs := got.Conversation.Messages
		if err := session.ValidateToolPairing(msgs); err != nil {
			t.Fatalf("ValidateToolPairing: %v", err)
		}
		var sawEarly, sawFinal bool
		for _, m := range msgs {
			if m.Instruction != nil || strings.Contains(m.Text, "WS-A-ENGINE-RULES") {
				t.Fatalf("cross-env copy retained project instruction message: %+v", m)
			}
			if m.Text == "reading engine/a.go" {
				if m.Reasoning != "EARLY-REASONING" || m.ReasoningItemID != "rs_early" {
					t.Fatalf("pre-drop turn reasoning cleared unexpectedly: %+v", m)
				}
				sawEarly = true
			}
			if m.Text == "done" {
				if m.Reasoning != "" || m.ReasoningItemID != "" {
					t.Fatalf("post-drop turn reasoning survived cross-env strip: %+v", m)
				}
				if m.ProviderPhase != "final_answer" {
					t.Fatalf("ProviderPhase lost: %q", m.ProviderPhase)
				}
				sawFinal = true
			}
		}
		if !sawEarly || !sawFinal {
			t.Fatalf("missing expected assistant turns: early=%v final=%v", sawEarly, sawFinal)
		}
	}

	t.Run("ForkSessionSuccessor same environment preserves instructions", func(t *testing.T) {
		forkID, err := svc.ForkSessionSuccessor(ctx, ForkSuccessorRequest{Source: "src"})
		if err != nil {
			t.Fatalf("ForkSessionSuccessor same env: %v", err)
		}
		got, err := store.Load(ctx, forkID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		assertPreserved(t, got)
		// A cold Service over the same store sees the same state: it lives in
		// the stored session, not a process-local cache.
		restarted, err := newService(t).LoadSession(ctx, forkID)
		if err != nil {
			t.Fatalf("LoadSession after restart: %v", err)
		}
		assertPreserved(t, restarted)
	})

	t.Run("ForkSessionSuccessor new environment strips instructions", func(t *testing.T) {
		forkID, err := svc.ForkSessionSuccessor(ctx, ForkSuccessorRequest{
			Source:    "src",
			Placement: SuccessorPlacement{Selector: "ws-b", SelectorPresent: true},
		})
		if err != nil {
			t.Fatalf("ForkSessionSuccessor new env: %v", err)
		}
		got, err := store.Load(ctx, forkID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got.EnvironmentRef != envB {
			t.Fatalf("fork EnvironmentRef = %+v, want %+v", got.EnvironmentRef, envB)
		}
		assertStripped(t, got)
	})

	t.Run("CreateSession carryover same environment preserves instructions", func(t *testing.T) {
		created, err := svc.CreateSessionWithProfile(
			ctx, session.ModeDefault, session.Limits{MaxTurns: 10}, ProviderSelector{}, ProfileDefault,
			WithSourceSession("src"), WithPlacementBinding(provider.makeBinding(envA)),
		)
		if err != nil {
			t.Fatalf("CreateSessionWithProfile same env: %v", err)
		}
		got, err := store.Load(ctx, created.ID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		assertPreserved(t, got)
	})

	t.Run("CreateSession carryover new environment strips instructions", func(t *testing.T) {
		created, err := svc.CreateSessionWithProfile(
			ctx, session.ModeDefault, session.Limits{MaxTurns: 10}, ProviderSelector{}, ProfileDefault,
			WithSourceSession("src"), WithPlacementBinding(provider.makeBinding(envB)),
		)
		if err != nil {
			t.Fatalf("CreateSessionWithProfile new env: %v", err)
		}
		got, err := store.Load(ctx, created.ID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got.EnvironmentRef != envB {
			t.Fatalf("created EnvironmentRef = %+v, want %+v", got.EnvironmentRef, envB)
		}
		assertStripped(t, got)
	})
}
