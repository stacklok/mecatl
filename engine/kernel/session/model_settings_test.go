package session_test

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

func TestModelSettingsOptionsSubmitLoadOwnershipAndAdmission(t *testing.T) {
	h, s, p := newIteratorSession(t)
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	scope := s.Snapshot().SessionID()
	items := []value.Value{value.String("original"), value.Null()}
	nested := value.Map{"items": value.Array(items)}
	binding := session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m", Settings: session.ModelSettings{
		ReasoningEffort: new("high"),
		Options:         value.Map{"flag": value.Bool(true), "nested": value.Object(nested), "empty": value.Object(nil)},
	}}
	want := binding.Clone()
	wantJSON, err := json.Marshal(want.Settings.Options)
	mustBatch(t, err)
	mustBatch(t, b.ReplaceModelBinding(scope, binding))
	// Authoring detaches every mutable descendant of Options.
	binding.Settings.Options["flag"] = value.Null()
	binding.Settings.Options["new"] = value.Null()
	items[0] = value.Bool(false)
	nested["new"] = value.Null()
	submitBatch(t, s, b)
	for seam, candidate := range iteratorSessions(t, h, s, p) {
		t.Run(seam, func(t *testing.T) {
			v, ok := candidate.Snapshot().ModelBinding()
			if !ok || !bindingMatches(v, want) {
				t.Fatal("binding changed")
			}
			options := v.Settings().Options()
			if got, err := json.Marshal(options); err != nil || string(got) != string(wantJSON) || options.Len() != 3 {
				t.Fatalf("Options view = %s, %v; want %s", got, err, wantJSON)
			}
			if n := testing.AllocsPerRun(100, func() {
				if _, ok := v.Settings().Options().Get("flag"); !ok {
					panic("options lookup")
				}
			}); n != 0 {
				t.Fatalf("Options navigation allocated %g times", n)
			}
			// MutableClone detaches Options from retained backing.
			owned := v.Settings().MutableClone()
			if !owned.Options.Equal(want.Settings.Options) {
				t.Fatal("MutableClone lost Options")
			}
			owned.Options["flag"] = value.Null()
			owned.Options["extra"] = value.Null()
			bindingOwned := v.MutableClone()
			bindingOwned.Settings.Options["flag"] = value.Null()
			if got, err := json.Marshal(v.Settings().Options()); err != nil || string(got) != string(wantJSON) {
				t.Fatalf("MutableClone aliased retained Options: %s, %v", got, err)
			}
		})
	}

	// Nil and empty Options both retain as an empty map.
	for _, empty := range []value.Map{nil, {}} {
		binding.Settings = session.ModelSettings{Options: empty}
		b = beginBatch(t, s)
		mustBatch(t, b.ReplaceModelBinding(scope, binding))
		submitBatch(t, s, b)
		for _, candidate := range iteratorSessions(t, h, s, p) {
			v, _ := candidate.Snapshot().ModelBinding()
			if v.Settings().Options().Len() != 0 {
				t.Fatal("empty Options not retained as empty")
			}
		}
	}
	if (session.ModelSettingsView{}).Options().Len() != 0 {
		t.Fatal("zero settings Options")
	}

	cycle := value.Map{}
	cycle["self"] = value.Object(cycle)
	wide := make(value.Map, 33) // Above the session policy's MaxMapPairs of 32.
	for i := range 33 {
		wide[strconv.Itoa(i)] = value.Null()
	}
	schema := make(value.Map, 257) // Above the schema cap under any policy.
	for i := range 257 {
		schema[strconv.Itoa(i)] = value.Null()
	}
	b = beginBatch(t, s)
	before := s.Snapshot().RecordCount()
	for name, tc := range map[string]struct {
		options value.Map
		wantErr error
	}{
		"uninitialized value": {value.Map{"x": {}}, codec.ErrInvalidData},
		"invalid UTF-8 key":   {value.Map{"\xff": value.Null()}, codec.ErrInvalidData},
		"invalid UTF-8 text":  {value.Map{"x": value.String("\xff")}, codec.ErrInvalidData},
		"cycle":               {cycle, codec.ErrLimitExceeded}, // Policy wire depth stops it before the local depth limit.
		"policy pairs":        {wide, codec.ErrLimitExceeded},
		"schema pairs":        {schema, codec.ErrLimitExceeded},
		"policy depth":        {value.Map{"d": deepArray(p.PayloadLimits.MaxDepth + 1)}, codec.ErrLimitExceeded},
	} {
		binding.Settings = session.ModelSettings{Options: tc.options}
		if err := b.ReplaceModelBinding(scope, binding); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: %v; want %v", name, err, tc.wantErr)
		}
	}
	mustBatch(t, b.Discard())
	if s.Snapshot().RecordCount() != before {
		t.Fatal("rejected Options retained records")
	}
}

