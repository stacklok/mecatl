package osfs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/tool"
)

// Grep safety budgets. Text files and bytes count only files that pass the
// binary sniff; visited entries count every directory entry the walk touches,
// so floods of empty directories, symlinks, or binaries still terminate. The
// wall-clock budget bounds slow regexes and slow reads that no count captures;
// it is checked at walk, file, chunk, and periodic line-match checkpoints, and
// caller cancellation or deadlines always take precedence.
const (
	maxGrepFiles          = 50_000
	maxGrepBytes          = 512 << 20 // 512 MiB
	maxGrepVisitedEntries = 200_000
	maxGrepDuration       = 30 * time.Second
	maxGrepLineBytes      = 1 << 20 // longer lines are skipped, not matched
	maxGrepDirBuckets     = 4096    // distinct breakdown keys before folding into grepOtherBucket
	// Keep aligned with engine/adapter/fstools/grep.go (maxGrepLineOutputBytes /
	// grepLineTruncatedMarker) so already-capped matches pass through unchanged.
	maxGrepMatchTextBytes = 1024
	grepMatchLimit        = 201 // GrepTool renders 200 matches plus its truncation marker.

	grepSniffBytes          = 8 << 10
	grepChunkBytes          = 64 << 10
	grepDurationCheckLines  = 256 // lineNo cadence for wall-clock checks in match()
	grepBreakdownDepth      = 4
	grepBreakdownTop        = 5
	grepLineTruncatedMarker = "... [line truncated]"
	grepOtherBucket         = "(other)"
)

var (
	errGrepMatchLimit = errors.New("osfs: grep match limit reached")
	errGrepNotRegular = errors.New("osfs: grep candidate is not a regular file")
)

// grepLimits carries the budgets of one search; tests use small values.
type grepLimits struct {
	files          int
	bytes          int64
	visitedEntries int
	lineBytes      int
	dirBuckets     int
	duration       time.Duration    // <= 0 disables the wall-clock budget
	now            func() time.Time // nil uses time.Now
}

var defaultGrepLimits = grepLimits{
	files:          maxGrepFiles,
	bytes:          maxGrepBytes,
	visitedEntries: maxGrepVisitedEntries,
	lineBytes:      maxGrepLineBytes,
	dirBuckets:     maxGrepDirBuckets,
	duration:       maxGrepDuration,
}

// Grep returns the matches of a regular expression across files selected by an
// optional path glob (relative to root), within aggregate safety budgets (see
// tool.ErrGrepBudgetExceeded), including a wall-clock budget. An unscoped
// search skips .git directories. Binary-looking files are skipped: a NUL in the
// first 8 KiB skips the file, and a NUL in any later scanned chunk discards that
// file's matches. Lines longer than 1 MiB are not matched, and match text is
// capped at 1 KiB. Caller cancellation or deadline returns (nil, ctx.Err()).
// The search never leaves the workspace root.
func (w *Workspace) Grep(ctx context.Context, pattern, pathGlob string) ([]tool.GrepMatch, error) {
	return w.grepWithLimits(ctx, pattern, pathGlob, defaultGrepLimits)
}

func (w *Workspace) grepWithLimits(ctx context.Context, pattern, pathGlob string, limits grepLimits) ([]tool.GrepMatch, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("osfs: invalid grep pattern: %w", err)
	}
	prefix, _ := re.LiteralPrefix()
	var literal []byte
	if prefix != "" && utf8.ValidString(prefix) && !strings.ContainsRune(prefix, utf8.RuneError) {
		literal = []byte(prefix)
	}
	search := grepSearch{
		ctx:               ctx,
		re:                re,
		literal:           literal,
		maxFiles:          limits.files,
		maxBytes:          limits.bytes,
		maxVisitedEntries: limits.visitedEntries,
		maxLineBytes:      limits.lineBytes,
		maxDirBuckets:     limits.dirBuckets,
		maxDuration:       limits.duration,
		now:               limits.now,
	}
	if search.now == nil {
		search.now = time.Now
	}
	if search.maxDuration > 0 {
		search.start = search.now()
		search.lastCheck = search.start
	}
	if pathGlob == "" {
		err = w.grepAll(&search)
	} else {
		err = w.grepGlob(pathGlob, &search)
	}
	switch {
	case err == nil, errors.Is(err, errGrepMatchLimit):
		return search.matches, nil
	case errors.Is(err, tool.ErrGrepBudgetExceeded):
		return search.matches, err
	default:
		return nil, err
	}
}

