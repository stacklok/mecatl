package apiaudit

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/stacklok/toolhive-core/audit"
)

// maxQueued bounds the events waiting to be written; an event queued past
// it is dropped and reported.
const maxQueued = 1024

// admittedReserve is how many of maxQueued only events about admitted
// requests may fill: a refusal is dropped once fewer remain. Refusals come
// from anyone who reaches the API, so a flood of them must not crowd out the
// records of who was let in and which sessions they reached.
const admittedReserve = maxQueued / 4

// writeTimeout bounds the write of one event, as the broker's records are.
const writeTimeout = 10 * time.Second

var (
	errQueueFull   = errors.New("the mecak8s audit queue is full")
	errQueueClosed = errors.New("mecak8s closed before writing the record")
	// errInFlightAtClose reports the event being written when close gave
	// up: its write ends within its own deadline, after close returns, so it
	// may still reach the destination.
	errInFlightAtClose = errors.New("mecak8s closed while writing the record")
)

// queue writes events in the order they were queued, one at a time, apart
// from the request that caused them, so no request waits on the
// destination. A drainer goroutine runs only while events wait.
//
// Shortcut: the queue is in memory and bounded; an event dropped when it is full, left at close, or lost with the process is only reported to the diagnostics, and events are not numbered; removed by #2848 (lossless delivery and gap detection).
type queue struct {
	w          EventWriter
	notWritten func(typ, id string, err error)

	mu     sync.Mutex
	items  []*audit.AuditEvent
	closed bool
	// writing is the event the drainer is writing; nil between writes.
	writing *audit.AuditEvent
	// idle is closed when the running drainer exits; nil while none runs.
	idle chan struct{}
}

func newQueue(w EventWriter, notWritten func(typ, id string, err error)) *queue {
	return &queue{w: w, notWritten: notWritten}
}

// push queues ev, or reports it dropped when the queue is closed or full;
// a refusal finds the queue full once only admittedReserve slots remain.
func (q *queue) push(ev *audit.AuditEvent, refusal bool) {
	limit := maxQueued
	if refusal {
		limit -= admittedReserve
	}
	q.mu.Lock()
	var err error
	switch {
	case q.closed:
		err = errQueueClosed
	case len(q.items) >= limit:
		err = errQueueFull
	}
	if err != nil {
		q.mu.Unlock()
		q.notWritten(ev.Type, ev.Metadata.AuditID, err)
		return
	}
	q.items = append(q.items, ev)
	if q.idle == nil {
		q.idle = make(chan struct{})
		go q.drain(q.idle)
	}
	q.mu.Unlock()
}

// drain writes the queued events until none is left, then exits and closes
// idle.
func (q *queue) drain(idle chan struct{}) {
	for {
		q.mu.Lock()
		q.writing = nil
		if len(q.items) == 0 {
			q.idle = nil
			q.mu.Unlock()
			close(idle)
			return
		}
		ev := q.items[0]
		q.items[0] = nil
		q.items = q.items[1:]
		q.writing = ev
		q.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		if err := q.w.AppendEvent(ctx, ev); err != nil {
			q.notWritten(ev.Type, ev.Metadata.AuditID, err)
		}
		cancel()
	}
}

// close stops q accepting events and writes those queued until ctx ends.
// Each event still queued then is reported, and so is the one being
// written, if any: it finishes within its own deadline, after close
// returns, so it may still be written.
func (q *queue) close(ctx context.Context) {
	q.mu.Lock()
	q.closed = true
	idle := q.idle
	q.mu.Unlock()
	if idle == nil {
		return
	}
	select {
	case <-idle:
		return
	case <-ctx.Done():
	}
	q.mu.Lock()
	left, writing := q.items, q.writing
	q.items = nil
	q.mu.Unlock()
	for _, ev := range left {
		q.notWritten(ev.Type, ev.Metadata.AuditID, errQueueClosed)
	}
	if writing != nil {
		q.notWritten(writing.Type, writing.Metadata.AuditID, errInFlightAtClose)
	}
}
