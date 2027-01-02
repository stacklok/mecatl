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

// grepFakeClock is a deterministic grepLimits.now. Every call advances time by
// step; the call numbered jumpAt (1-based, the search's start is call 1)
// additionally advances it by jump. Call numbers are pinned by the comments in
// each test, so a reordered checkpoint shows up as a failing test.
type grepFakeClock struct {
	t      time.Time
	calls  int
	step   time.Duration
	jumpAt int
	jump   time.Duration
}

func (c *grepFakeClock) now() time.Time {
	c.calls++
	c.t = c.t.Add(c.step)
	if c.calls == c.jumpAt {
		c.t = c.t.Add(c.jump)
	}
	return c.t
}

func (c *grepFakeClock) limits(mod func(*grepLimits)) grepLimits {
	return grepTestLimits(func(l *grepLimits) {
		l.now = c.now
		if mod != nil {
			mod(l)
		}
	})
}

func TestFormatGrepDuration(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "30s"},
		{time.Second, "1s"},
		{24100 * time.Millisecond, "24.1s"},
		{1500 * time.Millisecond, "1.5s"},
		{450 * time.Millisecond, "450ms"},
		{time.Millisecond, "1ms"},
		{999 * time.Microsecond, "999µs"},
		{0, "0s"},
	} {
		if got := formatGrepDuration(tc.d); got != tc.want {
			t.Errorf("formatGrepDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestGrepDurationBudgetErrors(t *testing.T) {
	// A one-second step per clock call means directory elapsed time equals the
	// number of checkpoints attributed to it. Unscoped, each single-line file
	// costs a visit, a scan entry, a post-sniff check, and the EOF record.
	files := map[string][]byte{
		"adeep/a/b/c/d/e/f.txt": []byte("hit\n"),
		"other/one.txt":         []byte("hit\n"),
	}
	for i := range 6 {
		files[fmt.Sprintf("sdk/ts/node_modules/pkg/f%d.txt", i)] = []byte("hit\n")
	}
	tests := []struct {
		name        string
		glob        string
		limits      func(*grepLimits)
		wantSummary string
		wantTop     string
		wantMatches int
	}{
		{
			name:        "unscoped ranks directories with depth-4 and dominant-child rollup",
			limits:      func(l *grepLimits) { l.duration = 30 * time.Second },
			wantSummary: "30s",
			wantTop:     "sdk/ts/node_modules/pkg/ (10s), adeep/a/b/c/ (6s), ./ (4s), other/ (4s)",
			wantMatches: 4,
		},
		{
			name:        "glob",
			glob:        "**/*.txt",
			limits:      func(l *grepLimits) { l.duration = 20 * time.Second },
			wantSummary: "20s",
			wantTop:     "adeep/a/b/c/ (9s), other/ (3s), ./ (2s)",
			wantMatches: 1,
		},
		{
			name:        "bucket cap folds into other",
			limits:      func(l *grepLimits) { l.duration = 20 * time.Second; l.dirBuckets = 2 },
			wantSummary: "20s",
			wantTop:     "(other) (15s), ./ (4s), adeep/ (1s)",
			wantMatches: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws, root := newGrepWorkspace(t, files)
			clock := &grepFakeClock{t: time.Unix(1_000_000, 0), step: time.Second}
			got, err := ws.grepWithLimits(context.Background(), "hit", tc.glob, clock.limits(tc.limits))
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

func TestGrepDurationBudgetMidFile(t *testing.T) {
	data := padTo([]byte("needle one\n"), 30<<10)
	data = append(data, "needle two\n"...)
	data = padTo(data, 200<<10)
	data = append(data, "needle three\n"...)
	ws, _ := newGrepWorkspace(t, map[string][]byte{"big/file.txt": data})

	// Unscoped clock calls: 1 start, 2 visit ".", 3 visit "big", 4 visit the
	// file, 5 scan entry, 6 after the sniff read. streamChunks then checks at the
	// top of each read (7, 9, ...) and after each read before feeding (8, 10, ...).
	// "needle two" sits in the first chunk, past the 8 KiB prefix.
	for _, tc := range []struct {
		name   string
		jumpAt int
		want   []string
	}{
		{"before the second read", 9, []string{"needle one", "needle two"}},
		{"after the first read, before feeding it", 8, []string{"needle one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: tc.jumpAt, jump: time.Minute}
			got, err := ws.grepWithLimits(context.Background(), "needle", "", clock.limits(nil))
			if !errors.Is(err, tool.ErrGrepBudgetExceeded) || !strings.Contains(err.Error(), "(30s); top directories: big/ (60s)") {
				t.Fatalf("error = %v, want duration budget naming big/", err)
			}
			var texts []string
			for _, m := range got {
				texts = append(texts, m.Text)
			}
			if !reflect.DeepEqual(texts, tc.want) {
				t.Fatalf("partial matches = %v, want %v", texts, tc.want)
			}
		})
	}
}

func TestGrepDurationBudgetInsideOneChunk(t *testing.T) {
	var data []byte
	data = append(data, bytes.Repeat([]byte("miss\n"), 254)...)
	data = append(data, "hit 255\nhit 256\nhit 257\n"...)
	data = append(data, bytes.Repeat([]byte("miss\n"), 300)...)
	ws, _ := newGrepWorkspace(t, map[string][]byte{"lines.txt": data})
	// Calls: 1 start, 2 visit ".", 3 visit the file, 4 scan entry, 5 after the
	// sniff read; 6 is the line-256 check inside the prefix (EOF fast path).
	// "(?i)hit" has no literal prefix, so every line reaches match.
	clock := &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 6, jump: time.Minute}
	got, err := ws.grepWithLimits(context.Background(), "(?i)hit", "", clock.limits(nil))
	wantErr := "grep search exceeds the workspace safety budget (30s); top directories: ./ (60s); narrow the path (for example, internal/**/*.go)"
	if !errors.Is(err, tool.ErrGrepBudgetExceeded) || err.Error() != wantErr {
		t.Fatalf("error = %v, want %q", err, wantErr)
	}
	want := []tool.GrepMatch{{Path: "lines.txt", Line: 255, Text: "hit 255"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("partial matches = %#v, want %#v", got, want)
	}
}

func TestGrepDurationBudgetBoundsSlowBinarySniff(t *testing.T) {
	ws, _ := newGrepWorkspace(t, map[string][]byte{"bins/x.bin": []byte("hit\x00")})
	// Calls: 1 start, 2 visit ".", 3 visit "bins", 4 visit the file, 5 scan
	// entry, 6 after the sniff read. The binary is skipped uncharged (files and
	// bytes budgets of 1 never trip), so only the clock can stop the search.
	clock := &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 6, jump: 45 * time.Second}
	got, err := ws.grepWithLimits(context.Background(), "hit", "", clock.limits(func(l *grepLimits) { l.files = 1; l.bytes = 1 }))
	want := "grep search exceeds the workspace safety budget (30s); top directories: bins/ (45s); narrow the path (for example, internal/**/*.go)"
	if !errors.Is(err, tool.ErrGrepBudgetExceeded) || err.Error() != want || len(got) != 0 {
		t.Fatalf("grep = %#v, %v; want no matches and %q", got, err, want)
	}
}

func TestGrepDurationBudgetLateNULDiscardsAndStops(t *testing.T) {
	late := padTo([]byte("needle early\n"), 20<<10)
	late = append(late, "needle\x00late\n"...)
	lateData := padTo(late, 100<<10)
	// Test both when more files remain and when the late-NUL file is last, so
	// stopping directly on the late-NUL read is pinned rather than delegated to
	// a later walk checkpoint.
	for _, tc := range []struct {
		name  string
		files map[string][]byte
	}{
		{
			name: "with following file",
			files: map[string][]byte{
				"a-before.txt": []byte("needle before\n"),
				"b-late.txt":   lateData,
				"c-after.txt":  []byte("needle after\n"),
			},
		},
		{
			name: "as final file",
			files: map[string][]byte{
				"a-before.txt": []byte("needle before\n"),
				"b-late.txt":   lateData,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, _ := newGrepWorkspace(t, tc.files)
			// Calls: 1 start, 2 visit ".", 3-6 a-before.txt (visit, scan entry,
			// sniff, EOF record), 7 visit b-late.txt, 8 scan entry, 9 sniff, 10
			// top of the read loop, 11 after the NUL chunk is read.
			clock := &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 11, jump: time.Minute}
			got, err := ws.grepWithLimits(context.Background(), "needle", "", clock.limits(nil))
			if !errors.Is(err, tool.ErrGrepBudgetExceeded) {
				t.Fatalf("error = %v, want ErrGrepBudgetExceeded", err)
			}
			if want := []tool.GrepMatch{{Path: "a-before.txt", Line: 1, Text: "needle before"}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("partial matches = %#v, want %#v", got, want)
			}
		})
	}
}

func TestGrepDurationCrossedAfterFinalEOFIsComplete(t *testing.T) {
	// Small-file (scan EOF) path:
	// Calls: 1 start, 2 visit ".", 3 visit a.txt, 4 scan entry, 5 after the
	// sniff read, 6 the EOF record that crosses the budget.
	t.Run("small file", func(t *testing.T) {
		files := map[string][]byte{"a.txt": []byte("hit\n")}
		ws, _ := newGrepWorkspace(t, files)
		clock := &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 6, jump: time.Minute}
		got, err := ws.grepWithLimits(context.Background(), "(?i)hit", "", clock.limits(nil))
		if err != nil || len(got) != 1 || clock.calls != 6 {
			t.Fatalf("grep = %#v, %v (%d calls); want 1 match, nil error, 6 calls", got, err, clock.calls)
		}

		// The same overrun is reported by the next entry when more work remains.
		files["b.txt"] = []byte("hit\n")
		ws, _ = newGrepWorkspace(t, files)
		clock = &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 6, jump: time.Minute}
		got, err = ws.grepWithLimits(context.Background(), "(?i)hit", "", clock.limits(nil))
		if !errors.Is(err, tool.ErrGrepBudgetExceeded) || len(got) != 1 {
			t.Fatalf("grep = %#v, %v; want a.txt's match and ErrGrepBudgetExceeded", got, err)
		}
	})

	// Multi-chunk (streamChunks EOF) path: 9 KiB file with 1 KiB lines (< 256
	// lines, > 8 KiB sniff). Calls: 1 start, 2 visit ".", 3 visit "big", 4 visit
	// big/a.txt, 5 scan entry, 6 after sniff, 7 streamChunks iter 1 top, 8 post-
	// read (1 KiB), 9 streamChunks iter 2 top (reads 0, io.EOF), 10 EOF record.
	t.Run("streaming file", func(t *testing.T) {
		line := strings.Repeat("f", 1023) + "\n"
		bigData := append([]byte("hit\n"), bytes.Repeat([]byte(line), 9)...)
		files := map[string][]byte{"big/a.txt": bigData}
		ws, _ := newGrepWorkspace(t, files)
		clock := &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 10, jump: time.Minute}
		got, err := ws.grepWithLimits(context.Background(), "(?i)hit", "", clock.limits(nil))
		if err != nil || len(got) != 1 || clock.calls != 10 {
			t.Fatalf("grep = %#v, %v (%d calls); want 1 match, nil error, 10 calls", got, err, clock.calls)
		}

		files["z/b.txt"] = []byte("hit\n")
		ws, _ = newGrepWorkspace(t, files)
		clock = &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 10, jump: time.Minute}
		got, err = ws.grepWithLimits(context.Background(), "(?i)hit", "", clock.limits(nil))
		wantErr := "grep search exceeds the workspace safety budget (30s); top directories: big/ (60s); narrow the path (for example, internal/**/*.go)"
		if !errors.Is(err, tool.ErrGrepBudgetExceeded) || err.Error() != wantErr || len(got) != 1 {
			t.Fatalf("grep = %#v, %v; want 1 match and %q", got, err, wantErr)
		}
	})
}

