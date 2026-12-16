package client

import (
	"reflect"
	"testing"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

func TestCapabilitiesWithSessionMedia(t *testing.T) {
	global := &mecatlv1.ServerCapabilities{Image: true, Audio: true, Teams: true}

	overlaid := capabilitiesWithSessionMediaFrom(capabilitiesFrom(global), &mecatlv1.SessionCapabilities{})
	if overlaid.Image || overlaid.Audio || !overlaid.Teams || !overlaid.SessionMediaPresent {
		t.Fatalf("explicit text-only session capabilities = %+v", overlaid)
	}
	fallback := capabilitiesWithSessionMediaFrom(capabilitiesFrom(global), nil)
	if !fallback.Image || !fallback.Audio || !fallback.Teams || fallback.SessionMediaPresent {
		t.Fatalf("older-server fallback capabilities = %+v", fallback)
	}
}

// TestCapabilitiesFrom covers the proto→plain translation, including the nil
// (older-server) case that MUST degrade to the all-false zero value rather than
// panic — the backward-compat guarantee.
func TestCapabilitiesFrom(t *testing.T) {
	tests := []struct {
		name string
		in   *mecatlv1.ServerCapabilities
		want Capabilities
	}{
		{
			name: "nil (older server) → all false",
			in:   nil,
			want: Capabilities{},
		},
		{
			name: "empty proto → all false",
			in:   &mecatlv1.ServerCapabilities{},
			want: Capabilities{},
		},
		{
			name: "all on (incl. media + model-selection caps)",
			in: &mecatlv1.ServerCapabilities{
				Mcp:              true,
				SlashCommands:    true,
				Memory:           true,
				Skills:           true,
				Teams:            true,
				Agents:           true,
				Shell:            true,
				Soul:             true,
				UserModel:        true,
				ModelSelection:   true,
				Image:            true,
				Audio:            true,
				Steer:            true,
				ManualCompaction: true,
			},
			want: Capabilities{
				MCP:              true,
				SlashCommands:    true,
				Memory:           true,
				Skills:           true,
				Teams:            true,
				Agents:           true,
				Shell:            true,
				Soul:             true,
				UserModel:        true,
				ModelSelection:   true,
				Image:            true,
				Audio:            true,
				Steer:            true,
				ManualCompaction: true,
			},
		},
		{
			name: "manual compaction maps independently",
			in:   &mecatlv1.ServerCapabilities{ManualCompaction: true},
			want: Capabilities{ManualCompaction: true},
		},
		{
			name: "subagent_ask_reviewer maps independently",
			in:   &mecatlv1.ServerCapabilities{SubagentAskReviewer: new("inert")},
			want: Capabilities{SubagentAskReviewer: "inert"},
		},
		{
			name: "model_selection maps independently",
			in:   &mecatlv1.ServerCapabilities{ModelSelection: true},
			want: Capabilities{ModelSelection: true},
		},
		{
			name: "media caps map independently (image on, audio off)",
			in: &mecatlv1.ServerCapabilities{
				Image: true,
			},
			want: Capabilities{
				Image: true,
			},
		},
		{
			name: "mixed (each field maps independently)",
			in: &mecatlv1.ServerCapabilities{
				Mcp:    true,
				Memory: true,
				Shell:  true,
				Audio:  true,
			},
			want: Capabilities{
				MCP:    true,
				Memory: true,
				Shell:  true,
				Audio:  true,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := capabilitiesFrom(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("capabilitiesFrom(%v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestCapabilitiesFromManualDreamPresenceAndTargets(t *testing.T) {
	if got := capabilitiesFrom(&mecatlv1.ServerCapabilities{}); got.ManualDream != nil {
		t.Fatalf("absent manual dream = %+v", got.ManualDream)
	}
	got := capabilitiesFrom(&mecatlv1.ServerCapabilities{ManualDream: &mecatlv1.ManualDreamCapabilities{
		ProjectMemory: &mecatlv1.DreamTargetCapability{Generate: true, Decide: true},
		UserModel:     &mecatlv1.DreamTargetCapability{UnavailableReason: "disabled\xff"},
	}})
	if got.ManualDream == nil || !got.ManualDream.ProjectMemory.Generate || !got.ManualDream.ProjectMemory.Decide || got.ManualDream.UserModel.UnavailableReason != "disabled�" {
		t.Fatalf("manual dream mapping = %+v", got.ManualDream)
	}
}

// TestResolvedModelFrom covers the proto→plain translation of the effective model,
// including the nil (older-server) case that MUST degrade to the zero value rather
// than panic — the backward-compat guarantee that drives the UI to show no model
// segment.
func TestResolvedModelFrom(t *testing.T) {
	tests := []struct {
		name string
		in   *mecatlv1.ResolvedModel
		want ResolvedModel
	}{
		{
			name: "nil (older server) → zero value",
			in:   nil,
			want: ResolvedModel{},
		},
		{
			name: "empty proto → zero value",
			in:   &mecatlv1.ResolvedModel{},
			want: ResolvedModel{},
		},
		{
			name: "populated maps each field",
			in:   &mecatlv1.ResolvedModel{ProviderId: "openai", ModelId: "gpt-5", ContextWindow: 400000},
			want: ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ContextWindow: 400000},
		},
		{
			name: "requested effort maps beside the applied one",
			in:   &mecatlv1.ResolvedModel{ProviderId: "openai", ModelId: "gpt-5", ReasoningEffort: "", RequestedReasoningEffort: "max"},
			want: ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", RequestedReasoningEffort: "max"},
		},
		{
			name: "passthrough model id with no provider still maps",
			in:   &mecatlv1.ResolvedModel{ModelId: "some/passthrough"},
			want: ResolvedModel{ModelID: "some/passthrough"},
		},
		{
			name: "explicit stored overrides map verbatim",
			in: &mecatlv1.ResolvedModel{
				ProviderId:               "openai",
				ModelId:                  "gpt-5",
				ReasoningEffort:          "xhigh",
				RequestedReasoningEffort: "xhigh",
				OverrideProviderId:       "openai",
				OverrideModelId:          "gpt-5-mini",
				OverrideReasoningEffort:  "auto",
			},
			want: ResolvedModel{
				ProviderID:               "openai",
				ModelID:                  "gpt-5",
				ReasoningEffort:          "xhigh",
				RequestedReasoningEffort: "xhigh",
				OverrideProviderID:       "openai",
				OverrideModelID:          "gpt-5-mini",
				OverrideReasoningEffort:  "auto",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvedModelFrom(tc.in); got != tc.want {
				t.Fatalf("resolvedModelFrom(%v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}
