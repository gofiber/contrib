package zerolog

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/gofiber/fiber/v3"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/rs/zerolog"
	"github.com/valyala/fasthttp"
)

func Test_GetResBody(t *testing.T) {
	t.Parallel()

	readableResBody := "this is readable response body"

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		GetResBody: func(c fiber.Ctx) []byte {
			return []byte(readableResBody)
		},
		Fields: []string{FieldResBody},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("------this is unreadable resp------")
	})

	_, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, readableResBody, logs[FieldResBody])
}

func Test_SkipBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		SkipField: func(field string, _ fiber.Ctx) bool {
			return field == FieldBody
		},
		Logger: &logger,
		Fields: []string{FieldPID, FieldBody},
	}))

	body := bytes.NewReader([]byte("this is test"))
	resp, err := app.Test(httptest.NewRequest("GET", "/", body))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)
	_, ok := logs[FieldBody]

	assert.Equal(t, false, ok)
}

func Test_SkipResBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		SkipField: func(field string, _ fiber.Ctx) bool {
			return field == FieldResBody
		},
		Logger: &logger,
		Fields: []string{FieldResBody},
	}))

	body := bytes.NewReader([]byte("this is test"))
	resp, err := app.Test(httptest.NewRequest("GET", "/", body))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)
	_, ok := logs[FieldResBody]

	assert.Equal(t, false, ok)
}

func Test_Logger(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return errors.New("some random error")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, "some random error", logs[FieldError])
	assert.Equal(t, float64(500), logs[FieldStatus])
}

func Test_Latency(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
	}))

	app.Get("/", func(c fiber.Ctx) error {
		time.Sleep(100 * time.Millisecond)
		return c.SendStatus(fiber.StatusOK)
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	latencyStr, ok := logs[FieldLatency].(string)
	assert.Equal(t, true, ok)
	assert.Equal(t, true, strings.Contains(latencyStr, "ms"))
	assert.Equal(t, float64(200), logs[FieldStatus])
}

func Test_Logger_Next(t *testing.T) {
	t.Parallel()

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

func Test_Logger_Skip(t *testing.T) {
	t.Parallel()

	type skipKey struct{}
	skipLog := func(c fiber.Ctx) error {
		c.Locals(skipKey{}, skipKey{})
		return c.Next()
	}

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Skip: func(c fiber.Ctx) bool {
			return c.Locals(skipKey{}) != nil
		},
		Fields: []string{
			FieldResBody,
		},
	}))
	app.Get("/", skipLog, func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNotFound)
	})

	body := []byte("HELLO")
	app.Get("/log", func(c fiber.Ctx) error {
		return c.Send(body)
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)
	assert.Equal(t, 0, len(buf.Bytes()))

	resp, err = app.Test(httptest.NewRequest("GET", "/log", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]any{
		FieldResBody: string(body),
	}

	var logs map[string]any
	err = json.Unmarshal(buf.Bytes(), &logs)
	assert.Equal(t, nil, err)

	for key, value := range expected {
		assert.Equal(t, value, logs[key])
	}
}

func Test_Logger_All(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{
			FieldProtocol,
			FieldPID,
			FieldBody,
			FieldIP,
			FieldHost,
			FieldURL,
			FieldLatency,
			FieldRoute,
			FieldMethod,
			FieldResBody,
			FieldQueryParams,
			FieldBytesReceived,
			FieldBytesSent,
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		time.Sleep(100 * time.Millisecond)
		return c.SendStatus(fiber.StatusNotFound)
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/?foo=bar", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)

	expected := map[string]interface{}{
		"body":          "",
		"ip":            "0.0.0.0",
		"host":          "example.com",
		"url":           "/?foo=bar",
		"level":         "warn",
		"message":       "Client error",
		"method":        "GET",
		"route":         "/",
		"protocol":      "HTTP/1.1",
		"pid":           float64(os.Getpid()),
		"queryParams":   "foo=bar",
		"resBody":       "Not Found",
		"bytesReceived": float64(0),
		"bytesSent":     float64(9),
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	for key, value := range expected {
		assert.Equal(t, value, logs[key])
	}

	latencyStr, ok := logs[FieldLatency].(string)
	assert.Equal(t, true, ok)
	assert.Equal(t, true, strings.Contains(latencyStr, "ms"))
}

func Test_Response_Body(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldResBody},
	}))

	expectedGetResponse := "Sample response body"

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(expectedGetResponse)
	})

	_, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expectedGetResponse, logs[FieldResBody])
}

