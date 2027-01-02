package openai

import (
	"testing"

	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/value"
)

func TestModelOptionsRoundTrip(t *testing.T) {
	for _, summary := range []ReasoningSummary{ReasoningSummaryAuto, ReasoningSummaryConcise, ReasoningSummaryDetailed} {
		in := ModelOptions{ReasoningSummary: summary}
		m, err := in.Map()
		if err != nil {
			t.Fatalf("Map(%q): %v", summary, err)
		}
		if !m.Equal(value.Map{"reasoning_summary": value.String(string(summary))}) {
			t.Errorf("Map(%q) = %v", summary, m)
		}
		s := session.ModelSettings{Options: m}
		if err := s.Validate(); err != nil {
			t.Errorf("ModelSettings.Validate(%q): %v", summary, err)
		}
		got, err := ParseModelOptions(value.BorrowMap(m))
		if err != nil || got != in {
			t.Errorf("ParseModelOptions(Map(%q)) = %+v, %v", summary, got, err)
		}
	}
}

func TestModelOptionsZero(t *testing.T) {
	m, err := ModelOptions{}.Map()
	if err != nil || m != nil {
		t.Errorf("zero Map = %v, %v; want nil, nil", m, err)
	}
	omitted := value.Map{"reasoning_summary": value.String("")}
	for _, src := range []value.MapView{{}, value.BorrowMap(value.Map{}), value.BorrowMap(omitted)} {
		if got, err := ParseModelOptions(src); err != nil || got != (ModelOptions{}) {
			t.Errorf("ParseModelOptions(empty) = %+v, %v", got, err)
		}
	}
}

func TestModelOptionsRejectsInvalid(t *testing.T) {
	for _, bad := range []ReasoningSummary{"verbose", "AUTO", " auto", "none"} {
		o := ModelOptions{ReasoningSummary: bad}
		if m, err := o.Map(); err == nil {
			t.Errorf("Map(%q) = %v, want error", bad, m)
		}
	}
}

func TestParseModelOptionsRejectsInvalid(t *testing.T) {
	cases := map[string]value.Map{
		"unknown_key": {"store": value.Bool(true)},
		"int":         {"reasoning_summary": value.Int64(1)},
		"bool":        {"reasoning_summary": value.Bool(false)},
		"null":        {"reasoning_summary": value.Null()},
		"map":         {"reasoning_summary": value.Object(value.Map{})},
		"array":       {"reasoning_summary": value.Array(nil)},
		"unsupported": {"reasoning_summary": value.String("brief")},
	}
	for name, m := range cases {
		if got, err := ParseModelOptions(value.BorrowMap(m)); err == nil {
			t.Errorf("%s: ParseModelOptions = %+v, want error", name, got)
		}
	}
}
