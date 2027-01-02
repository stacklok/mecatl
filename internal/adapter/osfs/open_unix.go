//go:build unix

package osfs

import (
	"os"
	"syscall"
)

// grepOpenFlags opens Grep candidates without blocking: a FIFO or device
// raced in after the directory walk returns immediately and is then rejected
// by the regular-file check instead of hanging the search.
const grepOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