func Test_Request_Id(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldRequestID},
	}))

	requestID := "bf985e8e-6a32-42ec-8e50-05a21db8f0e4"

	app.Get("/", func(c fiber.Ctx) error {
		c.Response().Header.Set(fiber.HeaderXRequestID, requestID)
		return c.SendString("hello")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, requestID, logs[FieldRequestID])
}

func Test_Skip_URIs(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Next: func(c fiber.Ctx) bool {
			return c.Path() == "/ignore_logging"
		},
	}))

	app.Get("/ignore_logging", func(c fiber.Ctx) error {
		return errors.New("no log")
	})

	resp, err := app.Test(httptest.NewRequest("GET", "/ignore_logging", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, 0, buf.Len())
}

func Test_Req_Headers(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldReqHeaders},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("foo", "bar")
	req.Header.Add("baz", "foo")

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"Host":    "example.com",
		"Baz":     "foo",
		"Foo":     "bar",
		"level":   "info",
		"message": "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_Req_Headers_WrapHeaders(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger:      &logger,
		Fields:      []string{FieldReqHeaders},
		WrapHeaders: true,
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("foo", "bar")
	req.Header.Add("baz", "foo")

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"reqHeaders": map[string]interface{}{
			"Host": "example.com",
			"Baz":  "foo",
			"Foo":  "bar",
		},
		"level":   "info",
		"message": "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_Res_Headers(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldResHeaders},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		c.Set("foo", "bar")
		c.Set("baz", "foo")
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/", nil)

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"Content-Type": "text/plain; charset=utf-8",
		"Baz":          "foo",
		"Foo":          "bar",
		"level":        "info",
		"message":      "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_Res_Headers_WrapHeaders(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger:      &logger,
		Fields:      []string{FieldResHeaders},
		WrapHeaders: true,
	}))

	app.Get("/", func(c fiber.Ctx) error {
		c.Set("foo", "bar")
		c.Set("baz", "foo")
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/", nil)

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"resHeaders": map[string]interface{}{
			"Content-Type": "text/plain; charset=utf-8",
			"Baz":          "foo",
			"Foo":          "bar",
		},
		"level":   "info",
		"message": "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_Res_Headers_RedactsSensitiveValues(t *testing.T) {
	for _, wrapHeaders := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrap=%t", wrapHeaders), func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)

			app := fiber.New()
			app.Use(New(Config{
				Logger:      &logger,
				Fields:      []string{FieldResHeaders},
				WrapHeaders: wrapHeaders,
			}))

			app.Get("/", func(c fiber.Ctx) error {
				c.Response().Header.Add(fiber.HeaderSetCookie, "session=secret")
				c.Response().Header.Add(fiber.HeaderSetCookie, "refresh=secret")
				c.Set(fiber.HeaderLocation, "/reset?token=secret")
				c.Set("X-Csrf-Token", "secret")
				c.Set("X-Safe", "visible")
				return c.SendStatus(fiber.StatusNoContent)
			})

			resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusNoContent, resp.StatusCode)

			var logs map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
			if wrapHeaders {
				logs = logs[FieldResHeaders].(map[string]any)
			}

			// A multi-value sensitive header stays an array of redacted values.
			assert.Equal(t, []any{"[REDACTED]", "[REDACTED]"}, logs["Set-Cookie"])
			assert.Equal(t, "[REDACTED]", logs["Location"])
			assert.Equal(t, "[REDACTED]", logs["X-Csrf-Token"])
			assert.Equal(t, "visible", logs["X-Safe"])
		})
	}
}

// Without normalizing, a header can have the name of a field. The entry has it under its canonical name, while
// SkipHeader and RedactHeader get the name as it was sent.
func Test_Headers_NamedLikeFields(t *testing.T) {
	t.Parallel()

	for wrapHeaders, want := range map[bool]string{
		false: `{"level":"warn","status":403,"url":"/","message":"Client error",
			"Level":"info","Status":["200","200"],"Secret":"[REDACTED]","Url":"/other"}`,
		true: `{"level":"warn","status":403,"url":"/","message":"Client error",
			"reqHeaders":{"Level":"info","Status":["200","200"],"Secret":"[REDACTED]"},"resHeaders":{"Url":"/other"}}`,
	} {
		t.Run(fmt.Sprintf("wrap=%t", wrapHeaders), func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)

			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(New(Config{
				Logger: &logger,
				Fields: []string{FieldStatus, FieldURL, FieldReqHeaders, FieldResHeaders},
				SkipHeader: func(header string, _ fiber.Ctx) bool {
					return slices.Contains([]string{"skipped", "Host", "Content-Type"}, header)
				},
				RedactHeader: func(header string, _ fiber.Ctx) bool { return header == "secret" },
				WrapHeaders:  wrapHeaders,
			}))
			app.Get("/", func(c fiber.Ctx) error {
				c.Set("url", "/other")
				return c.SendStatus(fiber.StatusForbidden)
			})

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header = http.Header{
				"level": {"info"}, "status": {"200"}, "STATUS": {"200"}, "secret": {"value"}, "skipped": {"value"},
			}
			_, err := app.Test(req)
			assert.NoError(t, err)
			assert.JSONEq(t, want, buf.String())
		})
	}
}

