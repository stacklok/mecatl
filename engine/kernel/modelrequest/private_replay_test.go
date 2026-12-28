package modelrequest

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

func opaque(adapter, kind string, data string) *session.OpaqueProviderData {
	return &session.OpaqueProviderData{Adapter: adapter, Kind: kind, Version: 1, Data: []byte(data)}
}

func selectorFor(route, apiFlavor, model string, p *session.OpaqueProviderData) format.PrivateReplaySelector {
	return format.PrivateReplaySelector{SourceRoute: route, SourceAPIFlavor: apiFlavor, SourceModel: model, Adapter: p.Adapter, Kind: p.Kind, Version: p.Version}
}

func content(kind session.ResponseContentKind, private *session.OpaqueProviderData, parts ...string) session.ResponseItem {
	return session.ResponseItem{Content: &session.ResponseContent{Kind: kind, Parts: textParts(parts...)}, Private: private}
}

// settleCalls closes every requested call of response as not invoked.
func settleCalls(t *testing.T, f *constructionFixture, response session.ModelResponseView) {
	t.Helper()
	for call := range response.Calls() {
		requireConstruction(t, f.b.AddToolDisposition(call.ID(), session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedOther}}))
	}
}

// assertColdReplay accepts the built request, reloads history, and reconstructs
// it from both live and cold snapshots with an identical CID.
func assertColdReplay(t *testing.T, f *constructionFixture, built ConstructionResult) {
	t.Helper()
	id, err := f.b.AddModelRequest(f.run, f.view(), session.ModelRequest{Recipe: built.Recipe()})
	requireConstruction(t, err)
	f.submit()
	loaded, err := session.Load(t.Context(), f.h, f.run.SessionID(), testConfigFor(f.policy))
	requireConstruction(t, err)
	assertReconstructed(t, f.s.Snapshot(), id, built.Request())
	assertReconstructed(t, loaded.Snapshot(), id, built.Request())
}

