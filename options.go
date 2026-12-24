package shm

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Finder resolves a logical shared memory name to a filesystem path.
type Finder func(name string) string

// RingMode selects the concurrency model of a Ring[T] or ByteRing.
type RingMode uint32

const (
	// ModeSPSC is single-producer, single-consumer (default, wait-free when overwrite is disabled).
	ModeSPSC RingMode = 1
	// ModeMPSC is multi-producer, single-consumer (ByteRing only).
	ModeMPSC RingMode = 2
	// ModeMPMC is multi-producer, multi-consumer (2x-stepped Vyukov lock-free ring).
	ModeMPMC RingMode = 3
)

func (m RingMode) String() string {
	switch m {
	case ModeSPSC:
		return "SPSC"
	case ModeMPSC:
		return "MPSC"
	case ModeMPMC:
		return "MPMC"
	default:
		return fmt.Sprintf("RingMode(%d)", uint32(m))
	}
}

const (
	defaultPerm           fs.FileMode = 0o600
	defaultDirPerm        fs.FileMode = 0o755
	defaultMaxMessageSize             = 4096
	defaultCheckThreshold             = 64
	defaultStallTimeout               = 5 * time.Second
	defaultMaxWorkers                 = 128
	maxAllowedWorkers                 = 4096
)

// RecoveryConfig configures automatic crash detection and recovery for lock-free rings.
type RecoveryConfig struct {
	// CheckThreshold is the number of consecutive stalls at the same position before probing worker liveness.
	CheckThreshold int
	// Deprecated: StallTimeout is ignored. Recovery is driven solely by kernel liveness locks and
	// per-slot owner tokens, so no time-based fallback is needed.
	StallTimeout time.Duration
	// MaxWorkers is the maximum number of concurrently attached handles sharing kernel liveness locks.
	MaxWorkers int
}

func defaultRecoveryConfig() RecoveryConfig {
	return RecoveryConfig{
		CheckThreshold: defaultCheckThreshold,
		StallTimeout:   defaultStallTimeout,
		MaxWorkers:     defaultMaxWorkers,
	}
}

func normalizeRecoveryConfig(cfg RecoveryConfig) (RecoveryConfig, error) {
	def := defaultRecoveryConfig()
	if cfg.CheckThreshold <= 0 {
		cfg.CheckThreshold = def.CheckThreshold
	}
	if cfg.StallTimeout <= 0 {
		cfg.StallTimeout = def.StallTimeout
	}
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = def.MaxWorkers
	}
	if cfg.MaxWorkers > maxAllowedWorkers {
		return RecoveryConfig{}, fmt.Errorf("%w: MaxWorkers %d exceeds limit %d", ErrInvalidOption, cfg.MaxWorkers, maxAllowedWorkers)
	}
	return cfg, nil
}

// Option configures OpenRegion, New[T], and Remove.
type Option interface {
	applyRegion(*regionOptions)
}

// RingOption configures NewRing[T], AttachRing[T], NewByteRing, and AttachByteRing.
type RingOption interface {
	applyRing(*ringOptions)
}

type commonOption func(*regionOptions)

func (f commonOption) applyRegion(o *regionOptions) {
	f(o)
}

func (f commonOption) applyRing(o *ringOptions) {
	f(&o.regionOptions)
}

type regionOnlyOption func(*regionOptions)

func (f regionOnlyOption) applyRegion(o *regionOptions) {
	f(o)
}

type ringOnlyOption func(*ringOptions)

func (f ringOnlyOption) applyRing(o *ringOptions) {
	f(o)
}

type regionOptions struct {
	name        string
	finder      Finder
	finderSet   bool
	force       bool
	perm        fs.FileMode
	permSet     bool
	syncOnClose bool
	preallocate bool
	createOnly  bool
	openOnly    bool
	readOnly    bool
}

type ringOptions struct {
	regionOptions

	mode          RingMode
	modeSet       bool
	overwrite     bool
	overwriteSet  bool
	maxMsgSize    int
	maxMsgSizeSet bool
	slotCount     uint64
	slotCountSet  bool
	paddedSlots   bool
	paddedSet     bool
	backoffCfg    BackoffConfig
	autoRecover   bool
	autoRecSet    bool
	recoveryCfg   RecoveryConfig
	recoverySet   bool
	maxWorkersSet bool
}

func defaultRegionOptions() regionOptions {
	return regionOptions{
		finder:      defaultFinder,
		perm:        defaultPerm,
		preallocate: defaultPreallocate,
	}
}

func defaultRingOptions() ringOptions {
	return ringOptions{
		regionOptions: defaultRegionOptions(),
		mode:          ModeSPSC,
		backoffCfg:    defaultBackoffConfig(),
		autoRecover:   true,
		recoveryCfg:   defaultRecoveryConfig(),
	}
}

func (o *regionOptions) validate(fallbackName string) error {
	if o.finderSet && o.finder == nil {
		return fmt.Errorf("%w: finder cannot be nil", ErrInvalidOption)
	}
	if o.finder == nil {
		o.finder = defaultFinder
	}
	if o.name == "" {
		o.name = fallbackName
	}
	if err := validateName(o.name); err != nil {
		return err
	}
	if o.createOnly && o.openOnly {
		return fmt.Errorf("%w: WithCreateOnly and WithOpenOnly conflict", ErrInvalidOption)
	}
	if o.readOnly && (o.force || o.createOnly) {
		return fmt.Errorf("%w: WithReadOnly conflicts with WithForce/WithCreateOnly", ErrInvalidOption)
	}
	return nil
}

