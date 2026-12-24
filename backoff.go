package shm

import (
	"context"
	"runtime"
	"time"
)

const (
	defaultSpinCount  = 32
	defaultYieldCount = 16
	defaultMinSleep   = 50 * time.Microsecond
	defaultMaxSleep   = time.Millisecond
)

// BackoffConfig configures the three-stage adaptive backoff used by blocking operations.
//
// A zero field selects its default. A negative SpinCount or YieldCount disables that stage
// (0 spins / 0 yields), so blocking operations go straight to the next stage.
type BackoffConfig struct {
	// SpinCount is the number of tight spin retries before yielding (0 = default, <0 = none).
	SpinCount int
	// YieldCount is the number of runtime.Gosched() retries before sleeping (0 = default, <0 = none).
	YieldCount int
	// MinSleep is the initial exponential sleep duration (<=0 = default).
	MinSleep time.Duration
	// MaxSleep caps the exponential sleep duration (<=0 = default; raised to MinSleep if smaller).
	MaxSleep time.Duration
}

func defaultBackoffConfig() BackoffConfig {
	return BackoffConfig{
		SpinCount:  defaultSpinCount,
		YieldCount: defaultYieldCount,
		MinSleep:   defaultMinSleep,
		MaxSleep:   defaultMaxSleep,
	}
}

// normalizeBackoffConfig resolves defaults. It is idempotent: a normalized config
// never contains zero counts (disabled stages are kept as -1).
func normalizeBackoffConfig(cfg BackoffConfig) BackoffConfig {
	def := defaultBackoffConfig()
	if cfg.SpinCount == 0 {
		cfg.SpinCount = def.SpinCount
	} else if cfg.SpinCount < 0 {
		cfg.SpinCount = -1
	}
	if cfg.YieldCount == 0 {
		cfg.YieldCount = def.YieldCount
	} else if cfg.YieldCount < 0 {
		cfg.YieldCount = -1
	}
	if cfg.MinSleep <= 0 {
		cfg.MinSleep = def.MinSleep
	}
	if cfg.MaxSleep <= 0 {
		cfg.MaxSleep = def.MaxSleep
	}
	if cfg.MaxSleep < cfg.MinSleep {
		cfg.MaxSleep = cfg.MinSleep
	}
	return cfg
}

type backoff struct {
	spins  int
	yields int
	minS   time.Duration
	maxS   time.Duration
	step   int
	sleep  time.Duration
	timer  *time.Timer
}

func newBackoff(cfg BackoffConfig) backoff {
	cfg = normalizeBackoffConfig(cfg)
	return backoff{
		spins:  max(cfg.SpinCount, 0),
		yields: max(cfg.YieldCount, 0),
		minS:   cfg.MinSleep,
		maxS:   cfg.MaxSleep,
		sleep:  cfg.MinSleep,
	}
}

func (b *backoff) reset() {
	b.step = 0
	b.sleep = b.minS
}

func (b *backoff) close() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}

func (b *backoff) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if b.step < b.spins {
		b.step++
		return nil
	}
	if b.step < b.spins+b.yields {
		b.step++
		runtime.Gosched()
		return nil
	}

	// Go >= 1.23 timer semantics (go.mod declares 1.23): Reset/Stop never leave a stale
	// value in the channel, so no drain is required.
	d := b.sleep
	if b.timer == nil {
		b.timer = time.NewTimer(d)
	} else {
		b.timer.Reset(d)
	}

	select {
	case <-ctx.Done():
		b.timer.Stop()
		return ctx.Err()
	case <-b.timer.C:
	}

	next := b.sleep * 2
	if next > b.maxS || next <= 0 {
		next = b.maxS
	}
	b.sleep = next
	return nil
}
