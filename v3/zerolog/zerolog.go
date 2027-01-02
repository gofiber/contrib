package zerolog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/valyala/fasthttp"
)

// handlingErrorKey is the key of the user value that marks a request while the logger with this cfg
// logs it and is the one to handle its error.
type handlingErrorKey struct{ cfg *Config }

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Return new handler
	return func(c fiber.Ctx) error {
		// Routing was restarted. The pass under way logs the request, and the error of this chain
		// goes to whoever restarted it.
		request := c.RequestCtx()
		if request.UserValue(handlingErrorKey{&cfg}) != nil {
			return c.Next()
		}
		skip := cfg.Next != nil && cfg.Next(c) // it may panic, so there is no mark yet
		request.SetUserValue(handlingErrorKey{&cfg}, true)

		// Don't execute middleware if Next returns true. The mark stays, or a restart would bring the request back.
		if skip {
			return c.Next()
		}

		refusal := refusalStatus(c)
		defer func() {
			// After a refusal Fiber runs the error handler, which may restart routing too.
			// After a timeout the handler may still be using the user values.
			if refusal == 0 && request.LastTimeoutErrorResponse() == nil {
				request.SetUserValue(handlingErrorKey{&cfg}, nil)
			}
		}()

		start := time.Now()
		// What the entry of a request that times out shows of it is read now: its handler goes on using c.
		reqCtx := c.Context()
		received := copyRequestLine(c, cfg.Fields)
		announced := c.Request().Header.ContentLength()

		// Handle request, store err for logging
		chainErr := c.Next()
		// For a refusal Fiber runs the error handler, and the headers a run here set would go out with that answer.
		if chainErr != nil && refusal == 0 && request.LastTimeoutErrorResponse() == nil {
			// Manually call error handler
			err := c.App().ErrorHandler(c, chainErr)
			if timedOut := request.LastTimeoutErrorResponse(); timedOut != nil {
				// It restarted a chain that timed out, whose handler may still be using the response. The entry and
				// middleware before us get that error, not another one the error handler may return.
				if fiberErr, ok := errors.AsType[*fiber.Error](err); !ok || fiberErr == nil || fiberErr.Code != timedOut.StatusCode() {
					err = nil
				}
				chainErr = err
			} else if err != nil {
				_ = c.SendStatus(fiber.StatusInternalServerError)
			}
		}

		response := sentResponse(c)
		timedOut := response != c.Response()
		var result error
		switch {
		case timedOut:
			if chainErr == nil {
				// An app run on c.RequestCtx() answers its own errors, and the error handler may keep that of a restart.
				chainErr = fiber.NewError(response.StatusCode())
			}
			// As in Fiber's logger: the timeout error keeps middleware before us off the handler's response.
			result = chainErr
		case refusal != 0:
			// Fiber keeps only the headers of what the chain wrote, and answers after us.
			response = new(fasthttp.Response)
			c.Response().Header.CopyTo(&response.Header)
			response.SetStatusCode(refusal)
		}

		// New: Skip check AFTER c.Next() but BEFORE log assembly
		if cfg.Skip != nil && cfg.Skip(c) {
			return result
		}

		latency := time.Since(start)

		status := response.StatusCode()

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

		logger := cfg.logger(c, response, timedOut, received, announced, latency, chainErr)
		ctx := reqCtx
		if !timedOut {
			hookCtx := &logContext{Context: c.Context(), c: c}
			// Deferred, as a panic level or a hook may panic.
			defer hookCtx.detach()
			ctx = hookCtx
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
// values kept only in c.Locals (e.g. the request ID) stay visible. A hook may
// keep it, but c serves other requests later, so the fallback ends with detach.
type logContext struct {
	context.Context
	mu sync.Mutex
	c  fiber.Ctx // nil once detached
}

func (l *logContext) Value(key any) any {
	if v := l.Context.Value(key); v != nil {
		return v
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c == nil {
		return nil
	}
	return l.c.Value(key)
}

// String keeps fmt from reading c, which it would do without the lock.
func (l *logContext) String() string {
	return fmt.Sprint(l.Context)
}

// detach returns once no lookup is using c any more.
func (l *logContext) detach() {
	l.mu.Lock()
	l.c = nil
	l.mu.Unlock()
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refusalStatus returns 0, or the status Fiber gave a request the server refused while reading it.
// Fiber runs the Use chain for such a request all the same, with the routes skipped, discards the
// error and the body the chain produced, and sends its own answer with the headers the chain left.
// Call it before the chain runs: the chain may overwrite the status. Middleware in front may have
// done so already, which cannot be told, as Fiber keeps the status nowhere else.
func refusalStatus(c fiber.Ctx) (status int) {
	c.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		if key != nil && reflect.TypeOf(key).PkgPath() == replayPackage {
			status = c.Response().StatusCode()
		}
	})
	return status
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
