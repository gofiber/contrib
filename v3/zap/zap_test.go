package zap

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/gofiber/fiber/v3"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func setupLogsCapture() (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(zap.InfoLevel)
	return zap.New(core), logs
}

func Test_GetResBody(t *testing.T) {
	var readableResBody = "this is readable response body"

	var app = fiber.New()
	var logger, logs = setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		GetResBody: func(c fiber.Ctx) []byte {
			return []byte(readableResBody)
		},
		Fields: []string{"resBody"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("------this is unreadable resp------")
	})

	_, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, readableResBody, logs.All()[0].ContextMap()["resBody"])
}

// go test -run Test_SkipBody
func Test_SkipBody(t *testing.T) {
	logger, logs := setupLogsCapture()

	app := fiber.New()
	app.Use(New(Config{
		SkipBody: func(_ fiber.Ctx) bool {
			return true
		},
		Logger: logger,
		Fields: []string{"pid", "body"},
	}))

	body := bytes.NewReader([]byte("this is test"))
	resp, err := app.Test(httptest.NewRequest("GET", "/", body))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	_, ok := logs.All()[0].ContextMap()["body"]
	assert.Equal(t, false, ok)
}

// go test -run Test_SkipResBody
func Test_SkipResBody(t *testing.T) {
	logger, logs := setupLogsCapture()

	app := fiber.New()
	app.Use(New(Config{
		SkipResBody: func(_ fiber.Ctx) bool {
			return true
		},
		Logger: logger,
		Fields: []string{"pid", "resBody"},
	}))

	body := bytes.NewReader([]byte("this is test"))
	resp, err := app.Test(httptest.NewRequest("GET", "/", body))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	_, ok := logs.All()[0].ContextMap()["resBody"]
	assert.Equal(t, false, ok)
}

// go test -run Test_StreamedRequest_NotBuffered
func Test_StreamedRequest_NotBuffered(t *testing.T) {
	logger, logs := setupLogsCapture()

	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"status", "bytesReceived", "body"},
	}))
	app.Post("/", func(_ fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})

	unread := bytes.NewReader([]byte("streamed"))

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodPost)
	fctx.Request.SetRequestURI("/")
	fctx.Request.SetBodyStream(unread, unread.Len())
	app.Handler()(fctx)

	// the stream the handler left alone is not read for a log field
	assert.Equal(t, len("streamed"), unread.Len())
	assert.Equal(t, map[string]interface{}{
		"status":        int64(fiber.StatusUnauthorized),
		"bytesReceived": int64(len("streamed")),
		"body":          "",
	}, logs.All()[0].ContextMap())
}

// go test -run Test_StreamedMultipartForm_NotMarshaled
func Test_StreamedMultipartForm_NotMarshaled(t *testing.T) {
	const body = "--b\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--b--\r\n"

	logger, logs := setupLogsCapture()

	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 8})
	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"status", "bytesReceived", "body"},
	}))
	app.Post("/", func(_ fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(body)))
	req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=b")

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)

	assert.Equal(t, map[string]interface{}{
		"status":        int64(fiber.StatusUnauthorized),
		"bytesReceived": int64(len(body)),
		"body":          "",
	}, logs.All()[0].ContextMap())
}

// A form read off a stream is all that is left of the body, and Body would write it back with its files.
func Test_ParsedMultipartForm(t *testing.T) {
	const form = "--b\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--b--\r\n"

	for _, tc := range []struct {
		name              string
		streamed, chunked bool
		body              string
		received          int
	}{
		{name: "off a stream", streamed: true, received: len(form)},
		{name: "off a chunked stream", streamed: true, chunked: true},
		{name: "out of a buffered body", chunked: true, body: form, received: len(form)},
		{name: "by fasthttp", body: form, received: len(form)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := setupLogsCapture()

			app := fiber.New(fiber.Config{StreamRequestBody: tc.streamed})
			app.Use(New(Config{Logger: logger, Fields: []string{"bytesReceived", "body", "resBody"}}))
			app.Post("/", func(c fiber.Ctx) error {
				value := c.FormValue("field")
				c.Request().Header.SetContentType(fiber.MIMETextPlain) // the form stays, whatever the header says
				return c.SendString(value)
			})

			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
			req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=b")
			if tc.chunked {
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			_, err := app.Test(req)
			assert.NoError(t, err)
			assert.Equal(t, map[string]any{
				"bytesReceived": int64(tc.received),
				"body":          tc.body,
				"resBody":       "value",
			}, logs.All()[0].ContextMap())
		})
	}
}