func Test_FieldsSnakeCase(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(requestid.New())
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{
			FieldResBody,
			FieldQueryParams,
			FieldBytesReceived,
			FieldBytesSent,
			FieldRequestID,
			FieldResHeaders,
			FieldReqHeaders,
		},
		FieldsSnakeCase: true,
		WrapHeaders:     true,
	}))

	app.Get("/", func(c fiber.Ctx) error {
		c.Set("Foo", "bar")
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/?param=value", nil)
	req.Header.Add("X-Request-ID", "uuid")
	req.Header.Add("Baz", "foo")

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"bytes_received": float64(0),
		"bytes_sent":     float64(5),
		"query_params":   "param=value",
		"req_headers": map[string]interface{}{
			"Host":         "example.com",
			"Baz":          "foo",
			"X-Request-Id": "uuid",
		},
		"res_headers": map[string]interface{}{
			"Content-Type": "text/plain; charset=utf-8",
			"Foo":          "bar",
			"X-Request-Id": "uuid",
		},
		"request_id": "uuid",
		"res_body":   "hello",
		"level":      "info",
		"message":    "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_LoggerLevelsAndMessages(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	levels := []zerolog.Level{zerolog.ErrorLevel, zerolog.WarnLevel, zerolog.InfoLevel}
	messages := []string{"server error", "client error", "success"}

	app := fiber.New()
	app.Use(New(Config{
		Logger:   &logger,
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

	tests := []struct {
		Req     *http.Request
		Status  int
		Level   string
		Message string
	}{
		{
			Req:     httptest.NewRequest("GET", "/500", nil),
			Status:  fiber.StatusInternalServerError,
			Level:   levels[0].String(),
			Message: messages[0],
		},
		{
			Req:     httptest.NewRequest("GET", "/400", nil),
			Status:  fiber.StatusBadRequest,
			Level:   levels[1].String(),
			Message: messages[1],
		},
		{
			Req:     httptest.NewRequest("GET", "/200", nil),
			Status:  fiber.StatusOK,
			Level:   levels[2].String(),
			Message: messages[2],
		},
	}

	for _, test := range tests {
		name := fmt.Sprintf("%s %s", test.Req.Method, test.Req.URL)

		t.Run(name, func(t *testing.T) {
			buf.Reset()
			resp, err := app.Test(test.Req)

			assert.Equal(t, nil, err)
			assert.Equal(t, test.Status, resp.StatusCode)

			var logs map[string]any
			_ = json.Unmarshal(buf.Bytes(), &logs)

			assert.Equal(t, test.Level, logs["level"])
			assert.Equal(t, test.Message, logs["message"])
		})
	}
}

func Test_Logger_FromContext(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	app := fiber.New()
	app.Use(New(Config{
		GetLogger: func(c fiber.Ctx) zerolog.Logger {
			return zerolog.New(&buf).
				With().
				Str("foo", "bar").
				Logger()
		},
	}))

	_, err := app.Test(httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, nil, err)

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, "bar", logs["foo"])
}

func Test_Logger_WhitelistHeaders(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldReqHeaders},
		SkipHeader: func(header string, _ fiber.Ctx) bool {
			switch header {
			case "Foo", "Host", "Bar":
				return false
			default:
				return true
			}
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("foo", "bar")
	req.Header.Add("baz", "foo")

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"Host":    "example.com",
		"Foo":     "bar",
		"level":   "info",
		"message": "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)

	app.Get("/res-headers", func(c fiber.Ctx) error {
		c.Set("test", "skip")
		c.Set("bar", "bar")
		return c.SendString("hello")
	})
	req = httptest.NewRequest("GET", "/res-headers", nil)
	req.Header.Add("foo", "bar")
	req.Header.Add("baz", "foo")

	resp, err = app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected = map[string]interface{}{
		"Bar":     "bar",
		"level":   "info",
		"message": "Success",
	}
}

func Test_WhitelistHeaders_Resp_Headers(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldResHeaders},
		SkipHeader: func(header string, _ fiber.Ctx) bool {
			return header != "Bar"
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		c.Set("test", "skip")
		c.Set("bar", "bar")
		return c.SendString("hello")
	})
	req := httptest.NewRequest("GET", "/", nil)

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"Bar":     "bar",
		"level":   "info",
		"message": "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_Logger_BlacklistHeaders(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldReqHeaders},
		SkipHeader: func(header string, _ fiber.Ctx) bool {
			return header == "Foo"
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("hello")
	})

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("foo", "bar")
	req.Header.Add("baz", "foo")

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"Host":    "example.com",
		"Baz":     "foo",
		"level":   "info",
		"message": "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_BlacklistHeaders_Resp_Headers(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldResHeaders},
		SkipHeader: func(header string, _ fiber.Ctx) bool {
			return header == "Test"
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		c.Set("test", "skip")
		c.Set("bar", "bar")
		return c.SendString("hello")
	})
	req := httptest.NewRequest("GET", "/", nil)

	resp, err := app.Test(req)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	expected := map[string]interface{}{
		"Bar":          "bar",
		"Content-Type": "text/plain; charset=utf-8",
		"level":        "info",
		"message":      "Success",
	}

	var logs map[string]any
	_ = json.Unmarshal(buf.Bytes(), &logs)

	assert.Equal(t, expected, logs)
}

