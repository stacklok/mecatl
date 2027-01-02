package client_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/engine/adapter/fstools"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/osfs"
	"github.com/stacklok/mecatl/internal/executor/client"
	filesconformance "github.com/stacklok/mecatl/internal/executor/conformance/files"
	filesserver "github.com/stacklok/mecatl/internal/executor/server/files"
)

var errGrepBudget = fmt.Errorf(
	"%w (50000 text files); top directories: vendor/ (49000 files); narrow the path", tool.ErrGrepBudgetExceeded)

// budgetWorkspace returns canned Grep results over an otherwise working workspace.
type budgetWorkspace struct {
	*memfs.Workspace
	matches []tool.GrepMatch
	err     error
}

func (b *budgetWorkspace) Grep(context.Context, string, string) ([]tool.GrepMatch, error) {
	return b.matches, b.err
}

// recordingFiles records the Grep requests it serves.
type recordingFiles struct {
	executorv1.FileServiceServer
	mu   sync.Mutex
	reqs []*executorv1.GrepRequest
}

func (r *recordingFiles) Grep(
	ctx context.Context,
	req *executorv1.GrepRequest,
) (*executorv1.GrepResponse, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, proto.CloneOf(req))
	r.mu.Unlock()
	return r.FileServiceServer.Grep(ctx, req)
}

// grepFixture serves ws through a files.Server and records its Grep requests.
func grepFixture(t *testing.T, ws filesserver.Workspace) (*client.Workspace, *recordingFiles) {
	t.Helper()
	srv, err := filesserver.New(ws, filesserver.WithPathEscapeErrors(memfs.ErrPathEscape))
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingFiles{FileServiceServer: srv}
	conn := filesconformance.NewClient(t, rec)
	return filesconformance.NewWorkspace(conn, root), rec
}

func runGrepTool(t *testing.T, ws tool.Workspace, pattern string) session.ToolResult {
	t.Helper()
	env := tool.MustEnvironment(
		session.EnvironmentRef{Kind: session.EnvKindMem, ID: "test"}, ws, memledger.New(), nil)
	raw := fmt.Sprintf(`{"pattern":%q}`, pattern)
	res, err := fstools.GrepTool{}.Execute(
		t.Context(), session.NewToolCall("id", "Grep", []byte(raw)), env)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestGrepRequestsPartialResults(t *testing.T) {
	ws, rec := grepFixture(t, &budgetWorkspace{Workspace: memfs.NewWorkspace(root)})
	if _, err := ws.Grep(t.Context(), "x", "*.go"); err != nil {
		t.Fatal(err)
	}
	if len(rec.reqs) != 1 || !rec.reqs[0].GetAllowPartialResults() {
		t.Fatalf("requests = %v, want one with allow_partial_results", rec.reqs)
	}
}

func TestGrepReturnsPartialMatchesWithTheIncompleteReason(t *testing.T) {
	matches := []tool.GrepMatch{{Path: "a.go", Line: 3, Text: "alpha"}, {Path: "b.go", Line: 4, Text: "beta"}}
	ws, _ := grepFixture(t, &budgetWorkspace{
		Workspace: memfs.NewWorkspace(root), matches: matches, err: errGrepBudget,
	})
	got, err := ws.Grep(t.Context(), "x", "")
	wantBudgetError(t, err)
	if len(got) != 2 || got[0] != matches[0] || got[1] != matches[1] {
		t.Fatalf("matches = %v, want %v", got, matches)
	}
}

func TestGrepReturnsNoMatchesWithTheIncompleteReason(t *testing.T) {
	ws, _ := grepFixture(t, &budgetWorkspace{Workspace: memfs.NewWorkspace(root), err: errGrepBudget})
	got, err := ws.Grep(t.Context(), "x", "")
	wantBudgetError(t, err)
	if len(got) != 0 {
		t.Fatalf("matches = %v, want none", got)
	}
}

func wantBudgetError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, tool.ErrGrepBudgetExceeded) {
		t.Fatalf("err = %v, want tool.ErrGrepBudgetExceeded", err)
	}
	if err.Error() != errGrepBudget.Error() {
		t.Errorf("err = %q, want the incomplete reason %q verbatim", err, errGrepBudget)
	}
	if status.Code(err) != codes.Unknown {
		t.Errorf("budget error carries a gRPC status: %v", err)
	}
}

func TestGrepToolRendersPartialAndEmptyLimitResults(t *testing.T) {
	t.Run("partial matches end with the incomplete trailer", func(t *testing.T) {
		ws, _ := grepFixture(t, &budgetWorkspace{
			Workspace: memfs.NewWorkspace(root),
			matches:   []tool.GrepMatch{{Path: "a.go", Line: 3, Text: "alpha"}},
			err:       errGrepBudget,
		})
		res := runGrepTool(t, ws, "alpha")
		want := "a.go:3:alpha\n\n... [search incomplete: " + errGrepBudget.Error() + "]\n"
		if res.IsError || res.Content != want {
			t.Fatalf("result = %+v, want %q", res, want)
		}
	})

	t.Run("no matches is an error with the directory breakdown", func(t *testing.T) {
		ws, _ := grepFixture(t, &budgetWorkspace{Workspace: memfs.NewWorkspace(root), err: errGrepBudget})
		res := runGrepTool(t, ws, "alpha")
		if !res.IsError || !strings.Contains(res.Content, "top directories: vendor/ (49000 files)") ||
			strings.Contains(res.Content, "search incomplete") {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestGrepOverOSFSWithLongMinifiedLinesStaysWithinMessageLimit(t *testing.T) {
	dir := t.TempDir()
	ows, err := osfs.NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 300 matching lines of 64 KiB each would be 19 MiB if sent whole, over the
	// 8 MiB message limit; osfs caps the match count and each match's text.
	line := "needle" + strings.Repeat("x", 64<<10) + "\n"
	for i := range 3 {
		data := strings.Repeat(line, 100)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("min%d.js", i)), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := filesserver.New(ows,
		filesserver.WithMaxResults(kubernetes.MaxListEntries),
		filesserver.WithPathEscapeErrors(osfs.ErrPathEscape),
	)
	if err != nil {
		t.Fatal(err)
	}
	conn := filesconformance.NewClient(t, srv)
	ws := client.NewWorkspace(conn, dir, nil)

	matches, err := ws.Grep(t.Context(), "needle", "")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if len(matches) < 200 {
		t.Fatalf("got %d matches, want at least 200", len(matches))
	}
	resp := &executorv1.GrepResponse{}
	for _, m := range matches {
		resp.Matches = append(resp.Matches, &executorv1.GrepMatch{Path: m.Path, Line: int32(m.Line), Text: m.Text}) //nolint:gosec // test line numbers fit.
	}
	if size := proto.Size(resp); size > kubernetes.MaxMessageBytes/8 {
		t.Errorf("response is %d bytes, want far below the %d-byte message limit", size, kubernetes.MaxMessageBytes)
	}
	res := runGrepTool(t, ws, "needle")
	if res.IsError || !strings.Contains(res.Content, "min0.js:1:needle") {
		t.Fatalf("GrepTool result = %.200q (error %v)", res.Content, res.IsError)
	}
}
