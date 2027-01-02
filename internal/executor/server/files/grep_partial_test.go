package files_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/tool"
	filesconformance "github.com/stacklok/mecatl/internal/executor/conformance/files"
	"github.com/stacklok/mecatl/internal/executor/server/files"
)

var errBudget = fmt.Errorf("%w; top directories: vendor/ (9 files)", tool.ErrGrepBudgetExceeded)

// emptyBudgetError is a budget error whose text is empty.
type emptyBudgetError struct{}

func (emptyBudgetError) Error() string { return "" }
func (emptyBudgetError) Unwrap() error { return tool.ErrGrepBudgetExceeded }

// grepStub returns canned Grep results over an otherwise working workspace.
type grepStub struct {
	*memfs.Workspace
	matches []tool.GrepMatch
	err     error
}

func (g *grepStub) Grep(context.Context, string, string) ([]tool.GrepMatch, error) {
	return g.matches, g.err
}

func grepThrough(
	t *testing.T,
	ws *grepStub,
	req *executorv1.GrepRequest,
	opts ...files.Option,
) (*executorv1.GrepResponse, error) {
	t.Helper()
	ws.Workspace = memfs.NewWorkspace(root)
	srv := newServer(t, ws, opts...)
	client := executorv1.NewFileServiceClient(filesconformance.NewClient(t, srv))
	return client.Grep(t.Context(), req)
}

func someMatches(n int) []tool.GrepMatch {
	out := make([]tool.GrepMatch, n)
	for i := range out {
		out[i] = tool.GrepMatch{Path: "a.go", Line: i + 1, Text: "needle"}
	}
	return out
}