func Test_StreamedRequest_NotBuffered(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	unread := strings.NewReader("streamed")
	left := -1

	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(func(c fiber.Ctx) error {
		c.Request().SetBodyStream(unread, unread.Len())
		err := c.Next()
		left = unread.Len()
		return err
	})
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldStatus, FieldBytesReceived, FieldBody},
	}))
	app.Post("/", func(_ fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/", nil))
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	// the stream the handler left alone is not read for a log field
	assert.Equal(t, len("streamed"), left)

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.EqualValues(t, fiber.StatusUnauthorized, logs[FieldStatus])
	assert.EqualValues(t, len("streamed"), logs[FieldBytesReceived])
	assert.Equal(t, "", logs[FieldBody])
}

func Test_StreamedMultipartForm_NotMarshaled(t *testing.T) {
	t.Parallel()

	const body = "--b\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--b--\r\n"

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 8})
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldStatus, FieldBytesReceived, FieldBody},
	}))
	app.Post("/", func(_ fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=b")

	resp, err := app.Test(req)
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.EqualValues(t, fiber.StatusUnauthorized, logs[FieldStatus])
	assert.EqualValues(t, len(body), logs[FieldBytesReceived])
	assert.Equal(t, "", logs[FieldBody])
}

// A form that a handler read is logged like any other body, unless it came off a stream and is all that is left of it.
func Test_ParsedMultipartForm(t *testing.T) {
	t.Parallel()

	const form = "--b\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--b--\r\n"

	for _, tc := range []struct {
		name              string
		streamed, chunked bool
		body              string
		received          int
	}{
		{name: "parsed by fasthttp", body: form, received: len(form)},
		{name: "chunked", chunked: true, body: form, received: len(form)},
		{name: "streamed", streamed: true, received: len(form)},
		{name: "streamed and chunked", streamed: true, chunked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)

			app := fiber.New()
			app.Use(New(Config{Logger: &logger, Fields: []string{FieldBytesReceived, FieldBody, FieldResBody}}))
			app.Post("/", func(c fiber.Ctx) error {
				value := c.FormValue("field")
				c.Request().Header.SetContentType(fiber.MIMETextPlain)
				return c.SendString(value)
			})
			// The app that reads the request need not be the one the logger is in.
			front := fiber.New(fiber.Config{StreamRequestBody: tc.streamed})
			front.Use(func(c fiber.Ctx) error {
				app.Handler()(c.RequestCtx())
				return nil
			})

			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form))
			req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=b")
			if tc.chunked {
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			_, err := front.Test(req)
			assert.NoError(t, err)

			var logs map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
			assert.EqualValues(t, tc.received, logs[FieldBytesReceived])
			assert.Equal(t, tc.body, logs[FieldBody])
			assert.Equal(t, "value", logs[FieldResBody])
		})
	}
}

