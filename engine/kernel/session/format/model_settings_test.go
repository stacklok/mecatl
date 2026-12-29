package format_test

import (
	"bytes"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session/format"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// optionsLimits keep operational policy above the Options schema cap.
func optionsLimits() codec.Limits {
	l := toolLimits()
	l.MaxMapPairs = 512
	return l
}

func richModelBinding() format.ModelBinding {
	return richModelBindingWith(value.Map{"items": value.Array([]value.Value{value.String("original"), value.Null()})})
}

func richModelBindingWith(nested value.Map) format.ModelBinding {
	return format.ModelBinding{Route: "r", APIFlavor: "a", Model: "m", Settings: format.ModelSettings{
		ReasoningEffort: new("high"),
		Options:         value.Map{"flag": value.Bool(true), "nested": value.Object(nested)},
	}}
}

func TestModelSettingsOptionsRoundtripAndDetach(t *testing.T) {
	nested := value.Map{"items": value.Array([]value.Value{value.String("original"), value.Null()})}
	v := richModelBindingWith(nested)
	before := v.Clone()
	wire, err := codec.Encode(v, optionsLimits())
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode[format.ModelBinding](wire, optionsLimits())
	if err != nil || !got.Equal(v) || v.Validate() != nil {
		t.Fatalf("roundtrip: %v", err)
	}
	clone := v.Clone()
	v.Settings.Options["flag"] = value.Null()
	nested["new"] = value.Null()
	clear(wire)
	if !got.Equal(before) || !clone.Equal(before) || got.Equal(v) {
		t.Fatal("decode/clone retained mutable Options aliases")
	}
}

func TestModelSettingsOptionsNilEmptyEquivalence(t *testing.T) {
	if !(format.ModelSettings{}).Equal(format.ModelSettings{Options: value.Map{}}) {
		t.Fatal("nil and empty Options differ")
	}
	if (format.ModelSettings{Options: value.Map{"k": value.Null()}}).Equal(format.ModelSettings{}) {
		t.Fatal("Equal ignored Options")
	}
	if err := (format.ModelSettings{}).Validate(); err != nil {
		t.Fatalf("zero settings: %v", err)
	}
	var wires [][]byte
	for _, opts := range []value.Map{nil, {}} {
		v := format.ModelBinding{Route: "r", APIFlavor: "a", Model: "m", Settings: format.ModelSettings{Options: opts}}
		wire, err := codec.Encode(v, optionsLimits())
		if err != nil {
			t.Fatal(err)
		}
		wires = append(wires, wire)
		got, err := codec.Decode[format.ModelBinding](wire, optionsLimits())
		if err != nil || !got.Equal(v) || len(got.Settings.Options) != 0 {
			t.Fatalf("empty Options roundtrip: %+v, %v", got.Settings.Options, err)
		}
	}
	if !reflect.DeepEqual(wires[0], wires[1]) {
		t.Fatal("nil and empty Options encode differently")
	}
}

func TestModelSettingsOptionsValidation(t *testing.T) {
	deep := func(n int) value.Value {
		child := value.Null()
		for range n {
			child = value.Array([]value.Value{child})
		}
		return child
	}
	cycle := value.Map{}
	cycle["self"] = value.Object(cycle)
	for _, tc := range []struct {
		name    string
		options value.Map
		wantErr error
	}{
		{"uninitialized value", value.Map{"invalid": {}}, codec.ErrInvalidData},
		{"invalid UTF-8 string", value.Map{"text": value.String("\xff")}, codec.ErrInvalidData},
		{"invalid UTF-8 key", value.Map{"\xff": value.Null()}, codec.ErrInvalidData},
		{"nested invalid", value.Map{"n": value.Array([]value.Value{value.Object(value.Map{"invalid": {}})})}, codec.ErrInvalidData},
		{"excessive depth", value.Map{"deep": deep(129)}, value.ErrDepthExceeded},
		{"cycle", cycle, value.ErrDepthExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := richModelBinding()
			v.Settings.Options = tc.options
			if err := v.Settings.Validate(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("settings validate: %v; want %v", err, tc.wantErr)
			}
			if err := v.Validate(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("binding validate: %v; want %v", err, tc.wantErr)
			}
			l := optionsLimits()
			l.MaxDepth = 1024
			if out, err := codec.Encode(v, l); out != nil || !errors.Is(err, tc.wantErr) {
				t.Fatalf("invalid Options published: %x, %v", out, err)
			}
		})
	}
	ok := richModelBinding()
	ok.Settings.Options = value.Map{"deep": deep(127)}
	l := optionsLimits()
	l.MaxDepth = 1024
	if _, err := codec.Encode(ok, l); err != nil || ok.Validate() != nil {
		t.Fatalf("local depth 128: %v", err)
	}
}

