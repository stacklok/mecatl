package serverintegration

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/serverkit/server"
)

// TestGapMarkerObservedCrossProcess is AC7.7: the best-effort durable
// gap marker, when it lands, is observed by watchers in a SECOND process.
//
// Two independent Services over two independent jsonlstore handles on ONE
// directory model two replicas — the same shape Scenario 6 uses, and the only
// honest one available offline: what makes cross-process observation work is that
// the marker is a durable record, not an in-memory notification, so a second
// adapter instance reading the same bytes is exactly the property under test.
//
// Note what this test does NOT claim. It proves the marker is observable WHEN IT
// LANDS. The append-gap guarantee is deliberately weaker than an absolute: a failed
// append consumes no position, so it leaves nothing for another process to see,
// and a total backend outage cannot record its own failure. Writer A's
// AppendEvent fails while its AppendGap succeeds precisely because that is the
// LIKELY failure the tier covers — one rejected record — and not the outage it
// does not.
func TestGapMarkerObservedCrossProcess(t *testing.T) {
	dir := t.TempDir()

	writerStore, err := jsonlstore.New(dir)
	if err != nil {
		t.Fatalf("writer store: %v", err)
	}
	readerStore, err := jsonlstore.New(dir)
	if err != nil {
		t.Fatalf("reader store: %v", err)
	}

	// Process A: its event appends fail, its gap marker lands.
	writerLog := newCountingCursorLog(writerStore)
	writerSvc, writerClient, id := watchedRun(t, writerLog)

	// Process B: a separate Service over a separate handle on the same bytes.
	readerSvc := watchService(t, readerStore, false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	envelopes, err := readerSvc.WatchSessionEvents(ctx, id, "", "")
	if err != nil {
		t.Fatalf("cross-process watch: %v", err)
	}

	sawGap := false
	sawBoundary := false
	var secondRun chan struct{}
	for env, iterErr := range envelopes {
		if iterErr != nil {
			t.Fatalf("cross-process watch: %v", iterErr)
		}
		if env.Phase == server.WatchPhaseGap {
			sawGap = true
			if env.Event != nil {
				t.Fatal("a gap frame carries an event; a gap is a delivery-envelope phase, never a session.Event")
			}
			if env.Cursor == "" {
				t.Fatal("a gap frame carries no cursor; it occupies a real append position and cursors must advance past it")
			}
			break
		}
		if env.Event == nil && env.Phase == server.WatchPhaseLive && !sawBoundary {
			sawBoundary = true
			writerLog.failAppends(true)
			secondRun = driveRunBackground(t, writerClient, id, "second")
		}
	}
	if secondRun != nil {
		waitRun(t, secondRun)
	}
	if !sawGap {
		t.Fatal("the second process never observed the durable gap marker writer A recorded")
	}
	_ = writerSvc
}