// validateName rejects names that could escape the finder's base directory
// (absolute paths, ".." components, volume names), empty names, NUL bytes,
// and names ending in a path separator.
func validateName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: invalid shared memory name %q", ErrInvalidOption, name)
	}
	if strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("%w: shared memory name contains NUL byte", ErrInvalidOption)
	}
	if strings.HasSuffix(name, string(os.PathSeparator)) || strings.HasSuffix(name, "/") {
		return fmt.Errorf("%w: invalid shared memory name %q", ErrInvalidOption, name)
	}
	if !filepath.IsLocal(name) || !filepath.IsLocal(filepath.FromSlash(name)) {
		return fmt.Errorf("%w: shared memory name %q must be a local relative path", ErrInvalidOption, name)
	}
	clean := filepath.Base(filepath.Clean(name))
	if clean == "." || clean == ".." || clean == string(os.PathSeparator) {
		return fmt.Errorf("%w: invalid shared memory name %q", ErrInvalidOption, name)
	}
	return nil
}

// WithName sets the logical shared memory name.
func WithName(name string) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.name = name
	})
}

// WithFinder overrides the path resolution function. Passing nil fails validation.
func WithFinder(fn Finder) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.finder = fn
		o.finderSet = true
	})
}

// WithForce rebuilds and zeroes the mapping if size, header, or layout does not match.
// When the existing mapping already matches completely, existing data is preserved.
func WithForce(force bool) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.force = force
	})
}

// WithPerm sets the Unix file mode (default 0600). When explicitly specified during creation,
// Fchmod is applied to bypass process umask restrictions.
func WithPerm(perm fs.FileMode) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.perm = perm
		o.permSet = true
	})
}

// WithSyncOnClose controls whether Close flushes dirty pages to disk (default false).
func WithSyncOnClose(sync bool) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.syncOnClose = sync
	})
}

// WithPreallocate controls whether Linux preallocates backing pages with fallocate (default true on Linux).
func WithPreallocate(prealloc bool) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.preallocate = prealloc
	})
}

// WithCreateOnly fails with ErrAlreadyExists if the target shared memory file already exists.
func WithCreateOnly(createOnly bool) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.createOnly = createOnly
	})
}

// WithOpenOnly fails with ErrNotFound if the target shared memory file does not exist.
func WithOpenOnly(openOnly bool) interface {
	Option
	RingOption
} {
	return commonOption(func(o *regionOptions) {
		o.openOnly = openOnly
	})
}

// WithReadOnly maps a Region or Object[T] read-only.
func WithReadOnly(readOnly bool) Option {
	return regionOnlyOption(func(o *regionOptions) {
		o.readOnly = readOnly
	})
}

// WithMode sets the queue concurrency mode (ModeSPSC, ModeMPSC, or ModeMPMC).
func WithMode(mode RingMode) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.mode = mode
		o.modeSet = true
	})
}

// WithOverwrite enables evicting the oldest entry when full (ModeSPSC only).
func WithOverwrite(overwrite bool) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.overwrite = overwrite
		o.overwriteSet = true
	})
}

// WithMaxMessageSize sets the max payload size in bytes for ByteRing.
func WithMaxMessageSize(bytes int) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.maxMsgSize = bytes
		o.maxMsgSizeSet = true
	})
}

// WithSlotCount explicitly overrides the power-of-2 slot count for fixed-slot ByteRing modes.
func WithSlotCount(count uint64) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.slotCount = count
		o.slotCountSet = true
	})
}

// WithPaddedSlots aligns ring slots to 128-byte cache lines to minimize false sharing under contention.
func WithPaddedSlots(padded bool) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.paddedSlots = padded
		o.paddedSet = true
	})
}

// WithBackoff configures the adaptive spin/yield/sleep backoff used by blocking operations.
func WithBackoff(cfg BackoffConfig) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.backoffCfg = normalizeBackoffConfig(cfg)
	})
}

// WithAutoRecover enables or disables kernel byte-range lock based crash auto-recovery (default true).
func WithAutoRecover(enabled bool) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.autoRecover = enabled
		o.autoRecSet = true
	})
}

// WithRecoveryConfig configures crash detection threshold, stall timeout, and MaxWorkers.
func WithRecoveryConfig(cfg RecoveryConfig) RingOption {
	return ringOnlyOption(func(o *ringOptions) {
		o.recoveryCfg = cfg
		o.recoverySet = true
		o.maxWorkersSet = cfg.MaxWorkers > 0
	})
}

func collectRegionOptions(opts []Option) (*regionOptions, error) {
	o := defaultRegionOptions()
	for _, opt := range opts {
		if opt != nil {
			opt.applyRegion(&o)
		}
	}
	return &o, nil
}

func collectRingOptions(opts []RingOption) (*ringOptions, error) {
	o := defaultRingOptions()
	for _, opt := range opts {
		if opt != nil {
			opt.applyRing(&o)
		}
	}
	o.backoffCfg = normalizeBackoffConfig(o.backoffCfg)
	rc, err := normalizeRecoveryConfig(o.recoveryCfg)
	if err != nil {
		return nil, err
	}
	o.recoveryCfg = rc
	return &o, nil
}