// Looking for the body must not cost a copy of the form either. Not parallel: it reads the allocations of the whole process.
func Test_ParsedMultipartForm_NotCopied(t *testing.T) {
	const size = 1 << 20
	form := "--b\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\n" + strings.Repeat("A", size) + "\r\n--b--\r\n"
	logger, _ := setupLogsCapture()
	var before, after runtime.MemStats
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(func(c fiber.Ctx) error {
		defer runtime.ReadMemStats(&after)
		return c.Next()
	}, New(Config{Logger: logger, Fields: []string{"bytesReceived", "body"}}))
	app.Post("/", func(c fiber.Ctx) error {
		_, err := c.Request().MultipartForm()
		runtime.ReadMemStats(&before)
		return err
	})

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
	req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=b")
	_, err := app.Test(req)
	assert.NoError(t, err)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(size))
}

// go test -run Test_StreamedResponse_NotBuffered
func Test_StreamedResponse_NotBuffered(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		sent int64
	}{
		{name: "known length", size: len("streamed"), sent: int64(len("streamed"))},
		{name: "unknown length", size: -1, sent: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := setupLogsCapture()

			unread := bytes.NewReader([]byte("streamed"))

			app := fiber.New()
			app.Use(New(Config{
				Logger: logger,
				Fields: []string{"status", "bytesSent", "resBody"},
			}))
			app.Get("/", func(c fiber.Ctx) error {
				return c.SendStream(unread, tc.size)
			})

			fctx := &fasthttp.RequestCtx{}
			fctx.Request.Header.SetMethod(fiber.MethodGet)
			fctx.Request.SetRequestURI("/")
			app.Handler()(fctx)

			// the stream is for the client, not the log
			assert.Equal(t, len("streamed"), unread.Len())
			assert.Equal(t, map[string]interface{}{
				"status":    int64(fiber.StatusOK),
				"bytesSent": tc.sent,
				"resBody":   "",
			}, logs.All()[0].ContextMap())
		})
	}
}

// go test -run Test_Logger
func Test_Logger(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"pid", "latency", "error"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return errors.New("some random error")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "some random error", logs.All()[0].Context[3].String)
}

// go test -run Test_Logger_Next
func Test_Logger_Next(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		Next: func(_ fiber.Ctx) bool {
			return true
		},
	}))

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)
}

// go test -run Test_Logger_All
func Test_Logger_All(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"protocol", "pid", "body", "ip", "host", "url", "route", "method", "resBody", "queryParams", "bytesReceived", "bytesSent"},
	}))

	resp, err := app.Test(httptest.NewRequest("GET", "/?foo=bar", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	expected := map[string]interface{}{
		"body":          "",
		"ip":            "0.0.0.0",
		"host":          "example.com",
		"url":           "/?foo=bar",
		"method":        "GET",
		"route":         "/",
		"protocol":      "HTTP/1.1",
		"pid":           strconv.Itoa(os.Getpid()),
		"queryParams":   "foo=bar",
		"resBody":       "Not Found",
		"bytesReceived": int64(0),
		"bytesSent":     int64(9),
	}

	assert.Equal(t, expected, logs.All()[0].ContextMap())
}

// go test -run Test_Query_Params
func Test_Query_Params(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"queryParams"},
	}))

	resp, err := app.Test(httptest.NewRequest("GET", "/?foo=bar&baz=moz", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	expected := "foo=bar&baz=moz"
	assert.Equal(t, expected, logs.All()[0].Context[1].String)
}

// go test -run Test_Response_Body
func Test_Response_Body(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"resBody"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("Sample response body")
	})

	app.Post("/test", func(c fiber.Ctx) error {
		return c.Send([]byte("Post in test"))
	})

	_, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)

	expectedGetResponse := "Sample response body"
	assert.Equal(t, expectedGetResponse, logs.All()[0].ContextMap()["resBody"])

	_, err = app.Test(httptest.NewRequest("POST", "/test", nil))
	assert.Equal(t, nil, err)

	expectedPostResponse := "Post in test"
	t.Log(logs.All())
	assert.Equal(t, expectedPostResponse, logs.All()[1].ContextMap()["resBody"])
}

