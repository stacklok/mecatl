package fstools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// grepStub is a Workspace whose Grep returns canned results; every other method
// panics on the nil embedded interface, which Grep never reaches.
type grepStub struct {
	tool.Workspace
	matches []tool.GrepMatch
	err     error
}

func (s *grepStub) Grep(context.Context, string, string) ([]tool.GrepMatch, error) {
	return s.matches, s.err
}

func grepCall(t *testing.T) session.ToolCall {
	t.Helper()
	return call(t, "Grep", map[string]any{"pattern": "x"})
}

func TestGrepLongLineTruncatedOnMemfs(t *testing.T) {
	for _, r := range []string{"é", "€", "😀"} {
		for off := 0; off < len(r); off++ {
			t.Run(fmt.Sprintf("%s/%d", r, off), func(t *testing.T) {
				// Place the rune so it straddles the truncation cut point.
				cut := maxGrepLineOutputBytes - len(grepLineTruncatedMarker)
				line := "needle" + strings.Repeat("a", cut-len("needle")-off) +
					strings.Repeat(r, 2000/len(r))
				ws := memfs.NewWorkspace("/")
				var sb strings.Builder
				for i := 0; i < 10; i++ {
					sb.WriteString(line + "\n")
				}
				seed(t, ws, "long.txt", sb.String())
				res := exec(t, GrepTool{}, call(t, "Grep", map[string]any{"pattern": "needle"}), ws)
				if res.IsError {
					t.Fatalf("Grep errored: %s", res.Content)
				}
				if !utf8.ValidString(res.Content) {
					t.Fatal("output is not valid UTF-8")
				}
				if strings.Contains(res.Content, "exceeded") {
					t.Fatalf("lines were not capped before the output cap: %d bytes", len(res.Content))
				}
				rows := strings.Split(strings.TrimSuffix(res.Content, "\n"), "\n")
				if len(rows) != 10 {
					t.Fatalf("got %d rows, want 10", len(rows))
				}
				for _, row := range rows {
					text := strings.SplitN(row, ":", 3)[2]
					if len(text) > maxGrepLineOutputBytes || !strings.HasSuffix(text, grepLineTruncatedMarker) {
						t.Fatalf("row text len=%d, want <=%d ending in marker", len(text), maxGrepLineOutputBytes)
					}
				}
			})
		}
	}
}

func TestTruncateGrepLineIdempotent(t *testing.T) {
	// A line a workspace already truncated to exactly the cap is left alone.
	pre := strings.Repeat("a", maxGrepLineOutputBytes-len(grepLineTruncatedMarker)) + grepLineTruncatedMarker
	if len(pre) != maxGrepLineOutputBytes {
		t.Fatalf("setup: len = %d", len(pre))
	}
	if got := truncateGrepLine(pre); got != pre {
		t.Errorf("already-truncated line changed: %q", got[len(got)-40:])
	}
	once := truncateGrepLine(strings.Repeat("b", 5000))
	if twice := truncateGrepLine(once); twice != once {
		t.Error("second truncation changed the line")
	}

	ws := &grepStub{matches: []tool.GrepMatch{{Path: "a.go", Line: 1, Text: pre}}}
	res := exec(t, GrepTool{}, grepCall(t), ws)
	if res.IsError || res.Content != "a.go:1:"+pre+"\n" {
		t.Errorf("pre-truncated line was re-marked: %q", res.Content)
	}

	// If an upstream UTF-8 repair expands an already-marked line slightly past
	// the cap, re-truncating must not leave a partial or doubled marker.
	expanded := strings.Repeat("a", maxGrepLineOutputBytes-len(grepLineTruncatedMarker)+4) + grepLineTruncatedMarker
	got := truncateGrepLine(expanded)
	if len(got) > maxGrepLineOutputBytes || strings.Count(got, grepLineTruncatedMarker) != 1 || !strings.HasSuffix(got, grepLineTruncatedMarker) {
		t.Errorf("expanded pre-truncated line = %q (len %d)", got[len(got)-50:], len(got))
	}
}

