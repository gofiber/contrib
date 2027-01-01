package sentry

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type testCase struct {
	desc    string
	path    string
	method  string
	body    string
	handler fiber.Handler
	event   *sentry.Event
	status  int // 0 means 200
}

func testCasesBeforeRegister(t *testing.T) []testCase {
	return []testCase{
		{
			desc:   "MustGetHubFromContext without Sentry middleware",
			path:   "/no-middleware",
			method: "GET",
			handler: func(c fiber.Ctx) error {
				defer func() {
					if r := recover(); r == nil {
						t.Fatal("MustGetHubFromContext did not panic")
					}
				}()
				_ = MustGetHubFromContext(c) // This should panic
				return nil
			},
			event: nil, // No event expected because a panic should occur
		},
		{
			desc:   "GetHubFromContext without Sentry middleware",
			path:   "/no-middleware-2",
			method: "GET",
			handler: func(c fiber.Ctx) error {
				hub := GetHubFromContext(c)
				if hub != nil {
					t.Fatal("Expected nil, got a Sentry hub instance")
				}
				return nil
			},
			event: nil, // No Sentry event expected here
		},
	}
}

var testCasesAfterRegister = []testCase{
	{
		desc:   "panic",
		path:   "/panic",
		method: "GET",
		handler: func(c fiber.Ctx) error {
			panic("test")
		},
		status: http.StatusInternalServerError,
		event: &sentry.Event{
			Level:   sentry.LevelFatal,
			Message: "test",
			Request: &sentry.Request{
				URL:    "http://example.com/panic",
				Method: "GET",
				Headers: map[string]string{
					"Host":       "example.com",
					"User-Agent": "fiber",
				},
			},
		},
	},
	{
		desc:   "post",
		path:   "/post",
		method: "POST",
		body:   "payload",
		handler: func(c fiber.Ctx) error {
			hub := MustGetHubFromContext(c)
			hub.CaptureMessage("post: " + string(c.Body()))
			return nil
		},
		event: &sentry.Event{
			Level:   sentry.LevelInfo,
			Message: "post: payload",
			Request: &sentry.Request{
				URL:    "http://example.com/post",
				Method: "POST",
				Headers: map[string]string{
					"Content-Length": "7",
					"Host":           "example.com",
					"User-Agent":     "fiber",
				},
			},
		},
	},
	{
		desc:   "get",
		path:   "/get",
		method: "GET",
		handler: func(c fiber.Ctx) error {
			hub := MustGetHubFromContext(c)
			hub.CaptureMessage("get")
			return nil
		},
		event: &sentry.Event{
			Level:   sentry.LevelInfo,
			Message: "get",
			Request: &sentry.Request{
				URL:    "http://example.com/get",
				Method: "GET",
				Headers: map[string]string{
					"Host":       "example.com",
					"User-Agent": "fiber",
				},
			},
		},
	},
	{
		desc:   "large body",
		path:   "/post/large",
		method: "POST",
		body:   strings.Repeat("Large", 3*1024), // 15 KB
		handler: func(c fiber.Ctx) error {
			hub := MustGetHubFromContext(c)
			hub.CaptureMessage(fmt.Sprintf("post: %d KB", len(c.Body())/1024))
			return nil
		},
		event: &sentry.Event{
			Level:   sentry.LevelInfo,
			Message: "post: 15 KB",
			Request: &sentry.Request{
				URL:    "http://example.com/post/large",
				Method: "POST",
				// Actual request body omitted because too large.
				Data: "",
				Headers: map[string]string{
					"Content-Length": "15360",
					"Host":           "example.com",
					"User-Agent":     "fiber",
				},
			},
		},
	},
	{
		desc:   "ignore body",
		path:   "/post/body-ignored",
		method: "POST",
		body:   "client sends, fasthttp always reads, SDK reports",
		handler: func(c fiber.Ctx) error {
			hub := MustGetHubFromContext(c)
			hub.CaptureMessage("body ignored")
			return nil
		},
		event: &sentry.Event{
			Level:   sentry.LevelInfo,
			Message: "body ignored",
			Request: &sentry.Request{
				URL:    "http://example.com/post/body-ignored",
				Method: "POST",
				Headers: map[string]string{
					"Content-Length": "48",
					"Host":           "example.com",
					"User-Agent":     "fiber",
				},
			},
		},
	},
}