// go test -run Test_Logger_AppendUint
func Test_Logger_AppendUint(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"bytesReceived", "bytesSent", "status"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	output := logs.All()[0].ContextMap()
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, "0 5 200", fmt.Sprintf("%d %d %d", output["bytesReceived"], output["bytesSent"], output["status"]))
}

// go test -run Test_Logger_Data_Race -race
func Test_Logger_Data_Race(t *testing.T) {
	app := fiber.New()
	logger := zap.NewExample()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"bytesReceived", "bytesSent", "status"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	var (
		resp1, resp2 *http.Response
		err1, err2   error
	)
	wg := &sync.WaitGroup{}
	wg.Add(1)
	go func() {
		resp1, err1 = app.Test(httptest.NewRequest("GET", "/", nil))
		wg.Done()
	}()
	resp2, err2 = app.Test(httptest.NewRequest("GET", "/", nil))
	wg.Wait()

	assert.Equal(t, nil, err1)
	assert.Equal(t, fiber.StatusOK, resp1.StatusCode)
	assert.Equal(t, nil, err2)
	assert.Equal(t, fiber.StatusOK, resp2.StatusCode)
}

// go test -v -run=^$ -bench=Benchmark_Logger -benchmem -count=4
func Benchmark_Logger(b *testing.B) {
	app := fiber.New()

	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("Hello, World!")
	})

	h := app.Handler()

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod("GET")
	fctx.Request.SetRequestURI("/")

	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		h(fctx)
	}

	assert.Equal(b, 200, fctx.Response.Header.StatusCode())
}

// go test -run Test_Request_Id
func Test_Request_Id(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"requestId"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		c.Response().Header.Add(fiber.HeaderXRequestID, "bf985e8e-6a32-42ec-8e50-05a21db8f0e4")
		return c.SendString("hello")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, "bf985e8e-6a32-42ec-8e50-05a21db8f0e4", logs.All()[0].Context[1].String)
}

// go test -run Test_Skip_URIs
func Test_Skip_URIs(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger:   logger,
		SkipURIs: []string{"/ignore_logging"},
	}))

	app.Get("/ignore_logging", func(c fiber.Ctx) error {
		return errors.New("no log")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/ignore_logging", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, 0, len(logs.All()))
}

// go test -run Test_Req_Headers
func Test_Req_Headers(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"reqHeaders"},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	expected := map[string]interface{}{
		"Host": "example.com",
		"Baz":  "foo",
		"Foo":  "bar",
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("foo", "bar")
	req.Header.Add("baz", "foo")
	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, expected, logs.All()[0].ContextMap())
}

// With DisableHeaderNormalizing headers keep the spelling they were sent in, and "ip" would pass for that field.
func Test_Req_Headers_CanonicalNames(t *testing.T) {
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"ip", "reqHeaders"},
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header = http.Header{
		"ip":            {"192.0.2.1"},
		"X-Tag":         {"a"},
		"x-tag":         {"b"},
		"authorization": {"secret"},
	}
	_, err := app.Test(req)
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{
		"ip":            "0.0.0.0",
		"Host":          "example.com",
		"Ip":            "192.0.2.1",
		"X-Tag":         []any{"a", "b"},
		"Authorization": "[REDACTED]",
	}, logs.All()[0].ContextMap())
}

