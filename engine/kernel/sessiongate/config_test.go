package sessiongate_test

import (
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestConfigValidate(t *testing.T) {
	good := sessiongate.Config{Clock: newFakeClock(), CommitTimeout: commitTimeout}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid config = %v", err)
	}
	noClock := good
	noClock.Clock = nil
	zero := good
	zero.CommitTimeout = 0
	negative := good
	negative.CommitTimeout = -1
	for name, cfg := range map[string]sessiongate.Config{"nil clock": noClock, "zero timeout": zero, "negative timeout": negative} {
		if err := cfg.Validate(); !errors.Is(err, sessiongate.ErrInvalid) {
			t.Errorf("%s: Validate() = %v", name, err)
		}
	}
}