func TestPrivateReplayInterleavedProviderShapesRoundTrip(t *testing.T) {
	text := func(s string) session.ContentPart { return session.ContentPart{Text: &s} }
	anthropicThinking := opaque("anthropic", "thinking", "signature")
	anthropicEmptyText := opaque("anthropic", "thinking", "empty-text-signature")
	anthropicRedacted := opaque("anthropic", "redacted_thinking", "\xff\x00opaque")
	openaiSummary := opaque("openai", "reasoning", "encrypted-1")
	openaiEmpty := opaque("openai", "reasoning", "encrypted-2")
	openaiCall1 := opaque("openai", "function_call", `{"id":"fc_1"}`)
	openaiCall2 := opaque("openai", "function_call", `{"id":"fc_2"}`)
	openaiPhase := opaque("openai", "message", `{"phase":"commentary"}`)

	for _, tc := range []struct {
		name, route, api, model string
		items                   []session.ResponseItem
		want                    []format.AssistantItem
		selectors               []*session.OpaqueProviderData
	}{
		{
			name: "anthropic", route: "anthropic-route", api: "anthropic.messages", model: "claude",
			items: []session.ResponseItem{
				content(session.ResponseContentReasoning, anthropicThinking, "thinking"),
				content(session.ResponseContentOutput, nil, "he", "llo"),
				content(session.ResponseContentReasoning, anthropicEmptyText, ""),
				content(session.ResponseContentReasoning, anthropicRedacted),
				{Call: &session.RequestedCall{ProviderCallID: "toolu_1", Name: "tool", Arguments: []byte("{}")}},
			},
			want: []format.AssistantItem{
				{Reasoning: &format.ContentBlock{Parts: []session.ContentPart{text("thinking")}}, Private: anthropicThinking},
				{Output: &format.ContentBlock{Parts: []session.ContentPart{text("hello")}}},
				{Reasoning: &format.ContentBlock{Parts: []session.ContentPart{text("")}}, Private: anthropicEmptyText},
				{Reasoning: &format.ContentBlock{}, Private: anthropicRedacted},
				{Call: &format.ToolCall{ProviderCallID: "toolu_1", Name: "tool", Arguments: []byte("{}")}},
			},
			selectors: []*session.OpaqueProviderData{anthropicThinking, anthropicEmptyText, anthropicRedacted},
		},
		{
			name: "openai", route: "openai-route", api: "openai.responses", model: "gpt",
			items: []session.ResponseItem{
				content(session.ResponseContentReasoning, openaiSummary, "first ", "", "second", "second"),
				{Call: &session.RequestedCall{ProviderCallID: "call_1", Name: "tool", Arguments: []byte("{}")}, Private: openaiCall1},
				content(session.ResponseContentOutput, openaiPhase, "answer"),
				content(session.ResponseContentReasoning, openaiEmpty),
				{Call: &session.RequestedCall{ProviderCallID: "call_2", Name: "tool", Arguments: []byte("{}")}, Private: openaiCall2},
			},
			want: []format.AssistantItem{
				// Provider part boundaries and empty parts survive without coalescing.
				{Reasoning: &format.ContentBlock{Parts: []session.ContentPart{text("first "), text(""), text("second"), text("second")}}, Private: openaiSummary},
				{Call: &format.ToolCall{ProviderCallID: "call_1", Name: "tool", Arguments: []byte("{}")}, Private: openaiCall1},
				{Output: &format.ContentBlock{Parts: []session.ContentPart{text("answer")}}, Private: openaiPhase},
				{Reasoning: &format.ContentBlock{}, Private: openaiEmpty},
				{Call: &format.ToolCall{ProviderCallID: "call_2", Name: "tool", Arguments: []byte("{}")}, Private: openaiCall2},
			},
			selectors: []*session.OpaqueProviderData{openaiSummary, openaiEmpty, openaiCall1, openaiCall2, openaiPhase},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConstructionFixture(t)
			requireConstruction(t, f.b.ReplaceModelBinding(f.run.SessionID(), session.ModelBinding{Route: tc.route, APIFlavor: tc.api, Model: tc.model}))
			response := f.response(tc.items)
			settleCalls(t, f, response)
			var params format.ParametersV1
			for _, p := range tc.selectors {
				params.PrivateReplay = append(params.PrivateReplay, selectorFor(tc.route, tc.api, tc.model, p))
			}
			built := f.build(params)
			if built.Route() != tc.route {
				t.Fatalf("Route() = %q; want %q", built.Route(), tc.route)
			}
			got := built.Request().MutableClone().Conversation[0].Assistant
			if len(got.Items) != len(tc.want) {
				t.Fatalf("items = %d; want %d", len(got.Items), len(tc.want))
			}
			for i, want := range tc.want {
				if !got.Items[i].Equal(want) {
					t.Fatalf("item %d = %#v; want %#v", i, got.Items[i], want)
				}
				if want.Reasoning != nil && len(got.Items[i].Reasoning.Parts) != len(want.Reasoning.Parts) {
					t.Fatalf("item %d reasoning part boundaries changed", i)
				}
			}
			assertColdReplay(t, f, built)
			requireConstruction(t, f.b.Discard())
		})
	}
}

func TestPrivateReplayRouteIsolation(t *testing.T) {
	f := newConstructionFixture(t)
	reasoning := opaque("p", "reasoning", "r")
	output := opaque("p", "output", "o")
	refusal := opaque("p", "refusal", "f")
	call := opaque("p", "call", "c")
	response := f.response([]session.ResponseItem{
		content(session.ResponseContentReasoning, reasoning, "think"),
		content(session.ResponseContentOutput, output, "out"),
		content(session.ResponseContentRefusal, refusal, "no"),
		{Call: &session.RequestedCall{ProviderCallID: "id", Name: "tool"}, Private: call},
	})
	settleCalls(t, f, response)
	var other, same format.ParametersV1
	for _, p := range []*session.OpaqueProviderData{reasoning, output, refusal, call} {
		// Same API flavor, model, adapter, kind, and version; only the route differs.
		other.PrivateReplay = append(other.PrivateReplay, selectorFor("other route", "api", "model", p))
		same.PrivateReplay = append(same.PrivateReplay, selectorFor("route", "api", "model", p))
	}
	if _, err := Construct(f.view(), other, testLimits()); !errors.Is(err, ErrIncompatiblePrivateReplay) {
		t.Fatalf("cross-route replay = %v; want ErrIncompatiblePrivateReplay", err)
	}
	other.OmitUnmatchedPrivate = true
	got := f.build(other).Request().MutableClone().Conversation[0].Assistant.Items
	want := []format.AssistantItem{
		{Output: &format.ContentBlock{Parts: textParts("out")}},
		{Refusal: &format.ContentBlock{Parts: textParts("no")}},
		{Call: &format.ToolCall{ProviderCallID: "id", Name: "tool"}},
	}
	if len(got) != len(want) {
		t.Fatalf("items = %#v; want reasoning omitted and private stripped", got)
	}
	for i := range want {
		if !got[i].Equal(want[i]) || got[i].Private != nil {
			t.Fatalf("item %d = %#v; want %#v", i, got[i], want[i])
		}
	}
	if items := f.build(same).Request().MutableClone().Conversation[0].Assistant.Items; len(items) != 4 || items[0].Reasoning == nil || items[3].Private == nil {
		t.Fatalf("same-route replay = %#v", items)
	}
	requireConstruction(t, f.b.Discard())
}