func Test_Sentry(t *testing.T) {
	app := fiber.New()

	testFunc := func(t *testing.T, tC testCase) {
		t.Run(tC.desc, func(t *testing.T) {
			if err := sentry.Init(sentry.ClientOptions{
				BeforeSend: func(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
					require.Equal(t, tC.event.Message, event.Message)
					require.Equal(t, tC.event.Request, event.Request)
					require.Equal(t, tC.event.Level, event.Level)
					require.Equal(t, tC.event.Exception, event.Exception)
					return event
				},
			}); err != nil {
				t.Fatal(err)
			}

			app.Add([]string{tC.method}, tC.path, tC.handler)

			req, err := http.NewRequest(tC.method, "http://example.com"+tC.path, strings.NewReader(tC.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("User-Agent", "fiber")

			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("Request %q failed: %s", tC.path, err)
			}
			resp.Body.Close()

			wantStatus := tC.status
			if wantStatus == 0 {
				wantStatus = http.StatusOK
			}
			if resp.StatusCode != wantStatus {
				t.Fatalf("Status code = %d", resp.StatusCode)
			}
		})
	}

	for _, tC := range testCasesBeforeRegister(t) {
		testFunc(t, tC)
	}

	app.Use(New())

	for _, tC := range testCasesAfterRegister {
		testFunc(t, tC)
	}

	if ok := sentry.Flush(time.Second); !ok {
		t.Fatal("sentry.Flush timed out")
	}
}

func Test_GetHubFromContext_PassLocalsToContext(t *testing.T) {
	app := fiber.New(fiber.Config{PassLocalsToContext: true})
	app.Use(New())

	app.Get("/", func(c fiber.Ctx) error {
		hub := GetHubFromContext(c)
		hubFromContext := GetHubFromContext(c.Context())
		require.NotNil(t, hub)
		require.NotNil(t, hubFromContext)
		return c.SendStatus(http.StatusOK)
	})

	req, err := http.NewRequest(http.MethodGet, "http://example.com/", nil)
	require.NoError(t, err)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func gzipBody(t *testing.T, payload []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func Test_Sentry_RequestBodyInEvent(t *testing.T) {
	events := make(chan *sentry.Event, 1)
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		SendDefaultPII: true,
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			events <- event
			return event
		},
	}))

	app := fiber.New()
	app.Use(New())
	app.Post("/", func(c fiber.Ctx) error {
		MustGetHubFromContext(c).CaptureMessage("body")
		return nil
	})

	jsonBody := func(n int) string { return `{"k":"` + strings.Repeat("a", n-8) + `"}` }
	testCases := []struct {
		desc, encoding, body, want string
	}{
		// sentry-go reports non-JSON bodies as "[Filtered]"; a decoded body would read {"k":"v"}.
		{desc: "compressed body is not decoded", encoding: "gzip", body: string(gzipBody(t, []byte(`{"k":"v"}`))), want: "[Filtered]"},
		{desc: "body at limit is kept", body: jsonBody(maxRequestBodyBytes), want: jsonBody(maxRequestBodyBytes)},
		{desc: "body over limit is omitted", body: jsonBody(maxRequestBodyBytes + 1), want: ""},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader(tc.body))
			require.NoError(t, err)
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			if tc.encoding != "" {
				req.Header.Set(fiber.HeaderContentEncoding, tc.encoding)
			}

			resp, err := app.Test(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)

			require.Len(t, events, 1)
			require.Equal(t, tc.want, (<-events).Request.Data)
		})
	}
}