func TestGrepContextWinsOverDurationBudget(t *testing.T) {
	ws, _ := newGrepWorkspace(t, map[string][]byte{"a.txt": []byte("hit\n")})
	newClock := func() *grepFakeClock {
		// Time is already past the budget at the first walk checkpoint (call 2).
		return &grepFakeClock{t: time.Unix(1_000_000, 0), jumpAt: 2, jump: time.Hour}
	}

	// Err reports cancellation at the first checkDuration, which also sees the
	// budget exhausted: the context error must win.
	ctx := &grepCountingCancelContext{Context: context.Background(), cancelAt: 2}
	got, err := ws.grepWithLimits(ctx, "hit", "", newClock().limits(nil))
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("unscoped = %#v, %v; want nil, context.Canceled", got, err)
	}

	// Mid-scan after collecting partial matches: cancel right before the
	// post-read streamChunks checkpoint while the clock is past maxDuration.
	// Context cancellation must win and discard partial matches from a.txt and
	// b.txt's prefix.
	line := strings.Repeat("f", 1023) + "\n"
	streamWS, _ := newGrepWorkspace(t, map[string][]byte{
		"a.txt": []byte("hit\n"),
		"b.txt": append([]byte("hit\n"), bytes.Repeat([]byte(line), 9)...),
	})
	midCtx, midCancel := context.WithCancel(context.Background())
	midCalls := 0
	midClock := func() time.Time {
		midCalls++
		switch midCalls {
		case 10: // streamChunks top of loop on b.txt, after a.txt and b.txt prefix matched
			midCancel()
			return time.Unix(1_000_000, 0)
		case 11: // would fire at the post-read checkDuration if duration ran before ctx.Err
			return time.Unix(1_000_000, 0).Add(time.Hour)
		default:
			return time.Unix(1_000_000, 0)
		}
	}
	got, err = streamWS.grepWithLimits(midCtx, "(?i)hit", "", grepTestLimits(func(l *grepLimits) { l.now = midClock }))
	if !errors.Is(err, context.Canceled) || errors.Is(err, tool.ErrGrepBudgetExceeded) || got != nil {
		t.Fatalf("mid-scan cancel = %#v, %v; want nil, context.Canceled", got, err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	deadline, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"canceled", canceled, context.Canceled},
		{"deadline", deadline, context.DeadlineExceeded},
	} {
		for _, glob := range []string{"", "*.txt"} {
			got, err := ws.grepWithLimits(tc.ctx, "hit", glob, newClock().limits(nil))
			if !errors.Is(err, tc.want) || errors.Is(err, tool.ErrGrepBudgetExceeded) || got != nil {
				t.Fatalf("%s glob %q = %#v, %v; want nil, %v", tc.name, glob, got, err, tc.want)
			}
		}
	}
}