func deepArray(depth int) value.Value {
	v := value.Null()
	for range depth {
		v = value.Array([]value.Value{v})
	}
	return v
}

func TestModelSettingsSubmitLoadExactOwnershipAndOmission(t *testing.T) {
	h, s, p := newIteratorSession(t)
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	scope := s.Snapshot().SessionID()
	binding := session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m", Settings: session.ModelSettings{
		ReasoningEffort: new(" target-native/尾 \n"), MaxOutputTokens: new(int64(9223372036854775807)),
	}}
	want := binding.Clone()
	mustBatch(t, b.ReplaceModelBinding(scope, binding))
	*binding.Settings.ReasoningEffort = "changed"
	*binding.Settings.MaxOutputTokens = -1
	submitBatch(t, s, b)
	old := s.Snapshot()
	for seam, candidate := range iteratorSessions(t, h, s, p) {
		t.Run(seam, func(t *testing.T) {
			snapshot := candidate.Snapshot()
			v, ok := snapshot.ModelBinding()
			fromRecord, recordOK := snapshot.RecordAt(1).ModelBinding()
			if !ok || !recordOK || v != fromRecord || v.SessionID() != scope || !bindingMatches(v, want) {
				t.Fatal("typed settings changed or lost scope")
			}
			if n := testing.AllocsPerRun(100, func() {
				effort, e := v.Settings().ReasoningEffort()
				tokens, m := v.Settings().MaxOutputTokens()
				if !e || effort != *want.Settings.ReasoningEffort || !m || tokens != *want.Settings.MaxOutputTokens {
					panic("settings scalar")
				}
			}); n != 0 {
				t.Fatalf("settings scalar navigation allocated %g times", n)
			}
			clear(snapshot.RecordAt(1).MutableClone().Payload)
			if !bindingMatches(v, want) {
				t.Fatal("format export aliased settings")
			}
		})
	}
	b = beginBatch(t, s)
	for _, settings := range []session.ModelSettings{
		{ReasoningEffort: new("")}, {ReasoningEffort: new("\xff")},
		{MaxOutputTokens: new(int64(0))}, {MaxOutputTokens: new(int64(-1))},
	} {
		binding.Settings = settings
		if err := b.ReplaceModelBinding(scope, binding); !errors.Is(err, codec.ErrInvalidData) {
			t.Fatalf("invalid settings accepted: %v", err)
		}
	}
	binding.Settings = session.ModelSettings{}
	mustBatch(t, b.ReplaceModelBinding(scope, binding))
	submitBatch(t, s, b)
	for _, candidate := range iteratorSessions(t, h, s, p) {
		v, ok := candidate.Snapshot().ModelBinding()
		_, e := v.Settings().ReasoningEffort()
		_, m := v.Settings().MaxOutputTokens()
		if !ok || e || m || candidate.Snapshot().RecordCount() != 3 {
			t.Fatal("nil settings inherited controls or invalid additions retained")
		}
	}
	v, _ := old.ModelBinding()
	if !bindingMatches(v, want) {
		t.Fatal("replacement changed pinned settings")
	}
	var zero session.ModelSettingsView
	if v, ok := zero.ReasoningEffort(); ok || v != "" {
		t.Fatal("zero effort")
	}
	if v, ok := zero.MaxOutputTokens(); ok || v != 0 {
		t.Fatal("zero max tokens")
	}
}