type grepSearch struct {
	ctx       context.Context
	re        *regexp.Regexp
	literal   []byte
	matches   []tool.GrepMatch
	files     int
	readBytes int64
	visited   int
	maxFiles  int
	maxBytes  int64
	// maxVisitedEntries of zero disables the entry cap; zero maxLineBytes and
	// maxDirBuckets use the production defaults.
	maxVisitedEntries int
	maxLineBytes      int
	maxDirBuckets     int
	// maxDuration of zero or less disables the wall-clock budget.
	maxDuration time.Duration
	now         func() time.Time
	start       time.Time
	lastCheck   time.Time

	dirs map[string]*grepDirStats // breakdown keyed by directory, depth <= grepBreakdownDepth
	buf  []byte                   // reusable sniff/chunk buffer
	line []byte                   // reusable carry for a line split across chunks
}

type grepDirStats struct {
	files   int
	bytes   int64
	entries int
	elapsed time.Duration
}

func (w *Workspace) grepGlob(pathGlob string, search *grepSearch) error {
	lastDir := ""
	return walkGlobAccounted(search.ctx, w.fs.r.FS(), pathGlob, func(dir string, entries []fs.DirEntry) error {
		// doublestar lists each directory twice in a row for "**/<segment>"
		// patterns; charge those entries once.
		if dir == lastDir {
			return search.checkDuration(dir)
		}
		lastDir = dir
		return search.visitEntries(dir, len(entries))
	}, func(rel string, entry fs.DirEntry) error {
		if !entry.Type().IsRegular() {
			return nil
		}
		return search.scan(w.fs.r, rel)
	})
}

// grepAll walks the os.Root-confined FS, so paths are root-relative and a
// mid-walk directory-to-symlink swap cannot lead outside the workspace.
func (w *Workspace) grepAll(search *grepSearch) error {
	return fs.WalkDir(w.fs.r.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if err := search.ctx.Err(); err != nil {
			return err
		}
		if err := search.visitEntries(path.Dir(rel), 1); err != nil {
			return err
		}
		if walkErr != nil {
			return nil // unreadable entry: skip, like the glob walk
		}
		if entry.IsDir() {
			if entry.Name() == ".git" && rel != "." {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil // symlinks, FIFOs, devices, sockets
		}
		return search.scan(w.fs.r, rel)
	})
}

