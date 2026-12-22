package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-yaml"
	"github.com/gofrs/flock"

	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
	"github.com/stacklok/mecatl/internal/adapter/yamldiag"
)

// switch_lineage.go persists client-observed model/effort switch predecessor →
// successor pairs under XDG_STATE_HOME (<state>/mecatui/session_lineage.yaml) so
// /sessions and `mecatui sessions` can distinguish cross-provider (and legacy
// fork-based) switch predecessors across restarts without altering server wire
// contracts. It shares state.go's fail-soft read and atomic O_NOFOLLOW write
// discipline, serialized across processes via a sibling flock.

const (
	switchLineageVersion    = 1
	maxSwitchLineageEntries = 1000
)

var (
	switchLineageSubpath         = filepath.Join("mecatui", "session_lineage.yaml")
	errUnsupportedLineageVersion = errors.New("mecatui: unsupported session lineage schema version")
	errLineageTooLarge           = errors.New("mecatui: session lineage exceeds size limit")
)

type lineageReadStatus int

const (
	lineageAbsent lineageReadStatus = iota
	lineageOK
	lineageMalformed
	lineageUnsupportedVersion
	lineageReadError
)

type switchLineageEntry struct {
	SuccessorID    string `yaml:"successorId"`
	RecordedAtUnix int64  `yaml:"recordedAtUnix,omitempty"`
}

type switchLineageFile struct {
	Version    int                           `yaml:"version"`
	Superseded map[string]switchLineageEntry `yaml:"superseded,omitempty"`
}

// switchLineageStore is the main-owned concrete ui.SwitchLineageStore backed by
// <XDG_STATE_HOME>/mecatui/session_lineage.yaml. A "" path disables persistence
// fail-soft (Load returns nil; Record returns an error the ui ignores fail-soft).
type switchLineageStore struct {
	mu   sync.Mutex
	path string
	now  func() time.Time
}

func newSwitchLineageStore(env xdgconfig.ResolveEnv) *switchLineageStore {
	base := xdgconfig.UserStateDir(env)
	if base == "" {
		return &switchLineageStore{now: time.Now}
	}
	return &switchLineageStore{
		path: filepath.Join(base, switchLineageSubpath),
		now:  time.Now,
	}
}

// Load returns the persisted predecessor -> successor session ID map, or nil
// when absent, unreadable, oversized, symlinked, unsupported-version, or malformed.
func (s *switchLineageStore) Load() map[string]string {
	if s == nil || s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sf, status, _ := s.readLocked()
	if status != lineageOK || len(sf.Superseded) == 0 {
		return nil
	}
	out := make(map[string]string, len(sf.Superseded))
	for src, entry := range sf.Superseded {
		dst := entry.SuccessorID
		if src == "" || dst == "" || src == dst || !utf8.ValidString(src) || !utf8.ValidString(dst) {
			continue
		}
		out[src] = dst
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Record persists sourceID -> targetID atomically under a cross-process sibling
// flock, capping the map to the most recent maxSwitchLineageEntries records and
// refusing to clobber files written by a newer schema version or exceed
// maxStateBytes.
func (s *switchLineageStore) Record(sourceID, targetID string) (err error) {
	if s == nil || s.path == "" {
		return errors.New("mecatui: no XDG state dir to persist session switch lineage")
	}
	if sourceID == "" || targetID == "" || sourceID == targetID || !utf8.ValidString(sourceID) || !utf8.ValidString(targetID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := rejectFinalSymlink(s.path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	lockPath := s.path + ".lock"
	if err := rejectFinalSymlink(lockPath); err != nil {
		return err
	}
	lock := flock.New(lockPath, flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() {
		if unlockErr := lock.Unlock(); err == nil && unlockErr != nil {
			err = unlockErr
		}
		_ = lock.Close()
	}()

	return s.recordLocked(sourceID, targetID)
}

func (s *switchLineageStore) recordLocked(sourceID, targetID string) error {
	sf, status, readErr := s.readLocked()
	switch status {
	case lineageUnsupportedVersion:
		return errUnsupportedLineageVersion
	case lineageReadError:
		return readErr
	case lineageOK:
		// keep existing entries
	default:
		sf = switchLineageFile{}
	}
	sf.Version = switchLineageVersion
	if sf.Superseded == nil {
		sf.Superseded = make(map[string]switchLineageEntry)
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	sf.Superseded[sourceID] = switchLineageEntry{
		SuccessorID:    targetID,
		RecordedAtUnix: nowFn().Unix(),
	}
	pruneSwitchLineage(sf.Superseded, maxSwitchLineageEntries)
	out, err := yaml.Marshal(sf)
	if err != nil {
		return err
	}
	if len(out) > maxStateBytes {
		return errLineageTooLarge
	}
	return writeStateFile(s.path, out)
}

func pruneSwitchLineage(entries map[string]switchLineageEntry, limit int) {
	if len(entries) <= limit {
		return
	}
	type item struct {
		id string
		ts int64
	}
	list := make([]item, 0, len(entries))
	for id, e := range entries {
		list = append(list, item{id: id, ts: e.RecordedAtUnix})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].ts != list[j].ts {
			return list[i].ts < list[j].ts
		}
		return list[i].id < list[j].id
	})
	drop := len(entries) - limit
	for i := range drop {
		delete(entries, list[i].id)
	}
}

func rejectFinalSymlink(path string) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return &os.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
	}
	return nil
}

func (s *switchLineageStore) readLocked() (switchLineageFile, lineageReadStatus, error) {
	data, err := readStateFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return switchLineageFile{}, lineageAbsent, nil
		}
		return switchLineageFile{}, lineageReadError, err
	}
	if len(data) > maxStateBytes {
		return switchLineageFile{}, lineageMalformed, nil
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return switchLineageFile{}, lineageAbsent, nil
	}
	document, err := yamldiag.ParseSettingsDocument(data)
	if err != nil {
		return switchLineageFile{}, lineageMalformed, nil
	}
	// Check the version header before decoding superseded so a newer schema
	// version with a different field shape is preserved instead of clobbered.
	var header struct {
		Version any `yaml:"version"`
	}
	if err := document.Decode(document.Mapping(), &header); err == nil && header.Version != nil {
		switch v := header.Version.(type) {
		case uint64:
			if v != switchLineageVersion {
				return switchLineageFile{}, lineageUnsupportedVersion, nil
			}
		case int64:
			if v != switchLineageVersion {
				return switchLineageFile{}, lineageUnsupportedVersion, nil
			}
		case int:
			if v != switchLineageVersion {
				return switchLineageFile{}, lineageUnsupportedVersion, nil
			}
		default:
			return switchLineageFile{}, lineageUnsupportedVersion, nil
		}
	}
	var sf switchLineageFile
	if err := document.Decode(document.Mapping(), &sf); err != nil {
		return switchLineageFile{}, lineageMalformed, nil
	}
	if sf.Version != switchLineageVersion {
		return switchLineageFile{}, lineageUnsupportedVersion, nil
	}
	return sf, lineageOK, nil
}
