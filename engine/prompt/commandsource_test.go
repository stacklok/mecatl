package prompt_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/prompt"
)

// mapCommandSource is an in-memory prompt.CommandSource over a fixed
// name → raw-template map, for the byte-parity tests.
type mapCommandSource struct {
	bodies map[string]string
	list   []prompt.Command
	err    error
}

func (m mapCommandSource) ListCommands(context.Context) ([]prompt.Command, error) {
	return m.list, m.err
}

func (m mapCommandSource) CommandBody(_ context.Context, name string) (string, bool, error) {
	if m.err != nil {
		return "", false, m.err
	}
	body, ok := m.bodies[name]
	return body, ok, nil
}

// TestSourceExpanderByteParityWithDirExpander pins the core contract: for the
// IDENTICAL raw template (frontmatter included) and the identical invocation,
// the SourceExpander's output is byte-for-byte the DirCommandExpander's — the
// shared parseCommand/stripFrontmatter/substitute path guarantees a template
// expands the same whichever backend serves it.
func TestSourceExpanderByteParityWithDirExpander(t *testing.T) {
	templates := map[string]string{
		// Frontmatter + $ARGUMENTS + positional refs (incl. out-of-range $3).
		"review": "---\ndescription: review a change\n---\nReview $1 then $2 (extra: $3).\nAll: $ARGUMENTS\nLiteral $HOME stays.",
		// No frontmatter, positional only.
		"fix": "Fix the bug in $1.",
		// Frontmatter with no closing delimiter (NOT valid frontmatter — kept).
		"odd": "---\nnot closed\nBody with $ARGUMENTS",
		// Placeholder-less template with trailing newline.
		"checklist": "---\ndescription: run checklist\n---\nRun the checklist.\n",
		// Empty body after frontmatter stripping.
		"empty": "---\ndescription: empty\n---\n",
	}
	invocations := []string{
		"/review foo.go bar.go",
		"  /review one",
		"/fix pkg/thing.go",
		"/odd a b c",
		"/review",
		"/review \"quoted  spaces\"\nsecond line",
		"/checklist focus on auth",
		"/checklist\nline one\nline two",
		"/checklist   \t\n",
		"/empty hello world",
	}

	ws := memfs.NewWorkspace("/proj")
	for name, body := range templates {
		writeFile(t, ws, ".mecatl/commands/"+name+".md", body)
	}
	dirExp := prompt.NewDirCommandExpander(ws)
	srcExp := prompt.NewSourceExpander(mapCommandSource{bodies: templates})

	for _, in := range invocations {
		fromDir, dirOK, dirErr := dirExp.Expand(context.Background(), in)
		fromSrc, srcOK, srcErr := srcExp.Expand(context.Background(), in)
		if dirErr != nil || srcErr != nil {
			t.Fatalf("Expand(%q) errs: dir=%v src=%v", in, dirErr, srcErr)
		}
		if dirOK != srcOK {
			t.Fatalf("Expand(%q) expanded: dir=%v src=%v", in, dirOK, srcOK)
		}
		if fromDir != fromSrc {
			t.Errorf("Expand(%q) diverged:\n dir: %q\n src: %q", in, fromDir, fromSrc)
		}
	}
}

// TestSourceExpanderPassThrough pins the two normal non-expansion outcomes:
// a non-command input and an unknown command name both return the input
// unchanged with expanded=false and NO error.
func TestSourceExpanderPassThrough(t *testing.T) {
	exp := prompt.NewSourceExpander(mapCommandSource{bodies: map[string]string{"known": "body"}})
	for _, in := range []string{"plain text", "/unknown-cmd args", "/", ""} {
		out, ok, err := exp.Expand(context.Background(), in)
		if err != nil {
			t.Fatalf("Expand(%q) err = %v, want nil", in, err)
		}
		if ok || out != in {
			t.Errorf("Expand(%q) = (%q, %v), want pass-through", in, out, ok)
		}
	}
}

