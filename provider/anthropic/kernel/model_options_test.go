package kernel

import (
	"math"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

func TestModelOptionsRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		in   ModelOptions
		want value.Map
	}{
		{
			name: "adaptive",
			in:   ModelOptions{ThinkingMode: ThinkingModeAdaptive},
			want: value.Map{"thinking_mode": value.String("adaptive")},
		},
		{
			name: "adaptive_summarized",
			in:   ModelOptions{ThinkingMode: ThinkingModeAdaptive, ThinkingDisplay: ThinkingDisplaySummarized},
			want: value.Map{"thinking_mode": value.String("adaptive"), "thinking_display": value.String("summarized")},
		},
		{
			name: "adaptive_omitted",
			in:   ModelOptions{ThinkingMode: ThinkingModeAdaptive, ThinkingDisplay: ThinkingDisplayOmitted},
			want: value.Map{"thinking_mode": value.String("adaptive"), "thinking_display": value.String("omitted")},
		},
		{
			name: "enabled_min_budget",
			in:   ModelOptions{ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 1024},
			want: value.Map{"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(1024)},
		},
		{
			name: "enabled_with_display",
			in: ModelOptions{
				ThinkingMode:         ThinkingModeEnabled,
				ThinkingBudgetTokens: 4096,
				ThinkingDisplay:      ThinkingDisplayOmitted,
			},
			want: value.Map{
				"thinking_mode":          value.String("enabled"),
				"thinking_budget_tokens": value.Int64(4096),
				"thinking_display":       value.String("omitted"),
			},
		},
		{
			name: "disabled",
			in:   ModelOptions{ThinkingMode: ThinkingModeDisabled},
			want: value.Map{"thinking_mode": value.String("disabled")},
		},
		{
			name: "between_tools",
			in:   ModelOptions{ThinkingMode: ThinkingModeBetweenTools},
			want: value.Map{"thinking_mode": value.String("between_tools")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := tc.in.Map()
			if err != nil {
				t.Fatalf("Map(): %v", err)
			}
			if !m.Equal(tc.want) {
				t.Errorf("Map() = %v, want %v", m, tc.want)
			}
			s := session.ModelSettings{Options: m}
			if err := s.Validate(); err != nil {
				t.Errorf("ModelSettings.Validate(): %v", err)
			}
			got, err := ParseModelOptions(value.BorrowMap(m))
			if err != nil || got != tc.in {
				t.Errorf("ParseModelOptions(Map()) = %+v, %v; want %+v, nil", got, err, tc.in)
			}
		})
	}
}

func TestModelOptionsZeroAndBlankEquivalence(t *testing.T) {
	m, err := ModelOptions{}.Map()
	if err != nil || m != nil {
		t.Errorf("zero Map() = %v, %v; want nil, nil", m, err)
	}

	zeroSources := map[string]value.MapView{
		"zero_view":     {},
		"empty_map":     value.BorrowMap(value.Map{}),
		"blank_mode":    value.BorrowMap(value.Map{"thinking_mode": value.String("")}),
		"zero_budget":   value.BorrowMap(value.Map{"thinking_budget_tokens": value.Int64(0)}),
		"blank_display": value.BorrowMap(value.Map{"thinking_display": value.String("")}),
		"all_blank_zero": value.BorrowMap(value.Map{
			"thinking_mode":          value.String(""),
			"thinking_budget_tokens": value.Int64(0),
			"thinking_display":       value.String(""),
		}),
	}
	for name, src := range zeroSources {
		t.Run(name, func(t *testing.T) {
			got, err := ParseModelOptions(src)
			if err != nil || got != (ModelOptions{}) {
				t.Errorf("ParseModelOptions = %+v, %v; want zero, nil", got, err)
			}
		})
	}

	// Explicit zero budget / blank display alongside valid adaptive mode behaves identically to omission.
	got, err := ParseModelOptions(value.BorrowMap(value.Map{
		"thinking_mode":          value.String("adaptive"),
		"thinking_budget_tokens": value.Int64(0),
		"thinking_display":       value.String(""),
	}))
	want := ModelOptions{ThinkingMode: ThinkingModeAdaptive}
	if err != nil || got != want {
		t.Errorf("ParseModelOptions(adaptive+zeros) = %+v, %v; want %+v, nil", got, err, want)
	}
}