// go test -run Test_LoggerLevelsAndMessages
func Test_LoggerLevelsAndMessages(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	levels := []zapcore.Level{zapcore.ErrorLevel, zapcore.WarnLevel, zapcore.InfoLevel}
	messages := []string{"server error", "client error", "success"}
	app.Use(New(Config{
		Logger:   logger,
		Messages: messages,
		Levels:   levels,
	}))

	app.Get("/200", func(c fiber.Ctx) error {
		c.Status(fiber.StatusOK)
		return nil
	})
	app.Get("/400", func(c fiber.Ctx) error {
		c.Status(fiber.StatusBadRequest)
		return nil
	})
	app.Get("/500", func(c fiber.Ctx) error {
		c.Status(fiber.StatusInternalServerError)
		return nil
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/500", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, levels[0], logs.All()[0].Level)
	assert.Equal(t, messages[0], logs.All()[0].Message)
	resp, err = app.Test(httptest.NewRequest("GET", "/400", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, levels[1], logs.All()[1].Level)
	assert.Equal(t, messages[1], logs.All()[1].Message)
	resp, err = app.Test(httptest.NewRequest("GET", "/200", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, levels[2], logs.All()[2].Level)
	assert.Equal(t, messages[2], logs.All()[2].Message)
}

// go test -run Test_LoggerLevelsAndMessagesSingle
func Test_LoggerLevelsAndMessagesSingle(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	levels := []zapcore.Level{zapcore.ErrorLevel}
	messages := []string{"server error"}
	app.Use(New(Config{
		Logger:   logger,
		Messages: messages,
		Levels:   levels,
	}))

	app.Get("/200", func(c fiber.Ctx) error {
		c.Status(fiber.StatusOK)
		return nil
	})
	app.Get("/400", func(c fiber.Ctx) error {
		c.Status(fiber.StatusBadRequest)
		return nil
	})
	app.Get("/500", func(c fiber.Ctx) error {
		c.Status(fiber.StatusInternalServerError)
		return nil
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/500", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, levels[0], logs.All()[0].Level)
	assert.Equal(t, messages[0], logs.All()[0].Message)
	resp, err = app.Test(httptest.NewRequest("GET", "/400", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, levels[0], logs.All()[1].Level)
	assert.Equal(t, messages[0], logs.All()[1].Message)
	resp, err = app.Test(httptest.NewRequest("GET", "/200", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, levels[0], logs.All()[2].Level)
	assert.Equal(t, messages[0], logs.All()[2].Message)
}

// go test -run Test_Fields_Func
func Test_Fields_Func(t *testing.T) {
	app := fiber.New()
	logger, logs := setupLogsCapture()

	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"protocol", "pid", "body", "ip", "host", "url", "route", "method", "resBody", "queryParams", "bytesReceived", "bytesSent"},
		FieldsFunc: func(c fiber.Ctx) []zap.Field {
			return []zap.Field{zap.String("test.custom.field", "test")}
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"body":              "",
		"ip":                "0.0.0.0",
		"host":              "example.com",
		"url":               "/",
		"method":            "GET",
		"route":             "/",
		"protocol":          "HTTP/1.1",
		"pid":               strconv.Itoa(os.Getpid()),
		"queryParams":       "",
		"resBody":           "hello",
		"bytesReceived":     int64(0),
		"bytesSent":         int64(5),
		"test.custom.field": "test",
	}

	assert.Equal(t, expected, logs.All()[0].ContextMap())
}

// go test -run Test_Logger_MountedErrorHandler
func Test_Logger_MountedErrorHandler(t *testing.T) {
	logger, _ := setupLogsCapture()

	api := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, _ error) error {
			return c.Status(fiber.StatusTeapot).SendString("handled by the mounted app")
		},
	})
	api.Get("/", func(_ fiber.Ctx) error {
		return errors.New("internal detail")
	})

	app := fiber.New()
	app.Use(New(Config{Logger: logger}))
	app.Use("/api", api)

	resp, err := app.Test(httptest.NewRequest("GET", "/api", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusTeapot, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	assert.Equal(t, nil, err)
	assert.Equal(t, "handled by the mounted app", string(body))
}

// A chain restarted behind the loggers returns its error to whoever restarted it, and each logger writes one entry for
// the request, or none if it was to skip it. Once they are done, a restart in front of them is logged again.
func Test_Logger_RestartedRouting(t *testing.T) {
	for path, tc := range map[string]struct{ handled, entries int }{
		"/behind":      {handled: 1, entries: 1},
		"/in-front":    {handled: 2, entries: 2},
		"/skipped":     {handled: 1, entries: 0},
		"/panics":      {handled: 2, entries: 1}, // recover hands the panic to the error handler, which restarts routing
		"/next-panics": {handled: 2, entries: 1},
	} {
		t.Run(path, func(t *testing.T) {
			handled := 0
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				if handled++; handled < 10 { // without a limit, a failure would overflow the stack
					c.Path("/error")
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			first, firstLogs := setupLogsCapture()
			second, secondLogs := setupLogsCapture()
			app.Use(recoverer.New(), func(c fiber.Ctx) error {
				if c.Path() != "/in-front" {
					return c.Next()
				}
				assert.NoError(t, c.Next())
				c.Path("/missing")
				return c.RestartRouting()
			},
				New(Config{Logger: first, SkipURIs: []string{"/skipped"}}),
				New(Config{Logger: second, Next: func(c fiber.Ctx) bool {
					if c.Path() == "/next-panics" {
						panic("x")
					}
					return c.Path() == "/skipped"
				}}),
			)
			app.Get("/behind", func(c fiber.Ctx) error {
				c.Path("/missing")
				err := c.RestartRouting()
				assert.ErrorIs(t, err, fiber.ErrNotFound)
				return err
			})
			app.Get("/panics", func(fiber.Ctx) error { panic("x") })

			_, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
			assert.NoError(t, err)
			assert.Equal(t, tc.handled, handled)
			assert.Equal(t, tc.entries, firstLogs.Len())
			assert.Equal(t, tc.entries, secondLogs.Len())
		})
	}
}

// Fiber runs the Use chain for a request it refused to read, and then the error handler, once, for the refusal.
func Test_Logger_RefusedRequest(t *testing.T) {
	for name, next := range map[string]fiber.Handler{
		"chain fails":   func(fiber.Ctx) error { return fiber.ErrForbidden },
		"chain answers": func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusServiceUnavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			logger, logs := setupLogsCapture()

			var handled []error
			app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
				if handled = append(handled, err); len(handled) < 10 {
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(New(Config{
				Logger:     logger,
				Fields:     []string{"status", "resBody", "bytesSent"},
				GetResBody: func(c fiber.Ctx) []byte { return c.Response().Body() },
			}), next)

			_, err := app.Test(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("too large")))
			assert.Error(t, err, "Test reports the read error of a refused request")
			assert.Equal(t, []error{fiber.ErrRequestEntityTooLarge}, handled)
			assert.Equal(t, 1, logs.Len())
			assert.Equal(t, zap.WarnLevel, logs.All()[0].Level)
			assert.Equal(t, map[string]any{
				"status":    int64(fiber.StatusRequestEntityTooLarge),
				"resBody":   "",
				"bytesSent": int64(0),
			}, logs.All()[0].ContextMap())
		})
	}
}

// go test -race -run Test_Logger_TimedOutHandler
func Test_Logger_TimedOutHandler(t *testing.T) {
	logger, logs := setupLogsCapture()

	answered := make(chan struct{})
	untouched := make(chan string, 1)
	finished := make(chan struct{})

	app := fiber.New()
	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"status", "resBody", "bytesSent"},
	}))
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		defer close(finished)
		<-answered
		untouched <- fmt.Sprintf("%d %q", c.Response().StatusCode(), c.Response().Body())
		return c.Status(fiber.StatusAccepted).SendString("late")
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

	// The handler still owns the live response: nothing may have been written into it.
	close(answered)
	assert.Equal(t, `200 ""`, <-untouched)
	<-finished

	assert.Equal(t, "Server error", logs.All()[0].Message)
	assert.Equal(t, map[string]any{
		"status":    int64(fiber.StatusServiceUnavailable),
		"resBody":   fiber.ErrServiceUnavailable.Message,
		"bytesSent": int64(len(fiber.ErrServiceUnavailable.Message)),
	}, logs.All()[0].ContextMap())
}

// go test -race -run Test_Logger_TimedOutHandler_GetResBody
func Test_Logger_TimedOutHandler_GetResBody(t *testing.T) {
	logger, logs := setupLogsCapture()

	answered := make(chan struct{})
	finished := make(chan struct{})

	app := fiber.New()
	app.Use(New(Config{
		Logger: logger,
		Fields: []string{"resBody"},
		GetResBody: func(c fiber.Ctx) []byte {
			return c.Response().Body()
		},
	}))
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		defer close(finished)
		<-answered
		return c.SendString("late")
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	close(answered)
	<-finished

	assert.Equal(t, map[string]any{
		"resBody": fiber.ErrServiceUnavailable.Message,
	}, logs.All()[0].ContextMap())
}

// go test -race -run Test_Logger_TimedOutHandler_ReturnsError
func Test_Logger_TimedOutHandler_ReturnsError(t *testing.T) {
	logged, _ := setupLogsCapture()
	for name, logger := range map[string]*zap.Logger{
		"logged":     logged,
		"not logged": zap.NewNop(),
	} {
		t.Run(name, func(t *testing.T) {
			errs := make(chan error, 1)
			// Released only after the test: a handler done before the deadline could win timeout's select.
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				errs <- err
				return err
			})
			app.Use(New(Config{Logger: logger}))
			app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
				<-release
				return c.SendString("late")
			}, timeout.Config{Timeout: 10 * time.Millisecond}))
			app.Get("/bad", func(fiber.Ctx) error { return fiber.ErrBadRequest })

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/slow", nil))
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
			assert.ErrorIs(t, <-errs, fiber.ErrServiceUnavailable)

			resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/bad", nil))
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
			assert.NoError(t, <-errs)
		})
	}
}

