package format_test

import (
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
)

func TestAssistantItemUnion(t *testing.T) {
	for mask := 0; mask < 8; mask++ {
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
		valid := mask == 1 || mask == 2 || mask == 4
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
