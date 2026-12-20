package modelresilience

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
)

func TestConfigValidate(t *testing.T) {
	clock := newFakeClock()
	valid := Config{Clock: clock}
	tests := []struct {
		name   string
		mutate func(*Config)
		ok     bool
	}{
		{"zero durations", func(*Config) {}, true},
		{"base without max", func(c *Config) { c.BaseBackoff = time.Hour }, true},
		{"base equals max", func(c *Config) { c.BaseBackoff, c.MaxBackoff = time.Second, time.Second }, true},
		{"nil clock", func(c *Config) { c.Clock = nil }, false},
		{"negative attempts", func(c *Config) { c.MaxAttempts = -1 }, false},
		{"negative recovery budget", func(c *Config) { c.RecoveryBudget = -1 }, false},
		{"negative base backoff", func(c *Config) { c.BaseBackoff = -1 }, false},
		{"negative max backoff", func(c *Config) { c.MaxBackoff = -1 }, false},
		{"negative per-attempt timeout", func(c *Config) { c.PerAttemptTimeout = -1 }, false},
		{"negative stream idle timeout", func(c *Config) { c.StreamIdleTimeout = -1 }, false},
		{"negative slow first byte", func(c *Config) { c.SlowFirstByteThreshold = -1 }, false},
		{"negative silent stall", func(c *Config) { c.SilentStallThreshold = -1 }, false},
		{"base exceeds max", func(c *Config) { c.BaseBackoff, c.MaxBackoff = 2*time.Second, time.Second }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid
			tt.mutate(&cfg)
			err := cfg.Validate()
			if tt.ok != (err == nil) {
				t.Fatalf("Validate() = %v, want ok=%v", err, tt.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("Validate() = %v, want ErrInvalidConfig", err)
			}
			if _, werr := Wrap(&scriptInvoker{}, cfg); (werr == nil) != tt.ok || (werr != nil && !errors.Is(werr, ErrInvalidConfig)) {
				t.Fatalf("Wrap() = %v, want ok=%v", werr, tt.ok)
			}
		})
	}
}

func TestWrapRejectsNilInnerAndNormalizes(t *testing.T) {
	if _, err := Wrap(nil, Config{Clock: newFakeClock()}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Wrap(nil) = %v, want ErrInvalidConfig", err)
	}
	inv, err := Wrap(&scriptInvoker{}, Config{Clock: newFakeClock()})
	if err != nil {
		t.Fatal(err)
	}
	if inv.cfg.MaxAttempts != 1 || inv.cfg.Rand == nil {
		t.Fatalf("normalized cfg = %+v, want MaxAttempts 1 and Rand set", inv.cfg)
	}
	if r := inv.cfg.Rand(); r < 0 || r >= 1 {
		t.Fatalf("default Rand() = %v, want [0, 1)", r)
	}
}

func TestInvokeNilEmitIsNoOp(t *testing.T) {
	clock := newFakeClock()
	inner := &scriptInvoker{attempts: []attemptFunc{
		func(_ context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			emit(contentDelta("hi"))
			return success(), nil
		},
	}}
	inv := mustWrap(t, inner, Config{Clock: clock, SlowFirstByteThreshold: time.Second})
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
	if err != nil || out.Response == nil {
		t.Fatalf("Invoke() = %+v, %v", out, err)
	}
}