// Looking for the body must not cost a copy of the form either. Not parallel: it reads the allocations of the whole process.
func Test_ParsedMultipartForm_NotCopied(t *testing.T) {
	const size = 1 << 20
	form := "--b\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\n" + strings.Repeat("A", size) + "\r\n--b--\r\n"
	logger := zerolog.New(io.Discard)
	var before, after runtime.MemStats
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(func(c fiber.Ctx) error {
		defer runtime.ReadMemStats(&after)
		return c.Next()
	}, New(Config{Logger: &logger, Fields: []string{FieldBytesReceived, FieldBody}}))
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

func Test_StreamedResponse_NotBuffered(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		size int
		sent int
	}{
		{name: "known length", size: len("streamed"), sent: len("streamed")},
		{name: "unknown length", size: -1, sent: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)

			unread := strings.NewReader("streamed")
			left := -1

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				left = unread.Len()
				return err
			})
			app.Use(New(Config{
				Logger: &logger,
				Fields: []string{FieldStatus, FieldBytesSent, FieldResBody},
			}))
			app.Get("/", func(c fiber.Ctx) error {
				return c.SendStream(unread, tc.size)
			})

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusOK, resp.StatusCode)
			// the stream is for the client, not the log
			assert.Equal(t, len("streamed"), left)

			var logs map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
			assert.EqualValues(t, fiber.StatusOK, logs[FieldStatus])
			assert.EqualValues(t, tc.sent, logs[FieldBytesSent])
			assert.Equal(t, "", logs[FieldResBody])
		})
	}
}

func Test_Body_LoggedAsReceived(t *testing.T) {
	t.Parallel()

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
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)

			app := fiber.New(fiber.Config{BodyLimit: 1024})
			app.Use(New(Config{
				Logger: &logger,
				Fields: []string{FieldStatus, FieldBody},
			}))
			app.Post("/", func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusNoContent)
			})

			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentEncoding, tc.encoding)
			resp, err := app.Test(req)
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusNoContent, resp.StatusCode)

			// zerolog replaces invalid UTF-8 as encoding/json does
			want, err := json.Marshal(string(tc.body))
			assert.NoError(t, err)
			var wantBody string
			assert.NoError(t, json.Unmarshal(want, &wantBody))

			var logs map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
			assert.EqualValues(t, fiber.StatusNoContent, logs[FieldStatus])
			assert.Equal(t, wantBody, logs[FieldBody])
		})
	}
}

// A chain restarted behind the logger returns its error to whoever restarted it, and the request has one entry, or none
// if Next skipped it. The logger is done with a request when it panicked or when middleware in front restarts routing.
func Test_Logger_RestartedRouting(t *testing.T) {
	t.Parallel()

	for path, entries := range map[string]int{"/behind": 1, "/skipped": 0, "/in-front": 2, "/panics": 1, "/next-panics": 1} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			calls := 0
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				if calls++; calls < 10 { // ends what would overflow the stack
					c.Path("/error")
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(recoverer.New(), func(c fiber.Ctx) error {
				if c.Path() != "/in-front" {
					return c.Next()
				}
				assert.NoError(t, c.Next())
				c.Path("/missing")
				return c.RestartRouting()
			})
			var logs [2]bytes.Buffer
			for i := range logs {
				logger := zerolog.New(&logs[i])
				app.Use(New(Config{Logger: &logger, Next: func(c fiber.Ctx) bool {
					if c.Path() == "/next-panics" {
						panic("test")
					}
					return c.Path() == "/skipped"
				}}))
			}
			app.Get("/behind", func(c fiber.Ctx) error {
				c.Path("/missing")
				err := c.RestartRouting()
				assert.ErrorIs(t, err, fiber.ErrNotFound)
				return err
			})
			app.Get("/panics", func(fiber.Ctx) error { panic("test") })

			_, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
			assert.NoError(t, err)
			for i := range logs {
				assert.Equal(t, entries, strings.Count(logs[i].String(), "\n"))
			}
		})
	}
}

// Fiber runs the Use chain for a request it refused to read, and then the error handler, once, for the refusal.
func Test_Logger_RefusedRequest(t *testing.T) {
	t.Parallel()

	for name, next := range map[string]fiber.Handler{
		"chain fails":   func(fiber.Ctx) error { return fiber.ErrForbidden },
		"chain answers": func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusServiceUnavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)

			var handled []error
			app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
				if handled = append(handled, err); len(handled) < 10 {
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(New(Config{
				Logger:     &logger,
				Fields:     []string{FieldStatus, FieldBytesSent, FieldResBody, FieldRequestID},
				GetResBody: func(c fiber.Ctx) []byte { return c.Response().Body() },
			}), func(c fiber.Ctx) error {
				c.Set(fiber.HeaderXRequestID, "id")
				return c.Next()
			}, next)

			_, err := app.Test(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("too large")))
			assert.Error(t, err, "Test returns the read error of a refused request")
			assert.Equal(t, []error{fiber.ErrRequestEntityTooLarge}, handled)
			assert.Equal(t, `{"level":"warn","status":413,"bytesSent":0,"resBody":"","requestId":"id","message":"Client error"}`+"\n", buf.String())
		})
	}
}