func TestGrepPartialResultOnLimitError(t *testing.T) {
	req := &executorv1.GrepRequest{Pattern: "needle", AllowPartialResults: true}

	t.Run("matches with opt-in return a partial response", func(t *testing.T) {
		wrapped := fmt.Errorf("walk: %w", errBudget)
		resp, err := grepThrough(t, &grepStub{matches: someMatches(3), err: wrapped}, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.GetMatches()) != 3 || resp.GetMatches()[2].GetLine() != 3 {
			t.Errorf("matches = %v", resp.GetMatches())
		}
		if resp.GetIncompleteReason() != wrapped.Error() {
			t.Errorf("incomplete_reason = %q, want %q", resp.GetIncompleteReason(), wrapped)
		}
	})

	t.Run("opt-in without matches returns an empty incomplete response", func(t *testing.T) {
		resp, err := grepThrough(t, &grepStub{err: errBudget}, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.GetMatches()) != 0 {
			t.Errorf("matches = %v, want none", resp.GetMatches())
		}
		if resp.GetIncompleteReason() != errBudget.Error() {
			t.Errorf("incomplete_reason = %q, want %q", resp.GetIncompleteReason(), errBudget)
		}
	})

	t.Run("reason is bounded and valid UTF-8", func(t *testing.T) {
		long := fmt.Errorf("%w: %s", errBudget, strings.Repeat("\xff€", 3000))
		resp, err := grepThrough(t, &grepStub{matches: someMatches(1), err: long}, req)
		if err != nil {
			t.Fatal(err)
		}
		reason := resp.GetIncompleteReason()
		if len(reason) > 2048 || !utf8.ValidString(reason) || !strings.HasSuffix(reason, "...") {
			t.Errorf("reason len=%d valid=%v tail=%q", len(reason), utf8.ValidString(reason), reason[len(reason)-8:])
		}
	})

	t.Run("a multi-byte rune is never split", func(t *testing.T) {
		for pad := 0; pad < 4; pad++ {
			msg := strings.Repeat("a", 2040+pad) + strings.Repeat("😀", 10)
			err := fmt.Errorf("%w: %s", errBudget, msg)
			resp, gerr := grepThrough(t, &grepStub{matches: someMatches(1), err: err}, req)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if r := resp.GetIncompleteReason(); len(r) > 2048 || !utf8.ValidString(r) {
				t.Fatalf("pad %d: len=%d valid=%v", pad, len(r), utf8.ValidString(r))
			}
		}
	})

	t.Run("empty error text falls back to a non-empty reason", func(t *testing.T) {
		resp, err := grepThrough(t, &grepStub{matches: someMatches(1), err: emptyBudgetError{}}, req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetIncompleteReason() == "" {
			t.Error("a limit error produced a response that looks complete")
		}
	})

	t.Run("max_results still applies", func(t *testing.T) {
		capped := &executorv1.GrepRequest{Pattern: "needle", AllowPartialResults: true, MaxResults: 2}
		_, err := grepThrough(t, &grepStub{matches: someMatches(3), err: errBudget}, capped)
		wantReason(t, err, codes.ResourceExhausted, limitExceeded)
		_, err = grepThrough(t, &grepStub{matches: someMatches(3), err: errBudget}, req,
			files.WithMaxResults(2))
		wantReason(t, err, codes.ResourceExhausted, limitExceeded)
	})
}

func TestGrepLimitErrorFailsWithoutPartialResults(t *testing.T) {
	for name, matches := range map[string][]tool.GrepMatch{
		"old client with matches":   someMatches(3),
		"old client and no matches": nil,
	} {
		t.Run(name, func(t *testing.T) {
			req := &executorv1.GrepRequest{Pattern: "needle"}
			resp, err := grepThrough(t, &grepStub{matches: matches, err: errBudget}, req)
			wantReason(t, err, codes.ResourceExhausted, limitExceeded)
			if resp != nil {
				t.Errorf("response = %v, want none", resp)
			}
			if got := status.Convert(err).Message(); got != errBudget.Error() {
				t.Errorf("message = %q, want %q", got, errBudget.Error())
			}
		})
	}

	t.Run("status message is bounded", func(t *testing.T) {
		long := fmt.Errorf("%w: %s", errBudget, strings.Repeat("\xff€", 3000))
		_, err := grepThrough(t, &grepStub{err: long}, &executorv1.GrepRequest{Pattern: "x"})
		wantReason(t, err, codes.ResourceExhausted, limitExceeded)
		msg := status.Convert(err).Message()
		if len(msg) > 2048 || !utf8.ValidString(msg) {
			t.Errorf("message len=%d valid=%v", len(msg), utf8.ValidString(msg))
		}
	})

	t.Run("empty error text has a non-empty message", func(t *testing.T) {
		_, err := grepThrough(t, &grepStub{err: emptyBudgetError{}}, &executorv1.GrepRequest{Pattern: "x"})
		wantReason(t, err, codes.ResourceExhausted, limitExceeded)
		if status.Convert(err).Message() == "" {
			t.Error("empty status message")
		}
	})
}

func TestGrepNeverReportsPartialResultsForOtherErrors(t *testing.T) {
	req := &executorv1.GrepRequest{Pattern: "needle", AllowPartialResults: true}
	for name, tc := range map[string]struct {
		err  error
		code codes.Code
		msg  string
	}{
		"canceled":       {context.Canceled, codes.Canceled, ""},
		"deadline":       {context.DeadlineExceeded, codes.DeadlineExceeded, ""},
		"canceled limit": {fmt.Errorf("%w: %w", tool.ErrGrepBudgetExceeded, context.Canceled), codes.Canceled, ""},
		"untyped":        {errors.New("open /host/secret/path: boom"), codes.Internal, "file operation failed"},
		"untyped near":   {errors.New(tool.ErrGrepBudgetExceeded.Error()), codes.Internal, "file operation failed"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := grepThrough(t, &grepStub{matches: someMatches(2), err: tc.err}, req)
			if resp != nil || status.Code(err) != tc.code {
				t.Fatalf("resp = %v, err = %v, want code %v", resp, err, tc.code)
			}
			if tc.msg != "" && status.Convert(err).Message() != tc.msg {
				t.Errorf("message = %q, want %q", status.Convert(err).Message(), tc.msg)
			}
			if filesconformance.Reason(err) == limitExceeded {
				t.Errorf("error reported as a limit: %v", err)
			}
		})
	}
}
