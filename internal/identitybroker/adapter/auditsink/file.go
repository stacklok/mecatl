package auditsink

import (
	"errors"
	"fmt"
	"os"
)

// ErrNotRegularFile refuses an audit file that is not a regular file, such
// as a directory, /dev/stdout, or a FIFO: it cannot be synced, so every
// record would fail.
var ErrNotRegularFile = errors.New("the audit file is not a regular file")

// File is an audit file opened for a Sink: the *os.File, and whether the
// file ended in a partial line when it was opened.
type File struct {
	*os.File
	// midLine reports that the file ended in a partial line, so the Sink
	// writing to it starts its first write on a new line.
	midLine bool
}

// OpenFile opens the audit file at path for appending, creating it with
// mode 0600 if it does not exist, for a Sink to write to. It writes nothing.
// When the file ends in a partial line, as when an earlier process stopped
// part way through a record, the Sink given the File starts its first write
// with a newline, as it does after a torn write of its own: the newline goes
// in the same write and sync as that record, so a disk still full fails only
// the record, and the partial line itself stays as it is. A non-empty file
// it cannot read is taken to end in a partial line, so at worst it gains an
// empty line each time it is opened.
func OpenFile(path string) (*File, error) {
	// Checked before opening too, since opening a FIFO blocks until the
	// other end opens it.
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return nil, ErrNotRegularFile
	}
	// Opened for reading as well, to read the file's last byte, unless the
	// file may only be written; writes only append either way.
	readable := true
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if errors.Is(err, os.ErrPermission) {
		readable = false
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat the audit file: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, ErrNotRegularFile
	}
	return &File{File: f, midLine: endsMidLine(f, info.Size(), readable)}, nil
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