func Test_Logger_TimedOutHandler(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	wrote := make(chan struct{})

	app := fiber.New()
	app.Use(New(Config{
		Logger:      &logger,
		Fields:      []string{FieldStatus, FieldResBody, FieldBytesSent, FieldRequestID, FieldResHeaders},
		WrapHeaders: true,
	}))
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		<-wrote
		return err
	})
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		c.Set(fiber.HeaderXRequestID, "late")
		err := c.Status(fiber.StatusAccepted).SendString("late")
		close(wrote)
		// Still writing its answer while the entry is assembled.
		_ = c.SendStatus(fiber.StatusAccepted)
		return err
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	// Fiber sends its timeout response with Connection: close, so the entry carries that header too.
	assert.True(t, resp.Close)

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.Equal(t, map[string]any{
		"level":        "error",
		"message":      "Server error",
		FieldStatus:    float64(fiber.StatusServiceUnavailable),
		FieldResBody:   fiber.ErrServiceUnavailable.Message,
		FieldBytesSent: float64(len(fiber.ErrServiceUnavailable.Message)),
		FieldRequestID: "",
		FieldResHeaders: map[string]any{
			fiber.HeaderConnection:  "close",
			fiber.HeaderContentType: fiber.MIMETextPlainCharsetUTF8,
		},
	}, logs)
}

func Test_Logger_TimedOutHandler_GetResBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	wrote := make(chan struct{})

	app := fiber.New()
	app.Use(New(Config{
		Logger: &logger,
		Fields: []string{FieldResBody},
		GetResBody: func(c fiber.Ctx) []byte {
			return c.Response().Body()
		},
	}))
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		<-wrote
		return err
	})
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		err := c.SendString("late")
		close(wrote)
		return err
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.Equal(t, fiber.ErrServiceUnavailable.Message, logs[FieldResBody])
}

func Test_Logger_TimedOutHandler_ReturnsError(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]Config{
		"logged":   {},
		"skipped":  {Skip: func(fiber.Ctx) bool { return true }},
		"disabled": {Levels: []zerolog.Level{zerolog.Disabled}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logger := zerolog.New(io.Discard)
			cfg.Logger = &logger
			errs := make(chan error, 1)

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				errs <- err
				return err
			})
			app.Use(New(cfg))
			app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
				<-c.Context().Done()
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

func Test_Logger_TimedOutHandler_Request(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		config fiber.Config
		want   map[string]any
	}{
		"direct": {
			want: map[string]any{
				"level":            "error",
				"message":          "Server error",
				FieldStatus:        float64(fiber.StatusServiceUnavailable),
				FieldIP:            "0.0.0.0",
				FieldHost:          "example.com",
				FieldPath:          "/",
				FieldBytesReceived: float64(0),
			},
		},
		"trusted proxy": {
			config: fiber.Config{
				TrustProxy:       true,
				TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
				ProxyHeader:      fiber.HeaderXForwardedFor,
			},
			want: map[string]any{
				"level":            "error",
				"message":          "Server error",
				FieldStatus:        float64(fiber.StatusServiceUnavailable),
				FieldPath:          "/",
				FieldBytesReceived: float64(0),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)
			finished := make(chan struct{})
			// Held until the 503 is out: a handler that returns first can win timeout.New's select.
			release := make(chan struct{})
			free := sync.OnceFunc(func() { close(release) })
			t.Cleanup(free)

			app := fiber.New(tc.config)
			app.Use(New(Config{
				Logger: &logger,
				Fields: []string{
					FieldStatus, FieldIP, FieldHost, FieldPath, FieldReferer, FieldIPs, FieldUserAgent,
					FieldQueryParams, FieldBody, FieldReqHeaders, FieldBytesReceived,
				},
				WrapHeaders: true,
			}))
			app.Post("/", timeout.New(func(c fiber.Ctx) error {
				defer close(finished)
				<-c.Context().Done()
				_, _, _, _ = c.IP(), c.Query("a"), c.Cookies("b"), c.GetReqHeaders()
				<-release
				return nil
			}, timeout.Config{Timeout: 10 * time.Millisecond}))

			req := httptest.NewRequest(http.MethodPost, "/?a=1", strings.NewReader("body"))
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

			var logs map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
			assert.Equal(t, tc.want, logs)
		})
	}
}

