package toolexec

import (
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Concurrency is the closed in-memory scheduling class of one requested tool
// call. The zero value is ConcurrencySerial so omitted or default
// classification is always safe.
type Concurrency int

const (
	// ConcurrencySerial marks a call that must run as a serial barrier: it
	// cannot prepare or execute until all earlier calls in the response have
	// settled, and no later call in the response may prepare or execute until it
	// settles. Use this for mutating tools, argument-dependent parent-mutating
	// calls, or any call requiring exclusive execution.
	ConcurrencySerial Concurrency = iota
	// ConcurrencyParallelRead marks a read-only call eligible to overlap with
	// adjacent ConcurrencyParallelRead calls in the same wave and commit its
	// ToolDisposition independently as soon as it finishes.
	ConcurrencyParallelRead
)

// String returns a stable lowercase label, or Concurrency(n) for unknown
// values.
func (c Concurrency) String() string {
	switch c {
	case ConcurrencySerial:
		return "serial"
	case ConcurrencyParallelRead:
		return "parallel-read"
	}
	return "Concurrency(" + strconv.Itoa(int(c)) + ")"
}

// valid reports whether c is a defined Concurrency value.
func (c Concurrency) valid() bool {
	return c == ConcurrencySerial || c == ConcurrencyParallelRead
}

// ClassifyInput is the immutable input to Classifier.Classify. It intentionally
// carries only the requested call (no Snapshot, context, or error) so
// scheduling classification stays a pure, side-effect-free inspection of the
// call's tool name, raw argument bytes, and scoped identity.
type ClassifyInput struct {
	// Call is the accepted requested call to classify.
	Call session.RequestedCallView
}

// Classifier is an optional interface implemented by an Executor to classify
// requested tool calls for concurrent scheduling by Batch. An Executor that
// does not implement Classifier defaults every call to ConcurrencySerial.
//
// Classify is the sole scheduling classification seam: Batch runs Classify for
// all calls of a response sequentially on the caller's coordinator goroutine
// before preparing or committing any call. Returning any value outside the
// closed Concurrency vocabulary fails closed with ErrCaptureFailed before any
// commit is appended.
//
// Provisional: the two-value Concurrency vocabulary and argument-only
// ClassifyInput (without Snapshot) cover read-parallel / mutate-serial
// scheduling; revisit if future tool-catalog or hook subsystems (#2670, #3293)
// demonstrate a need for richer scheduling classes.
type Classifier interface {
	// Classify inspects in.Call and returns its scheduling class. It must be
	// pure and side-effect-free and must not mutate input backing.
	Classify(in ClassifyInput) Concurrency
}

// classify returns exec's scheduling class for call and whether the returned
// value is valid. Executors that do not implement Classifier default to
// ConcurrencySerial.
func classify(exec Executor, call session.RequestedCallView) (Concurrency, bool) {
	c, ok := exec.(Classifier)
	if !ok {
		return ConcurrencySerial, true
	}
	v := c.Classify(ClassifyInput{Call: call})
	return v, v.valid()
}
