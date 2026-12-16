package toolexec

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

type serialOnlyExecutor struct{}

func (serialOnlyExecutor) Prepare(context.Context, PrepareInput) (Preparation, error) {
	return Preparation{}, nil
}

func (serialOnlyExecutor) Execute(context.Context, ExecuteInput) (Outcome, error) {
	return Outcome{}, nil
}

type classifyingExecutor struct {
	serialOnlyExecutor
	fn func(ClassifyInput) Concurrency
}

func (e classifyingExecutor) Classify(in ClassifyInput) Concurrency {
	return e.fn(in)
}

func TestConcurrencyZeroAndString(t *testing.T) {
	var zero Concurrency
	if zero != ConcurrencySerial {
		t.Fatalf("zero Concurrency = %v, want ConcurrencySerial", zero)
	}
	for c, want := range map[Concurrency]string{
		ConcurrencySerial:       "serial",
		ConcurrencyParallelRead: "parallel-read",
		Concurrency(-1):         "Concurrency(-1)",
		Concurrency(2):          "Concurrency(2)",
	} {
		if got := c.String(); got != want {
			t.Errorf("Concurrency(%d).String() = %q, want %q", int(c), got, want)
		}
	}
}

func TestConcurrencyValid(t *testing.T) {
	if !ConcurrencySerial.valid() {
		t.Error("ConcurrencySerial.valid() = false, want true")
	}
	if !ConcurrencyParallelRead.valid() {
		t.Error("ConcurrencyParallelRead.valid() = false, want true")
	}
	for _, invalid := range []Concurrency{-1, 2, 99} {
		if invalid.valid() {
			t.Errorf("Concurrency(%d).valid() = true, want false", int(invalid))
		}
	}
}

func TestClassify(t *testing.T) {
	var zeroCall session.RequestedCallView

	t.Run("default non-classifier executor", func(t *testing.T) {
		got, ok := classify(serialOnlyExecutor{}, zeroCall)
		if !ok || got != ConcurrencySerial {
			t.Fatalf("classify(serialOnlyExecutor) = (%v, %v), want (serial, true)", got, ok)
		}
	})

	t.Run("classifier returns valid classes", func(t *testing.T) {
		for _, want := range []Concurrency{ConcurrencySerial, ConcurrencyParallelRead} {
			var called bool
			exec := classifyingExecutor{
				fn: func(in ClassifyInput) Concurrency {
					called = true
					if in.Call.ID() != zeroCall.ID() {
						t.Errorf("ClassifyInput.Call.ID() = %v, want %v", in.Call.ID(), zeroCall.ID())
					}
					return want
				},
			}
			got, ok := classify(exec, zeroCall)
			if !called {
				t.Fatalf("Classify was not invoked for %v", want)
			}
			if !ok || got != want {
				t.Fatalf("classify(%v) = (%v, %v), want (%v, true)", want, got, ok, want)
			}
		}
	})

	t.Run("classifier returns invalid class", func(t *testing.T) {
		for _, invalid := range []Concurrency{-1, 2, 42} {
			exec := classifyingExecutor{
				fn: func(ClassifyInput) Concurrency { return invalid },
			}
			got, ok := classify(exec, zeroCall)
			if ok || got != invalid {
				t.Fatalf("classify(%d) = (%v, %v), want (%v, false)", int(invalid), got, ok, invalid)
			}
		}
	})
}