// The entry shows the request as it came in and the response the client got, and the handler keeps what is on c.
func Test_Logger_TimedOutHandler_RewritesRequest(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		byHand  bool                       // in an app run on c.RequestCtx(), timeout.New abandons the Ctx of that app, not the logger's
		path    string                     // "/missing" gets to the handler by a restart of the error handler
		returns func(chainErr error) error // what the error handler returns instead of the restarted chain's error
	}{
		"same app":                     {path: "/upload"},
		"app run by hand":              {path: "/upload", byHand: true},
		"restarted chain":              {path: "/missing"},
		"restarted chain, error kept":  {path: "/missing", returns: func(error) error { return nil }},
		"restarted chain, other error": {path: "/missing", returns: func(error) error { return fiber.ErrNotFound }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := zerolog.New(&buf)
			var status int
			var mark any
			var contextErr error
			answered, done := make(chan struct{}), make(chan struct{})

			handler := timeout.New(func(c fiber.Ctx) error {
				defer close(done)
				c.Method(fiber.MethodPut)
				c.Path("/late")
				c.Request().SetRequestURI("/late?b=2")
				c.Request().SetHost("late.example")
				c.Request().Header.SetProtocol("HTTP/1.0")
				c.Request().Header.SetContentLength(9)
				<-answered
				status, contextErr = c.Response().StatusCode(), c.Context().Err()
				c.RequestCtx().VisitUserValuesAll(func(key, value any) {
					if _, ok := key.(handlingErrorKey); ok {
						mark = value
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

			var returned error
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
				c.Path("/upload")
				err := c.RestartRouting()
				if tc.returns != nil {
					return tc.returns(err)
				}
				return err
			}})
			app.Use(func(c fiber.Ctx) error {
				c.SetContext(context.WithValue(c.Context(), ctxValueKey{}, "set"))
				returned = c.Next()
				return returned
			})
			app.Use(New(Config{Logger: &logger, Fields: []string{
				FieldStatus, FieldError, FieldMethod, FieldPath, FieldURL, FieldHost, FieldProtocol, FieldBytesReceived,
			}}))
			app.Post("/upload", handler)

			resp, err := app.Test(httptest.NewRequest(http.MethodPost, tc.path+"?a=1", strings.NewReader("body")))
			close(answered)
			<-done
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
			assert.Equal(t, fiber.ErrServiceUnavailable, returned)
			assert.Equal(t, fiber.StatusOK, status, "the handler's response was written to")
			assert.NotNil(t, mark, "the handler's user values were written to")
			assert.ErrorIs(t, contextErr, context.DeadlineExceeded)
			assert.JSONEq(t, `{"level":"error","message":"Server error","status":503,"error":"Service Unavailable","method":"POST",
				"path":"`+tc.path+`","url":"`+tc.path+`?a=1","host":"example.com","protocol":"HTTP/1.1","bytesReceived":4}`, buf.String())
		})
	}
}

// go test -race: behind a timeout.New, fasthttp may be sending the response while its headers are read.
// Not parallel, as other tests would put the two in order.
func Test_Logger_BehindTimeout_ResHeaders(t *testing.T) {
	logged := make(chan struct{})
	logger := zerolog.New(io.Discard).Hook(zerolog.HookFunc(func(*zerolog.Event, zerolog.Level, string) { close(logged) }))

	app := fiber.New(fiber.Config{ServerHeader: "Fiber"})
	app.Use(timeout.New(New(Config{Logger: &logger, Fields: []string{FieldResHeaders}}), timeout.Config{
		Timeout:   10 * time.Millisecond,
		OnTimeout: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusServiceUnavailable) },
	}))
	app.Get("/", func(c fiber.Ctx) error {
		for c.RequestCtx().LastTimeoutErrorResponse() == nil { // not ordered with the sending, as Done() would be
			time.Sleep(time.Millisecond)
		}
		return nil
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	<-logged
}

// Not parallel, and measured against GetRespHeaders so an upgrade does not break it.
func Test_Res_Headers_Allocs(t *testing.T) {
	app := fiber.New()
	c := app.AcquireCtx(&fasthttp.RequestCtx{})
	defer app.ReleaseCtx(c)
	for i := range 10 {
		c.Set("X-Header-"+strconv.Itoa(i), "value")
	}

	immutable := fiber.New(fiber.Config{Immutable: true})
	copied := testing.AllocsPerRun(100, func() { _ = responseHeaders(immutable, c.Response()) })
	got := testing.AllocsPerRun(100, func() { _ = responseHeaders(app, c.Response()) })
	assert.Less(t, got, copied)
}

type ctxValueKey struct{}

func Test_Logger_HookReadsUserContext(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf).Hook(zerolog.HookFunc(func(e *zerolog.Event, _ zerolog.Level, _ string) {
		if v, ok := e.GetCtx().Value(ctxValueKey{}).(string); ok {
			e.Str("ctx_value", v)
		}
		if id := requestid.FromContext(e.GetCtx()); id != "" {
			e.Str("hook_request_id", id)
		}
	}))

	app := fiber.New()
	app.Use(requestid.New())
	app.Use(New(Config{Logger: &logger}))
	app.Get("/", func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), ctxValueKey{}, "from-user-context"))
		return c.SendStatus(fiber.StatusOK)
	})

	req := httptest.NewRequest(fiber.MethodGet, "/", nil)
	req.Header.Set(fiber.HeaderXRequestID, "rid-123")
	resp, err := app.Test(req)
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.Equal(t, "from-user-context", logs["ctx_value"])
	assert.Equal(t, "rid-123", logs["hook_request_id"])
}

