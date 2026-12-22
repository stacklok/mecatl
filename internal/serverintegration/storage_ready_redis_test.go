package serverintegration

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/stacklok/mecatl/adapters/redisstore"
)

// miniredisRun starts an in-process miniredis for the StorageReady tests.
func miniredisRun() (*miniredis.Miniredis, error) { return miniredis.Run() }

// redisstoreNew wraps redisstore.New for the StorageReady tests.
func redisstoreNew(addr string) (*redisstore.Store, error) { return redisstore.New(addr) }

// TestStorageReadyRedis: a Redis-backed service's StorageReady pings the SAME
// store the Service serves traffic through. Over a live miniredis it reports
// true; after the broker closes it reports false (so /readyz flips not-ready on
// a Redis outage). Built inline (newDrainTestService uses memstore).
func TestStorageReadyRedis(t *testing.T) {
	mr, err := miniredisRun()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	defer mr.Close()
	st, err := redisstoreNew(mr.Addr())
	if err != nil {
		t.Fatalf("redisstore.New: %v", err)
	}
	defer st.Close()
	svc := newStorageReadyTestService(t, st)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !svc.StorageReady(ctx) {
		t.Error("StorageReady on a live miniredis = false, want true")
	}
	mr.Close()
	// After the broker closes, the ping must fail (a short-timeout ctx keeps it
	// from wedging). Allow a brief window for the client to notice.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pingCtx, pingCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if !svc.StorageReady(pingCtx) {
			pingCancel()
			return
		}
		pingCancel()
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("StorageReady on a closed miniredis stayed true, want false (Redis outage → /readyz not-ready)")
}