func TestGrepDurationDisabled(t *testing.T) {
	if defaultGrepLimits.duration != maxGrepDuration || defaultGrepLimits.now != nil {
		t.Fatalf("defaultGrepLimits = (%v, %v), want (%v, nil)", defaultGrepLimits.duration, defaultGrepLimits.now != nil, maxGrepDuration)
	}
	ws, _ := newGrepWorkspace(t, map[string][]byte{"a.txt": []byte("hit\n")})
	clock := &grepFakeClock{t: time.Unix(1_000_000, 0), step: time.Hour}
	got, err := ws.grepWithLimits(context.Background(), "hit", "", clock.limits(func(l *grepLimits) { l.duration = 0 }))
	if err != nil || len(got) != 1 || clock.calls != 0 {
		t.Fatalf("grep = %#v, %v with %d clock calls; want one match, no error, no clock reads", got, err, clock.calls)
	}
}

func TestGrepDurationIgnoresBackwardClock(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	offsets := []time.Duration{0, 5 * time.Second, 2 * time.Second, 8 * time.Second, time.Second}
	i := 0
	s := grepSearch{ctx: context.Background(), maxDuration: 30 * time.Second, now: func() time.Time {
		off := offsets[min(i, len(offsets)-1)]
		i++
		return base.Add(off)
	}}
	s.start = s.now()
	s.lastCheck = s.start
	for _, want := range []time.Duration{5 * time.Second, 5 * time.Second, 8 * time.Second, 8 * time.Second} {
		if got := s.recordDuration("d"); got != want {
			t.Fatalf("recordDuration = %v, want %v", got, want)
		}
	}
	if got := s.dirs["d"].elapsed; got != 8*time.Second {
		t.Fatalf("elapsed = %v, want 8s", got)
	}

	// End to end, a clock that steps backward never trips the budget or panics.
	ws, _ := newGrepWorkspace(t, map[string][]byte{"a.txt": []byte("hit\n"), "b.txt": []byte("hit\n")})
	clock := &grepFakeClock{t: base, step: -time.Second}
	got, err := ws.grepWithLimits(context.Background(), "(?i)hit", "", clock.limits(nil))
	if err != nil || len(got) != 2 {
		t.Fatalf("grep = %#v, %v; want two matches and no error", got, err)
	}
}