func TestModelSettingsOptionsSchemaCap(t *testing.T) {
	for _, over := range []int{0, 1} {
		v := richModelBinding()
		v.Settings.Options = make(value.Map, 256+over)
		for i := range 256 + over {
			v.Settings.Options[strconv.Itoa(i)] = value.Null()
		}
		l := optionsLimits()
		out, err := codec.Encode(v, l)
		if over == 0 {
			if err != nil || v.Validate() != nil {
				t.Fatalf("exact cap: %v", err)
			}
			if got, err := codec.Decode[format.ModelBinding](out, l); err != nil || !got.Equal(v) {
				t.Fatalf("exact cap roundtrip: %v", err)
			}
			continue
		}
		// Direct validation must enforce the same bound as the generated codec.
		if v.Settings.Validate() == nil || v.Validate() == nil || !errors.Is(err, codec.ErrLimitExceeded) || out != nil {
			t.Fatalf("one over: %v", err)
		}
		got, err := codec.Decode[format.ModelBinding](v.AppendCBOR(nil), l)
		if !errors.Is(err, codec.ErrLimitExceeded) || !reflect.DeepEqual(got, format.ModelBinding{}) {
			t.Fatalf("decode cap: %v", err)
		}
	}
}

func TestModelSettingsOptionsCodecLimitsAndSharedBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opts  value.Map
		limit func(*codec.Limits)
	}{
		{"string", value.Map{"p": value.String("ab")}, func(l *codec.Limits) { l.MaxStringBytes = 1 }},
		{"array", value.Map{"p": value.Array([]value.Value{value.Null(), value.Null()})}, func(l *codec.Limits) { l.MaxArrayElements = 1 }},
		{"wire depth", value.Map{"p": value.Array([]value.Value{value.Null()})}, func(l *codec.Limits) { l.MaxDepth = 3 }},
		{"shared nodes", value.Map{"p": value.Array([]value.Value{value.Null(), value.Null()})}, func(l *codec.Limits) { l.MaxNodes = 12 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := format.ModelBinding{Route: "r", APIFlavor: "a", Model: "m", Settings: format.ModelSettings{Options: tc.opts}}
			if err := v.Validate(); err != nil {
				t.Fatal("structural validation imposed operational policy", err)
			}
			wire, err := codec.Encode(v, optionsLimits())
			if err != nil {
				t.Fatal(err)
			}
			l := optionsLimits()
			tc.limit(&l)
			if out, err := codec.Encode(v, l); out != nil || !errors.Is(err, codec.ErrLimitExceeded) {
				t.Fatalf("Options limit bypassed on encode: %v", err)
			}
			if got, err := codec.Decode[format.ModelBinding](wire, l); !errors.Is(err, codec.ErrLimitExceeded) || !reflect.DeepEqual(got, format.ModelBinding{}) {
				t.Fatalf("Options limit bypassed on decode: %v", err)
			}
		})
	}
}

func TestModelSettingsOptionsMalformedDecode(t *testing.T) {
	v := richModelBinding()
	v.Settings.Options = value.Map{"k": value.String("Z")}
	wire := v.AppendCBOR(nil)
	i := bytes.Index(wire, []byte{0x61, 'Z'})
	if i < 0 {
		t.Fatalf("marker missing in %x", wire)
	}
	wire[i+1] = 0xff
	got, err := codec.Decode[format.ModelBinding](wire, optionsLimits())
	if !errors.Is(err, codec.ErrInvalidData) || !reflect.DeepEqual(got, format.ModelBinding{}) {
		t.Fatalf("decoded malformed Options: %v", err)
	}
}