// openConfinedRegular opens rel through r without blocking and rejects any
// non-regular file, closing the race between the walk and the open.
func openConfinedRegular(r *os.Root, rel string) (*os.File, error) {
	f, err := r.OpenFile(filepath.FromSlash(rel), grepOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errGrepNotRegular
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// scan searches one candidate file. Files whose first 8 KiB contain a NUL are
// skipped uncharged; later chunks are charged as read, and a late NUL
// discards the file's matches.
func (s *grepSearch) scan(r *os.Root, rel string) error {
	dir := path.Dir(rel)
	if err := s.checkDuration(dir); err != nil {
		return err
	}
	f, err := openConfinedRegular(r, rel)
	if err != nil {
		// vanished, unreadable, or not a regular file: skip unless out of time
		return s.checkDuration(dir)
	}
	defer func() { _ = f.Close() }()
	if s.buf == nil {
		s.buf = make([]byte, grepChunkBytes)
	}
	n, err := io.ReadFull(f, s.buf[:grepSniffBytes])
	eof := false
	switch {
	case err == nil:
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		eof = true
	default:
		return s.checkDuration(dir)
	}
	if err := s.checkDuration(dir); err != nil {
		return err
	}
	prefix := s.buf[:n]
	if bytes.IndexByte(prefix, 0) >= 0 {
		return nil
	}
	stats := s.dirStats(dir)
	stats.files++
	s.files++
	if s.files > s.maxFiles {
		return s.budgetError(grepResourceFiles)
	}
	if err := s.chargeBytes(stats, n); err != nil {
		return err
	}
	if eof && len(s.literal) > 0 && !bytes.Contains(prefix, s.literal) {
		s.recordDuration(dir)
		return s.ctx.Err()
	}

	s.line = s.line[:0]
	lines := grepLines{s: s, rel: rel, dir: dir, lineNo: 1, mark: len(s.matches), max: s.maxLineBytes}
	if lines.max <= 0 {
		lines.max = maxGrepLineBytes
	}
	if err := lines.feed(prefix); err != nil {
		return err
	}
	if eof {
		// A budget crossed only by the completed final file is reported by the
		// next entry, not by marking this finished file incomplete.
		if err := lines.finish(); err != nil {
			return err
		}
		s.recordDuration(dir)
		return nil
	}
	return s.streamChunks(f, stats, &lines)
}

func (s *grepSearch) streamChunks(f *os.File, stats *grepDirStats, lines *grepLines) error {
	for {
		if err := s.checkDuration(lines.dir); err != nil {
			return err
		}
		n, readErr := f.Read(s.buf)
		if n > 0 {
			chunk := s.buf[:n]
			if bytes.IndexByte(chunk, 0) >= 0 {
				lines.discard()
				return s.checkDuration(lines.dir)
			}
			if err := s.checkDuration(lines.dir); err != nil {
				return err
			}
			// Matches from earlier, NUL-free chunks stay when the budget trips.
			if err := s.chargeBytes(stats, n); err != nil {
				return err
			}
			if err := lines.feed(chunk); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			if err := lines.finish(); err != nil {
				return err
			}
			s.recordDuration(lines.dir)
			return nil
		}
		if readErr != nil {
			lines.discard()
			return s.checkDuration(lines.dir)
		}
	}
}

func (s *grepSearch) chargeBytes(stats *grepDirStats, n int) error {
	stats.bytes += int64(n)
	if int64(n) > s.maxBytes-s.readBytes {
		return s.budgetError(grepResourceBytes)
	}
	s.readBytes += int64(n)
	return nil
}

// grepLines splits a file's bytes into lines with strings.Split(data, "\n")
// semantics across chunk boundaries.
type grepLines struct {
	s          *grepSearch
	rel        string
	dir        string // path.Dir(rel), the breakdown key for elapsed time
	lineNo     int
	mark       int // len(s.matches) before this file
	max        int
	discarding bool // the current line exceeded max; skip through its newline
}

func (l *grepLines) feed(chunk []byte) error {
	s := l.s
	for len(chunk) > 0 {
		if len(s.literal) > 0 && len(s.line) == 0 && !l.discarding {
			// Skip whole lines before the next literal occurrence. Only complete
			// lines are considered, so a chunk boundary never splits the literal.
			if last := bytes.LastIndexByte(chunk, '\n'); last >= 0 {
				skip := last + 1
				if i := bytes.Index(chunk[:last], s.literal); i >= 0 {
					skip = bytes.LastIndexByte(chunk[:i], '\n') + 1
				}
				if skip > 0 {
					l.lineNo += bytes.Count(chunk[:skip], []byte{'\n'})
					chunk = chunk[skip:]
					if err := s.ctx.Err(); err != nil {
						return err
					}
					continue
				}
			}
		}
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			l.carry(chunk)
			return nil
		}
		if err := l.completeLine(chunk[:i]); err != nil {
			return err
		}
		chunk = chunk[i+1:]
	}
	return nil
}

func (l *grepLines) carry(partial []byte) {
	s := l.s
	if l.discarding {
		return
	}
	if len(s.line)+len(partial) > l.max {
		l.discarding = true
		s.line = s.line[:0]
		return
	}
	s.line = append(s.line, partial...)
}

func (l *grepLines) completeLine(tail []byte) error {
	s := l.s
	lineNo := l.lineNo
	l.lineNo++
	if l.discarding {
		l.discarding = false
		return s.ctx.Err()
	}
	line := tail
	if len(s.line) > 0 {
		if len(s.line)+len(tail) > l.max {
			s.line = s.line[:0]
			return s.ctx.Err()
		}
		line = append(s.line, tail...)
		s.line = line[:0]
	} else if len(tail) > l.max {
		return s.ctx.Err()
	}
	return l.match(lineNo, line)
}

// finish evaluates the final segment after the last newline, which is "" for
// an empty file or a file ending in a newline.
func (l *grepLines) finish() error {
	if l.discarding {
		return nil
	}
	line := l.s.line
	l.s.line = line[:0]
	return l.match(l.lineNo, line)
}

func (l *grepLines) discard() {
	l.s.matches = l.s.matches[:l.mark]
}

func (l *grepLines) match(lineNo int, line []byte) error {
	s := l.s
	if lineNo%grepDurationCheckLines == 0 {
		if err := s.checkDuration(l.dir); err != nil {
			return err
		}
	} else if err := s.ctx.Err(); err != nil {
		return err
	}
	if len(s.literal) > 0 && !bytes.Contains(line, s.literal) {
		return nil
	}
	if !s.re.Match(line) {
		return nil
	}
	s.matches = append(s.matches, tool.GrepMatch{Path: l.rel, Line: lineNo, Text: grepMatchText(line)})
	if len(s.matches) == grepMatchLimit {
		return errGrepMatchLimit
	}
	return nil
}

// grepMatchText bounds a matched line to maxGrepMatchTextBytes without
// splitting a valid UTF-8 rune.
func grepMatchText(line []byte) string {
	if len(line) <= maxGrepMatchTextBytes {
		return string(line)
	}
	limit := maxGrepMatchTextBytes - len(grepLineTruncatedMarker)
	n := 0
	for n < limit {
		_, size := utf8.DecodeRune(line[n:])
		if n+size > limit {
			break
		}
		n += size
	}
	return string(line[:n]) + grepLineTruncatedMarker
}

// visitEntries charges n entries found in the root-relative directory dir.
func (s *grepSearch) visitEntries(dir string, n int) error {
	s.dirStats(dir).entries += n
	s.visited += n
	if s.maxVisitedEntries > 0 && s.visited > s.maxVisitedEntries {
		return s.budgetError(grepResourceEntries)
	}
	return s.checkDuration(dir)
}

// recordDuration charges the time since the last checkpoint to dir and returns
// the total elapsed time. A clock stepping backward charges nothing.
func (s *grepSearch) recordDuration(dir string) time.Duration {
	if s.maxDuration <= 0 {
		return 0
	}
	now := s.now()
	if delta := now.Sub(s.lastCheck); delta > 0 {
		s.dirStats(dir).elapsed += delta
		s.lastCheck = now
	}
	return s.lastCheck.Sub(s.start)
}

// checkDuration returns the context error first, so caller cancellation and
// deadlines win over the wall-clock budget, then the budget error once the
// elapsed time reaches maxDuration.
func (s *grepSearch) checkDuration(dir string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.maxDuration > 0 && s.recordDuration(dir) >= s.maxDuration {
		return s.budgetError(grepResourceDuration)
	}
	return nil
}

// dirStats returns the breakdown bucket for dir, truncated to
// grepBreakdownDepth. Once maxDirBuckets keys exist, new keys share
// grepOtherBucket so the breakdown stays bounded without dropping counts.
func (s *grepSearch) dirStats(dir string) *grepDirStats {
	for i, depth := 0, 0; i < len(dir); i++ {
		if dir[i] == '/' {
			if depth++; depth == grepBreakdownDepth {
				dir = dir[:i]
				break
			}
		}
	}
	if stats, ok := s.dirs[dir]; ok {
		return stats
	}
	if s.dirs == nil {
		s.dirs = make(map[string]*grepDirStats)
	}
	limit := s.maxDirBuckets
	if limit <= 0 {
		limit = maxGrepDirBuckets
	}
	key := strings.Clone(dir)
	if len(s.dirs) >= limit {
		key = grepOtherBucket
		if stats, ok := s.dirs[key]; ok {
			return stats
		}
	}
	stats := &grepDirStats{}
	s.dirs[key] = stats
	return stats
}

type grepResource int

const (
	grepResourceFiles grepResource = iota
	grepResourceBytes
	grepResourceEntries
	grepResourceDuration
)

func (r grepResource) value(stats *grepDirStats) int64 {
	switch r {
	case grepResourceFiles:
		return int64(stats.files)
	case grepResourceBytes:
		return stats.bytes
	case grepResourceDuration:
		return int64(stats.elapsed)
	default:
		return int64(stats.entries)
	}
}

func (r grepResource) format(n int64) string {
	switch r {
	case grepResourceFiles:
		return fmt.Sprintf("%d text files", n)
	case grepResourceBytes:
		return formatGrepBytes(n) + " text bytes"
	case grepResourceDuration:
		return formatGrepDuration(time.Duration(n))
	default:
		return fmt.Sprintf("%d visited entries", n)
	}
}

func formatGrepBytes(n int64) string {
	for _, unit := range []struct {
		size int64
		name string
	}{{1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if n >= unit.size {
			if n%unit.size == 0 {
				return fmt.Sprintf("%d %s", n/unit.size, unit.name)
			}
			return fmt.Sprintf("%.1f %s", float64(n)/float64(unit.size), unit.name)
		}
	}
	return fmt.Sprintf("%d", n)
}

func formatGrepDuration(d time.Duration) string {
	switch {
	case d >= time.Second:
		if d%time.Second == 0 {
			return fmt.Sprintf("%ds", d/time.Second)
		}
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d >= time.Millisecond:
		return fmt.Sprintf("%dms", d/time.Millisecond)
	}
	return d.String()
}

func (s *grepSearch) budgetError(r grepResource) error {
	var limit int64
	switch r {
	case grepResourceFiles:
		limit = int64(s.maxFiles)
	case grepResourceBytes:
		limit = s.maxBytes
	case grepResourceDuration:
		limit = int64(s.maxDuration)
	default:
		limit = int64(s.maxVisitedEntries)
	}
	return fmt.Errorf("%w (%s); top directories: %s; narrow the path (for example, internal/**/*.go)",
		tool.ErrGrepBudgetExceeded, r.format(limit), s.topDirectories(r))
}

// topDirectories ranks root-relative directories by the exhausted resource.
// Each top-level bucket drills into a single child holding at least 75% of
// it, so a nested hotspot is named directly.
func (s *grepSearch) topDirectories(r grepResource) string {
	totals := make(map[string]int64)
	children := make(map[string][]string)
	var roots []string
	for key, stats := range s.dirs {
		v := r.value(stats)
		if v == 0 {
			continue
		}
		if key == "." || key == grepOtherBucket {
			if _, seen := totals[key]; !seen {
				roots = append(roots, key)
			}
			totals[key] += v
			continue
		}
		parent := ""
		for i := 0; ; {
			j := strings.IndexByte(key[i:], '/')
			prefix := key
			if j >= 0 {
				prefix = key[:i+j]
			}
			if _, seen := totals[prefix]; !seen {
				if parent == "" {
					roots = append(roots, prefix)
				} else {
					children[parent] = append(children[parent], prefix)
				}
			}
			totals[prefix] += v
			if j < 0 {
				break
			}
			parent = prefix
			i += j + 1
		}
	}

	type entry struct {
		path  string
		total int64
	}
	entries := make([]entry, 0, len(roots))
	for _, dir := range roots {
		dir = drillDominant(dir, totals, children)
		entries = append(entries, entry{path: dir, total: totals[dir]})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(b.total, a.total), strings.Compare(a.path, b.path))
	})
	if len(entries) > grepBreakdownTop {
		entries = entries[:grepBreakdownTop]
	}
	if len(entries) == 0 {
		return "(none)"
	}
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = formatTopDirEntry(e.path, e.total, r)
	}
	return strings.Join(parts, ", ")
}

func drillDominant(dir string, totals map[string]int64, children map[string][]string) string {
drill:
	for {
		for _, child := range children[dir] {
			if totals[child]*4 >= totals[dir]*3 {
				dir = child
				continue drill
			}
		}
		return dir
	}
}

func formatTopDirEntry(label string, total int64, r grepResource) string {
	switch label {
	case ".":
		label = "./"
	case grepOtherBucket:
	default:
		label += "/"
	}
	return fmt.Sprintf("%s (%s)", label, r.format(total))
}
