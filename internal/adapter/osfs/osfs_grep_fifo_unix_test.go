//go:build unix

package osfs

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/tool"
)

func TestGrepSkipsFIFOWithoutBlocking(t *testing.T) {
	ws, root := newGrepWorkspace(t, map[string][]byte{"match.txt": []byte("needle\n")})
	if err := syscall.Mkfifo(filepath.Join(root, "pipe.txt"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	// The walk filters FIFOs by type; the open helper is the guard for a FIFO
	// swapped in after the walk, so exercise it directly too.
	done := make(chan error, 1)
	go func() {
		f, err := openConfinedRegular(ws.fs.r, "pipe.txt")
		if f != nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errGrepNotRegular) {
			t.Fatalf("openConfinedRegular(FIFO) = %v, want errGrepNotRegular", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("openConfinedRegular blocked on a FIFO")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, glob := range []string{"", "*.txt"} {
		got, err := ws.Grep(ctx, "needle", glob)
		if err != nil {
			t.Fatalf("Grep(%q): %v", glob, err)
		}
		if want := []tool.GrepMatch{{Path: "match.txt", Line: 1, Text: "needle"}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("Grep(%q) = %#v, want %#v", glob, got, want)
		}
	}
}
