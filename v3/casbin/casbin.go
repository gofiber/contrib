package casbin

import (
	"fmt"
	"slices"

	"github.com/casbin/casbin/v3"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// Middleware holds the enforce and role-lookup functions resolved at
// construction time from a Casbin enforcer, plus the shared handler config.
type Middleware struct {
	lookup       func(fiber.Ctx) string
	unauthorized fiber.Handler
	forbidden    fiber.Handler

	allowAmbiguousSlashes bool

	// enforce, enforceAll and getRolesForUser are set by New to call the enforcer
	// without exposing the concrete Casbin type to the request handlers.
	enforce         func(rvals ...any) (bool, error)
	enforceAll      func(requests [][]any) (bool, error)
	getRolesForUser func(name string, domain ...string) ([]string, error)
}

// New creates an authorization middleware for use in Fiber with Casbin v3.
func New(config ...Config) *Middleware {
	cfg, err := configDefault(config...)
	if err != nil {
		panic(fmt.Errorf("fiber: casbin middleware error -> %w", err))
	}

	return &Middleware{
		// The enforcer may keep the subject, so it must not view a request buffer.
		lookup:          func(c fiber.Ctx) string { return utils.CopyString(cfg.Lookup(c)) },
		unauthorized:    withStatus(fiber.StatusUnauthorized, cfg.Unauthorized),
		forbidden:       withStatus(fiber.StatusForbidden, cfg.Forbidden),
		enforce:         cfg.Enforcer.Enforce,
		enforceAll:      enforceAll(cfg.Enforcer),
		getRolesForUser: cfg.Enforcer.GetRolesForUser,

		allowAmbiguousSlashes: cfg.AllowAmbiguousSlashes,
	}
}

// withStatus sets the status before handler runs, as a handler that only writes
// a body would answer 200 otherwise.
func withStatus(status int, handler fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Status(status)
		return handler(c)
	}
}

// enforceAll returns a function that reports whether the policy allows all of the
// requests. Casbin's synchronized enforcers decide in one call, as the policy can
// change between two and parts of both would add up. Any other type is only asked
// through Enforce, which may be all that a wrapper overrides.
func enforceAll(enforcer casbin.IEnforcer) func(requests [][]any) (bool, error) {
	synchronized := false
	switch enforcer.(type) {
	case *casbin.SyncedEnforcer, *casbin.SyncedCachedEnforcer, *casbin.SyncedContextEnforcer, *casbin.DistributedEnforcer:
		synchronized = true
	}

	return func(requests [][]any) (bool, error) {
		if synchronized && len(requests) > 1 {
			results, err := enforcer.BatchEnforce(requests)
			if slices.Contains(results, false) {
				return false, nil
			}
			return err == nil, err
		}
		for _, request := range requests {
			if ok, err := enforcer.Enforce(request...); err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}
}

// RequiresPermissions tries to find the current subject and determine if the
// subject has the required permissions according to predefined Casbin policies.
func (m *Middleware) RequiresPermissions(permissions []string, opts ...Option) fiber.Handler {
	options := optionsDefault(opts...)

	return func(c fiber.Ctx) error {
		if len(permissions) == 0 {
			return c.Next()
		}

		sub := m.lookup(c)
		if len(sub) == 0 {
			return m.unauthorized(c)
		}

		switch options.ValidationRule {
		case MatchAllRule:
			requests := make([][]any, len(permissions))
			for i, permission := range permissions {
				vals := append([]string{sub}, options.PermissionParser(permission)...)
				requests[i] = stringSliceToInterfaceSlice(vals)
			}
			if ok, err := m.enforceAll(requests); err != nil {
				return c.SendStatus(fiber.StatusInternalServerError)
			} else if !ok {
				return m.forbidden(c)
			}
			return c.Next()
		case AtLeastOneRule:
			for _, permission := range permissions {
				vals := append([]string{sub}, options.PermissionParser(permission)...)
				if ok, err := m.enforce(stringSliceToInterfaceSlice(vals)...); err != nil {
					return c.SendStatus(fiber.StatusInternalServerError)
				} else if ok {
					return c.Next()
				}
			}
			return m.forbidden(c)
		}

		return c.Next()
	}
}

// RoutePermission tries to find the current subject and determine if the
// subject has the required permissions according to predefined Casbin policies.
// This method uses http Path and Method as object and action. When the router
// or a handler may work with other spellings of the path, all of them have to be
// allowed, and so does GET for a HEAD request.
func (m *Middleware) RoutePermission() fiber.Handler {
	return func(c fiber.Ctx) error {
		sub := m.lookup(c)
		if len(sub) == 0 {
			return m.unauthorized(c)
		}

		methods := []string{c.Method()}
		// The router answers HEAD with the handlers of GET routes, so GET has to be allowed too.
		if methods[0] == fiber.MethodHead && !c.App().Config().DisableHeadAutoRegister {
			methods = append(methods, fiber.MethodGet)
		}

		paths, ok := routePaths(c, m.allowAmbiguousSlashes)
		if !ok {
			return m.forbidden(c)
		}

		for _, path := range paths {
			for _, method := range methods {
				if ok, err := m.enforce(sub, path, method); err != nil {
					return c.SendStatus(fiber.StatusInternalServerError)
				} else if !ok {
					return m.forbidden(c)
				}
			}
		}

		return c.Next()
	}
}

// RequiresRoles tries to find the current subject and determine if the
// subject has the required roles according to predefined Casbin policies.
func (m *Middleware) RequiresRoles(roles []string, opts ...Option) fiber.Handler {
	options := optionsDefault(opts...)

	return func(c fiber.Ctx) error {
		if len(roles) == 0 {
			return c.Next()
		}

		sub := m.lookup(c)
		if len(sub) == 0 {
			return m.unauthorized(c)
		}

		userRoles, err := m.getRolesForUser(sub)
		if err != nil {
			return c.SendStatus(fiber.StatusInternalServerError)
		}

		switch options.ValidationRule {
		case MatchAllRule:
			for _, role := range roles {
				if !containsString(userRoles, role) {
					return m.forbidden(c)
				}
			}
			return c.Next()
		case AtLeastOneRule:
			for _, role := range roles {
				if containsString(userRoles, role) {
					return c.Next()
				}
			}
			return m.forbidden(c)
		}

		return c.Next()
	}
}
