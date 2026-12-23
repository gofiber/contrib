// Package openfeature tells feature flags who a request is from, and puts routes behind flags.
package openfeature

import (
	"context"
	"reflect"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/open-feature/go-sdk/openfeature"
)

// sdkKey is the key that the SDK looks up a request's evaluation context with. It is not
// exported, but the SDK asks any context it is given for it.
var sdkKey = func() any {
	spy := keySpy{Context: context.Background()}
	openfeature.TransactionContext(&spy)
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
// that gets c.Context() is for that request's user. If an earlier New already set one, it adds
// to it. New panics if config has no EvaluationContext.
func New(config Config) fiber.Handler {
	if config.EvaluationContext == nil {
		panic("openfeature middleware: EvaluationContext is required")
	}

	return func(c fiber.Ctx) error {
		if config.Next != nil && config.Next(c) {
			return c.Next()
		}

		ctx := openfeature.MergeTransactionContext(c.Context(), detach(config.EvaluationContext(c)))
		c.SetContext(ctx)
		// c is a context.Context too, but does not look into c.Context(). Without this, a check
		// that gets c by mistake would leave out the user, without an error.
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
			evalCtx = detach(cfg.EvaluationContext(c))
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

// detach copies evalCtx. Its strings may be views of the request, whose memory Fiber uses again,
// while providers keep them: to report who saw which variant, or as a cache key.
func detach(evalCtx openfeature.EvaluationContext) openfeature.EvaluationContext {
	attributes := evalCtx.Attributes()
	copied := make(map[string]any, len(attributes))
	for name, value := range attributes {
		if text, ok := value.(string); ok { // the usual case, without reflection
			value = strings.Clone(text)
		} else if value != nil {
			value = deepCopy(reflect.ValueOf(value)).Interface()
		}
		copied[strings.Clone(name)] = value
	}
	return openfeature.NewEvaluationContext(strings.Clone(evalCtx.TargetingKey()), copied)
}

// deepCopy copies a string, slice or map of any type, such as fiber.Map, and those in it.
// Other values stay as they are.
func deepCopy(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(strings.Clone(v.String())).Convert(v.Type())
	case reflect.Interface:
		if !v.IsNil() {
			return deepCopy(v.Elem())
		}
	case reflect.Slice:
		if !v.IsNil() {
			copied := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			for i := range v.Len() {
				copied.Index(i).Set(deepCopy(v.Index(i)))
			}
			return copied
		}
	case reflect.Map:
		if !v.IsNil() {
			copied := reflect.MakeMapWithSize(v.Type(), v.Len())
			for key, value := range v.Seq2() {
				copied.SetMapIndex(deepCopy(key), deepCopy(value))
			}
			return copied
		}
	}
	return v
}