func TestPrivateReplayDisplayOnlyReasoningIsNeverProjected(t *testing.T) {
	f := newConstructionFixture(t)
	f.response([]session.ResponseItem{
		content(session.ResponseContentReasoning, nil, "display only"),
		content(session.ResponseContentOutput, nil, "answer"),
	})
	for _, params := range []format.ParametersV1{{}, {OmitUnmatchedPrivate: true}, {PrivateReplay: []format.PrivateReplaySelector{selectorFor("route", "api", "model", opaque("p", "f", ""))}}} {
		items := f.build(params).Request().MutableClone().Conversation[0].Assistant.Items
		if len(items) != 1 || items[0].Output == nil || items[0].Reasoning != nil {
			t.Fatalf("display-only reasoning projected: %#v", items)
		}
	}
	requireConstruction(t, f.b.Discard())
}

func TestConstructionResultRouteAndRouteIndependentCID(t *testing.T) {
	if (ConstructionResult{}).Route() != "" {
		t.Fatal("zero ConstructionResult has a route")
	}
	f := newConstructionFixture(t)
	requireConstruction(t, f.b.AddEffectiveInput(f.run, session.EffectiveInput{Inputs: []session.InputItem{inline(session.PromptContext, "hello")}}))
	before := f.build(format.ParametersV1{})
	requireConstruction(t, f.b.ReplaceModelBinding(f.run.SessionID(), session.ModelBinding{Route: "replacement route", APIFlavor: "api", Model: "model"}))
	after := f.build(format.ParametersV1{})
	if before.Route() != "route" || after.Route() != "replacement route" {
		t.Fatalf("routes = %q, %q", before.Route(), after.Route())
	}
	if before.Request().CID() != after.Request().CID() {
		t.Fatal("route changed the logical request CID")
	}
	// Reconstruct returns the request only; the origin route stays in the snapshot.
	id, err := f.b.AddModelRequest(f.run, f.view(), session.ModelRequest{Recipe: after.Recipe()})
	requireConstruction(t, err)
	f.submit()
	assertReconstructed(t, f.s.Snapshot(), id, after.Request())
	requireConstruction(t, f.b.Discard())
}

func TestModelSettingsOptionsParticipateInRequestIdentity(t *testing.T) {
	f := newConstructionFixture(t)
	bind := func(options value.Map) ConstructionResult {
		t.Helper()
		requireConstruction(t, f.b.ReplaceModelBinding(f.run.SessionID(), session.ModelBinding{Route: "route", APIFlavor: "api", Model: "model", Settings: session.ModelSettings{Options: options}}))
		return f.build(format.ParametersV1{})
	}
	empty := bind(nil)
	first := bind(value.Map{"k": value.String("v"), "n": value.Object(value.Map{"on": value.Bool(true)})})
	second := bind(value.Map{"k": value.String("w")})
	again := bind(value.Map{"k": value.String("v"), "n": value.Object(value.Map{"on": value.Bool(true)})})
	if got, err := json.Marshal(first.Request().Settings().Options()); err != nil || string(got) != `{"k":"v","n":{"on":true}}` {
		t.Fatalf("Options = %s, %v", got, err)
	}
	if empty.Request().Settings().Options().Len() != 0 {
		t.Fatal("absent Options not empty")
	}
	if first.Request().CID() == second.Request().CID() || first.Request().CID() == empty.Request().CID() || second.Request().CID() == (contentid.CID{}) {
		t.Fatal("different Options share a CID")
	}
	if first.Request().CID() != again.Request().CID() {
		t.Fatal("equal Options changed the CID")
	}
	requireConstruction(t, f.b.Discard())
}
