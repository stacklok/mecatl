package format_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

func TestToolResultPartsMustBeNonEmpty(t *testing.T) {
	media := sessionformat.ContentPart{Media: &sessionformat.Media{Kind: "image", MIMEType: "image/x", Source: "inline", InlineData: []byte{1}}}
	cases := []struct {
		name  string
		parts []sessionformat.ContentPart
		valid bool
	}{
		{"nil", nil, false},
		{"empty", []sessionformat.ContentPart{}, false},
		{"single empty text", []sessionformat.ContentPart{{Text: new("")}}, false},
		{"multiple empty text", []sessionformat.ContentPart{{Text: new("")}, {Text: new("")}}, false},
		{"empty part", []sessionformat.ContentPart{{}}, false},
		{"invalid UTF-8 text", []sessionformat.ContentPart{{Text: new("\xff")}}, false},
		{"single text", []sessionformat.ContentPart{{Text: new("out")}}, true},
		{"media with empty text", []sessionformat.ContentPart{{Text: new("")}, media}, true},
		{"empty and non-empty text", []sessionformat.ContentPart{{Text: new("")}, {Text: new("out")}}, true},
	}
	for _, outcome := range []format.ToolOutcome{format.ToolOutcomeReturnedSuccess, format.ToolOutcomeReturnedError, format.ToolOutcomeNotInvoked, format.ToolOutcomeIndeterminate} {
		for _, tc := range cases {
			t.Run(string(outcome)+"/"+tc.name, func(t *testing.T) {
				result := format.ToolResult{Outcome: outcome, Parts: tc.parts}
				if err := result.Validate(); (err == nil) != tc.valid {
					t.Fatalf("ToolResult.Validate() = %v, want valid=%v", err, tc.valid)
				}
				req := request()
				req.Conversation = []format.ConversationItem{callResponse("id"), {ToolResult: &result}}
				result.ProviderCallID = "id"
				if err := req.Validate(); (err == nil) != tc.valid {
					t.Fatalf("RequestV1.Validate() = %v, want valid=%v", err, tc.valid)
				}
				encoded, err := codec.Encode(result, limits())
				if (err == nil) != tc.valid {
					t.Fatalf("codec.Encode(ToolResult) = %v, want valid=%v", err, tc.valid)
				}
				if tc.valid {
					if _, err := codec.Decode[format.ToolResult](encoded, limits()); err != nil {
						t.Fatalf("codec.Decode(ToolResult) = %v", err)
					}
				} else {
					raw := result.AppendCBOR(nil)
					if _, err := codec.Decode[format.ToolResult](raw, limits()); err == nil {
						t.Fatalf("codec.Decode(ToolResult) unexpectedly accepted invalid parts (%s)", tc.name)
					}
				}
			})
		}
	}
}
