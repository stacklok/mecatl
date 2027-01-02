package osfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/tool"
)

func grepTestLimits(mod func(*grepLimits)) grepLimits {
	limits := defaultGrepLimits
	if mod != nil {
		mod(&limits)
	}
	return limits
}

func newGrepWorkspace(t *testing.T, files map[string][]byte) (*Workspace, string) {
	t.Helper()
	root := t.TempDir()
	writeGrepFixture(t, root, files)
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	return ws, root
}

// padTo appends newline-terminated filler lines until data is at least n bytes.
func padTo(data []byte, n int) []byte {
	for len(data) < n {
		data = append(data, strings.Repeat("f", 63)+"\n"...)
	}
	return data
}

func TestGrepSkipsBinaryWithoutChargingTextBudgets(t *testing.T) {
	ws, _ := newGrepWorkspace(t, map[string][]byte{
		"a-binary.bin": append([]byte("needle\x00"), bytes.Repeat([]byte("needle\n"), 100)...),
		"b-text.txt":   []byte("needle\n"),
	})
	limits := grepTestLimits(func(l *grepLimits) { l.files = 1; l.bytes = 7 })
	for _, glob := range []string{"", "**"} {
		got, err := ws.grepWithLimits(context.Background(), "needle", glob, limits)
		if err != nil {
			t.Fatalf("grep(%q): %v", glob, err)
		}
		if want := []tool.GrepMatch{{Path: "b-text.txt", Line: 1, Text: "needle"}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("grep(%q) = %#v, want %#v", glob, got, want)
		}
	}
}

