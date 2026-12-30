// Package openfeature adds feature flags to Fiber with the OpenFeature SDK. It tells every flag check
// who the request is from, and puts routes behind flags.
package openfeature

import (
	"cmp"
	"context"
	"reflect"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/open-feature/go-sdk/openfeature"
)

// sdkKey is the key under which the SDK looks up the evaluation context of a request. The SDK does
// not export it, so keySpy catches it during a lookup.
var sdkKey = func() any {
	spy := keySpy{Context: context.Background()}
	openfeature.EvaluationContextFromContext(&spy)
	return spy.key
}()

// keySpy is a context that remembers the key it was asked for.
type keySpy struct {
	context.Context
	key any
}

func (s *keySpy) Value(key any) any {
	s.key = key
	return nil
}

// New returns a middleware that sets the evaluation context of a request, so every flag check
// that gets c.Context() is for that request's user. If an earlier New has already set one, this
// one adds to it. New panics if config has no EvaluationContext.
func New(config Config) fiber.Handler {
	if config.EvaluationContext == nil {
		panic("openfeature middleware: EvaluationContext is required")
	}

	return func(c fiber.Ctx) error {
		if config.Next != nil && config.Next(c) {
			return c.Next()
		}

		evalCtx := extend(openfeature.EvaluationContextFromContext(c.Context()), config.EvaluationContext(c))
		ctx := openfeature.ContextWithEvaluationContext(c.Context(), evalCtx)
		c.SetContext(ctx)
		// c is a context.Context too, but it does not look into c.Context(). Without this line, a
		// check that gets c by mistake would leave out the user and report no error.
		c.Locals(sdkKey, ctx.Value(sdkKey))
		return c.Next()
	}
}

// RequireFlag returns a handler that only lets a request through if flag is on for it.
// It panics if flag is empty.
func RequireFlag(flag string, config ...FlagConfig) fiber.Handler {
	if flag == "" {
		panic("openfeature middleware: RequireFlag needs a flag key")
	}
	cfg := flagConfigDefault(config...)

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		var evalCtx openfeature.EvaluationContext
		if cfg.EvaluationContext != nil {
			evalCtx = extend(evalCtx, cfg.EvaluationContext(c))
		}
		on, err := cfg.Client.BooleanValue(c.Context(), flag, cfg.Default, evalCtx, cfg.Options...)
		if err != nil && cfg.ErrorHandler != nil {
			return cfg.ErrorHandler(c, err)
		}
		if !on {
			return cfg.Disabled(c)
		}
		return c.Next()
	}
}

// extend returns base with a copy of evalCtx on top. Strings from the request point to memory that
// Fiber reuses, but providers keep them, to report who saw which variant or as a cache key.
func extend(base, evalCtx openfeature.EvaluationContext) openfeature.EvaluationContext {
	attributes := base.Attributes()
	copies := map[identity]reflect.Value{}
	for name, value := range evalCtx.Attributes() {
		if text, ok := value.(string); ok { // the usual case, without reflection
			value = strings.Clone(text)
		} else if value != nil {
			value = deepCopy(reflect.ValueOf(value), copies).Interface()
		}
		attributes[strings.Clone(name)] = value
	}
	targetingKey := cmp.Or(evalCtx.TargetingKey(), base.TargetingKey())
	return openfeature.NewEvaluationContext(strings.Clone(targetingKey), attributes)
}

// identity tells one slice or map from another.
type identity struct {
	typ     reflect.Type
	pointer any // an unsafe.Pointer
	length  int
}

// deepCopy copies a string, slice or map of any type, such as fiber.Map, including the ones nested
// in it. It returns other values unchanged. copies has the copy of every slice and map met so far, so
// one that contains itself does not recurse forever.
func deepCopy(v reflect.Value, copies map[identity]reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(strings.Clone(v.String())).Convert(v.Type())
	case reflect.Interface:
		if !v.IsNil() {
			return deepCopy(v.Elem(), copies)
		}
	case reflect.Slice, reflect.Map:
		if v.IsNil() {
			return v
		}
		id := identity{v.Type(), v.UnsafePointer(), v.Len()}
		copied, met := copies[id]
		if met {
			return copied
		}
		if v.Kind() == reflect.Slice {
			copied = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			copies[id] = copied
			for i := range v.Len() {
				copied.Index(i).Set(deepCopy(v.Index(i), copies))
			}
			return copied
		}
		copied = reflect.MakeMapWithSize(v.Type(), v.Len())
		copies[id] = copied
		for entries := v.MapRange(); entries.Next(); {
			copied.SetMapIndex(deepCopy(entries.Key(), copies), deepCopy(entries.Value(), copies))
		}
		return copied
	}
	return v
}
