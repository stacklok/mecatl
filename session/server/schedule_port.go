package server

import (
	"context"
	"time"

	"github.com/stacklok/mecatl/engine/port"
)

// ScheduleFirer is the in-process scheduler a Service fires manual schedules
// through, stops on Close and drains on Drain. The concrete tick loop lives in
// internal/adapter/scheduler, which this package does not import: composition
// builds it and hands it over through Config.Scheduler or Service.SetScheduler.
//
// FireNow reports a rejected manual fire with one of the engine/port sentinels
// (port.ErrFireNowDisabled, port.ErrFireNowOverlap, port.ErrFireNowExhausted,
// port.ErrFireNowNotLeader), matched with errors.Is. The Service maps each to its own
// error (ErrScheduleDisabled, ErrFireNowOverlap, ErrScheduleExhausted,
// ErrScheduleNotLeader) and appends the firer's error text to the message, so
// the text the firer gives its sentinels is part of what a client sees.
//
// Stop must be idempotent: Service.Close and the composition's own closer both
// call it.
//
// A typed nil pointer stored in a ScheduleFirer is a non-nil interface. Only an
// untyped nil clears or omits the firer.
type ScheduleFirer interface {
	// FireNow fires the named schedule once, now, outside its cadence.
	FireNow(ctx context.Context, name string, now time.Time) (port.ScheduleFire, error)
	// Stop cancels the tick loop and joins in-flight fires.
	Stop() error
	// Drain stops new fires from starting; in-flight fires finish.
	Drain()
}
