package format_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/modelrequest/format"
	sessionformat "github.com/stacklok/mecatl/kernel/session/format"
)

func limits() codec.Limits {
	return codec.Limits{MaxBytes: 1 << 22, MaxStringBytes: 1 << 20, MaxByteStringBytes: 1 << 20, MaxArrayElements: 10000, MaxMapPairs: 100, MaxDepth: 64, MaxNodes: 100000, MaxCollectionElements: 100000}
}

func request() format.RequestV1 { return format.RequestV1{APIFlavor: "a", Model: "m"} }

func callResponse(n int) format.ConversationItem {
	a := &format.AssistantMessage{}
	for range n {
		a.Items = append(a.Items, format.AssistantItem{Call: &format.ToolCall{Name: "tool", Arguments: []byte{0xff, '{', 'x'}}})
	}
	return format.ConversationItem{Assistant: a}
}

func result() format.ConversationItem {
	return format.ConversationItem{ToolResult: &format.ToolResult{Outcome: format.ToolOutcomeReturnedSuccess, Parts: []sessionformat.ContentPart{{Text: new("out")}}}}
}

func TestRequestCanonical(t *testing.T) {
	v := request()
	wire, err := codec.Encode(v, limits())
	if err != nil {
		t.Fatal(err)
	}
	// Seven required short keys; there is no version, envelope or embedded identity.
	const want = "a761616161616380616d616d6172806173a1616fa0617480617580"
	if hex.EncodeToString(wire) != want {
		t.Fatalf("canonical request = %x", wire)
	}
	empty := v.Clone()
	empty.RootInstructions = []format.ContentBlock{}
	empty.UserInstructions = []format.ContentBlock{}
	empty.Tools = []sessionformat.ToolDefinition{}
	empty.Conversation = []format.ConversationItem{}
	other, err := codec.Encode(empty, limits())
	if err != nil || !bytes.Equal(wire, other) || !v.Equal(empty) {
		t.Fatalf("nil/empty: %v", err)
	}
	decoded, err := codec.Decode[format.RequestV1](wire, limits())
	if err != nil || !decoded.Equal(v) {
		t.Fatalf("roundtrip: %v", err)
	}
	// Optional text and envelopes retain meaningful present-empty distinctions.
	v.Conversation = []format.ConversationItem{{User: &format.UserMessage{Parts: []sessionformat.ContentPart{{Text: new("")}}}}, {Assistant: &format.AssistantMessage{Items: []format.AssistantItem{{Output: &format.ContentBlock{}, Private: &sessionformat.OpaqueProviderData{Adapter: "a", Kind: "k", Version: 1}}}}}}
	wire, err = codec.Encode(v, limits())
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = codec.Decode[format.RequestV1](wire, limits())
	if err != nil || !decoded.Equal(v) {
		t.Fatalf("present empty: %v", err)
	}
	if decoded.Conversation[0].User.Parts[0].Text == nil || decoded.Conversation[1].Assistant.Items[0].Private == nil {
		t.Fatal("lost presence")
	}
	absent := v.Clone()
	absent.Conversation[1].Assistant.Items[0].Private = nil
	absentWire, err := codec.Encode(absent, limits())
	if err != nil || bytes.Equal(absentWire, wire) {
		t.Fatal("envelope presence collapsed")
	}
}

func TestRequestNestedEmptyCollections(t *testing.T) {
	v := request()
	v.RootInstructions = []format.ContentBlock{{}}
	v.UserInstructions = []format.ContentBlock{{}}
	v.Conversation = []format.ConversationItem{{User: &format.UserMessage{}}, {Assistant: &format.AssistantMessage{}}, callResponse(1), result()}
	v.Conversation[2].Assistant.Items[0].Call.Arguments = nil
	empty := v.Clone()
	empty.RootInstructions[0].Parts = []sessionformat.ContentPart{}
	empty.UserInstructions[0].Parts = []sessionformat.ContentPart{}
	empty.Conversation[0].User.Parts = []sessionformat.ContentPart{}
	empty.Conversation[1].Assistant.Items = []format.AssistantItem{}
	empty.Conversation[2].Assistant.Items[0].Call.Arguments = []byte{}
	wire, err := codec.Encode(v, limits())
	if err != nil {
		t.Fatal(err)
	}
	other, err := codec.Encode(empty, limits())
	if err != nil || !bytes.Equal(wire, other) || !v.Equal(empty) {
		t.Fatalf("nested nil/empty: %v", err)
	}
	decoded, err := codec.Decode[format.RequestV1](wire, limits())
	if err != nil || !decoded.Equal(v) {
		t.Fatalf("nested roundtrip: %v", err)
	}
}