// go test -race -run Test_Logger_TimedOutHandler_Request
func Test_Logger_TimedOutHandler_Request(t *testing.T) {
	for name, tc := range map[string]struct {
		config fiber.Config
		want   map[string]any
	}{
		"direct": {
			want: map[string]any{
				"status":        int64(fiber.StatusServiceUnavailable),
				"ip":            "0.0.0.0",
				"host":          "example.com",
				"path":          "/",
				"bytesReceived": int64(0),
			},
		},
		"trusted proxy": {
			config: fiber.Config{
				TrustProxy:       true,
				TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
				ProxyHeader:      fiber.HeaderXForwardedFor,
			},
			want: map[string]any{
				"status":        int64(fiber.StatusServiceUnavailable),
				"path":          "/",
				"bytesReceived": int64(0),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			logger, logs := setupLogsCapture()
			finished := make(chan struct{})
			// Held until the 503 is out: a handler that returns first can win timeout.New's select.
			release := make(chan struct{})
			free := sync.OnceFunc(func() { close(release) })
			t.Cleanup(free)

			app := fiber.New(tc.config)
			app.Use(New(Config{
				Logger: logger,
				Fields: []string{"status", "ip", "host", "path", "referer", "ips", "ua", "queryParams", "body", "reqHeaders", "bytesReceived"},
			}))
			app.Post("/", timeout.New(func(c fiber.Ctx) error {
				defer close(finished)
				<-c.Context().Done()
				_, _, _, _ = c.IP(), c.Query("a"), c.Cookies("b"), c.GetReqHeaders()
				<-release
				return nil
			}, timeout.Config{Timeout: 10 * time.Millisecond}))

			req := httptest.NewRequest(http.MethodPost, "/?a=1", bytes.NewReader([]byte("body")))
			req.TransferEncoding = []string{"chunked"}
			req.Header.Set(fiber.HeaderCookie, "b=2")
			req.Header.Set(fiber.HeaderReferer, "https://example.com/")
			req.Header.Set(fiber.HeaderUserAgent, "test")
			req.Header.Set(fiber.HeaderXForwardedFor, "203.0.113.7")
			resp, err := app.Test(req)
			free()
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
			<-finished

			assert.Equal(t, tc.want, logs.All()[0].ContextMap())
		})
	}
}

