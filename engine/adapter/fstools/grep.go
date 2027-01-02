package fstools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

const (
	// maxGrepLineOutputBytes caps each rendered match line. It matches the
	// osfs cap so a line osfs already truncated is not marked a second time.
	maxGrepLineOutputBytes = 1024
	// grepLineTruncatedMarker ends a match line cut to maxGrepLineOutputBytes.
	grepLineTruncatedMarker = "... [line truncated]"
	// maxGrepIncompleteReasonBytes bounds workspace error text echoed to the model.
	maxGrepIncompleteReasonBytes = 2048
)

// grepDescription is the model-facing documentation for the Grep tool.
const grepDescription = `Search file contents for a regular expression and return matching lines with their file path and line number.

When to use:
- To find where a symbol, string, or pattern appears across the workspace.
- To locate the definition or usages of a function before reading or editing.

When NOT to use:
- To find files by name (use Glob) or to read a whole file (use Read).

Arguments:
- pattern (required): a regular expression (RE2 syntax) to match per line.
- path    (optional): a glob restricting which files are searched; empty means
  search all files except .git/ directories, which an explicit glob such as
  ".git/**" can still search. A leading "/" is stripped (the glob is
  root-relative, not an absolute path).

Example:
  {"pattern": "func New[A-Z]", "path": "internal/**/*.go"}

Limits:
- Returns at most 200 matches per call; beyond that the result is truncated with
  a marker — narrow the pattern or path. Matching lines are truncated at 1,024
  bytes. Binary files and lines over 1 MiB are skipped.
- Broad searches also have a safety budget. If one is hit, the matches found so
  far may be returned with a "search incomplete" note and a directory
  breakdown; narrow path and search again.`

// GrepTool searches file contents for a regular expression. It does not mutate
// state, so ReadOnly is true.
type GrepTool struct{}

// Compile-time assertion that GrepTool implements tool.Tool.
var _ tool.Tool = GrepTool{}

// grepArgs is the JSON argument shape for the Grep tool.
type grepArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

// Spec returns the model-facing specification of the Grep tool.
func (GrepTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{
		Name:        "Grep",
		Description: grepDescription,
		Schema: schema(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "description": "RE2 regular expression to match per line."},
    "path": {"type": "string", "description": "Optional glob restricting which files are searched (root-relative; a leading '/' is stripped)."}
  },
  "required": ["pattern"]
}`),
		// path is intentionally optional/absent from "required" — fine because the
		// openai adapter sends tools NON-STRICT (see bash.go's note); don't add it.
	}
}

// ReadOnly reports that Grep does not mutate state.
func (GrepTool) ReadOnly() bool { return true }

// Execute runs the search and returns capped, formatted matches.
func (GrepTool) Execute(ctx context.Context, in session.ToolCall, env tool.Environment) (session.ToolResult, error) {
	ws := env.Workspace()
	var args grepArgs
	if msg, ok := parseArgs(in, &args); !ok {
		return session.NewToolError(in.ID, msg), nil
	}
	if args.Pattern == "" {
		return session.NewToolError(in.ID, "the \"pattern\" argument is required"), nil
	}

	matches, err := ws.Grep(ctx, args.Pattern, args.Path)
	// Only matches with tool.ErrGrepBudgetExceeded are a partial result, and
	// cancellation or deadline still wins; see tool.Workspace.Grep.
	partial := errors.Is(err, tool.ErrGrepBudgetExceeded) && len(matches) > 0 &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	if err != nil && !partial {
		return session.NewToolError(in.ID, fmt.Sprintf("grep failed: %s", boundGrepReason(err.Error()))), nil
	}
	if len(matches) == 0 {
		return session.NewToolResult(in.ID, "no matches"), nil
	}

	truncated := false
	if len(matches) > maxGrepMatches {
		matches = matches[:maxGrepMatches]
		truncated = true
	}

	var b strings.Builder
	for _, m := range matches {
		fmt.Fprintf(&b, "%s:%d:%s\n", m.Path, m.Line, truncateGrepLine(m.Text))
	}
	var notice string
	if truncated {
		notice = fmt.Sprintf("... [output truncated: showing first %d matches; narrow the pattern or path]\n", maxGrepMatches)
	}
	if !partial {
		return session.NewToolResult(in.ID, truncateBytes(b.String()+notice)), nil
	}

	// Trim the matches, not the trailer, reserving room for the notice, trailer,
	// and the marker truncate appends.
	trailer := "\n... [search incomplete: " + boundGrepReason(err.Error()) + "]\n"
	budget := max(MaxOutputBytes-len(notice)-len(trailer)-len(TruncationMarker), 0)
	return session.NewToolResult(in.ID, truncate(b.String(), budget)+notice+trailer), nil
}

// truncateGrepLine caps a matched line at maxGrepLineOutputBytes on a rune
// boundary, leaving an already-capped line unchanged.
func truncateGrepLine(s string) string {
	if len(s) <= maxGrepLineOutputBytes {
		return s
	}
	return cutOnRune(s, maxGrepLineOutputBytes-len(grepLineTruncatedMarker)) + grepLineTruncatedMarker
}

// boundGrepReason makes a workspace error safe to echo to the model: valid
// UTF-8 and at most maxGrepIncompleteReasonBytes.
func boundGrepReason(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= maxGrepIncompleteReasonBytes {
		return s
	}
	return cutOnRune(s, maxGrepIncompleteReasonBytes-len("...")) + "..."
}
