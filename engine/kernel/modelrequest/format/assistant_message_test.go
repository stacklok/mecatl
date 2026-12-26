package format_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

func TestAssistantItemUnion(t *testing.T) {
	for mask := 0; mask < 16; mask++ {
		v := format.AssistantItem{}
		if mask&1 != 0 {
			v.Output = &format.ContentBlock{}
		}
		if mask&2 != 0 {
			v.Refusal = &format.ContentBlock{}
		}
		if mask&4 != 0 {
			v.Call = &format.ToolCall{Name: "tool"}
		}
		if mask&8 != 0 {
			v.Reasoning = &format.ContentBlock{}
		}
		valid := mask == 1 || mask == 2 || mask == 4 || mask == 8
		wire, err := codec.Encode(v, limits())
		if valid {
			if err != nil || v.Validate() != nil {
				t.Fatalf("mask %d: %v", mask, err)
			}
			decoded, err := codec.Decode[format.AssistantItem](wire, limits())
			if err != nil || !decoded.Equal(v) {
				t.Fatalf("mask %d roundtrip: %v", mask, err)
			}
		} else {
			if v.Validate() == nil || wire != nil || !errors.Is(err, codec.ErrInvalidData) {
				t.Fatalf("mask %d accepted: %v", mask, err)
			}
			if _, err := codec.Decode[format.AssistantItem](v.AppendCBOR(nil), limits()); !errors.Is(err, codec.ErrInvalidData) {
				t.Fatalf("mask %d decoded: %v", mask, err)
			}
		}
	}
}

func TestAssistantItemReasoningAndPrivate(t *testing.T) {
	private := func() *sessionformat.OpaqueProviderData {
		return &sessionformat.OpaqueProviderData{Producer: "p", Format: "f", Version: 1, Data: []byte{1, 2}}
	}
	text := func(s string) sessionformat.ContentPart { return sessionformat.ContentPart{Text: &s} }
	cases := map[string]format.AssistantItem{
		"empty parts":        {Reasoning: &format.ContentBlock{}},
		"empty parts+priv":   {Reasoning: &format.ContentBlock{}, Private: private()},
		"parts":              {Reasoning: &format.ContentBlock{Parts: []sessionformat.ContentPart{text("a"), text(""), text("b")}}},
		"parts+priv":         {Reasoning: &format.ContentBlock{Parts: []sessionformat.ContentPart{text("a")}}, Private: private()},
		"present-empty priv": {Output: &format.ContentBlock{}, Private: &sessionformat.OpaqueProviderData{Producer: "p", Format: "f", Version: 1}},
		"call+priv":          {Call: &format.ToolCall{Name: "t"}, Private: private()},
		"refusal+priv":       {Refusal: &format.ContentBlock{}, Private: private()},
	}
	wires := map[string][]byte{}
	for name, v := range cases {
		wire, err := codec.Encode(v, limits())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wires[name] = wire
		decoded, err := codec.Decode[format.AssistantItem](wire, limits())
		if err != nil || !decoded.Equal(v) {
			t.Fatalf("%s roundtrip: %v", name, err)
		}
		clone := v.Clone()
		if !clone.Equal(v) {
			t.Fatalf("%s clone differs", name)
		}
		if clone.Private != nil && len(clone.Private.Data) != 0 {
			clone.Private.Data[0] = 9
			if clone.Equal(v) || v.Private.Data[0] == 9 {
				t.Fatalf("%s clone aliases private", name)
			}
		}
		if (clone.Reasoning != nil) != (v.Reasoning != nil) {
			t.Fatalf("%s clone lost reasoning", name)
		}
	}
	// Empty reasoning parts and absent reasoning are distinct; so are text boundaries.
	if bytes.Equal(wires["parts"], wires["empty parts"]) {
		t.Fatal("reasoning parts collapsed")
	}
	joined := format.AssistantItem{Reasoning: &format.ContentBlock{Parts: []sessionformat.ContentPart{text("ab")}}}
	if joined.Equal(cases["parts"]) {
		t.Fatal("Equal ignores reasoning part boundaries")
	}
	// Reasoning is validated, and so is a present private envelope.
	badBlock := format.AssistantItem{Reasoning: &format.ContentBlock{Parts: []sessionformat.ContentPart{{}}}}
	if badBlock.Validate() == nil {
		t.Fatal("invalid reasoning part accepted")
	}
	badPrivate := format.AssistantItem{Reasoning: &format.ContentBlock{}, Private: &sessionformat.OpaqueProviderData{}}
	if badPrivate.Validate() == nil {
		t.Fatal("invalid private envelope accepted")
	}
	if wire, err := codec.Encode(badPrivate, limits()); wire != nil || !errors.Is(err, codec.ErrInvalidData) {
		t.Fatalf("encode invalid private: %v", err)
	}
	// Private alone is not a branch.
	if (format.AssistantItem{Private: private()}).Validate() == nil {
		t.Fatal("private-only item accepted")
	}
}

func TestAssistantMessageProviderCallIDUniqueness(t *testing.T) {
	valid := format.AssistantMessage{
		Items: []format.AssistantItem{
			{Call: &format.ToolCall{Name: "tool", ProviderCallID: ""}},
			{Call: &format.ToolCall{Name: "tool", ProviderCallID: "id-a"}},
			{Call: &format.ToolCall{Name: "tool", ProviderCallID: ""}},
			{Call: &format.ToolCall{Name: "tool", ProviderCallID: "id-b"}},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid assistant message: %v", err)
	}
	wire, err := codec.Encode(valid, limits())
	if err != nil {
		t.Fatalf("encode valid: %v", err)
	}
	decoded, err := codec.Decode[format.AssistantMessage](wire, limits())
	if err != nil || !decoded.Equal(valid) {
		t.Fatalf("roundtrip valid: %v", err)
	}

	dup := format.AssistantMessage{
		Items: []format.AssistantItem{
			{Call: &format.ToolCall{Name: "tool", ProviderCallID: "dup"}},
			{Call: &format.ToolCall{Name: "tool", ProviderCallID: "dup"}},
		},
	}
	if err := dup.Validate(); err == nil {
		t.Fatal("Validate accepted duplicate nonempty provider call ID")
	}
	if wire, err := codec.Encode(dup, limits()); wire != nil || !errors.Is(err, codec.ErrInvalidData) {
		t.Fatalf("encode duplicate: %v", err)
	}
	if _, err := codec.Decode[format.AssistantMessage](dup.AppendCBOR(nil), limits()); !errors.Is(err, codec.ErrInvalidData) {
		t.Fatalf("decode duplicate: %v", err)
	}
}

func TestToolCallNameRequired(t *testing.T) {
	empty := format.ToolCall{ProviderCallID: "id", Arguments: []byte("{")}
	if err := empty.Validate(); err == nil {
		t.Fatal("Validate accepted empty name")
	}
	item := format.AssistantItem{Call: &empty}
	if wire, err := codec.Encode(item, limits()); !errors.Is(err, codec.ErrInvalidData) || wire != nil {
		t.Fatalf("encode empty name: %v", err)
	}
	if _, err := codec.Decode[format.AssistantItem](item.AppendCBOR(nil), limits()); !errors.Is(err, codec.ErrInvalidData) {
		t.Fatalf("decode empty name: %v", err)
	}
	for _, call := range []format.ToolCall{
		{Name: "tool"},
		{Name: "tool", Arguments: []byte{}},
		{Name: "tool", Arguments: []byte("not JSON \xff")},
	} {
		if err := call.Validate(); err != nil {
			t.Fatalf("empty provider ID or opaque arguments rejected: %v", err)
		}
	}
}
