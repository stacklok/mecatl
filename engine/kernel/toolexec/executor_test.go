package toolexec

import "testing"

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