func Test_Sentry_KeepsResponseStatusForUndecodableBody(t *testing.T) {
	require.NoError(t, sentry.Init(sentry.ClientOptions{}))

	app := fiber.New(fiber.Config{BodyLimit: 1024})
	app.Use(New())
	app.Post("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	body := gzipBody(t, make([]byte, 4096))
	for _, encoding := range []string{"compress", "x-compress", "bogus", "gzip"} {
		req, err := http.NewRequest(http.MethodPost, "http://example.com/", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set(fiber.HeaderContentEncoding, encoding)

		resp, err := app.Test(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode, encoding)
	}
}

func Test_Sentry_PanicMessageOutlivesRequest(t *testing.T) {
	events := make(chan *sentry.Event, 1)
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			events <- event
			return event
		},
	}))

	requestMemory := []byte("first")
	app := fiber.New()
	app.Use(New())
	app.Get("/string", func(fiber.Ctx) error {
		panic(utils.UnsafeString(requestMemory))
	})
	app.Get("/error", func(fiber.Ctx) error {
		panic(errors.New(utils.UnsafeString(requestMemory)))
	})

	testCases := []struct {
		desc string
		text func(*sentry.Event) string
	}{
		{desc: "string", text: func(event *sentry.Event) string { return event.Message }},
		{desc: "error", text: func(event *sentry.Event) string { return event.Exception[0].Value }},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			copy(requestMemory, "first")
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/"+tc.desc, http.NoBody))
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			require.Len(t, events, 1)
			event := <-events
			copy(requestMemory, "other")
			require.Equal(t, "first", tc.text(event))
		})
	}
}

func Test_Sentry_KeepsRequestTarget(t *testing.T) {
	app := fiber.New()
	app.Use(New())
	app.Get("/*", func(c fiber.Ctx) error {
		return c.SendString(c.OriginalURL() + " " + string(c.Request().URI().PathOriginal()) + " " + c.Host())
	})

	testCases := []struct {
		target, want string
	}{
		{target: "/a/../b?q=%20", want: "/a/../b?q=%20 /a/../b example.com"},
		{target: "http://other.example/a/../b", want: "http://other.example/a/../b /a/../b other.example"},
	}

	for _, tc := range testCases {
		// app.Test would send an absolute-form target in origin-form.
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetHost("example.com")
		ctx.Request.SetRequestURI(tc.target)
		app.Handler()(ctx)
		require.Equal(t, tc.want, string(ctx.Response.Body()))
	}
}

// captureEvents sets up the SDK to hand over every event it would send.
func captureEvents(t *testing.T) <-chan *sentry.Event {
	t.Helper()

	events := make(chan *sentry.Event, 1)
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		SendDefaultPII: true,
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			events <- event
			return event
		},
	}))
	return events
}

