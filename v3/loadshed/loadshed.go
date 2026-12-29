package loadshed

import (
	"time"

	"github.com/gofiber/fiber/v3"
)

type Config struct {
	// Function to skip this middleware when returned true.
	Next func(c fiber.Ctx) bool

	// Criteria defines the criteria to be used for load shedding.
	Criteria LoadCriteria

	// OnShed defines a custom handler that will be executed if a request should
	// be rejected.
	//
	// Its result is the answer to the request: returning `nil` without writing
	// to the response sends an empty 200. Return `c.Next()` to let the request
	// proceed to the next handler.
	OnShed func(c fiber.Ctx) error
}

var ConfigDefault = Config{
	Next: nil,
	Criteria: &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       10 * time.Second, // Evaluate the average CPU usage over the last 10 seconds.
		Getter:         &DefaultCPUPercentGetter{},
	},
}

func configWithDefaults(config ...Config) Config {
	cfg := ConfigDefault
	if len(config) > 0 {
		cfg = config[0]
	}
	// Determine whether cfg.Criteria is the shared default pointer.
	// Use type assertion + pointer comparison instead of interface equality (==)
	// to avoid panics when a custom LoadCriteria holds a non-comparable type.
	// Also treat a typed-nil *CPULoadCriteria as unset so defaults are applied.
	typedNilCPU := false
	isDefault := cfg.Criteria == nil
	if !isDefault {
		cfgCPU, cfgOK := cfg.Criteria.(*CPULoadCriteria)
		if cfgOK && cfgCPU == nil {
			// Typed-nil *CPULoadCriteria — treat as unset.
			isDefault = true
			typedNilCPU = true
		} else {
			defCPU, defOK := ConfigDefault.Criteria.(*CPULoadCriteria)
			isDefault = cfgOK && defOK && cfgCPU == defCPU
		}
	}
	if isDefault {
		// Clone the default CPULoadCriteria so each middleware instance has
		// its own sampler state (once/cached/cancel). This covers both the
		// no-args path (cfg inherits ConfigDefault.Criteria) and the
		// explicit Config{} path (Criteria is nil).
		// Use a guarded type assertion: users may replace ConfigDefault.Criteria
		// with a custom LoadCriteria implementation.
		if def, ok := ConfigDefault.Criteria.(*CPULoadCriteria); ok {
			cfg.Criteria = &CPULoadCriteria{
				LowerThreshold: def.LowerThreshold,
				UpperThreshold: def.UpperThreshold,
				Interval:       def.Interval,
				Getter:         def.Getter,
			}
		} else if cfg.Criteria == nil || typedNilCPU {
			// ConfigDefault.Criteria is a custom implementation; use it as-is.
			cfg.Criteria = ConfigDefault.Criteria
		}
	}
	return cfg
}

func New(config ...Config) fiber.Handler {
	cfg := configWithDefaults(config...)

	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Compute the load metric using the specified criteria
		metric, err := cfg.Criteria.Metric(c.RequestCtx())
		if err != nil {
			return c.Next() // If unable to get metric, allow the request
		}

		// Shed load if the criteria's ShouldShed method returns true
		if cfg.Criteria.ShouldShed(metric) {
			// Call the custom OnShed function
			if cfg.OnShed != nil {
				return cfg.OnShed(c)
			}

			return fiber.NewError(fiber.StatusServiceUnavailable)
		}

		return c.Next()
	}
}
