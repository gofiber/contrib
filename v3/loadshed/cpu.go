package loadshed

import (
	"context"
	"math"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

// LoadCriteria interface for different types of load metrics.
type LoadCriteria interface {
	Metric(ctx context.Context) (float64, error)
	ShouldShed(metric float64) bool
}

// CPULoadCriteria for using CPU as a load metric.
type CPULoadCriteria struct {
	LowerThreshold float64
	UpperThreshold float64
	Interval       time.Duration
	Getter         CPUPercentGetter

	once   sync.Once
	cached atomic.Uint64
	cancel context.CancelFunc
}

// samplerSteps is the number of samples that make up one Interval, as long as
// that leaves minSamplerStep for each of them.
const samplerSteps = 10

// minSamplerStep is the minimum time from one sample to the next to prevent
// busy-spin when a custom getter returns instantly or the interval is tiny.
const minSamplerStep = 100 * time.Millisecond

// cpuSample is the CPU usage measured up to end.
type cpuSample struct {
	end     time.Time
	percent float64
}

func (c *CPULoadCriteria) startSampler() {
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel

	interval := c.Interval
	if interval <= 0 {
		interval = time.Second
	}
	step := max(interval/samplerSteps, minSamplerStep)

	// Mark cached as "no sample yet" so callers (e.g. waitForSample in tests)
	// can detect when the first real sample has been written.
	c.cached.Store(math.Float64bits(math.NaN()))

	go func() {
		// Create a stopped, drained timer. We Reset it after each sample()
		// so the sleep duration is measured from the right point in time.
		timer := time.NewTimer(0)
		if !timer.Stop() {
			<-timer.C
		}
		defer func() {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}()

		var window []cpuSample

		for ctx.Err() == nil {
			start := time.Now()

			// Measure a whole interval if there is no sample in the last one,
			// as at the start, and the next step of it otherwise.
			span := step
			if len(window) == 0 || start.Sub(window[len(window)-1].end) >= interval {
				window, span = nil, interval
			}

			if percent, ok := c.sample(ctx, span); ok {
				window = append(window, cpuSample{end: time.Now(), percent: percent})
				window, percent = slide(window, interval)
				c.cached.Store(math.Float64bits(percent))
			}

			// Safe to Reset: the channel was drained either by the initial
			// stop+drain above or by the previous <-timer.C in the select.
			timer.Reset(step - time.Since(start))
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
		}
	}()
}

// slide drops the samples that are older than interval and returns the others
// with their average, in which each counts for the time since the one before.
func slide(window []cpuSample, interval time.Duration) ([]cpuSample, float64) {
	from := window[len(window)-1].end.Add(-interval)
	for !window[0].end.After(from) {
		window = window[1:]
	}

	var sum float64
	for _, s := range window {
		sum += s.percent * float64(s.end.Sub(from))
		from = s.end
	}
	return window, sum / float64(interval)
}

// sample performs a single CPU measurement with panic recovery.
// If the getter fails or panics, it fails open (cached → 0) and returns false.
func (c *CPULoadCriteria) sample(ctx context.Context, interval time.Duration) (percent float64, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			// Fail open: treat CPU as idle so the middleware never sheds
			// based on a panicking getter.
			c.cached.Store(math.Float64bits(0))
		}
	}()

	percentages, err := c.Getter.PercentWithContext(ctx, interval, false)
	if err != nil || len(percentages) == 0 || math.IsNaN(percentages[0]) || math.IsInf(percentages[0], 0) {
		// Fail open on errors and on results without a usable value: treat
		// CPU as idle so the middleware never sheds based on stale high values.
		c.cached.Store(math.Float64bits(0))
		return 0, false
	}
	return percentages[0], true
}

// Stop terminates the background CPU sampler goroutine.
// It is safe to call Stop concurrently and multiple times (context.CancelFunc
// is idempotent). Stop also interrupts any in-progress CPU sampling call,
// so shutdown is responsive regardless of the configured Interval.
// If called before the sampler has started, no goroutine is ever launched.
func (c *CPULoadCriteria) Stop() {
	c.once.Do(func() {
		// If Stop is called before Metric/New, set a no-op cancel without
		// starting the sampler goroutine. sync.Once guarantees that either
		// this func or startSampler runs, never both.
		c.cancel = func() {}
	})
	c.cancel()
}

// Metric returns the CPU usage percentage, averaged over the last Interval.
// On the first call it starts a background goroutine that continuously
// samples CPU usage, so individual requests are never blocked waiting for
// a CPU measurement.
// Before the first sample completes, it returns 0 (allowing requests through).
// On sampling errors the cached value is reset to 0, preserving fail-open
// behaviour: ShouldShed(0) is always false, so requests are allowed through.
// The context is not used, as no request waits for a measurement.
func (c *CPULoadCriteria) Metric(_ context.Context) (float64, error) {
	c.once.Do(c.startSampler)
	value := math.Float64frombits(c.cached.Load())
	if math.IsNaN(value) {
		// Before the first successful sample, the cached value may be a NaN
		// sentinel. Expose this as 0 to preserve the documented fail-open
		// behaviour.
		value = 0
	}
	return value, nil
}

func (c *CPULoadCriteria) ShouldShed(metric float64) bool {
	if metric > c.UpperThreshold*100 {
		return true
	} else if metric > c.LowerThreshold*100 {
		rejectionProbability := (metric - c.LowerThreshold*100) / (c.UpperThreshold - c.LowerThreshold)
		// #nosec G404
		return rand.Float64()*100 < rejectionProbability
	}
	return false
}

// CPUPercentGetter measures the CPU usage over interval, which is only a part
// of CPULoadCriteria.Interval in most calls.
type CPUPercentGetter interface {
	PercentWithContext(ctx context.Context, interval time.Duration, percpu bool) ([]float64, error)
}

// DefaultCPUPercentGetter leaves out the time a CPU idles while a task waits for I/O (Linux iowait), as it
// could run other work.
type DefaultCPUPercentGetter struct{}

func (*DefaultCPUPercentGetter) PercentWithContext(ctx context.Context, interval time.Duration, percpu bool) ([]float64, error) {
	// macOS may answer reads less than a second apart from a cache, which looks like an idle CPU.
	if runtime.GOOS == "darwin" && interval > 0 {
		interval = max(interval, time.Second)
	}
	return cpu.PercentWithContext(ctx, interval, percpu)
}