// A hook may keep the context and go on using it elsewhere: c.Locals is then out of reach, c.Context() is not.
func Test_Logger_HookKeepsContext(t *testing.T) {
	t.Parallel()

	for _, level := range []zerolog.Level{zerolog.InfoLevel, zerolog.PanicLevel} {
		t.Run(level.String(), func(t *testing.T) {
			t.Parallel()

			var last context.Context
			kept, done := make(chan context.Context), make(chan struct{})
			logger := zerolog.New(io.Discard).Hook(zerolog.HookFunc(func(e *zerolog.Event, _ zerolog.Level, _ string) {
				last = e.GetCtx()
				kept <- last
			}))
			go func() {
				defer close(done)
				for ctx := range kept {
					for range 50 { // while the logger returns and c gets the next request
						_, _ = ctx.Value("local"), fmt.Sprint(ctx)
					}
				}
			}()

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				defer func() {
					_ = recover()
					assert.Nil(t, last.Value("local"))
					assert.Equal(t, "from-user-context", last.Value(ctxValueKey{}))
				}()
				return c.Next()
			})
			app.Use(New(Config{Logger: &logger, Levels: []zerolog.Level{level}}))
			app.Get("/", func(c fiber.Ctx) error {
				c.Locals("local", "local")
				c.SetContext(context.WithValue(c.Context(), ctxValueKey{}, "from-user-context"))
				return c.SendStatus(fiber.StatusOK)
			})

			handler := app.Handler()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/")
			for range 200 {
				handler(fctx)
			}
			close(kept)
			<-done
		})
	}
}

func Test_Logger_TimedOutHandler_HookContext(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf).Hook(zerolog.HookFunc(func(e *zerolog.Event, _ zerolog.Level, _ string) {
		if v, ok := e.GetCtx().Value(ctxValueKey{}).(string); ok {
			e.Str("ctx_value", v)
		}
		e.Str("hook_request_id", requestid.FromContext(e.GetCtx()))
	}))
	wrote := make(chan struct{})

	app := fiber.New()
	app.Use(requestid.New())
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), ctxValueKey{}, "from-user-context"))
		return c.Next()
	})
	app.Use(New(Config{Logger: &logger}))
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		c.Locals("late", true)
		close(wrote)
		return nil
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	<-wrote

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.Equal(t, "from-user-context", logs["ctx_value"])
	assert.Empty(t, logs["hook_request_id"])
}

func Test_Logger_SSE_HookReadsLocals(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf).Hook(zerolog.HookFunc(func(e *zerolog.Event, _ zerolog.Level, _ string) {
		e.Str("hook_request_id", requestid.FromContext(e.GetCtx()))
	}))

	app := fiber.New()
	app.Use(requestid.New())
	app.Use(New(Config{Logger: &logger}))
	app.Get("/", sse.New(sse.Config{Handler: func(c fiber.Ctx, _ *sse.Stream) error {
		c.Locals("late", true)
		return nil
	}}))

	req := httptest.NewRequest(fiber.MethodGet, "/", nil)
	req.Header.Set(fiber.HeaderXRequestID, "rid-123")
	resp, err := app.Test(req)
	assert.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	assert.NoError(t, err)

	var logs map[string]any
	assert.NoError(t, json.Unmarshal(buf.Bytes(), &logs))
	assert.Equal(t, "rid-123", logs["hook_request_id"])
}