// A timed-out handler goes on using its request: the entry has what was read before it ran, and no callback gets c.
func Test_Logger_TimedOutHandler_RewritesRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		path string // "/missing" gets to the handler by a restart of the error handler
		// byHand puts the handler in an app run on c.RequestCtx(): timeout.New then abandons that app's Ctx.
		byHand, underLongerTimeout bool
		returns                    func(chainErr error) error // what the error handler returns instead of the restarted chain's error
	}{
		"same app":                               {path: "/upload"},
		"restarted chain":                        {path: "/missing"},
		"restarted chain, error kept":            {path: "/missing", returns: func(error) error { return nil }},
		"restarted chain, other error":           {path: "/missing", returns: func(error) error { return fiber.ErrNotFound }},
		"app run by hand":                        {path: "/upload", byHand: true},
		"app run by hand under a longer timeout": {path: "/upload", byHand: true, underLongerTimeout: true},
	} {
		t.Run(name, func(t *testing.T) {
			rewritten, answered, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			// What the handler finds on its request after the client got its answer.
			var status int
			var marked bool
			handler := timeout.New(func(c fiber.Ctx) error {
				defer close(done)
				// As a proxy or the reading of a streamed body would.
				c.Method(fiber.MethodPut)
				c.Path("/late")
				c.Request().SetRequestURI("/late?b=2")
				c.Request().SetHost("late.example")
				c.Request().Header.SetProtocol("HTTP/1.0")
				c.Request().Header.SetContentLength(9)
				close(rewritten)
				<-answered
				status = c.Response().StatusCode()
				c.RequestCtx().VisitUserValuesAll(func(key, value any) {
					if _, ok := key.(handlingErrorKey); ok {
						marked = value != nil
					}
				})
				return nil
			}, timeout.Config{Timeout: 10 * time.Millisecond})
			if tc.byHand {
				inner := fiber.New()
				inner.Post("/upload", handler)
				handler = func(c fiber.Ctx) error {
					inner.Handler()(c.RequestCtx())
					return nil
				}
			}

			logger, logs := setupLogsCapture()
			mw := New(Config{
				Logger:      logger,
				Fields:      []string{"status", "method", "path", "url", "host", "protocol", "bytesReceived", "resBody", "error"},
				FieldsFunc:  func(fiber.Ctx) []zap.Field { return []zap.Field{zap.Bool("FieldsFunc", true)} },
				SkipResBody: func(fiber.Ctx) bool { return false },
			})
			if tc.underLongerTimeout {
				mw = timeout.New(mw, timeout.Config{Timeout: time.Minute})
			}

			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
				c.Path("/upload")
				err := c.RestartRouting()
				if tc.returns != nil {
					return tc.returns(err)
				}
				return err
			}})
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				assert.Equal(t, fiber.ErrServiceUnavailable, err)
				assert.True(t, c.IsAbandoned())
				return err
			}, mw)
			app.Post("/upload", func(c fiber.Ctx) error {
				defer func() { <-rewritten }()
				return c.Next()
			}, handler)

			resp, err := app.Test(httptest.NewRequest(http.MethodPost, tc.path+"?a=1", bytes.NewReader([]byte("body"))))
			close(answered)
			<-done
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
			assert.Equal(t, fiber.StatusOK, status, "the handler's response was written to")
			assert.True(t, marked, "the handler's locals were written to")
			assert.Equal(t, 1, logs.Len())
			assert.Equal(t, map[string]any{
				"status":        int64(fiber.StatusServiceUnavailable),
				"method":        fiber.MethodPost,
				"path":          tc.path,
				"url":           tc.path + "?a=1",
				"host":          "example.com",
				"protocol":      "HTTP/1.1",
				"bytesReceived": int64(len("body")),
				"error":         fiber.ErrServiceUnavailable.Message,
			}, logs.All()[0].ContextMap())
		})
	}
}

