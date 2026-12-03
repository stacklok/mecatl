package auditsink

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrNotRegularFile refuses an audit file that is not a regular file, such
// as a directory, /dev/stdout, or a FIFO: it cannot be synced, so every
// record would fail.
var ErrNotRegularFile = errors.New("the audit file is not a regular file")

// errFileNotOpen fails a write to a File a failed rotation or reopen left
// closed, until the next write opens it.
var errFileNotOpen = errors.New("the audit file is not open")

// FileOptions configures how a File rotates.
type FileOptions struct {
	// MaxSize is the size in bytes a record may not take the file past:
	// before writing a record that would, the File rotates, unless the file
	// is empty. Zero never rotates.
	MaxSize int64
	// MaxBackups is how many rotated files the File keeps, deleting the
	// oldest beyond it after each rotation. Zero keeps every rotated file:
	// deleting one deletes its records, so retention is for the store the
	// files are shipped to, or for an operator who knows they were shipped.
	MaxBackups int
	// Report receives an error the File could not fail a record with, such
	// as a rotated file it could not delete; nil drops it.
	Report func(error)

	// now is the clock rotated files are named from; nil is time.Now.
	now func() time.Time
	// remove deletes a rotated file; nil is os.Remove.
	remove func(string) error
	// syncDir syncs the file's directory; nil is syncDir.
	syncDir func(string) error
}

// File is the audit file a Sink appends records to: a regular file at a
// fixed path that it syncs each record in, rotates by size, and reopens on
// request. A File moves to a new file only between records: a rotation or
// reopen that fails fails the record that started it, and the next record
// tries again, so a record is never written nowhere.
//
// Writes are for one writer at a time, as a Sink makes them; Reopen and
// Close may be called from any goroutine.
type File struct {
	path string
	opts FileOptions
	// reopen asks the next write to reopen the file at path.
	reopen atomic.Bool

	// mu guards the fields below against Close from another goroutine.
	mu sync.Mutex
	// f is the open file; nil when a rotation or reopen closed it and
	// opening the file at path has not yet succeeded.
	f *os.File
	// size is f's size.
	size int64
	// fresh reports that nothing was written to f since it was opened, and
	// midLine that f then ended in a partial line, as when an earlier
	// process stopped part way through a record.
	fresh   bool
	midLine bool
	// dirUnsynced reports that a file was created or renamed in the file's
	// directory since the directory was last synced: the next open syncs
	// it, and keeps trying until a sync succeeds.
	dirUnsynced bool
	closed      bool
}

// OpenFile opens the audit file at path for appending, creating it with
// mode 0600 if it does not exist, for a Sink to write to. It writes nothing.
// When the file ends in a partial line, as when an earlier process stopped
// part way through a record, the Sink writing to it starts its first write
// with a newline, as it does after a torn write of its own: the newline goes
// in the same write and sync as that record, so a disk still full fails only
// the record, and the partial line itself stays as it is. A non-empty file
// it cannot read is taken to end in a partial line, so at worst it gains an
// empty line each time it is opened. A file opened again, by a reopen or a
// rotation, is treated the same.
func OpenFile(path string, opts FileOptions) (*File, error) {
	if opts.MaxSize < 0 || opts.MaxBackups < 0 {
		return nil, errors.New("audit file rotation limits must not be negative")
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.remove == nil {
		opts.remove = os.Remove
	}
	if opts.syncDir == nil {
		opts.syncDir = syncDir
	}
	file := &File{path: path, opts: opts}
	if err := file.open(); err != nil {
		return nil, err
	}
	return file, nil
}

// Reopen asks the next write to close the file and open the one at the
// path again, as after an external tool renamed it to rotate it. It does
// not wait for that write.
func (f *File) Reopen() { f.reopen.Store(true) }

// Write appends p, first rotating or reopening the file when that is due.
// It does not end a partial line the file was opened with: a Sink does
// that, with its first record to the file.
func (f *File) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.prepareLocked(len(p)); err != nil {
		return 0, err
	}
	return f.writeLocked(p)
}

// writePrepared appends p to the file beforeWrite readied, without
// rotating or reopening it again, so the record a Sink composed for that
// file lands in it.
func (f *File) writePrepared(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.closed:
		return 0, os.ErrClosed
	case f.f == nil:
		return 0, errFileNotOpen
	}
	return f.writeLocked(p)
}