// TestSourceExpanderBackendFault pins the error contract: a genuine backend
// fault on a COMMAND-shaped input surfaces as (input, false, err).
func TestSourceExpanderBackendFault(t *testing.T) {
	boom := errors.New("backend down")
	exp := prompt.NewSourceExpander(mapCommandSource{err: boom})
	out, ok, err := exp.Expand(context.Background(), "/cmd x")
	if !errors.Is(err, boom) {
		t.Fatalf("Expand err = %v, want the backend fault", err)
	}
	if ok || out != "/cmd x" {
		t.Errorf("Expand on fault = (%q, %v), want the unchanged input", out, ok)
	}
	// A NON-command input never consults the backend, so no error either.
	if _, ok, err := exp.Expand(context.Background(), "plain"); err != nil || ok {
		t.Errorf("non-command input must not consult the backend: ok=%v err=%v", ok, err)
	}
}

// TestSourceExpanderListPassthrough pins List as a pure passthrough of the
// source's live listing (the Workspace argument is ignored).
func TestSourceExpanderListPassthrough(t *testing.T) {
	want := []prompt.Command{
		{Name: "fix", Description: "fix a bug"},
		{Name: "review", Description: "review a change"},
	}
	exp := prompt.NewSourceExpander(mapCommandSource{list: want})
	got, err := exp.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
}

// TestValidCommandName pins the shared invocation-grammar validator against
// the exact rune set parseCommand accepts.
func TestValidCommandName(t *testing.T) {
	valid := []string{"review", "fix-1", "a_b.c", "X9"}
	invalid := []string{"", "has space", "slash/y", "uni±code", "tab\tx", "/lead"}
	for _, n := range valid {
		if !prompt.ValidCommandName(n) {
			t.Errorf("ValidCommandName(%q) = false, want true", n)
		}
	}
	for _, n := range invalid {
		if prompt.ValidCommandName(n) {
			t.Errorf("ValidCommandName(%q) = true, want false", n)
		}
	}
}

// postCommandSource implements both CommandSource and CommandPostExpansionSource
// for testing post-prefix isolation, truncation, and fallback argument ordering.
type postCommandSource struct {
	bodies map[string]string
	posts  map[string]string
}

func (postCommandSource) ListCommands(context.Context) ([]prompt.Command, error) {
	return nil, nil
}

func (p postCommandSource) CommandBody(_ context.Context, name string) (string, bool, error) {
	body, ok := p.bodies[name]
	return body, ok, nil
}

func (p postCommandSource) CommandBodyWithPost(_ context.Context, name string) (string, string, bool, error) {
	body, ok := p.bodies[name]
	if !ok {
		return "", "", false, nil
	}
	return body, p.posts[name], true, nil
}

