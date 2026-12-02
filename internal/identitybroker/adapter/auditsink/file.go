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

// OpenFile opens the audit file at path for appending, creating it with
// mode 0600 if it does not exist, for a Sink to write to. When the file
// ends in a partial line, as when an earlier process stopped part way
// through a record, OpenFile ends that line with a newline, so the next
// record, whoever writes it, does not join it; the partial line itself stays
// as it is. A non-empty file it cannot read is taken to end in a partial
// line, so at worst it gains one empty line.
func OpenFile(path string) (*os.File, error) {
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
	if endsMidLine(f, info.Size(), readable) {
		if _, err := f.Write([]byte{'\n'}); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("end the partial last line of the audit file: %w", err)
		}
	}
	return f, nil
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