func (f *File) writeLocked(p []byte) (int, error) {
	n, err := f.f.Write(p)
	f.size += int64(n)
	if n > 0 {
		f.fresh = false
	}
	return n, err
}

// Sync implements Syncer.
func (f *File) Sync() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.closed:
		return os.ErrClosed
	case f.f == nil:
		return errFileNotOpen
	}
	return f.f.Sync()
}

// Close closes the file; later writes fail.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	if f.f == nil {
		return nil
	}
	err := f.f.Close()
	f.f = nil
	return err
}

// beforeWrite readies the file for a write of n bytes, rotating or
// reopening it when that is due. It reports whether nothing was written to
// the file since it was opened, and if so whether it ended in a partial
// line then. A Sink calls it before it decides whether a record must first
// end a partial line.
func (f *File) beforeWrite(n int) (fresh, midLine bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.prepareLocked(n); err != nil {
		return false, false, err
	}
	return f.fresh, f.fresh && f.midLine, nil
}

// prepareLocked readies the file for a write of n bytes: it reopens the
// file when asked to, opens it when a failed rotation or reopen left it
// closed, and rotates it when the write would take it past MaxSize.
func (f *File) prepareLocked(n int) error {
	if f.closed {
		return os.ErrClosed
	}
	if f.f != nil && f.reopen.Load() {
		if err := f.closeLocked(); err != nil {
			return fmt.Errorf("reopen the audit file: %w", err)
		}
	}
	if f.f == nil {
		f.reopen.Store(false)
		if err := f.open(); err != nil {
			return fmt.Errorf("open the audit file: %w", err)
		}
	}
	if f.opts.MaxSize == 0 || f.size == 0 || f.size+int64(n) <= f.opts.MaxSize {
		return nil
	}
	// A step that fails leaves the file closed or still too big, so the next
	// write tries the rotation again.
	if err := f.closeLocked(); err != nil {
		return fmt.Errorf("rotate the audit file: %w", err)
	}
	if err := f.rename(); err != nil {
		return fmt.Errorf("rotate the audit file: %w", err)
	}
	f.dirUnsynced = true
	if err := f.open(); err != nil {
		return fmt.Errorf("rotate the audit file: %w", err)
	}
	f.prune()
	return nil
}

// closeLocked syncs and closes the open file. When the sync fails the file
// stays open, so no record already accepted is left behind unsynced.
func (f *File) closeLocked() error {
	if err := f.f.Sync(); err != nil {
		return err
	}
	err := f.f.Close()
	f.f = nil
	return err
}

// rename moves the file at path aside to the first free rotated name
// later than every rotated file already there, so the names keep the order
// the files were rotated in even when the clock steps back.
func (f *File) rename() error {
	at := f.opts.now().UTC().Truncate(time.Millisecond)
	if names, err := f.backups(); err == nil && len(names) > 0 {
		if newest, ok := f.backupTime(names[len(names)-1]); ok && !at.After(newest) {
			at = newest.Add(time.Millisecond)
		}
	}
	for {
		to := f.backupName(at)
		if _, err := os.Lstat(to); errors.Is(err, os.ErrNotExist) {
			return os.Rename(f.path, to)
		} else if err != nil {
			return err
		}
		// Never replace a rotated file: its records would be lost.
		at = at.Add(time.Millisecond)
	}
}

// backupTimeFormat is the time in a rotated file's name, which sorts in
// the order the files were rotated.
const backupTimeFormat = "2006-01-02T15-04-05.000"

// backupName names the file rotated at at: the file's name with the time
// before its extension, as audit-2026-12-02T10-07-18.123.jsonl.
func (f *File) backupName(at time.Time) string {
	dir, stem, ext := f.nameParts()
	return filepath.Join(dir, stem+"-"+at.Format(backupTimeFormat)+ext)
}

func (f *File) nameParts() (dir, stem, ext string) {
	dir, base := filepath.Split(f.path)
	ext = filepath.Ext(base)
	return dir, strings.TrimSuffix(base, ext), ext
}