func TestGrepPartialResultWithBudgetError(t *testing.T) {
	budgetErr := fmt.Errorf("%w (scanned 9 files); top directories: vendor/ (9 files); narrow the path", tool.ErrGrepBudgetExceeded)
	matches := []tool.GrepMatch{{Path: "a.go", Line: 3, Text: "alpha"}, {Path: "b.go", Line: 4, Text: "beta"}}

	t.Run("normal", func(t *testing.T) {
		res := exec(t, GrepTool{}, grepCall(t), &grepStub{matches: matches, err: budgetErr})
		if res.IsError {
			t.Fatalf("partial result marked as error: %s", res.Content)
		}
		want := "a.go:3:alpha\nb.go:4:beta\n\n... [search incomplete: " + budgetErr.Error() + "]\n"
		if res.Content != want {
			t.Errorf("content = %q, want %q", res.Content, want)
		}
	})

	t.Run("oversized matches keep trailer", func(t *testing.T) {
		var big []tool.GrepMatch
		for i := 0; i < maxGrepMatches+10; i++ {
			big = append(big, tool.GrepMatch{Path: "f.txt", Line: i + 1, Text: strings.Repeat("m", maxGrepLineOutputBytes)})
		}
		res := exec(t, GrepTool{}, grepCall(t), &grepStub{matches: big, err: budgetErr})
		if res.IsError {
			t.Fatalf("partial result marked as error: %s", res.Content)
		}
		if len(res.Content) > MaxOutputBytes {
			t.Errorf("output %d bytes exceeds cap %d", len(res.Content), MaxOutputBytes)
		}
		if !strings.HasSuffix(res.Content, "\n... [search incomplete: "+budgetErr.Error()+"]\n") {
			t.Errorf("trailer missing or damaged: tail = %q", res.Content[len(res.Content)-200:])
		}
		if !strings.HasPrefix(res.Content, "f.txt:1:mmm") || !strings.Contains(res.Content, "output truncated") {
			t.Errorf("expected leading matches and truncation marker, got head %.60q", res.Content)
		}
	})

	t.Run("oversized invalid reason is bounded", func(t *testing.T) {
		reason := strings.Repeat("\xff€", 3000)
		var big []tool.GrepMatch
		for i := 0; i < maxGrepMatches; i++ {
			big = append(big, tool.GrepMatch{Path: "f.txt", Line: i + 1, Text: strings.Repeat("m", maxGrepLineOutputBytes)})
		}
		res := exec(t, GrepTool{}, grepCall(t), &grepStub{matches: big, err: fmt.Errorf("%w: %s", tool.ErrGrepBudgetExceeded, reason)})
		if res.IsError {
			t.Fatalf("partial result marked as error")
		}
		if len(res.Content) > MaxOutputBytes {
			t.Errorf("output %d bytes exceeds cap %d", len(res.Content), MaxOutputBytes)
		}
		if !utf8.ValidString(res.Content) {
			t.Error("output is not valid UTF-8")
		}
		i := strings.LastIndex(res.Content, "\n... [search incomplete: ")
		if i < 0 || !strings.HasSuffix(res.Content, "]\n") {
			t.Fatalf("trailer missing: tail = %q", res.Content[len(res.Content)-100:])
		}
		got := strings.TrimSuffix(strings.TrimPrefix(res.Content[i:], "\n... [search incomplete: "), "]\n")
		if len(got) > maxGrepIncompleteReasonBytes || !strings.HasSuffix(got, "...") {
			t.Errorf("reason len=%d, want <=%d ending in ...", len(got), maxGrepIncompleteReasonBytes)
		}
		if !strings.HasPrefix(res.Content, "f.txt:1:") {
			t.Error("matches should precede the trailer")
		}
	})

	t.Run("match-count notice kept", func(t *testing.T) {
		var many []tool.GrepMatch
		for i := 0; i < maxGrepMatches+5; i++ {
			many = append(many, tool.GrepMatch{Path: "f.txt", Line: i + 1, Text: "t"})
		}
		res := exec(t, GrepTool{}, grepCall(t), &grepStub{matches: many, err: budgetErr})
		if !strings.Contains(res.Content, "showing first 200 matches") ||
			!strings.HasSuffix(res.Content, "[search incomplete: "+budgetErr.Error()+"]\n") {
			t.Errorf("notice or trailer missing: tail = %q", res.Content[len(res.Content)-300:])
		}
	})
}

func TestGrepErrorsStayErrors(t *testing.T) {
	some := []tool.GrepMatch{{Path: "a.go", Line: 1, Text: "alpha"}}
	for _, tc := range []struct {
		name    string
		matches []tool.GrepMatch
		err     error
	}{
		{"no matches", nil, tool.ErrGrepBudgetExceeded},
		{"canceled", some, context.Canceled},
		{"deadline", some, context.DeadlineExceeded},
		{"wrapped canceled", some, fmt.Errorf("walk: %w", context.Canceled)},
		{"plain error with matches", some, errors.New("permission denied")},
		{"budget text without sentinel", some, errors.New(tool.ErrGrepBudgetExceeded.Error())},
		{"budget and canceled", some, fmt.Errorf("%w: %w", tool.ErrGrepBudgetExceeded, context.Canceled)},
		{"budget and deadline", some, fmt.Errorf("%w: %w", tool.ErrGrepBudgetExceeded, context.DeadlineExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := exec(t, GrepTool{}, grepCall(t), &grepStub{matches: tc.matches, err: tc.err})
			if !res.IsError || !strings.Contains(res.Content, tc.err.Error()) {
				t.Errorf("got IsError=%v content=%q, want error containing %q", res.IsError, res.Content, tc.err)
			}
			if strings.Contains(res.Content, "search incomplete") {
				t.Errorf("error result must not carry a partial trailer: %q", res.Content)
			}
		})
	}

	t.Run("oversized invalid error is bounded", func(t *testing.T) {
		err := fmt.Errorf("%w: %s", tool.ErrGrepBudgetExceeded, strings.Repeat("\xff€", 3000))
		res := exec(t, GrepTool{}, grepCall(t), &grepStub{err: err})
		if !res.IsError {
			t.Fatalf("expected error result, got %q", res.Content)
		}
		if !utf8.ValidString(res.Content) {
			t.Error("error content is not valid UTF-8")
		}
		got := strings.TrimPrefix(res.Content, "grep failed: ")
		if len(got) > maxGrepIncompleteReasonBytes || !strings.HasSuffix(got, "...") {
			t.Errorf("error len=%d, want <=%d ending in ...", len(got), maxGrepIncompleteReasonBytes)
		}
	})
}

// TestGrepDescriptionReachesCatalogSpecs checks the limits the model must know
// about arrive through the real catalog path.
func TestGrepDescriptionReachesCatalogSpecs(t *testing.T) {
	cat := tool.NewCatalog()
	if err := Register(cat); err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, s := range cat.Specs(session.ModeDefault) {
		if s.Name == "Grep" {
			desc = s.Description
		}
	}
	if desc == "" {
		t.Fatal("Grep missing from catalog specs")
	}
	for _, want := range []string{".git/", ".git/**", "1,024", "1 MiB", "safety budget", "search incomplete"} {
		if !strings.Contains(desc, want) {
			t.Errorf("Grep description does not mention %q", want)
		}
	}
}