func TestRequestPositionalPairingAndOpaqueArguments(t *testing.T) {
	v := request()
	v.Conversation = []format.ConversationItem{
		callResponse(4),
		result(),
		result(),
		result(),
		result(),
		callResponse(2),
		result(),
		result(),
		{User: &format.UserMessage{}},
		callResponse(0),
		callResponse(1),
		result(),
	}
	calls := v.Conversation[0].Assistant.Items
	v.Conversation[0].Assistant.Items = []format.AssistantItem{calls[0], {Output: &format.ContentBlock{}}, calls[1], {Refusal: &format.ContentBlock{}}, calls[2], calls[3]}
	for _, outcome := range []format.ToolOutcome{format.ToolOutcomeReturnedSuccess, format.ToolOutcomeReturnedError, format.ToolOutcomeNotInvoked, format.ToolOutcomeIndeterminate} {
		v.Conversation[1].ToolResult.Outcome = outcome
		wire, err := codec.Encode(v, limits())
		if err != nil || v.Validate() != nil {
			t.Fatalf("valid pairing/outcome: %v", err)
		}
		decoded, err := codec.Decode[format.RequestV1](wire, limits())
		if err != nil || !decoded.Equal(v) {
			t.Fatalf("roundtrip: %v", err)
		}
		if got := decoded.Conversation[0].Assistant.Items[0].Call; got.Name != "tool" || !bytes.Equal(got.Arguments, []byte{0xff, '{', 'x'}) {
			t.Fatal("rewrote opaque call")
		}
	}
}

func TestRequestMalformed(t *testing.T) {
	cases := map[string]func(*format.RequestV1){
		"empty APIFlavor": func(v *format.RequestV1) { v.APIFlavor = "" },
		"bad model":       func(v *format.RequestV1) { v.Model = string([]byte{0xff}) },
		"empty effort":    func(v *format.RequestV1) { v.Settings.ReasoningEffort = new("") },
		"zero tokens":     func(v *format.RequestV1) { v.Settings.MaxOutputTokens = new(int64(0)) },
		"negative tokens": func(v *format.RequestV1) { v.Settings.MaxOutputTokens = new(int64(-1)) },
		"empty union":     func(v *format.RequestV1) { v.Conversation = []format.ConversationItem{{}} },
		"two messages": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{{User: &format.UserMessage{}, Assistant: &format.AssistantMessage{}}}
		},
		"three messages": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{{User: &format.UserMessage{}, Assistant: &format.AssistantMessage{}, ToolResult: result().ToolResult}}
		},
		"empty assistant union": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{{Assistant: &format.AssistantMessage{Items: []format.AssistantItem{{}}}}}
		},
		"two assistant branches": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{{Assistant: &format.AssistantMessage{Items: []format.AssistantItem{{Output: &format.ContentBlock{}, Refusal: &format.ContentBlock{}}}}}}
		},
		"invalid UTF-8 call name": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(1), result()}
			v.Conversation[0].Assistant.Items[0].Call.Name = string([]byte{0xff})
		},
		"orphan result":  func(v *format.RequestV1) { v.Conversation = []format.ConversationItem{result()} },
		"missing result": func(v *format.RequestV1) { v.Conversation = []format.ConversationItem{callResponse(1)} },
		"too few results": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(3), result(), result()}
		},
		"too few results before user": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(2), result(), {User: &format.UserMessage{}}}
		},
		"too few results before assistant": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(2), result(), callResponse(0)}
		},
		"too many results": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(2), result(), result(), result()}
		},
		"result after callless assistant": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(0), result()}
		},
		"result after user": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(1), result(), {User: &format.UserMessage{}}, result()}
		},
		"interrupted results": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(1), {User: &format.UserMessage{}}, result()}
		},
		"assistant interrupts results": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(1), callResponse(1), result(), result()}
		},
		"unknown outcome": func(v *format.RequestV1) {
			v.Conversation = []format.ConversationItem{callResponse(1), result()}
			v.Conversation[1].ToolResult.Outcome = "other"
		},
		"duplicate tools": func(v *format.RequestV1) {
			v.Tools = []sessionformat.ToolDefinition{{Name: "t", ArgumentSchema: []byte("true")}, {Name: "t", ArgumentSchema: []byte("false")}}
		},
		"invalid part": func(v *format.RequestV1) {
			v.RootInstructions = []format.ContentBlock{{Parts: []sessionformat.ContentPart{{}}}}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			v := request()
			change(&v)
			if v.Validate() == nil {
				t.Fatal("validated malformed request")
			}
			if wire, err := codec.Encode(v, limits()); wire != nil || !errors.Is(err, codec.ErrInvalidData) {
				t.Fatalf("encode: %x %v", wire, err)
			}
			got, err := codec.Decode[format.RequestV1](v.AppendCBOR(nil), limits())
			if !errors.Is(err, codec.ErrInvalidData) || !reflect.DeepEqual(got, format.RequestV1{}) {
				t.Fatalf("decode: %v", err)
			}
		})
	}
}

func TestRequestSettingsAndClone(t *testing.T) {
	v := request()
	v.Settings = sessionformat.ModelSettings{ReasoningEffort: new(" exact target-native "), MaxOutputTokens: new(int64(9223372036854775807))}
	v.Tools = []sessionformat.ToolDefinition{{Name: "t", Description: "d", ArgumentSchema: []byte(`{"type":"object"}`)}}
	v.Conversation = []format.ConversationItem{callResponse(1), result()}
	clone := v.Clone()
	wire, err := codec.Encode(v, limits())
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode[format.RequestV1](wire, limits())
	if err != nil || !got.Equal(v) {
		t.Fatalf("settings: %v", err)
	}
	*v.Settings.ReasoningEffort = "changed"
	*v.Settings.MaxOutputTokens = 1
	v.Tools[0].ArgumentSchema[0] = '!'
	v.Conversation[0].Assistant.Items[0].Call.Arguments[0] = 0
	clear(wire)
	if !got.Equal(clone) {
		t.Fatal("clone/decode shares mutable backing")
	}
}