// go test -race: looking up a header writes to it, and the loggers on both sides of a timeout read the same response.
func Test_Logger_TimedOutHandler_TwoLoggers(t *testing.T) {
	logger, logs := setupLogsCapture()
	cfg := Config{Logger: logger, Fields: []string{"status", "requestId"}}

	app := fiber.New()
	app.Use(New(cfg), timeout.New(New(cfg), timeout.Config{
		Timeout: 10 * time.Millisecond,
		OnTimeout: func(c fiber.Ctx) error {
			c.Set(fiber.HeaderXRequestID, "id")
			return c.SendStatus(fiber.StatusGatewayTimeout)
		},
	}), func(c fiber.Ctx) error {
		for c.RequestCtx().LastTimeoutErrorResponse() == nil {
			time.Sleep(time.Millisecond)
		}
		return nil
	})

	_, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	assert.NoError(t, err)
	assert.Eventually(t, func() bool { return logs.Len() == 2 }, 5*time.Second, time.Millisecond)
	for _, entry := range logs.All() {
		assert.Equal(t, map[string]any{"status": int64(fiber.StatusGatewayTimeout), "requestId": "id"}, entry.ContextMap())
	}
}

// go test -run Test_Body_LoggedAsReceived
func Test_Body_LoggedAsReceived(t *testing.T) {
	gzipped := func(b []byte) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, err := w.Write(b)
		assert.NoError(t, err)
		assert.NoError(t, w.Close())
		return buf.Bytes()
	}

	for _, tc := range []struct {
		name     string
		encoding string
		body     []byte
	}{
		{name: "unknown coding", encoding: "unknown", body: []byte("raw")},
		{name: "compress", encoding: "compress", body: []byte("raw")},
		{name: "gzip", encoding: "gzip", body: gzipped([]byte("decoded"))},
		{name: "gzip past BodyLimit", encoding: "gzip", body: gzipped(make([]byte, 4096))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := setupLogsCapture()

			app := fiber.New(fiber.Config{BodyLimit: 1024})
			app.Use(New(Config{
				Logger: logger,
				Fields: []string{"status", "body"},
			}))
			app.Post("/", func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusNoContent)
			})

			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentEncoding, tc.encoding)
			resp, err := app.Test(req)
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusNoContent, resp.StatusCode)
			assert.Equal(t, map[string]interface{}{
				"status": int64(fiber.StatusNoContent),
				"body":   string(tc.body),
			}, logs.All()[0].ContextMap())
		})
	}
}