func TestGrepLateNULDiscardsFileMatches(t *testing.T) {
	late := padTo([]byte("needle early\n"), 20<<10)
	late = append(late, "needle\x00late\n"...)
	late = padTo(late, 100<<10)
	ws, _ := newGrepWorkspace(t, map[string][]byte{
		"a-before.txt": []byte("needle before\n"),
		"b-late.txt":   late,
		"c-after.txt":  []byte("needle after\n"),
	})
	got, err := ws.Grep(context.Background(), "needle", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []tool.GrepMatch{
		{Path: "a-before.txt", Line: 1, Text: "needle before"},
		{Path: "c-after.txt", Line: 1, Text: "needle after"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Grep = %#v, want %#v", got, want)
	}
}

func TestGrepMatchLimitStopsBeforeTailChunks(t *testing.T) {
	// Place matches past the 8 KiB prefix so streaming hits grepMatchLimit,
	// with a trailing NUL in the same file (which would discard matches if read)
	// and a subsequent file that must never be reached.
	data := padTo(nil, grepSniffBytes+1024)
	data = append(data, bytes.Repeat([]byte("needle\n"), 300)...)
	data = padTo(data, 200<<10)
	data = append(data, 0)
	ws, _ := newGrepWorkspace(t, map[string][]byte{
		"a-many.txt":  data,
		"z-after.txt": []byte("needle after\n"),
	})
	for _, glob := range []string{"", "*.txt"} {
		got, err := ws.Grep(context.Background(), "needle", glob)
		if err != nil {
			t.Fatalf("Grep(%q): %v", glob, err)
		}
		if len(got) != grepMatchLimit || got[grepMatchLimit-1].Path != "a-many.txt" || got[grepMatchLimit-1].Text != "needle" {
			t.Fatalf("Grep(%q) returned %d matches (last %#v), want %d from a-many.txt", glob, len(got), got[len(got)-1], grepMatchLimit)
		}
	}
}

func TestGrepMidFileByteBudgetKeepsVerifiedMatches(t *testing.T) {
	data := padTo([]byte("needle one\n"), 30<<10)
	data = append(data, "needle two\n"...)
	data = padTo(data, 200<<10)
	data = append(data, "needle three\n"...)
	ws, root := newGrepWorkspace(t, map[string][]byte{"big/file.txt": data})
	limits := grepTestLimits(func(l *grepLimits) { l.bytes = grepSniffBytes + grepChunkBytes })
	got, err := ws.grepWithLimits(context.Background(), "needle", "", limits)
	if !errors.Is(err, tool.ErrGrepBudgetExceeded) {
		t.Fatalf("error = %v, want ErrGrepBudgetExceeded", err)
	}
	if len(got) != 2 || got[0].Text != "needle one" || got[1].Text != "needle two" {
		t.Fatalf("partial matches = %#v, want the two matches before the budget", got)
	}
	msg := err.Error()
	if !strings.Contains(msg, "(72 KiB text bytes); top directories: big/ (136 KiB text bytes)") {
		t.Fatalf("error = %q, want byte summary and big/ breakdown", msg)
	}
	if strings.Contains(msg, root) {
		t.Fatalf("error %q leaks the host root", msg)
	}
}

func TestGrepSkipsOverlongLines(t *testing.T) {
	long := bytes.Repeat([]byte("x"), maxGrepLineBytes+10)
	exact := append(bytes.Repeat([]byte("y"), maxGrepLineBytes-len("needle")), "needle"...)
	var data []byte
	data = append(data, long...)
	data = append(data, "needle hidden in the overlong line\n"...)
	data = append(data, "needle after\n"...)
	data = append(data, exact...)
	data = append(data, '\n')
	data = append(data, long...) // unterminated final overlong line
	data = append(data, "needle"...)
	ws, _ := newGrepWorkspace(t, map[string][]byte{"long.txt": data})
	wantExact := strings.Repeat("y", maxGrepMatchTextBytes-len(grepLineTruncatedMarker)) + grepLineTruncatedMarker
	for _, pattern := range []string{"needle", "(?i)needle"} {
		got, err := ws.Grep(context.Background(), pattern, "")
		if err != nil {
			t.Fatal(err)
		}
		want := []tool.GrepMatch{
			{Path: "long.txt", Line: 2, Text: "needle after"},
			{Path: "long.txt", Line: 3, Text: wantExact},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Grep(%q) = %#v, want %#v", pattern, got, want)
		}
	}
}

func TestGrepLinesAcrossChunkBoundaries(t *testing.T) {
	// A line and a multi-byte rune straddle the 8 KiB prefix boundary, CRLF is
	// split across the first 64 KiB chunk boundary, a line ends exactly on the
	// second, and the file ends in "\n".
	padExact := func(data []byte, n int) []byte {
		for len(data) < n {
			k := min(64, n-len(data))
			data = append(data, strings.Repeat("f", k-1)+"\n"...)
		}
		return data
	}
	data := padExact(nil, grepSniffBytes-1)
	data = append(data, "雪needle\r\n"...)
	data = padExact(data, grepSniffBytes+grepChunkBytes-1)
	data = append(data, "\r\n"...)
	data = padExact(data, grepSniffBytes+2*grepChunkBytes-len("needle edge\n"))
	data = append(data, "needle edge\n"...)
	data = append(data, "needle tail\n"...)
	files := map[string][]byte{"chunks.txt": data}
	ws, _ := newGrepWorkspace(t, files)

	for _, pattern := range []string{"needle", `\r$`, `^$`, "雪", `edge$`} {
		got, err := ws.Grep(context.Background(), pattern, "")
		if err != nil {
			t.Fatal(err)
		}
		want, _ := referenceGrep(pattern, files, func(string) bool { return true })
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("Grep(%q) = %#v, want %#v", pattern, got, want)
		}
	}
}

func TestGrepMatchTextTruncation(t *testing.T) {
	for name, line := range map[string]string{
		"two-byte":   strings.Repeat("é", 600),
		"three-byte": strings.Repeat("雪", 400),
		"four-byte":  strings.Repeat("🙂", 300),
		"invalid":    strings.Repeat("\xff", 2000),
		"mixed":      "a" + strings.Repeat("雪\xff", 400),
	} {
		t.Run(name, func(t *testing.T) {
			got := grepMatchText([]byte(line))
			if len(got) > maxGrepMatchTextBytes || !strings.HasSuffix(got, grepLineTruncatedMarker) {
				t.Fatalf("len = %d, suffix ok = %v", len(got), strings.HasSuffix(got, grepLineTruncatedMarker))
			}
			kept := strings.TrimSuffix(got, grepLineTruncatedMarker)
			if !strings.HasPrefix(line, kept) || len(kept) < maxGrepMatchTextBytes-len(grepLineTruncatedMarker)-utf8.UTFMax+1 {
				t.Fatalf("kept %d bytes, not a maximal prefix", len(kept))
			}
			if utf8.ValidString(line) && !utf8.ValidString(got) {
				t.Fatalf("truncation split a rune: %q", got[len(got)-30:])
			}
		})
	}
	if got := grepMatchText(bytes.Repeat([]byte("a"), maxGrepMatchTextBytes)); len(got) != maxGrepMatchTextBytes || strings.HasSuffix(got, grepLineTruncatedMarker) {
		t.Fatalf("a line of exactly the bound must be unchanged")
	}

	ws, _ := newGrepWorkspace(t, map[string][]byte{"u.txt": []byte(strings.Repeat("雪", 400) + " needle\n")})
	got, err := ws.Grep(context.Background(), "needle", "")
	if err != nil || len(got) != 1 || len(got[0].Text) > maxGrepMatchTextBytes || !utf8.ValidString(got[0].Text) {
		t.Fatalf("Grep = %#v, %v; want one bounded valid-UTF-8 match", got, err)
	}
}

func TestGrepSkipsGitDirectoriesOnlyWhenUnscoped(t *testing.T) {
	ws, _ := newGrepWorkspace(t, map[string][]byte{
		".git/config":         []byte("needle\n"),
		".github/ci.yml":      []byte("needle\n"),
		".scratch/notes.md":   []byte("needle\n"),
		"sub/.git/HEAD":       []byte("needle\n"),
		"sub/code.go":         []byte("needle\n"),
		"worktree/.git":       []byte("gitdir: needle\n"),
		"worktree/.gitignore": []byte("needle\n"),
	})
	paths := func(glob string) []string {
		t.Helper()
		got, err := ws.Grep(context.Background(), "needle", glob)
		if err != nil {
			t.Fatalf("Grep(%q): %v", glob, err)
		}
		var out []string
		for _, m := range got {
			out = append(out, m.Path)
		}
		return out
	}
	if got, want := paths(""), []string{".github/ci.yml", ".scratch/notes.md", "sub/code.go", "worktree/.git", "worktree/.gitignore"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unscoped = %v, want %v", got, want)
	}
	if got, want := paths(".git/**"), []string{".git/config"}; !reflect.DeepEqual(got, want) {
		t.Errorf(".git/** = %v, want %v", got, want)
	}
	if got, want := paths("**"), []string{".git/config", ".github/ci.yml", ".scratch/notes.md", "sub/.git/HEAD", "sub/code.go", "worktree/.git", "worktree/.gitignore"}; !reflect.DeepEqual(got, want) {
		t.Errorf("** = %v, want %v", got, want)
	}
}

func TestGrepBudgetErrors(t *testing.T) {
	fileTree := func(counts map[string]int) map[string][]byte {
		files := make(map[string][]byte)
		for dir, n := range counts {
			for i := range n {
				files[fmt.Sprintf("%s/f%03d.txt", dir, i)] = []byte("hit\n")
			}
		}
		return files
	}
	binaries := make(map[string][]byte)
	for i := range 50 {
		binaries[fmt.Sprintf("bins/b%03d.bin", i)] = []byte("hit\x00")
	}
	var floodDirs []string
	for i := range 50 {
		floodDirs = append(floodDirs, fmt.Sprintf("flood/d%03d", i))
	}
	nodeModules := map[string][]byte{"other/one.txt": []byte("hit\n"), "sdk/python/x.py": []byte("hit\n")}
	for i := range 20 {
		nodeModules[fmt.Sprintf("sdk/typescript/node_modules/pkg%d/f%d.js", i%10, i)] = []byte("hit\n")
	}

	tests := []struct {
		name        string
		files       map[string][]byte
		emptyDirs   []string
		glob        string
		limits      func(*grepLimits)
		wantSummary string
		wantTop     string
		wantMatches int
	}{
		{
			name:        "text files ranked top five",
			files:       fileTree(map[string]int{"a": 6, "b": 5, "c": 4, "d": 3, "e": 2, "f": 1}),
			limits:      func(l *grepLimits) { l.files = 20 },
			wantSummary: "20 text files",
			wantTop:     "a/ (6 text files), b/ (5 text files), c/ (4 text files), d/ (3 text files), e/ (2 text files)",
			wantMatches: 20,
		},
		{
			name:        "text files via glob with tie break",
			files:       fileTree(map[string]int{"m": 2, "k": 2}),
			glob:        "**/*.txt",
			limits:      func(l *grepLimits) { l.files = 3 },
			wantSummary: "3 text files",
			wantTop:     "k/ (2 text files), m/ (2 text files)",
			wantMatches: 3,
		},
		{
			name:        "text bytes",
			files:       fileTree(map[string]int{"a": 1, "b": 1, "c": 1}),
			limits:      func(l *grepLimits) { l.bytes = 10 },
			wantSummary: "10 text bytes",
			wantTop:     "a/ (4 text bytes), b/ (4 text bytes), c/ (4 text bytes)",
			wantMatches: 2,
		},
		{
			name:        "dominant child rollup",
			files:       nodeModules,
			limits:      func(l *grepLimits) { l.files = 12 },
			wantSummary: "12 text files",
			wantTop:     "sdk/typescript/node_modules/ (11 text files), other/ (1 text files)",
			wantMatches: 12,
		},
		{
			name:        "bucket cap folds into other",
			files:       fileTree(map[string]int{"a": 1, "b": 1, "c": 1, "d": 1}),
			limits:      func(l *grepLimits) { l.files = 3; l.dirBuckets = 2 },
			wantSummary: "3 text files",
			wantTop:     "(other) (3 text files), a/ (1 text files)",
			wantMatches: 3,
		},
		{
			name:        "empty directory flood",
			emptyDirs:   floodDirs,
			limits:      func(l *grepLimits) { l.visitedEntries = 30 },
			wantSummary: "30 visited entries",
			wantTop:     "flood/ (29 visited entries), ./ (2 visited entries)",
		},
		{
			name:        "binary flood",
			files:       binaries,
			limits:      func(l *grepLimits) { l.visitedEntries = 30; l.files = 1 },
			wantSummary: "30 visited entries",
			wantTop:     "bins/ (29 visited entries), ./ (2 visited entries)",
		},
		{
			name:        "non-matching glob flood",
			files:       fileTree(map[string]int{"many": 50}),
			glob:        "**/*.nomatch",
			limits:      func(l *grepLimits) { l.visitedEntries = 30 },
			wantSummary: "30 visited entries",
			wantTop:     "many/ (50 visited entries), ./ (1 visited entries)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws, root := newGrepWorkspace(t, tc.files)
			for _, dir := range tc.emptyDirs {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ws.grepWithLimits(context.Background(), "hit", tc.glob, grepTestLimits(tc.limits))
			if !errors.Is(err, tool.ErrGrepBudgetExceeded) {
				t.Fatalf("error = %v, want ErrGrepBudgetExceeded", err)
			}
			want := fmt.Sprintf("grep search exceeds the workspace safety budget (%s); top directories: %s; narrow the path (for example, internal/**/*.go)", tc.wantSummary, tc.wantTop)
			if err.Error() != want {
				t.Fatalf("error =\n  %s\nwant\n  %s", err, want)
			}
			if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), filepath.Dir(root)) {
				t.Fatalf("error leaks the host root: %s", err)
			}
			if len(got) != tc.wantMatches {
				t.Fatalf("partial matches = %d, want %d", len(got), tc.wantMatches)
			}
		})
	}
}

