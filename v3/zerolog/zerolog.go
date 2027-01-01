package zerolog

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/valyala/fasthttp"
)

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		start := time.Now()
		// What the entry of a request that times out shows of it is read now: its handler goes on using c.
		reqCtx := c.Context()
		received := copyRequestLine(c, cfg.Fields)
		announced := c.Request().Header.ContentLength()

		// Handle request, store err for logging
		chainErr := c.Next()
		if chainErr != nil {
			// Manually call error handler
			if err := c.App().ErrorHandler(c, chainErr); err != nil {
				_ = c.SendStatus(fiber.StatusInternalServerError)
			}
		}

		response := sentResponse(c)
		timedOut := response != c.Response()
		status := response.StatusCode()
		var result error
		if timedOut {
			if chainErr == nil {
				// It was in an app run on c.RequestCtx(), which answers its own errors.
				chainErr = fiber.NewError(status)
			}
			// As in Fiber's logger: the timeout error keeps middleware before us off the handler's response.
			result = chainErr
		}

		// New: Skip check AFTER c.Next() but BEFORE log assembly
		if cfg.Skip != nil && cfg.Skip(c) {
			return result
		}

		latency := time.Since(start)

		index := 0
		switch {
		case status >= 500:
			// error index is zero
		case status >= 400:
			index = 1
		default:
			index = 2
		}

		levelIndex := index
		if levelIndex >= len(cfg.Levels) {
			levelIndex = len(cfg.Levels) - 1
		}
		level := cfg.Levels[levelIndex]

		// no log
		if level == zerolog.NoLevel || level == zerolog.Disabled {
			return result
		}

		messageIndex := index
		if messageIndex >= len(cfg.Messages) {
			messageIndex = len(cfg.Messages) - 1
		}
		message := cfg.Messages[messageIndex]

		logger := cfg.logger(c, response, received, announced, latency, chainErr)
		ctx := reqCtx
		if !timedOut {
			ctx = logContext{Context: c.Context(), c: c}
		}

		switch level {
		case zerolog.DebugLevel:
			logger.Debug().Ctx(ctx).Msg(message)
		case zerolog.InfoLevel:
			logger.Info().Ctx(ctx).Msg(message)
		case zerolog.WarnLevel:
			logger.Warn().Ctx(ctx).Msg(message)
		case zerolog.ErrorLevel:
			logger.Error().Ctx(ctx).Msg(message)
		case zerolog.FatalLevel:
			logger.Fatal().Ctx(ctx).Msg(message)
		case zerolog.PanicLevel:
			logger.Panic().Ctx(ctx).Msg(message)
		case zerolog.TraceLevel:
			logger.Trace().Ctx(ctx).Msg(message)
		}

		return result
	}
}

// logContext is c.Context() for zerolog hooks, falling back to c.Value so
// values kept only in c.Locals (e.g. the request ID) stay visible.
type logContext struct {
	context.Context
	c fiber.Ctx
}

func (l logContext) Value(key any) any {
	if v := l.Context.Value(key); v != nil {
		return v
	}
	return l.c.Value(key)
}

// sentResponse is what the client gets: a timeout has a response of its own, while the request and the response
// on c stay with the handler, which may still be using them.
func sentResponse(c fiber.Ctx) *fasthttp.Response {
	// An atomic load: a timeout.New in front may be storing the response right now.
	parked := c.RequestCtx().LastTimeoutErrorResponse()
	if parked == nil {
		return c.Response()
	}

	// A timeout.New in an app run on c.RequestCtx() abandons that app's Ctx only. Fiber would
	// release this one, and with it clear the context the handler still uses.
	c.Abandon()

	// Reading the headers can write to them, and behind a timeout.New fasthttp may be sending this response.
	sent := new(fasthttp.Response)
	parked.CopyTo(sent)
	return sent
}