func TestModelOptionsRejectsInvalid(t *testing.T) {
	cases := map[string]ModelOptions{
		"unsupported_mode":        {ThinkingMode: "auto"},
		"uppercase_mode":          {ThinkingMode: "ADAPTIVE"},
		"whitespace_mode":         {ThinkingMode: " adaptive"},
		"unsupported_display":     {ThinkingMode: ThinkingModeAdaptive, ThinkingDisplay: "full"},
		"negative_budget":         {ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: -1},
		"negative_budget_no_mode": {ThinkingBudgetTokens: -1024},
		"enabled_missing_budget":  {ThinkingMode: ThinkingModeEnabled},
		"enabled_budget_too_low":  {ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 1023},
		"budget_without_mode":     {ThinkingBudgetTokens: 2048},
		"budget_with_adaptive":    {ThinkingMode: ThinkingModeAdaptive, ThinkingBudgetTokens: 2048},
		"budget_with_disabled":    {ThinkingMode: ThinkingModeDisabled, ThinkingBudgetTokens: 2048},
		"budget_with_between":     {ThinkingMode: ThinkingModeBetweenTools, ThinkingBudgetTokens: 2048},
		"display_without_mode":    {ThinkingDisplay: ThinkingDisplayOmitted},
		"display_with_disabled":   {ThinkingMode: ThinkingModeDisabled, ThinkingDisplay: ThinkingDisplayOmitted},
		"display_with_between":    {ThinkingMode: ThinkingModeBetweenTools, ThinkingDisplay: ThinkingDisplaySummarized},
	}

	for name, opt := range cases {
		t.Run(name, func(t *testing.T) {
			if m, err := opt.Map(); err == nil {
				t.Errorf("Map(%+v) = %v, want error", opt, m)
			}
		})
	}
}

func TestParseModelOptionsRejectsInvalid(t *testing.T) {
	cases := map[string]value.Map{
		"unknown_key":            {"prefix_mismatch_behavior": value.String("drop_block")},
		"cache_control_key":      {"cache_control": value.String("1h")},
		"mode_int":               {"thinking_mode": value.Int64(1)},
		"mode_bool":              {"thinking_mode": value.Bool(true)},
		"mode_null":              {"thinking_mode": value.Null()},
		"mode_map":               {"thinking_mode": value.Object(value.Map{})},
		"mode_array":             {"thinking_mode": value.Array(nil)},
		"mode_unsupported":       {"thinking_mode": value.String("auto")},
		"budget_string":          {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.String("1024")},
		"budget_bool":            {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Bool(true)},
		"budget_null":            {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Null()},
		"budget_uint64_overflow": {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Uint64(math.MaxUint64)},
		"budget_negative":        {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(-1)},
		"budget_below_min":       {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(1023)},
		"budget_zero_enabled":    {"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(0)},
		"budget_on_adaptive":     {"thinking_mode": value.String("adaptive"), "thinking_budget_tokens": value.Int64(2048)},
		"budget_on_disabled":     {"thinking_mode": value.String("disabled"), "thinking_budget_tokens": value.Int64(2048)},
		"budget_on_between":      {"thinking_mode": value.String("between_tools"), "thinking_budget_tokens": value.Int64(2048)},
		"display_int":            {"thinking_mode": value.String("adaptive"), "thinking_display": value.Int64(1)},
		"display_null":           {"thinking_mode": value.String("adaptive"), "thinking_display": value.Null()},
		"display_unsupported":    {"thinking_mode": value.String("adaptive"), "thinking_display": value.String("brief")},
		"display_without_mode":   {"thinking_display": value.String("omitted")},
		"display_on_disabled":    {"thinking_mode": value.String("disabled"), "thinking_display": value.String("summarized")},
		"display_on_between":     {"thinking_mode": value.String("between_tools"), "thinking_display": value.String("omitted")},
	}

	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := ParseModelOptions(value.BorrowMap(m)); err == nil {
				t.Errorf("ParseModelOptions = %+v, want error", got)
			}
		})
	}
}