// backups lists the File's rotated files, oldest first: their names
// sort in the order they were rotated.
func (f *File) backups() ([]string, error) {
	dir, _, _ := f.nameParts()
	entries, err := os.ReadDir(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if _, ok := f.backupTime(e.Name()); ok && e.Type().IsRegular() {
			names = append(names, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(names)
	return names, nil
}

// backupTime returns the rotation time in name, a rotated file's name or
// path, and false for any other name: a sibling file, such as the gateway's
// audit-gateway.jsonl, is never a rotated file.
func (f *File) backupTime(name string) (time.Time, bool) {
	_, stem, ext := f.nameParts()
	middle, ok := strings.CutPrefix(filepath.Base(name), stem+"-")
	if !ok {
		return time.Time{}, false
	}
	if middle, ok = strings.CutSuffix(middle, ext); !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(backupTimeFormat, middle)
	if err != nil || at.Format(backupTimeFormat) != middle {
		return time.Time{}, false
	}
	return at, true
}

// prune deletes the oldest rotated files beyond MaxBackups. A file it
// cannot delete is reported and tried again after the next rotation.
func (f *File) prune() {
	if f.opts.MaxBackups == 0 {
		return
	}
	names, err := f.backups()
	if err != nil {
		f.report(fmt.Errorf("list rotated audit files: %w", err))
		return
	}
	for _, name := range names[:max(len(names)-f.opts.MaxBackups, 0)] {
		if err := f.opts.remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			f.report(fmt.Errorf("delete a rotated audit file beyond the backups kept: %w", err))
		}
	}
}

func (f *File) report(err error) {
	if f.opts.Report != nil {
		f.opts.Report(err)
	}
}

// open opens the file at path, noting whether it ends in a partial line.
// When it created the file, or a rotation renamed one, it syncs the
// directory, so the new file and the rename survive a crash with the
// records synced in them. When that sync fails, it removes the empty file it
// created and fails, so the next open, in this process or the next one,
// creates the file again and syncs again.
func (f *File) open() error {
	file, size, created, midLine, err := openAppend(f.path)
	if err != nil {
		return err
	}
	if created {
		f.dirUnsynced = true
	}
	if f.dirUnsynced {
		if err := f.opts.syncDir(filepath.Dir(f.path)); err != nil {
			opened, _ := file.Stat()
			_ = file.Close()
			if created && size == 0 {
				removeIfSame(f.path, opened)
			}
			return fmt.Errorf("sync the audit file's directory: %w", err)
		}
		f.dirUnsynced = false
	}
	f.f, f.size, f.fresh, f.midLine = file, size, true, midLine
	return nil
}

// removeIfSame removes the file at path if it is still the file opened,
// described by opened, and not one put there since.
func removeIfSame(path string, opened os.FileInfo) {
	if opened == nil {
		return
	}
	if current, err := os.Stat(path); err == nil && os.SameFile(opened, current) {
		_ = os.Remove(path)
	}
}

// Stat returns the FileInfo of the file the next record is written to, or
// of the file at the path when none is open.
func (f *File) Stat() (os.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.f != nil {
		return f.f.Stat()
	}
	return os.Stat(f.path)
}

// openAppend opens the regular file at path for appending, creating it with
// mode 0600. It returns the file, its size, whether it created the file,
// and whether the file ends in a partial line.
func openAppend(path string) (file *os.File, size int64, created, midLine bool, err error) {
	// Checked before opening too, since opening a FIFO blocks until the
	// other end opens it.
	info, err := os.Stat(path)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return nil, 0, false, false, ErrNotRegularFile
	case errors.Is(err, os.ErrNotExist):
		created = true
	}
	// Opened for reading as well, to read the file's last byte, unless the
	// file may only be written; writes only append either way.
	readable := true
	file, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if errors.Is(err, os.ErrPermission) {
		readable = false
		file, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if err != nil {
		return nil, 0, false, false, err
	}
	info, err = file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, false, false, fmt.Errorf("stat the audit file: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, false, false, ErrNotRegularFile
	}
	size = info.Size()
	return file, size, created, endsMidLine(file, size, readable), nil
}

// endsMidLine reports whether f, size bytes long, ends in a partial line.
// A non-empty file whose last byte it cannot read is taken to.
func endsMidLine(f *os.File, size int64, readable bool) bool {
	if size == 0 {
		return false
	}
	if !readable {
		return true
	}
	last := make([]byte, 1)
	n, _ := f.ReadAt(last, size-1)
	return n != 1 || last[0] != '\n'
}

// syncDir syncs the directory dir, so a file created or renamed in it
// stays there after a crash. Windows, and a file system that cannot sync a
// directory, such as some FUSE volumes, have nothing to sync.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}