func TestGrepBudgetCountsDeepDirectoriesAtDepthFour(t *testing.T) {
	ws, _ := newGrepWorkspace(t, map[string][]byte{
		"a/b/c/d/e/f/one.txt": []byte("hit\n"),
		"a/b/c/d/e/g/two.txt": []byte("hit\n"),
		"a/b/c/d/three.txt":   []byte("hit\n"),
	})
	_, err := ws.grepWithLimits(context.Background(), "hit", "", grepTestLimits(func(l *grepLimits) { l.files = 2 }))
	if err == nil || !strings.Contains(err.Error(), "top directories: a/b/c/d/ (3 text files);") {
		t.Fatalf("error = %v, want depth-4 rollup", err)
	}
}

func TestGrepCancellationDiscardsPartialMatches(t *testing.T) {
	var files = map[string][]byte{}
	for i := range 20 {
		files[fmt.Sprintf("f%02d.txt", i)] = []byte("hit\n")
	}
	ws, _ := newGrepWorkspace(t, files)

	ctx := &grepCountingCancelContext{Context: context.Background(), cancelAt: 40}
	got, err := ws.grepWithLimits(ctx, "hit", "", defaultGrepLimits)
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("grep = %d matches, %v; want nil, context.Canceled", len(got), err)
	}

	deadline, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	got, err = ws.grepWithLimits(deadline, "hit", "*.txt", defaultGrepLimits)
	if !errors.Is(err, context.DeadlineExceeded) || got != nil {
		t.Fatalf("grep = %d matches, %v; want nil, context.DeadlineExceeded", len(got), err)
	}
}

func TestGrepRelaxedReadsStayConfined(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	outside := filepath.Join(parent, "outside")
	writeGrepFixture(t, parent, map[string][]byte{"root/in.txt": []byte("needle\n"), "outside/secret.txt": []byte("needle\n")})
	ws, err := NewWorkspace(root, WithRelaxedReads())
	if err != nil {
		t.Fatal(err)
	}
	for _, glob := range []string{filepath.ToSlash(outside) + "/*.txt", "../outside/*.txt", "**"} {
		got, err := ws.Grep(context.Background(), "needle", glob)
		if err != nil {
			t.Fatalf("Grep(%q): %v", glob, err)
		}
		for _, m := range got {
			if m.Path != "in.txt" {
				t.Fatalf("Grep(%q) escaped the root: %#v", glob, got)
			}
		}
	}
}
