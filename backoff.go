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
type BackoffConfig struct {
	// SpinCount is the number of tight spin retries before yielding.
	SpinCount int
	// YieldCount is the number of runtime.Gosched() retries before sleeping.
	YieldCount int
	// MinSleep is the initial exponential sleep duration.
	MinSleep time.Duration
	// MaxSleep caps the exponential sleep duration.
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

func normalizeBackoffConfig(cfg BackoffConfig) BackoffConfig {
	def := defaultBackoffConfig()
	if cfg.SpinCount < 0 {
		cfg.SpinCount = def.SpinCount
	}
	if cfg.YieldCount < 0 {
		cfg.YieldCount = def.YieldCount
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
	cfg   BackoffConfig
	step  int
	sleep time.Duration
	timer *time.Timer
}

func newBackoff(cfg BackoffConfig) backoff {
	cfg = normalizeBackoffConfig(cfg)
	return backoff{
		cfg:   cfg,
		sleep: cfg.MinSleep,
	}
}

func (b *backoff) reset() {
	b.step = 0
	b.sleep = b.cfg.MinSleep
}

func (b *backoff) close() {
	if b.timer != nil {
		if !b.timer.Stop() {
			select {
			case <-b.timer.C:
			default:
			}
		}
		b.timer = nil
	}
}

func (b *backoff) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if b.step < b.cfg.SpinCount {
		b.step++
		return nil
	}
	if b.step < b.cfg.SpinCount+b.cfg.YieldCount {
		b.step++
		runtime.Gosched()
		return nil
	}

	d := b.sleep
	if b.timer == nil {
		b.timer = time.NewTimer(d)
	} else {
		if !b.timer.Stop() {
			select {
			case <-b.timer.C:
			default:
			}
		}
		b.timer.Reset(d)
	}

	select {
	case <-ctx.Done():
		if !b.timer.Stop() {
			select {
			case <-b.timer.C:
			default:
			}
		}
		return ctx.Err()
	case <-b.timer.C:
	}

	next := b.sleep * 2
	if next > b.cfg.MaxSleep || next <= 0 {
		next = b.cfg.MaxSleep
	}
	b.sleep = next
	return nil
}