// TestSourceExpanderPostExpansionFallbackArguments verifies that
// CommandPostExpansionSource preserves the post prefix before the body,
// appends fallback arguments after the body, and applies the 25,000-byte skill
// cap to post+body BEFORE appending fallback arguments so oversized skills
// never drop user input.
func TestSourceExpanderPostExpansionFallbackArguments(t *testing.T) {
	const truncationMarker = "\n... [output truncated: exceeded 25000 bytes]"
	post := "Bundled assets:\n- references/guide.md (12 bytes)\n\n" // 50 bytes (even)

	// Prefix with one ASCII byte so post + hugeBody puts 2-byte 'é' runes at odd
	// offsets; byte index 25,000 then lands on a continuation byte (0xA9),
	// forcing truncatePostExpansion's rune-safe backoff to cut at 24,999.
	hugeBody := "x" + strings.Repeat("é", 15_000) // 30,001 bytes (> 25,000)
	exactCapBody := strings.Repeat("a", 25_000-len(post))
	overCapBody := strings.Repeat("a", 25_001-len(post))

	src := postCommandSource{
		bodies: map[string]string{
			"handoff": "Follow the handoff playbook.\n",
			"exact":   exactCapBody,
			"over":    overCapBody,
			"huge":    hugeBody,
			"hugearg": "Header $ARGUMENTS\n" + hugeBody,
		},
		posts: map[string]string{
			"handoff": post,
			"exact":   post,
			"over":    post,
			"huge":    post,
			"hugearg": post,
		},
	}
	exp := prompt.NewSourceExpander(src)

	t.Run("within limit keeps post before body and ARGUMENTS after body", func(t *testing.T) {
		out, ok, err := exp.Expand(context.Background(), "/handoff resume")
		if err != nil || !ok {
			t.Fatalf("Expand = (%q, %v, %v)", out, ok, err)
		}
		want := post + "Follow the handoff playbook.\n\nARGUMENTS: resume"
		if out != want {
			t.Errorf("got %q, want %q", out, want)
		}
	})

	t.Run("no arguments or whitespace-only leaves post+body untouched", func(t *testing.T) {
		want := post + "Follow the handoff playbook.\n"
		for _, in := range []string{"/handoff", "/handoff   ", "/handoff\t\n"} {
			out, ok, err := exp.Expand(context.Background(), in)
			if err != nil || !ok {
				t.Fatalf("Expand(%q) = (%q, %v, %v)", in, out, ok, err)
			}
			if out != want {
				t.Errorf("Expand(%q) = %q, want %q", in, out, want)
			}
		}
	})

	t.Run("exact 25000-byte post+body is not truncated before appending ARGUMENTS", func(t *testing.T) {
		out, ok, err := exp.Expand(context.Background(), "/exact resume")
		if err != nil || !ok {
			t.Fatalf("Expand = (len=%d, %v, %v)", len(out), ok, err)
		}
		want := post + exactCapBody + "\n\nARGUMENTS: resume"
		if out != want {
			t.Errorf("exact-cap output mismatch: len=%d want=%d, hasMarker=%v", len(out), len(want), strings.Contains(out, truncationMarker))
		}
	})

	t.Run("25001-byte post+body truncates at 25000 bytes before appending ARGUMENTS", func(t *testing.T) {
		out, ok, err := exp.Expand(context.Background(), "/over resume")
		if err != nil || !ok {
			t.Fatalf("Expand = (len=%d, %v, %v)", len(out), ok, err)
		}
		want := post + exactCapBody + truncationMarker + "\n\nARGUMENTS: resume"
		if out != want {
			t.Errorf("over-cap output mismatch: len=%d want=%d", len(out), len(want))
		}
	})

	t.Run("oversized skill truncates post+body rune-safely first then appends ARGUMENTS", func(t *testing.T) {
		out, ok, err := exp.Expand(context.Background(), "/huge resume\nfocus on auth")
		if err != nil || !ok {
			t.Fatalf("Expand = (len=%d, %v, %v)", len(out), ok, err)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("truncated output is not valid UTF-8")
		}
		wantSuffix := truncationMarker + "\n\nARGUMENTS: resume\nfocus on auth"
		if !strings.HasSuffix(out, wantSuffix) {
			t.Errorf("output suffix mismatch: tail = %q, want suffix %q", out[max(0, len(out)-120):], wantSuffix)
		}
		prefix := strings.TrimSuffix(out, wantSuffix)
		if !strings.HasPrefix(prefix, post) {
			t.Errorf("truncated output missing post prefix")
		}
		if len(prefix) != 24_999 {
			t.Errorf("truncated prefix len = %d, want 24999 (backed off 1 byte from mid-rune cut at 25000)", len(prefix))
		}
	})

	t.Run("oversized skill with $ARGUMENTS does not append duplicate fallback", func(t *testing.T) {
		out, ok, err := exp.Expand(context.Background(), "/hugearg staging")
		if err != nil || !ok {
			t.Fatalf("Expand = (len=%d, %v, %v)", len(out), ok, err)
		}
		if !strings.Contains(out, "Header staging\n") {
			t.Errorf("expected $ARGUMENTS substitution in output")
		}
		if !strings.HasSuffix(out, truncationMarker) {
			t.Errorf("expected truncation marker at end with no duplicate fallback; tail = %q", out[max(0, len(out)-80):])
		}
		if strings.Contains(out, "\n\nARGUMENTS:") {
			t.Errorf("unexpected fallback ARGUMENTS block when $ARGUMENTS already consumed input")
		}
	})
}