func Test_Sentry_LeavesBodyStreamToHandler(t *testing.T) {
	events := captureEvents(t)

	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 1})
	app.Use(New())
	app.Post("/", func(c fiber.Ctx) error {
		MustGetHubFromContext(c).CaptureMessage("stream")
		return c.SendStream(c.Req().BodyStream())
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"k":"v"}`)))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, `{"k":"v"}`, string(body))
	require.Empty(t, (<-events).Request.Data)
}

func Test_Sentry_DoesNotRebuildMultipartForm(t *testing.T) {
	require.NoError(t, sentry.Init(sentry.ClientOptions{}))

	var before, after runtime.MemStats
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		runtime.ReadMemStats(&before)
		return c.Next()
	}, New(), func(fiber.Ctx) error {
		runtime.ReadMemStats(&after)
		return nil
	})

	// The server parses this form before the first handler runs and holds no other copy of the body.
	const size = 1 << 20
	form := "--b\r\nContent-Disposition: form-data; name=\"k\"\r\n\r\n" + strings.Repeat("v", size) + "\r\n--b--\r\n"
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
	req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=b")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(size))
}

func Test_Sentry_HubOutlivesRequest(t *testing.T) {
	events := captureEvents(t)
	type key struct{}
	var value any
	sentry.CurrentHub().Client().SetExternalContextTraceResolver(func(ctx context.Context) (sentry.TraceID, sentry.SpanID, bool) {
		value = ctx.Value(key{})
		return sentry.TraceID{}, sentry.SpanID{}, false
	})

	var hub *sentry.Hub
	app := fiber.New()
	app.Get("/first%", func(c fiber.Ctx) error {
		c.SetContext(context.WithoutCancel(c.RequestCtx())) // answers with the values of whatever request is served
		return c.Next()
	}, New(), func(c fiber.Ctx) error {
		hub = MustGetHubFromContext(c)
		return nil
	})
	app.Get("/other", func(c fiber.Ctx) error {
		c.Locals(key{}, "other")
		require.NotNil(t, hub)
		hub.CaptureMessage("late")
		return nil
	})

	ctx := &fasthttp.RequestCtx{}
	for _, path := range []string{"/first%", "/other"} {
		ctx.Request.SetRequestURI("http://example.com" + path)
		ctx.Request.SetBodyString(`{"path":"` + path + `"}`)
		app.Handler()(ctx)
	}
	event := <-events
	require.Equal(t, "http://example.com/first%", event.Request.URL)
	require.Equal(t, `{"path":"/first%"}`, event.Request.Data)
	require.Nil(t, value)
}

func Test_Sentry_CutsPanicText(t *testing.T) {
	events := captureEvents(t)
	kept := strings.Repeat("a", maxPanicTextBytes-1)
	long := kept + strings.Repeat("€", maxPanicTextBytes) // its first byte alone would still fit

	for _, value := range []any{long, fmt.Errorf("%s: %w", long, errors.New(long))} {
		app := fiber.New()
		app.Use(New())
		app.Get("/", func(fiber.Ctx) error { panic(value) })
		_, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
		require.NoError(t, err)

		event := <-events
		texts := []string{event.Message}
		if _, ok := value.(error); ok {
			require.Len(t, event.Exception, 2)
			texts = []string{event.Exception[0].Value, event.Exception[1].Value}
		}
		for _, text := range texts {
			require.Equal(t, kept, text)
		}
	}
}

// brokenError panics in its own Error method without a cause, or when it is a nil pointer.
type brokenError struct{ cause error }

func (e *brokenError) Error() string { return e.cause.Error() }

func Test_Sentry_ErrorWhoseMethodsPanic(t *testing.T) {
	var event *sentry.Event
	var hint *sentry.EventHint
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		BeforeSend: func(e *sentry.Event, h *sentry.EventHint) *sentry.Event {
			event, hint = e, h
			return nil
		},
	}))

	broken := (*brokenError)(nil)
	for value, want := range map[error]string{
		broken:                         "*sentry.brokenError: <nil>",
		fmt.Errorf("load: %w", broken): "*fmt.wrapError: load: <nil>",
		&brokenError{}:                 "*sentry.brokenError: " + fmt.Sprint(&brokenError{}),
	} {
		for _, repanic := range []bool{false, true} {
			var raised any
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				defer func() { raised = recover() }()
				return c.Next()
			}, New(Config{Repanic: repanic}))
			app.Get("/", func(fiber.Ctx) error { panic(value) })

			event = nil
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
			require.NoError(t, err)
			if repanic {
				require.IsType(t, errors.New(""), raised, "a recover in front reads it")
				require.EqualError(t, raised.(error), want)
			} else {
				require.Nil(t, raised)
				require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			}

			require.NotNil(t, event)
			require.Len(t, event.Exception, 1)
			exception := event.Exception[0]
			require.Equal(t, sentry.LevelFatal, event.Level)
			require.Equal(t, want, exception.Type+": "+exception.Value)
			frames := exception.Stacktrace.Frames
			require.Contains(t, frames[len(frames)-1].Function, t.Name(), "the trace ends in the handler")
			require.True(t, hint.RecoveredException == any(value), "the hint holds the original value")
		}
	}
}

func Test_Sentry_LeavesTargetToApp(t *testing.T) {
	events := captureEvents(t)
	app := fiber.New()
	app.Use(New())
	app.Post("/*", func(c fiber.Ctx) error {
		MustGetHubFromContext(c).CaptureMessage("target")
		return nil
	})

	for target, url := range map[string]string{
		"/a%20b?q=1":       "http://example.com/a b",
		"/100%?q=1":        "http://example.com/100%",
		"//a/http://b?q=1": "http://example.com//a/http://b",
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(http.MethodPost)
		ctx.Request.Header.SetHost("example.com")
		ctx.Request.SetRequestURI(target)
		ctx.Request.SetBodyString(`{"k":"v"}`)
		app.Handler()(ctx)

		require.Equal(t, http.StatusOK, ctx.Response.StatusCode(), target)
		require.Equal(t, &sentry.Request{
			URL:         url,
			Method:      http.MethodPost,
			QueryString: "q=1",
			Headers:     map[string]string{"Host": "example.com"},
			Data:        `{"k":"v"}`,
			Env:         map[string]string{"REMOTE_ADDR": "0.0.0.0", "REMOTE_PORT": "0"},
		}, (<-events).Request)
	}
}
