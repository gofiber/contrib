package openfeature

import (
	"slices"

	"github.com/gofiber/fiber/v3"
	"github.com/open-feature/go-sdk/openfeature"
)

// Config defines the config for New.
type Config struct {
	// Next skips the middleware when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// EvaluationContext returns what flags may know about the request: a targeting key, such as
	// a user ID, and attributes. The provider gets all of it. The middleware adds nothing.
	//
	// It can return values from c as they are, because strings are copied, also those in slices
	// and maps. Copy others, such as strings in a struct, with strings.Clone.
	//
	// Required.
	EvaluationContext func(c fiber.Ctx) openfeature.EvaluationContext
}

// FlagConfig defines the config for RequireFlag.
type FlagConfig struct {
	// Next skips the check and lets the request through when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Client evaluates the flag. Set it to use the provider of a domain, for example
	// openfeature.NewClient("checkout").
	//
	// Optional. Default: openfeature.NewDefaultClient()
	Client openfeature.IClient

	// EvaluationContext adds to what New has set, for this check only. Where both set the same, this
	// one wins, for example with a company's ID as the targeting key, to roll the flag out by
	// company. As in Config, the provider gets all of it, and strings are copied.
	//
	// Optional. Default: nil
	EvaluationContext func(c fiber.Ctx) openfeature.EvaluationContext

	// Options go to the SDK with this check: openfeature.WithHooks, once with all hooks because a
	// second one would replace the first, and openfeature.WithHookHints.
	//
	// Optional. Default: nil
	Options []openfeature.Option

	// Default is used when the provider has no value for the flag: it fails, is not set or not
	// ready yet, does not know the flag, or has it disabled. With true, the route stays open.
	//
	// Optional. Default: false
	Default bool

	// Disabled answers a request whose flag is off.
	//
	// Optional. Default: returns fiber.ErrNotFound, as Fiber does for an unknown route.
	Disabled fiber.Handler

	// ErrorHandler answers a request whose flag could not be evaluated. If it is set, Default
	// only matters when the SDK reports no error: no provider is set, or the flag is disabled.
	//
	// Optional. Default: nil
	ErrorHandler fiber.ErrorHandler
}

func flagConfigDefault(config ...FlagConfig) FlagConfig {
	var cfg FlagConfig
	if len(config) > 0 {
		cfg = config[0]
	}
	if cfg.Client == nil {
		cfg.Client = openfeature.NewDefaultClient()
	}
	if cfg.Disabled == nil {
		cfg.Disabled = func(fiber.Ctx) error { return fiber.ErrNotFound }
	}
	cfg.Options = slices.Clip(cfg.Options) // so a Client that appends to them gets a new array
	return cfg
}
