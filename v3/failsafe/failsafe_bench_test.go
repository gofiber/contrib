package failsafe_test

import (
	"testing"

	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/priority"
	"github.com/gofiber/contrib/v3/failsafe"
	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

// BenchmarkFailsafe backs the cost the README states.
func BenchmarkFailsafe(b *testing.B) {
	limiter := func() adaptivelimiter.AdaptiveLimiter[any] {
		return adaptivelimiter.NewBuilder[any]().WithLimits(1, 100, 50).Build()
	}
	for _, bc := range []struct {
		name   string
		config failsafe.Config
	}{
		{"none", failsafe.Config{Bulkhead: bulkhead.New[any](1), Next: func(fiber.Ctx) bool { return true }}},
		{"bulkhead", failsafe.Config{Bulkhead: bulkhead.New[any](100)}},
		{"circuit breaker", failsafe.Config{CircuitBreaker: newBreaker(5)}},
		{"adaptive limiter", failsafe.Config{AdaptiveLimiter: limiter()}},
		{"adaptive limiter and circuit breaker", failsafe.Config{AdaptiveLimiter: limiter(), CircuitBreaker: newBreaker(5)}},
		{"adaptive limiter and priority", failsafe.Config{
			AdaptiveLimiter: limiter(), Priority: func(fiber.Ctx) priority.Priority { return priority.High },
		}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			app := fiber.New()
			app.Use(failsafe.New(bc.config))
			app.Get("/", ok)
			handler := app.Handler()
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.SetRequestURI("/")
			b.ReportAllocs()
			for b.Loop() {
				ctx.ResetUserValues()
				handler(ctx)
			}
		})
	}
}
