//go:build !unix

package osfs

import "os"

// grepOpenFlags opens Grep candidates read-only; non-Unix platforms have no
// FIFO open that blocks, and the regular-file check still rejects other types.
const grepOpenFlags = os.O_RDONLY
