package casbin

import (
	"reflect"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/persist"
	fileadapter "github.com/casbin/casbin/v3/persist/file-adapter"
	"github.com/gofiber/fiber/v3"
)

// Config holds the configuration for the middleware
type Config struct {
	// ModelFilePath is path to model file for Casbin.
	// Optional. Default: "./model.conf".
	ModelFilePath string

	// PolicyAdapter is an interface for different persistent providers.
	// Optional. Default: fileadapter.NewAdapter("./policy.csv").
	PolicyAdapter persist.Adapter

	// Enforcer is a Casbin enforcer. If you want to use your own enforcer.
	// Any implementation of casbin.IEnforcer is accepted, e.g. *casbin.Enforcer,
	// *casbin.SyncedEnforcer, *casbin.CachedEnforcer, *casbin.SyncedCachedEnforcer
	// or *casbin.DistributedEnforcer.
	// Optional. Default: nil (one is created from ModelFilePath and PolicyAdapter).
	Enforcer casbin.IEnforcer

	// Lookup is a function that is used to look up current subject.
	// An empty string is considered as unauthenticated user.
	// Optional. Default: func(c fiber.Ctx) string { return "" }
	Lookup func(fiber.Ctx) string

	// Unauthorized defines the response body for unauthorized responses.
	// It runs with the 401 status already set, which it may replace. A custom
	// handler that answers 401 should send its own WWW-Authenticate challenge.
	// Optional. Default: 401 with `WWW-Authenticate: Bearer realm="Restricted"`,
	// unless the response already has a challenge.
	Unauthorized fiber.Handler

	// Forbidden defines the response body for forbidden responses.
	// It runs with the 403 status already set, which it may replace.
	// Optional. Default: func(c fiber.Ctx) error { return c.SendStatus(403) }
	Forbidden fiber.Handler

	// AllowAmbiguousSlashes makes RoutePermission leave "%2F", "%5C", "\" and "//"
	// in the path as they are. By default it also enforces the path with all of them
	// read as separators, as a handler does that uses a route param as a file name.
	// Set it only if the params are opaque ids to every handler and upstream.
	// Optional. Default: false
	AllowAmbiguousSlashes bool
}

var ConfigDefault = Config{
	ModelFilePath: "./model.conf",
	PolicyAdapter: fileadapter.NewAdapter("./policy.csv"),
	Lookup:        func(c fiber.Ctx) string { return "" },
	Unauthorized: func(c fiber.Ctx) error {
		// RFC 9110 section 15.5.2: a 401 response MUST carry a challenge.
		if len(c.Response().Header.Peek(fiber.HeaderWWWAuthenticate)) == 0 {
			c.Set(fiber.HeaderWWWAuthenticate, `Bearer realm="Restricted"`)
		}
		return c.SendStatus(fiber.StatusUnauthorized)
	},
	Forbidden: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) },
}

// Helper function to set default values
func configDefault(config ...Config) (Config, error) {
	// No config still needs the default enforcer, so it takes the same path.
	cfg := ConfigDefault
	if len(config) > 0 {
		cfg = config[0]
	}

	if isNilEnforcer(cfg.Enforcer) {
		if cfg.ModelFilePath == "" {
			cfg.ModelFilePath = ConfigDefault.ModelFilePath
		}

		if cfg.PolicyAdapter == nil {
			cfg.PolicyAdapter = ConfigDefault.PolicyAdapter
		}

		enforcer, err := casbin.NewEnforcer(cfg.ModelFilePath, cfg.PolicyAdapter)
		if err != nil {
			return cfg, err
		}

		cfg.Enforcer = enforcer
	}

	if cfg.Lookup == nil {
		cfg.Lookup = ConfigDefault.Lookup
	}

	if cfg.Unauthorized == nil {
		cfg.Unauthorized = ConfigDefault.Unauthorized
	}

	if cfg.Forbidden == nil {
		cfg.Forbidden = ConfigDefault.Forbidden
	}

	return cfg, nil
}

// isNilEnforcer reports whether e is nil or a nil pointer such as a nil
// *casbin.Enforcer, which a non-nil casbin.IEnforcer interface can hold.
func isNilEnforcer(e casbin.IEnforcer) bool {
	if e == nil {
		return true
	}
	v := reflect.ValueOf(e)
	return v.Kind() == reflect.Pointer && v.IsNil()
}
