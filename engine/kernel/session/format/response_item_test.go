package format_test

import (
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session/format"
)

func privateItems() []format.ResponseItem {
	private := func(b byte) *format.OpaqueProviderData {
		return &format.OpaqueProviderData{Producer: "p", Format: "f", Version: 1, Data: []byte{b, 0xff}}
	}
	return []format.ResponseItem{
		{Content: &format.ResponseContent{Kind: format.ResponseContentOutput, Parts: []format.ContentPart{{Text: new("out")}}}, Private: private(1)},
		{Content: &format.ResponseContent{Kind: format.ResponseContentReasoning}, Private: private(2)},
		{Content: &format.ResponseContent{Kind: format.ResponseContentRefusal, Parts: []format.ContentPart{{Text: new("no")}}}, Private: private(3)},
		{Call: &format.RequestedCall{ProviderCallID: "id", Name: "tool", Arguments: []byte("{")}, Private: private(4)},
		{Call: &format.RequestedCall{Name: "bare"}},
	}
}

func TestResponseItemPrivateRoundtripAndDetach(t *testing.T) {
	v := format.ModelResponse{RunID: 1, RequestID: 2, Terminal: format.ResponseTerminalNormal, Items: privateItems()}
	before := v.Clone()
	wire, err := codec.Encode(v, limits())
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode[format.ModelResponse](wire, limits())
	if err != nil || !got.Equal(v) || v.Validate() != nil {
		t.Fatalf("roundtrip: %v", err)
	}
	if got.Items[1].Private == nil || got.Items[4].Private != nil {
		t.Fatal("per-item Private presence not retained")
	}
	clone := v.Clone()
	for _, item := range v.Items[:4] {
		item.Private.Data[0] = 9
	}
	clear(wire)
	if !got.Equal(before) || !clone.Equal(before) || got.Equal(v) {
		t.Fatal("decode/clone retained Private aliases")
	}
	// Private participates in Equal.
	other := before.Clone()
	other.Items[0].Private = nil
	if other.Equal(before) {
		t.Fatal("Equal ignored ResponseItem.Private")
	}
}

func TestResponseItemPrivateValidation(t *testing.T) {
	for name, edit := range map[string]func(*format.OpaqueProviderData){
		"zero version":     func(p *format.OpaqueProviderData) { p.Version = 0 },
		"negative version": func(p *format.OpaqueProviderData) { p.Version = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			item := privateItems()[3]
			edit(item.Private)
			if err := item.Validate(); err == nil {
				t.Fatal("item Validate accepted invalid Private")
			}
			v := format.ModelResponse{RunID: 1, RequestID: 1, Terminal: format.ResponseTerminalNormal, Items: []format.ResponseItem{item}}
			if err := v.Validate(); err == nil {
				t.Fatal("response Validate accepted invalid item Private")
			}
			if wire, err := codec.Encode(v, limits()); !errors.Is(err, codec.ErrInvalidData) || wire != nil {
				t.Fatalf("encode: %v", err)
			}
			wire := v.AppendCBOR(nil)
			got, err := codec.Decode[format.ModelResponse](wire, limits())
			if !errors.Is(err, codec.ErrInvalidData) || !reflect.DeepEqual(got, format.ModelResponse{}) {
				t.Fatalf("decode: %v", err)
			}
			receiver := format.ModelResponse{RunID: 1, RequestID: 1, Terminal: format.ResponseTerminalNormal, Items: privateItems()[:1]}
			before := receiver.Clone()
			reader, err := codec.NewReader(wire, limits())
			if err != nil {
				t.Fatal(err)
			}
			if err := receiver.ReadCBOR(&reader, 0, math.MaxInt); !errors.Is(err, codec.ErrInvalidData) || !receiver.Equal(before) {
				t.Fatalf("ReadCBOR changed receiver: %v", err)
			}
		})
	}
}

func TestResponseItemPrivateCodecLimit(t *testing.T) {
	v := format.ModelResponse{RunID: 1, RequestID: 1, Terminal: format.ResponseTerminalNormal, Items: privateItems()[:1]}
	l := limits()
	l.MaxByteStringBytes = len(v.Items[0].Private.Data) - 1
	if out, err := codec.Encode(v, l); !errors.Is(err, codec.ErrLimitExceeded) || out != nil {
		t.Fatalf("encode: %v", err)
	}
	if got, err := codec.Decode[format.ModelResponse](v.AppendCBOR(nil), l); !errors.Is(err, codec.ErrLimitExceeded) || !reflect.DeepEqual(got, format.ModelResponse{}) {
		t.Fatalf("decode: %v", err)
	}
}
