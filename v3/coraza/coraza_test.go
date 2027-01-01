package coraza

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corazawaf "github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/debuglog"
	"github.com/corazawaf/coraza/v3/types"
	"github.com/gofiber/fiber/v3"
	fiberlog "github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/valyala/fasthttp"
)

const float64Epsilon = 1e-9

const testRules = `SecRuleEngine On
SecRequestBodyAccess On
SecRule ARGS:attack "@streq 1" "id:1001,phase:2,deny,status:403,msg:'attack detected'"`

func assertFloat64Within(t *testing.T, got, want float64, label string) {
	t.Helper()
	if math.IsNaN(got) || math.IsInf(got, 0) {
		t.Fatalf("expected %s to be a finite float, got %v", label, got)
	}
	if math.Abs(got-want) > float64Epsilon {
		t.Fatalf("expected %s to be %v +/- %v, got %v", label, want, float64Epsilon, got)
	}
}

func TestNewPanicsOnInvalidConfig(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected New to panic when config is invalid")
		}
	}()

	_ = New(Config{DirectivesFile: []string{"missing.conf"}})
}

func TestNewWithoutConfigReturnsMiddleware(t *testing.T) {
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/", nil))
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}
	if string(body) != "ok" {
		t.Fatalf("expected body ok, got %q", string(body))
	}
}

func TestNewEngineWithLocalFile(t *testing.T) {
	path := writeRuleFile(t, t.TempDir(), "local.conf", testRules)
	engine, err := NewEngine(Config{
		LogLevel:          fiberlog.LevelInfo,
		DirectivesFile:    []string{path},
		BlockMessage:      "blocked from config",
		RequestBodyAccess: true,
	})
	if err != nil {
		t.Fatalf("expected successful initialization, got error: %v", err)
	}

	if engine.initErr != nil {
		t.Fatalf("expected successful initialization, got error: %v", engine.initErr)
	}
	if engine.waf == nil {
		t.Fatal("expected engine WAF to be initialized")
	}
	if engine.blockMessage != "blocked from config" {
		t.Fatalf("expected block message to be initialized from config, got %q", engine.blockMessage)
	}
}

func TestSetBlockMessageEmptyResetsDefault(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	engine.SetBlockMessage("custom block")
	engine.SetBlockMessage("")

	engine.mu.RLock()
	got := engine.blockMessage
	engine.mu.RUnlock()
	if got != defaultBlockMessage {
		t.Fatalf("expected empty block message to restore default, got %q", got)
	}
}

func TestNewEngineWithRootFS(t *testing.T) {
	tempDir := t.TempDir()
	writeRuleFile(t, tempDir, "rootfs.conf", testRules)

	engine, err := NewEngine(Config{
		DirectivesFile:    []string{"rootfs.conf"},
		RootFS:            os.DirFS(tempDir),
		RequestBodyAccess: true,
	})
	if err != nil {
		t.Fatalf("expected RootFS initialization to succeed, got error: %v", err)
	}

	if engine.initErr != nil {
		t.Fatalf("expected RootFS initialization to succeed, got error: %v", engine.initErr)
	}
	if engine.waf == nil {
		t.Fatal("expected engine WAF to be initialized from RootFS")
	}
}

func TestNewEngineMissingFile(t *testing.T) {
	_, err := NewEngine(Config{
		DirectivesFile: []string{"missing.conf"},
	})
	if err == nil {
		t.Fatal("expected initialization to fail for missing directives file")
	}
}

func TestNewReturnsMiddleware(t *testing.T) {
	path := writeRuleFile(t, t.TempDir(), "test.conf", testRules)

	app := fiber.New()
	app.Use(New(Config{
		DirectivesFile:    []string{path},
		RequestBodyAccess: true,
	}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?attack=1", nil))
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected status 403, got %d", resp.StatusCode)
	}
}

func TestNewAppliesConfigDefaults(t *testing.T) {
	bodyRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_BODY "@contains attack" "id:1002,phase:2,deny,status:403,msg:'body attack detected'"`

	path := writeRuleFile(t, t.TempDir(), "body.conf", bodyRules)

	app := fiber.New()
	app.Use(New(Config{
		DirectivesFile: []string{path},
	}))
	app.Post("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload=attack"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp := performRequest(t, app, req)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected status 403 when New applies default request body access, got %d", resp.StatusCode)
	}
}

func TestResolveConfigHonorsExplicitZeroValueOverrides(t *testing.T) {
	resolved := resolveConfig(Config{}.WithRequestBodyAccess(false).WithLogLevel(fiberlog.LevelTrace))

	if resolved.RequestBodyAccess {
		t.Fatal("expected explicit request body access override to remain false")
	}
	if resolved.LogLevel != fiberlog.LevelTrace {
		t.Fatalf("expected explicit trace log level override, got %v", resolved.LogLevel)
	}
}

func TestEngineMiddlewareAllowsCleanRequest(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{})
	req := httptest.NewRequest(http.MethodGet, "/?name=safe", nil)

	resp := performRequest(t, app, req)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}
	if string(body) != "ok" {
		t.Fatalf("expected body ok, got %q", string(body))
	}

	metrics := engine.MetricsSnapshot()
	if metrics.TotalRequests != 1 || metrics.BlockedRequests != 0 {
		t.Fatalf("unexpected metrics after clean request: %+v", metrics)
	}
}

func TestEngineMiddlewareBlocksMaliciousRequest(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{})
	req := httptest.NewRequest(http.MethodGet, "/?attack=1", nil)

	resp := performRequest(t, app, req)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected status 403, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-WAF-Blocked") != "true" {
		t.Fatalf("expected X-WAF-Blocked header to be true, got %q", resp.Header.Get("X-WAF-Blocked"))
	}
	if !strings.Contains(string(body), defaultBlockMessage) {
		t.Fatalf("expected block message in response body, got %q", string(body))
	}
	// The default handler must not leak rule identifiers or match data.
	if strings.Contains(string(body), "1001") || strings.Contains(string(body), "attack detected") {
		t.Fatalf("expected rule details to be suppressed in response body, got %q", string(body))
	}

	metrics := engine.MetricsSnapshot()
	if metrics.TotalRequests != 1 || metrics.BlockedRequests != 1 {
		t.Fatalf("unexpected metrics after blocked request: %+v", metrics)
	}
}

func TestEngineMiddlewareBlocksMaliciousRequestBody(t *testing.T) {
	bodyRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_BODY "@contains attack" "id:1002,phase:2,deny,status:403,msg:'body attack detected'"`

	engine, err := newTestEngineWithRules(t, bodyRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload=attack"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp := performRequest(t, app, req)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected status 403 for malicious body, got %d", resp.StatusCode)
	}

	metrics := engine.MetricsSnapshot()
	if metrics.TotalRequests != 1 || metrics.BlockedRequests != 1 {
		t.Fatalf("unexpected metrics after blocked body request: %+v", metrics)
	}
}

func TestEngineMiddlewareRespectsFiberBodyLimit(t *testing.T) {
	bodyRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_BODY "@contains attack" "id:1002,phase:2,deny,status:403,msg:'body attack detected'"`

	engine, err := newTestEngineWithRules(t, bodyRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := fiber.New(fiber.Config{
		BodyLimit: 8,
	})
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload=attack"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	_, err = app.Test(req)
	if err == nil {
		t.Fatal("expected Fiber body limit error, got nil")
	}
	if !errors.Is(err, fasthttp.ErrBodyTooLarge) {
		t.Fatalf("expected Fiber body limit error, got %v", err)
	}
}

func TestEngineMiddlewareInspectsDecodedRequestBody(t *testing.T) {
	bodyRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_HEADERS:X-Deny-Encoded "@streq 1" "id:1003,phase:2,deny,status:406,chain"
SecRule REQUEST_HEADERS:Content-Encoding "@streq gzip" "chain"
SecRule REQUEST_HEADERS:Content-Length "@streq %{REQUEST_HEADERS.X-Wire-Length}" ""
SecRule ARGS|REQUEST_BODY "@contains attack" "id:1002,phase:2,deny,status:403,msg:'body attack detected'"`

	engine, err := newTestEngineWithRules(t, bodyRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := fiber.New(fiber.Config{BodyLimit: 4096})
	// A reader ahead of the WAF must not pin the form values of the encoded body.
	app.Use(func(c fiber.Ctx) error {
		_ = c.FormValue("payload")
		return c.Next()
	})
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		return c.SendString(strings.Join([]string{
			string(c.Body()), string(c.BodyRaw()), c.FormValue("payload"),
			c.Get(fiber.HeaderContentEncoding), c.Get(fiber.HeaderContentLength),
		}, "|"))
	})

	send := func(body []byte, contentType, encoding string, headers ...string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, contentType)
		req.Header.Set(fiber.HeaderContentEncoding, encoding)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp := performRequest(t, app, req)
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read response: %v", err)
		}
		return resp.StatusCode, string(got)
	}

	// Long enough to be compressed rather than stored, which would leave it readable.
	deniedBody := []byte("pad=" + strings.Repeat("a", 256) + "&payload=attack")
	for encoding, body := range map[string][]byte{
		"GZIP, identity": fasthttp.AppendGzipBytes(nil, deniedBody),
		"x-gzip":         fasthttp.AppendGzipBytes(nil, deniedBody),
		"deflate":        fasthttp.AppendDeflateBytes(nil, deniedBody),
		"br":             fasthttp.AppendBrotliBytes(nil, deniedBody),
		"zstd":           fasthttp.AppendZstdBytes(nil, deniedBody),
	} {
		if status, got := send(body, fiber.MIMEApplicationForm, encoding); status != http.StatusForbidden {
			t.Fatalf("%s: expected status 403 for an encoded body the rule denies, got %d with body %q", encoding, status, got)
		}
	}

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	if err := writer.WriteField("payload", "attack"); err != nil {
		t.Fatalf("failed to write multipart field: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("failed to close multipart writer: %v", err)
	}
	if status, got := send(fasthttp.AppendGzipBytes(nil, form.Bytes()), writer.FormDataContentType(), "gzip"); status != http.StatusForbidden {
		t.Fatalf("expected status 403 for an encoded multipart body the rule denies, got %d with body %q", status, got)
	}

	// A clean encoded body reaches every reader decoded, even when the encoded
	// bytes spell form values of their own.
	var cleanGzip bytes.Buffer
	zw := gzip.NewWriter(&cleanGzip)
	zw.Extra = []byte("&payload=attack&")
	if _, err := zw.Write([]byte("payload=clean")); err != nil {
		t.Fatalf("failed to write gzip body: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close gzip writer: %v", err)
	}
	if status, got := send(cleanGzip.Bytes(), fiber.MIMEApplicationForm, "gzip"); status != http.StatusOK || got != "payload=clean|payload=clean|clean||13" {
		t.Fatalf("expected the decoded clean body, got %d with body %q", status, got)
	}

	// Rules still see the headers as they were received.
	if status, got := send(cleanGzip.Bytes(), fiber.MIMEApplicationForm, "gzip",
		"X-Deny-Encoded", "1", "X-Wire-Length", strconv.Itoa(cleanGzip.Len())); status != http.StatusNotAcceptable {
		t.Fatalf("expected status 406 from the header rule, got %d with body %q", status, got)
	}

	// What cannot be decoded cannot be inspected: PostArgs would still read it.
	for _, encoding := range []string{"gzip", "compress", "gzip, unknown"} {
		if status, got := send(deniedBody, fiber.MIMEApplicationForm, encoding); status != http.StatusUnsupportedMediaType {
			t.Fatalf("%s: expected status 415 for an undecodable body, got %d with body %q", encoding, status, got)
		}
	}

	stacked := fasthttp.AppendGzipBytes(nil, fasthttp.AppendGzipBytes(nil, []byte("payload=clean")))
	if status, got := send(stacked, fiber.MIMEApplicationForm, "gzip, gzip"); status != http.StatusUnsupportedMediaType {
		t.Fatalf("expected status 415 for two codings, got %d with body %q", status, got)
	}

	oversized := fasthttp.AppendGzipBytes(nil, bytes.Repeat([]byte("a"), 8192))
	if status, got := send(oversized, fiber.MIMEApplicationForm, "gzip"); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected status 413 for a body decoding beyond BodyLimit, got %d with body %q", status, got)
	}
}

func TestEngineMiddlewareLeavesADecodedFormToItsReader(t *testing.T) {
	engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_HEADERS:Content-Type "@rx [+]json" "id:1000,phase:1,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRule ARGS:role "@streq admin" "id:1001,phase:2,deny,status:403"`)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		_ = c.Request().PostArgs() // parses the body while it is still encoded
		return c.Next()
	})
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("role=" + c.FormValue("role")) })

	for _, tc := range []struct {
		contentType, body, want string
		status                  int
	}{
		{fiber.MIMEApplicationForm, "role=admin", defaultBlockMessage, http.StatusForbidden},
		// The rules read JSON, so no handler may read a form.
		{fiber.MIMEApplicationForm + "+json", `"&role=admin&"`, "role=", http.StatusOK},
		{fiber.MIMEApplicationForm + "+json", `"` + strings.Repeat("&", maxDecodedFormArgs) + `"`, "role=", http.StatusOK},
		{"Application/X-WWW-Form-Urlencoded ; charset=utf-8", "role=user", "role=user", http.StatusOK},
		{fiber.MIMEApplicationForm, "role=user" + strings.Repeat("&a", maxDecodedFormArgs-1) + "&", "role=user", http.StatusOK},
		{fiber.MIMEApplicationForm, "role=user" + strings.Repeat("&a", maxDecodedFormArgs), "Failed to decode request body", http.StatusRequestEntityTooLarge},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(fasthttp.AppendGzipBytes(nil, []byte(tc.body))))
		req.Header.Set(fiber.HeaderContentType, tc.contentType)
		req.Header.Set(fiber.HeaderContentEncoding, "gzip")
		resp := performRequest(t, app, req)
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status || string(got) != tc.want {
			t.Fatalf("%s, %d bytes: expected %d %q, got %d %q", tc.contentType, len(tc.body), tc.status, tc.want, resp.StatusCode, got)
		}
	}
}

func TestEngineMiddlewareDecodesRequestBodyOnlyWhenInspected(t *testing.T) {
	bodyRules := `SecRuleEngine On
SecRequestBodyAccess Off
SecRule REQUEST_URI "@beginsWith /inspected" "id:1004,phase:1,pass,nolog,ctl:requestBodyAccess=On"
SecRule REQUEST_BODY "@contains attack" "id:1002,phase:2,deny,status:403,msg:'body attack detected'"`

	engine, err := NewEngine(Config{
		DirectivesFile: []string{writeRuleFile(t, t.TempDir(), "test.conf", bodyRules)},
	}.WithRequestBodyAccess(false))
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := fiber.New()
	app.Use(engine.Middleware())
	app.Post("/*", func(c fiber.Ctx) error {
		return c.Send(c.BodyRaw())
	})

	body := fasthttp.AppendGzipBytes(nil, []byte("pad="+strings.Repeat("a", 256)+"&payload=attack"))
	send := func(target string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
		req.Header.Set(fiber.HeaderContentEncoding, "gzip")
		return performRequest(t, app, req)
	}

	resp := send("/inspected")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected status 403 once a rule enables body access, got %d", resp.StatusCode)
	}

	resp = send("/")
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("expected the request to be left untouched without body access, got %d with body %q", resp.StatusCode, got)
	}
}

func TestEngineMiddlewareKeepsTheDecodedBodyBufferWithTheRequest(t *testing.T) {
	engine, err := newTestEngineWithRules(t, "SecRuleEngine On\nSecRequestBodyAccess On")
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	sent := fasthttp.AppendGzipBytes(nil, []byte("hello"))
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		received, keep := c.BodyRaw(), c.Request().KeepBodyBuffer // which Fiber v3.9 sets itself
		if err := c.Next(); err != nil {
			return err
		}
		if c.Request().KeepBodyBuffer != keep {
			t.Error("expected KeepBodyBuffer to be left as it was")
		}
		// Takes its body buffer from fasthttp's pool, like any request read meanwhile.
		var other fasthttp.Request
		other.SetBody(bytes.Repeat([]byte("x"), len(sent)))
		if !bytes.Equal(received, sent) {
			t.Errorf("expected the body as received, got %q", received)
		}
		return nil
	})
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		return c.Send(c.Body())
	})

	for range 20 {
		// Outside a server, as behind adaptor.FiberApp, the request does not keep its buffer.
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(http.MethodPost)
		ctx.Request.SetRequestURI("/")
		ctx.Request.Header.SetHost("example.com")
		ctx.Request.Header.Set(fiber.HeaderContentEncoding, "gzip")
		ctx.Request.SetBody(sent)
		app.Handler()(&ctx)
		if got := string(ctx.Response.Body()); got != "hello" {
			t.Fatalf("expected the decoded body, got %q", got)
		}
	}
}

// Behind a proxy that appends X-Forwarded-For, the last line is the trusted one.
func TestEngineMiddlewareKeepsRepeatedHeaderOrderWhenDecodingBody(t *testing.T) {
	engine, err := newTestEngineWithRules(t, "SecRuleEngine On\nSecRequestBodyAccess On")
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := fiber.New()
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		return c.SendString(strings.Join(c.GetReqHeaders()["X-Forwarded-For"], ",") + "|" + string(c.Body()))
	})

	body := string(fasthttp.AppendGzipBytes(nil, []byte("hello")))
	for name, framed := range map[string]string{
		"content-length": fmt.Sprintf("Content-Length: %d\r\nX-Forwarded-For: c\r\n\r\n%s", len(body), body),
		"chunked":        fmt.Sprintf("Transfer-Encoding: chunked\r\nX-Forwarded-For: c\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body),
	} {
		t.Run(name, func(t *testing.T) {
			raw := "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Encoding: gzip\r\n" +
				"X-Forwarded-For: a\r\nContent-Encoding: identity\r\nX-Forwarded-For: b\r\n" + framed

			var ctx fasthttp.RequestCtx
			if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
				t.Fatalf("failed to read request: %v", err)
			}
			app.Handler()(&ctx)
			if got, want := string(ctx.Response.Body()), "a,b,c|hello"; got != want {
				t.Fatalf("expected %q, got %q", want, got)
			}
		})
	}
}

func TestEngineMiddlewareInspectsMultipartFormThatGrowsBeyondBodyLimit(t *testing.T) {
	// 1003 runs before the strict rule: Coraza flags the backslashes of the \a names as a strict error.
	uploadRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQBODY_ERROR "!@eq 0" "id:200002,phase:2,t:none,deny,status:400"
SecRule FILES "@endsWith .php" "id:1003,phase:2,deny,status:403,msg:'php upload detected'"
SecRule MULTIPART_STRICT_ERROR "!@eq 0" "id:200003,phase:2,t:none,deny,status:400"`

	engine, err := newTestEngineWithRules(t, uploadRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	const bodyLimit = 64 * 1024

	app := fiber.New(fiber.Config{
		BodyLimit: bodyLimit,
	})
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		file, err := c.FormFile("file")
		if err != nil {
			return err
		}
		return c.SendString(file.Filename)
	})

	// fasthttp re-serializes a pre-parsed form with every backslash of a field
	// name doubled, so the body Coraza sees grows past BodyLimit. The growth is
	// spread over many fields: Coraza flags MULTIPART_STRICT_ERROR for a part
	// header line of 4096 bytes or more, even after the doubling.
	const fields, unitsPerName = 30, 1000
	for _, unit := range []string{"", "aa", `\a`} {
		var body strings.Builder
		for i := range fields {
			fieldName := "note" + strings.Repeat(unit, unitsPerName) + strconv.Itoa(i)
			body.WriteString("--A\r\nContent-Disposition: form-data; name=\"" + fieldName + "\"\r\n\r\nx\r\n")
		}
		body.WriteString("--A\r\nContent-Disposition: form-data; name=\"file\"; filename=\"shell.php\"\r\n\r\ndata\r\n--A--\r\n")
		if body.Len() >= bodyLimit {
			t.Fatalf("request body of %d bytes is not within the body limit", body.Len())
		}

		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body.String()))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=A")

		resp := performRequest(t, app, req)
		resp.Body.Close()

		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected status 403 with field names repeating %q, got %d", unit, resp.StatusCode)
		}
	}
}

func TestEngineMiddlewareRefusesStreamedBodyBeyondBodyLimit(t *testing.T) {
	bodyRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_BODY "@contains attack" "id:1002,phase:2,deny,status:403,msg:'body attack detected'"`

	engine, err := newTestEngineWithRules(t, bodyRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	// With StreamRequestBody fasthttp hands a larger body on; the adaptor must refuse it.
	app := fiber.New(fiber.Config{
		BodyLimit:         8,
		StreamRequestBody: true,
	})
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		return c.Send(c.Body())
	})

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload=attack"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp := performRequest(t, app, req)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected status 413 for a streamed body beyond the body limit, got %d", resp.StatusCode)
	}
}

func TestEngineMiddlewareAnswersMalformedRequestWithBadRequest(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("expected engine to initialize, got error: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.URL.Opaque = "/a%"
	resp := performRequest(t, newInstanceApp(engine, MiddlewareConfig{}), req)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, resp.StatusCode)
	}
}

func TestEngineMiddlewareInspectsARequestAsFiberServesIt(t *testing.T) {
	engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQUEST_HEADERS:Content-Type "@rx ^application/json" "id:900,phase:1,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRule REQUEST_HEADERS:Content-Type "@rx ^application/[a-z.]+[+]json" "id:901,phase:1,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRule REQUEST_HEADERS:Content-Type "@rx ^(?:application|text)/xml" "id:902,phase:1,pass,nolog,ctl:requestBodyProcessor=XML"
SecRule REQUEST_FILENAME "@beginsWith /hooks" "id:903,phase:1,t:normalizePathWin,pass,nolog,ctl:ruleRemoveById=1005"
SecRule REQUEST_FILENAME "@within /admin /" "id:1001,phase:1,deny,status:403"
SecRule REQUEST_METHOD "@streq GET" "id:1002,phase:1,deny,status:403,chain"
SecRule REQUEST_URI_RAW "@within /purge /p%3Bq" ""
SecRule REQUEST_FILENAME "@rx ^/orgs/[^/]+/export$" "id:1003,phase:1,deny,status:403"
SecRule SERVER_NAME "@streq admin.example.com" "id:1004,phase:1,deny,status:403"
SecRule ARGS|XML:/* "@contains <b>" "id:1005,phase:2,deny,status:403"
SecRule MULTIPART_STRICT_ERROR "!@eq 0" "id:1006,phase:2,deny,status:400"
SecRule REQUEST_HEADERS:Content-Type "@rx ^$" "id:1007,phase:1,deny,status:400"
SecRule REQUEST_FILENAME "@beginsWith /team/" "id:1008,phase:1,deny,status:403"
SecRule REQUEST_METHOD "@streq HEAD" "id:1009,phase:1,deny,status:403,chain"
SecRule REQUEST_FILENAME "@streq /status" ""
SecRule REQUEST_FILENAME "!@rx ^[/A-Za-z0-9é .;\x5c]*$" "id:1010,phase:1,deny,status:400"
SecRule REQUEST_FILENAME "@streq /raw" "id:1011,phase:1,pass,nolog,ctl:requestBodyAccess=Off"`)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}
	waf := &countingWAF{WAF: engine.waf}
	engine.waf, engine.state = waf, newRuntimeState(waf)
	engine.setWAFOptionsStateLocked(waf)

	const (
		form      = fiber.MIMEApplicationForm
		jsonBody  = `{"text":"\u003cb>"}`
		xmlBody   = `<c><text>&lt;b></text></c>`
		multipart = "--A\r\nContent-Disposition: form-data; name=\"up\"; filename=\"a.txt\"\r\n\r\nhi\r\n--A--\r\n"
	)
	for _, tc := range []struct {
		method, target, host, forwarded, contentType, encoding, body string
		config                                                       fiber.Config
		want, transactions                                           int
	}{
		{method: "GET", target: "/admin", want: 403, transactions: 1},
		{method: "GET", target: "/ADMIN", want: 403, transactions: 2},
		{method: "GET", target: "/Admin//", want: 403, transactions: 2},
		{method: "GET", target: "//", want: 403, transactions: 2},
		{method: "GET", target: "/.//", want: 403, transactions: 2},
		{method: "GET", target: "/%41dmin", want: 403, transactions: 2},
		{method: "GET", target: "/TEAM%2Fx", config: fiber.Config{UnescapePath: true}, want: 403, transactions: 2},
		{method: "GET", target: "/x/%2e%2e/admin", want: 403, transactions: 1}, // without the dot segments from the start
		{method: "GET", target: "/x%2F..%2Fadmin", config: fiber.Config{UnescapePath: true}, want: 403, transactions: 1},
		{method: "GET", target: "/admin%2F", config: fiber.Config{UnescapePath: true}, want: 403, transactions: 2},
		{method: "GET", target: "/admin/", config: fiber.Config{StrictRouting: true}, want: 403, transactions: 2},
		{method: "GET", target: "/TEAM/", config: fiber.Config{StrictRouting: true}, want: 403, transactions: 3},
		{method: "GET", target: "/ADMIN", config: fiber.Config{CaseSensitive: true}, want: 200, transactions: 1},
		{method: "HEAD", target: "/purge", want: 403, transactions: 2},
		{method: "HEAD", target: "/p%3Bq", want: 403, transactions: 2},
		{method: "HEAD", target: "/purge", config: fiber.Config{DisableHeadAutoRegister: true}, want: 200, transactions: 1},
		{method: "HEAD", target: "/status/", want: 403, transactions: 2},
		{method: "HEAD", target: "/X/", want: 200, transactions: 3},
		{method: "GET", target: "/orgs/a%2Fb/export", want: 403, transactions: 2},
		{method: "GET", target: "/a%2Fb", want: 200, transactions: 2},
		{method: "GET", target: "/posts/1/..%5C..%5Chooks?text=%3Cb%3E", want: 403, transactions: 2},
		{method: "GET", target: "/caf%C3%A9%20x", want: 200, transactions: 1},
		{method: "GET", target: "/X", want: 200, transactions: 2},

		{method: "GET", target: "/x", host: "Example.com.:8080", want: 200, transactions: 1},
		{method: "GET", target: "/x", host: "admin.example.com..", want: 403, transactions: 2},
		{method: "GET", target: "/x", host: "example.com", forwarded: "Admin.example.com.", want: 403, transactions: 2},
		{method: "GET", target: "/x", host: "admin.example.com", forwarded: "example.com", want: 403, transactions: 1},

		{method: "POST", target: "/x", contentType: form, body: "text=hi", want: 200, transactions: 1},
		{method: "POST", target: "/X/", contentType: form, body: "text=hi", want: 200, transactions: 2},
		{method: "POST", target: "/X/", contentType: "application/a,b+json", encoding: "gzip", body: jsonBody, want: 403, transactions: 2},
		{method: "POST", target: "/x", contentType: "application/vnd.api+json", body: `{"text":"hi"}`, want: 200, transactions: 1},
		{method: "POST", target: "/x", contentType: "application/a,b+json", body: jsonBody, want: 403, transactions: 2},
		{method: "POST", target: "/x", contentType: "application/problem+xml", body: xmlBody, want: 403, transactions: 2},
		{method: "POST", target: "/x", contentType: "application/json+xml", body: `"` + xmlBody + `"`, want: 403, transactions: 2},
		{method: "POST", target: "/x", contentType: "multipart/form-data; boundary=A", body: multipart, want: 200, transactions: 1},
		{method: "POST", target: "/raw", contentType: "multipart/form-data; boundary=A", body: multipart, want: 200, transactions: 1},
		{method: "POST", target: "/x", contentType: "multipart/form-data; xBOUNDARY=B; boundary=A", body: multipart, want: 400, transactions: 2},
	} {
		tc.config.TrustProxy, tc.config.TrustProxyConfig.Proxies = true, []string{"0.0.0.0"}
		app := fiber.New(tc.config)
		app.Use(engine.Middleware())
		app.Use(func(c fiber.Ctx) error { return c.SendStatus(http.StatusOK) })

		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(tc.method)
		ctx.Request.SetRequestURI(tc.target)
		ctx.Request.Header.SetHost(cmp.Or(tc.host, "example.com"))
		ctx.Request.Header.Set(fiber.HeaderXForwardedHost, tc.forwarded)
		ctx.Request.Header.SetContentType(tc.contentType)
		ctx.Request.SetBodyString(tc.body)
		if tc.encoding == "gzip" {
			ctx.Request.Header.Set(fiber.HeaderContentEncoding, tc.encoding)
			ctx.Request.SetBody(fasthttp.AppendGzipBytes(nil, []byte(tc.body)))
		}
		waf.transactions = 0
		app.Handler()(&ctx)
		if got := ctx.Response.StatusCode(); got != tc.want || waf.transactions != tc.transactions {
			t.Errorf("%s %s%s (forwarded %q, type %q): expected status %d from %d transactions, got %d from %d",
				tc.method, tc.host, tc.target, tc.forwarded, tc.contentType, tc.want, tc.transactions, got, waf.transactions)
		}
	}
}

func TestEngineMiddlewareInspectsQuotedCookiesAsHandlersReadThem(t *testing.T) {
	engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRule REQUEST_COOKIES:plan "@rx ^\s*trial" "id:1001,phase:1,deny,status:403"
SecRule &REQUEST_COOKIES "@gt 2" "id:1002,phase:1,deny,status:400"`)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}
	app := fiber.New()
	app.Use(engine.Middleware())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.Cookies("plan")) })

	for cookie, want := range map[string]int{
		`plan=trial`:                   http.StatusForbidden,
		`a=1; plan="trial"`:            http.StatusForbidden,
		`plan="trial "; b="2"`:         http.StatusForbidden,
		`plan=basic; plan=" trial"`:    http.StatusForbidden,
		`plan=" basic"; prefs={"a":1}`: http.StatusOK,
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderCookie, cookie)
		resp := performRequest(t, app, req)
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: expected status %d, got %d with body %q", cookie, want, resp.StatusCode, got)
		}
	}
}

func TestEngineMiddlewareSetsServerAddrAndPort(t *testing.T) {
	engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRule SERVER_ADDR "@ipMatch fe80::1" "id:1001,phase:1,deny,status:403,chain"
SecRule SERVER_PORT "@eq 8443" ""`)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}
	app := newInstanceApp(engine, MiddlewareConfig{})

	for _, tc := range []struct {
		local net.Addr
		want  int
	}{
		{&net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 8443, Zone: "eth0"}, http.StatusForbidden},
		{&net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 8444}, http.StatusOK},
		{&net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, http.StatusOK},
	} {
		var ctx fasthttp.RequestCtx
		ctx.Init2(localConn{addr: tc.local}, nil, false)
		ctx.Request.SetRequestURI("/")
		app.Handler()(&ctx)
		if got := ctx.Response.StatusCode(); got != tc.want {
			t.Fatalf("%v: expected status %d, got %d", tc.local, tc.want, got)
		}
	}
}

func TestEngineMiddlewareInspectsTheMultipartFormHandlersRead(t *testing.T) {
	uploadRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule REQBODY_ERROR "!@eq 0" "id:200002,phase:2,t:none,deny,status:400"
SecRule MULTIPART_STRICT_ERROR "!@eq 0" "id:200003,phase:2,t:none,deny,status:400"
SecRule FILES "@rx (?i)\.php$" "id:1000,phase:2,deny,status:403"
SecRule ARGS_POST "@contains ../" "id:1001,phase:2,deny,status:403"`

	engine, err := newTestEngineWithRules(t, uploadRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := fiber.New()
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		file := ""
		if fh, err := c.FormFile("file"); err == nil {
			file = fh.Filename
		}
		return c.SendString("folder=" + c.FormValue("folder") + " file=" + file)
	})

	part := func(disposition, value string) string {
		return "--A\r\nContent-Disposition: form-data; " + disposition + "\r\n\r\n" + value + "\r\n"
	}
	qpNote := func(value string) string {
		return "--A\r\nContent-Disposition: form-data; name=\"note\"\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" + value + "\r\n"
	}
	phpUpload := part(`name="file"; filename="shell.php"`, "<?php ?>")
	boundaryB := part(`name="folder"`, "../../etc") +
		part(`name="decoy"`, "\r\n--B\r\nContent-Disposition: form-data; name=\"folder\"\r\n\r\npictures\r\n--B--") + "--A--\r\n"
	boundaryNested := part(`name="decoy"`, "\r\n--a\r\nContent-Disposition: form-data; name=\"folder\"\r\n\r\npictures\r\n--a--") +
		part(`name="folder"`, "../../etc") + "--A--\r\n"

	clean := qpNote("hello=0D=0A") + part(`name="folder"`, "pictures") + part(`name="file"; filename="cat.png"`, "png") + "--A--\r\n"

	for _, tc := range []struct {
		name, contentType, body string
		preParsed               bool
		want                    int
	}{
		{"clean form", "multipart/form-data; boundary=A", clean, true, http.StatusOK},
		{"clean chunked form", "Multipart/Form-Data; Boundary=A", clean, false, http.StatusOK},
		{"control: quoted-printable note", "multipart/form-data; boundary=A", qpNote("hello=0D=0A") + phpUpload + "--A--\r\n", true, http.StatusForbidden},
		{"quoted-printable note closing the re-serialized form", "multipart/form-data; boundary=A", qpNote("hello=0D=0A--A--=0D=0A") + phpUpload + "--A--\r\n", true, http.StatusBadRequest},
		{"control: one boundary parameter", "multipart/form-data; boundary=A", boundaryB, false, http.StatusForbidden},
		{"duplicate boundary parameter", "multipart/form-data; boundary=A; boundary*=utf-8''B", boundaryB, false, http.StatusBadRequest},
		// fasthttp reads no boundary once a boundary* parameter is present, so handlers cannot read this form either.
		{"quoted boundary* parameter", "multipart/form-data; boundary=A; boundary*=\"utf-8';'A\"", boundaryNested, false, http.StatusBadRequest},
		{"boundary* parameter", "multipart/form-data; boundary=A; boundary*=\u00a0\"utf-8';'A\"", boundaryNested, false, http.StatusBadRequest},
		{"pre-parsed boundary* parameter", "multipart/form-data; boundary=A; boundary*=\u00a0\"utf-8';'A\"", boundaryNested, true, http.StatusBadRequest},
		{"control: plain field", "multipart/form-data; boundary=A", part(`name="folder"`, "../../etc") + "--A--\r\n", false, http.StatusForbidden},
		{"filename* parameter", "multipart/form-data; boundary=A", part(`name="folder"; filename*=iso-8859-1''x`, "../../etc") + "--A--\r\n", false, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				status int
				got    []byte
			)
			if tc.preParsed {
				// The server pre-parses a form that has a Content-Length.
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
				req.Header.Set(fiber.HeaderContentType, tc.contentType)
				resp := performRequest(t, app, req)
				defer resp.Body.Close()
				status = resp.StatusCode
				got, _ = io.ReadAll(resp.Body)
			} else {
				// A chunked form reaches the handlers as received.
				var ctx fasthttp.RequestCtx
				ctx.Request.Header.SetMethod(http.MethodPost)
				ctx.Request.SetRequestURI("/")
				ctx.Request.Header.SetHost("example.com")
				ctx.Request.Header.SetContentType(tc.contentType)
				ctx.Request.SetBodyString(tc.body)
				app.Handler()(&ctx)
				status = ctx.Response.StatusCode()
				got = ctx.Response.Body()
			}
			if status != tc.want {
				t.Fatalf("expected status %d, got %d with body %q", tc.want, status, got)
			}
			if tc.want == http.StatusOK && string(got) != "folder=pictures file=cat.png" {
				t.Fatalf("expected the handler to read the whole form, got %q", got)
			}
		})
	}
}

func TestEngineMiddlewareRefusesMultipartFormsHandlersCouldReadDifferently(t *testing.T) {
	// Without REQBODY_ERROR rules, so a refusal comes from the middleware and not from Coraza's parser.
	uploadRules := `SecRuleEngine On
SecRequestBodyAccess On
SecRule ARGS_POST "@contains ../" "id:1001,phase:2,deny,status:403"
SecRule ARGS_NAMES "@rx [\r\n]" "id:1002,phase:2,deny,status:403"
SecRule FILES "@rx (?i)\.php$" "id:1003,phase:2,deny,status:403"
SecRule FILES "@streq .env" "id:1004,phase:2,deny,status:403"
SecRule MULTIPART_FILENAME "@streq .netrc" "id:1005,phase:2,deny,status:403"
SecRule &FILES "@gt 1" "id:1006,phase:2,deny,status:403"`

	engine, err := newTestEngineWithRules(t, uploadRules)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	// A streaming net/http handler reads every part under the boundary mime.ParseMediaType reads.
	app := fiber.New(fiber.Config{BodyLimit: 16 << 20})
	var refusal error
	app.Use(engine.Middleware(MiddlewareConfig{ErrorHandler: func(c fiber.Ctx, e MiddlewareError) error {
		refusal = e.Err
		return c.Status(e.StatusCode).SendString(e.Message)
	}}))
	app.Post("/", adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var parts []string
		for p, err := mr.NextPart(); err == nil; p, err = mr.NextPart() {
			value, _ := io.ReadAll(p)
			parts = append(parts, p.FormName()+"="+string(value))
		}
		_, _ = io.WriteString(w, strings.Join(parts, " "))
	}))

	send := func(contentType, body string, preParsed bool) (int, string) {
		if preParsed {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(fiber.HeaderContentType, contentType)
			resp := performRequest(t, app, req)
			defer resp.Body.Close()
			got, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(got)
		}
		// Without a pre-parse, as for a chunked body, the handler reads the raw bytes.
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(http.MethodPost)
		ctx.Request.SetRequestURI("/")
		ctx.Request.Header.SetHost("example.com")
		ctx.Request.Header.SetContentType(contentType)
		ctx.Request.SetBodyString(body)
		app.Handler()(&ctx)
		return ctx.Response.StatusCode(), string(ctx.Response.Body())
	}
	form := func(boundary, folder string) string {
		return "--" + boundary + "\r\nContent-Disposition: form-data; name=\"folder\"\r\n\r\n" + folder + "\r\n--" + boundary + "--\r\n"
	}

	named := "--A\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\nhello\r\n"
	withPart := func(header string) string {
		return named + "--A\r\n" + header + "\r\n\r\n../../etc\r\n--A--\r\n"
	}

	controlName := withPart("Content-Disposition: form-data; name*=utf-8''x%01y")
	crlfName := named + "--A\r\nContent-Disposition: form-data; name*=utf-8''x%0D%0Ay\r\n\r\nv\r\n--A--\r\n"
	// Coraza reads this part as a file and handlers as a field.
	splitPart := named + "--A\r\nContent-Disposition: form-data; name=\"folder\"; filename=\"a.txt\"; filename*=utf-8''\r\n\r\n../../etc\r\n--A--\r\n"
	crlfFileName := named + "--A\r\nContent-Disposition: form-data; name*=utf-8''x%0D%0Ay; filename=\"x.txt\"\r\n\r\nv\r\n--A--\r\n"
	// The writer doubles each backslash, so this 8 MB header grows past the 10 MB a part header may have.
	grownName := withPart(`Content-Disposition: form-data; name="` + strings.Repeat(`\a`, 4<<20) + `"`)
	shortenedFilename := named + "--A\r\nContent-Disposition: form-data; name=\"file\"; filename=\"shell.php/\"\r\n\r\n<?php ?>\r\n--A--\r\n"
	file := func(header string) string {
		return named + "--A\r\nContent-Disposition: form-data; name=\"folder\"; " + header + "\r\n\r\npictures\r\n--A--\r\n"
	}

	for _, tc := range []struct {
		name, contentType, body string
		preParsed               bool
		want                    int
	}{
		{"boundary* parameter", "multipart/form-data; boundary=A; boundary*=utf-8''B", form("B", "../../etc") + form("A", "pictures"), false, http.StatusBadRequest},
		{"whitespace after =", "multipart/form-data; boundary= A", form("A", "../../etc") + "-- A--\r\n", false, http.StatusBadRequest},
		{"control: every part named", "multipart/form-data; boundary=A", named + form("A", "pictures"), false, http.StatusOK},
		{"part without Content-Disposition", "multipart/form-data; boundary=A", withPart("Content-Type: text/plain"), false, http.StatusBadRequest},
		{"form-data without name", "multipart/form-data; boundary=A", withPart("Content-Disposition: form-data"), false, http.StatusBadRequest},
		{"attachment", "multipart/form-data; boundary=A", withPart(`Content-Disposition: attachment; name="folder"; filename="x.txt"`), false, http.StatusBadRequest},
		{"control character in a field name", "multipart/form-data; boundary=A", controlName, false, http.StatusBadRequest},
		{"CR and LF in a field name", "multipart/form-data; boundary=A", crlfName, false, http.StatusBadRequest},
		{"Unicode space after the media type", "multipart/form-data\u00a0; boundary=A", splitPart, false, http.StatusBadRequest},
		{"Unicode space before the media type", "\u0085multipart/form-data; boundary=A", splitPart, false, http.StatusBadRequest},
		{"CR and LF in a file field name", "multipart/form-data; boundary=A", crlfFileName, false, http.StatusBadRequest},
		{"field name the writer grows past the header limit", "multipart/form-data; boundary=A", grownName, false, http.StatusBadRequest},
		{"filename handlers read shortened", "multipart/form-data; boundary=A", shortenedFilename, false, http.StatusBadRequest},
		{"pre-parsed filename handlers read shortened", "multipart/form-data; boundary=A", shortenedFilename, true, http.StatusBadRequest},
		{"denied filename behind a directory", "multipart/form-data; boundary=A", file(`filename="dir/.env"`), false, http.StatusForbidden},
		{"denied MULTIPART_FILENAME behind a directory", "multipart/form-data; boundary=A", file(`filename="a.txt"; filename*=utf-8''dir%2F.netrc`), true, http.StatusForbidden},
		{"filename* without filename", "multipart/form-data; boundary=A", file("filename*=utf-8''shell.php"), false, http.StatusForbidden},
		{"filename* next to a file of that name", "multipart/form-data; boundary=A", strings.Replace(file(`filename="cat.png"`), "--A--", "--A\r\nContent-Disposition: form-data; name=\"folder\"; filename*=utf-8''cat.png\r\n\r\nx\r\n--A--", 1), false, http.StatusForbidden},
		{"control: filename* without filename", "multipart/form-data; boundary=A", file("filename*=utf-8''cat.png"), true, http.StatusOK},
		{"space in a file part header name", "multipart/form-data; boundary=A", file("filename=\"shell.php\"\r\nX Note: a"), false, http.StatusBadRequest},
		{"space in a part header name of multipart/mixed", "multipart/mixed; boundary=A", file("filename=\"shell.php\"\r\nX Note: a"), false, http.StatusBadRequest},
		{"control: multipart/mixed", "multipart/mixed; boundary=A", file(`filename="cat.png"`), false, http.StatusOK},
		{"control: filename with a directory", "multipart/form-data; boundary=A", named + "--A\r\nContent-Disposition: form-data; name=\"folder\"; filename=\"dir/sub/cat.png\"\r\n\r\npictures\r\n--A--\r\n", false, http.StatusOK},
		{"base64 field part", "multipart/form-data; boundary=A", named + "--A\r\nContent-Disposition: form-data; name=\"folder\"\r\nContent-Transfer-Encoding: base64\r\n\r\nLi4vLi4vZXRj\r\n--A--\r\n", false, http.StatusBadRequest},
		{"base64 field part after 8bit", "multipart/form-data; boundary=A", named + "--A\r\nContent-Disposition: form-data; name=\"folder\"\r\nContent-Transfer-Encoding: 8bit\r\nContent-Transfer-Encoding: base64\r\n\r\nLi4vLi4vZXRj\r\n--A--\r\n", false, http.StatusBadRequest},
		{"control: 8BIT field part with a charset", "multipart/form-data; boundary=A", named + "--A\r\nContent-Disposition: form-data; name=\"folder\"\r\nContent-Type: text/plain; charset=ISO-8859-1\r\nContent-Transfer-Encoding: 8BIT\r\n\r\npictures\r\n--A--\r\n", false, http.StatusOK},
		{"control: Binary field part", "multipart/form-data; boundary=A", named + "--A\r\nContent-Disposition: form-data; name=\"folder\"\r\nContent-Transfer-Encoding: Binary\r\n\r\npictures\r\n--A--\r\n", false, http.StatusOK},
		{"control: base64 file part", "multipart/form-data; boundary=A", named + "--A\r\nContent-Disposition: form-data; name=\"folder\"; filename=\"cat.png\"\r\nContent-Transfer-Encoding: base64\r\n\r\npictures\r\n--A--\r\n", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, got := send(tc.contentType, tc.body, tc.preParsed)
			if status != tc.want {
				t.Fatalf("expected status %d, got %d with body %q", tc.want, status, got)
			}
			if tc.want == http.StatusOK && got != "note=hello folder=pictures" {
				t.Fatalf("expected the handler to read every part, got %q", got)
			}
		})
	}

	// Since Go 1.27.5 ReadForm drops a part named by name*, so Coraza and the handler both miss it.
	probe, err := multipart.NewReader(strings.NewReader(controlName), "A").ReadForm(1 << 20)
	if err != nil {
		t.Fatalf("failed to read the probe form: %v", err)
	}
	_, decodesNameExt := probe.Value["x\x01y"]
	for _, tc := range []struct{ name, body string }{
		{"pre-parsed control character in a field name", controlName},
		{"pre-parsed CR and LF in a field name", crlfName},
		{"pre-parsed CR and LF in a file field name", crlfFileName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, got := send("multipart/form-data; boundary=A", tc.body, true)
			if decodesNameExt && status != http.StatusBadRequest {
				t.Fatalf("expected status 400, got %d with body %q", status, got)
			}
			if !decodesNameExt && (status != http.StatusOK || got != "note=hello") {
				t.Fatalf("expected the handler to miss the dropped part, got %d with body %q", status, got)
			}
		})
	}

	long := strings.Repeat("a", 70)
	for _, tc := range []struct{ name, contentType, boundary string }{
		{"quoted", `multipart/form-data; boundary="A b"`, "A b"},
		{"other parameters", "multipart/form-data; charset=utf-8; boundary=A; x=y", "A"},
		{"whitespace around ;", "multipart/form-data ;\tboundary=A ; charset=utf-8", "A"},
		{"no whitespace", "multipart/form-data;boundary=A", "A"},
		{"capitalized name", "multipart/form-data; Boundary=A", "A"},
		{"upper-case name", "multipart/form-data; BOUNDARY=A", "A"},
		{"70 characters", "multipart/form-data; boundary=" + long, long},
		{"every RFC 2046 character", `multipart/form-data; boundary="'()+_,-./:=? 09azAZ"`, "'()+_,-./:=? 09azAZ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, got := send(tc.contentType, form(tc.boundary, "pictures"), false); status != http.StatusOK || got != "folder=pictures" {
				t.Fatalf("expected the handler to read the clean form, got %d with body %q", status, got)
			}
			if status, got := send(tc.contentType, form(tc.boundary, "../../etc"), false); status != http.StatusForbidden {
				t.Fatalf("expected status 403, got %d with body %q", status, got)
			}
		})
	}

	t.Run("ReadForm's part limit applies before the walk", func(t *testing.T) {
		refusal = nil
		status, got := send("multipart/form-data; boundary=A", strings.Repeat(named, 1000)+"--A\r\n\r\nx\r\n--A--\r\n", false)
		if status != http.StatusBadRequest || !errors.Is(refusal, multipart.ErrMessageTooLarge) {
			t.Fatalf("expected status 400 for too many parts, got %d with body %q and error %v", status, got, refusal)
		}
	})

	t.Run("form read from a streamed body ahead of the middleware", func(t *testing.T) {
		// The body stream is drained by then, so the middleware gets an empty body.
		app := fiber.New(fiber.Config{StreamRequestBody: true})
		app.Use(func(c fiber.Ctx) error {
			_ = c.FormValue("folder")
			return c.Next()
		})
		app.Use(engine.Middleware())
		app.Post("/", func(c fiber.Ctx) error {
			fh, err := c.FormFile("file")
			if err != nil {
				return err
			}
			return c.SendString("folder=" + c.FormValue("folder") + " file=" + fh.Filename)
		})

		body := "--A\r\nContent-Disposition: form-data; name=\"folder\"\r\n\r\npictures\r\n" +
			"--A\r\nContent-Disposition: form-data; name=\"file\"; filename=\"cat.png\"\r\n\r\npng\r\n--A--\r\n"
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=A")
		resp := performRequest(t, app, req)
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(got) != "folder=pictures file=cat.png" {
			t.Fatalf("expected the handler to read the form, got %d with body %q", resp.StatusCode, got)
		}
	})
}

func TestEngineMiddlewareRefusesUploadsCorazaFailsToRead(t *testing.T) {
	const form = "multipart/form-data; boundary=A"
	for _, tc := range []struct {
		name, rules, contentType string
		want                     int
	}{
		{"failure", "SecRuleEngine On", form, http.StatusInternalServerError},
		{"control: DetectionOnly", "SecRuleEngine DetectionOnly", form, http.StatusOK},
		{"control: body access turned off", "SecRuleEngine On\nSecAction \"id:1,phase:1,pass,nolog,ctl:requestBodyAccess=Off\"", form, http.StatusOK},
		{"control: no multipart body", "SecRuleEngine On\nSecAction \"id:1,phase:1,pass,nolog,ctl:requestBodyProcessor=MULTIPART\"", fiber.MIMETextPlain, http.StatusOK},
		{"control: no multipart processor", "SecRuleEngine On\nSecAction \"id:1,phase:1,pass,nolog,ctl:requestBodyProcessor=JSON\"", form, http.StatusOK},
		{"control: body cut in a part header", "SecRuleEngine On\nSecRequestBodyLimit 20\nSecRequestBodyLimitAction ProcessPartial", form, http.StatusOK},
	} {
		uploads := filepath.Join(t.TempDir(), "uploads")
		if err := os.Mkdir(uploads, 0o700); err != nil {
			t.Fatalf("failed to create the upload directory: %v", err)
		}
		engine, err := newTestEngineWithRules(t, "SecRequestBodyAccess On\nSecUploadDir "+uploads+"\n"+tc.rules)
		if err != nil {
			t.Fatalf("failed to create engine: %v", err)
		}
		if err := os.Remove(uploads); err != nil {
			t.Fatalf("failed to remove the upload directory: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(benchBodyMultipart))
		req.Header.Set(fiber.HeaderContentType, tc.contentType)
		resp := performRequest(t, newInstanceApp(engine, MiddlewareConfig{}), req)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: expected status %d, got %d", tc.name, tc.want, resp.StatusCode)
		}
	}
}

func TestEngineMiddlewareGivesForcedURLENCODEDTheFormArgumentsFirst(t *testing.T) {
	engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRequestBodyAccess On
SecArgumentsLimit 10
SecAction "id:1000,phase:1,pass,nolog,ctl:requestBodyProcessor=URLENCODED"
SecRule ARGS "@contains <script" "id:1001,phase:2,t:none,t:lowercase,deny,status:403"
`)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}
	app := fiber.New()
	app.Use(engine.Middleware())
	app.Post("/", func(c fiber.Ctx) error {
		return c.SendStatus(http.StatusOK)
	})

	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(http.MethodPost)
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetHost("example.com")
	ctx.Request.Header.SetContentType("multipart/form-data; boundary=A")
	ctx.Request.SetBodyString(strings.Repeat("x=0&", 20) + "\r\n--A\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\n<script>\r\n--A--\r\n")
	app.Handler()(&ctx)
	if status := ctx.Response.StatusCode(); status != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d", http.StatusForbidden, status)
	}
}

func TestEngineMiddlewareGivesForcedBodyProcessorsTheMultipartBodyAsReceived(t *testing.T) {
	form := "--A\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\nhello\r\n--A--\r\n"
	withNote := func(header, value string) string {
		return "--A\r\nContent-Disposition: form-data; " + header + "\r\n\r\n" + value + "\r\n--A--\r\n"
	}
	qpNote := withNote("name=\"note\"\r\nContent-Transfer-Encoding: quoted-printable", "=3Cscript>")
	newApp := func(t *testing.T, processor, rules string) *fiber.App {
		t.Helper()
		engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRequestBodyAccess On
SecAction "id:1000,phase:1,pass,nolog,ctl:requestBodyProcessor=`+processor+`"
SecRule REQUEST_BODY "@contains <script" "id:1001,phase:2,t:none,t:lowercase,deny,status:403"
`+rules)
		if err != nil {
			t.Fatalf("failed to create engine: %v", err)
		}
		app := fiber.New()
		app.Use(engine.Middleware())
		app.Post("/", func(c fiber.Ctx) error {
			return c.Send(c.Body())
		})
		return app
	}
	// A chunked form reaches the handlers as received.
	send := func(app *fiber.App, body string) (int, string) {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(http.MethodPost)
		ctx.Request.SetRequestURI("/")
		ctx.Request.Header.SetHost("example.com")
		ctx.Request.Header.SetContentType("multipart/form-data; boundary=A")
		ctx.Request.SetBodyString(body)
		app.Handler()(&ctx)
		return ctx.Response.StatusCode(), string(ctx.Response.Body())
	}

	for _, processor := range []string{"RAW", "URLENCODED"} {
		t.Run(processor, func(t *testing.T) {
			app := newApp(t, processor, "")
			for _, tc := range []struct {
				name, body string
				want       int
			}{
				{"control: clean form", form, http.StatusOK},
				{"control: payload in a part", withNote(`name="note"`, "<script>"), http.StatusForbidden},
				{"control: quoted-printable payload in a part", qpNote, http.StatusForbidden},
				{"payload ahead of the parts", "<script>\r\n" + form, http.StatusForbidden},
				{"payload behind the parts", form + "<script>\r\n", http.StatusForbidden},
				{"payload in a field part header", withNote("name=\"note\"\r\nX-Note: <script>", "hello"), http.StatusForbidden},
			} {
				t.Run(tc.name, func(t *testing.T) {
					status, got := send(app, tc.body)
					if status != tc.want {
						t.Fatalf("expected status %d, got %d with body %q", tc.want, status, got)
					}
					if tc.want == http.StatusOK && got != tc.body {
						t.Fatalf("expected the handler to read the body as received, got %q", got)
					}
				})
			}
		})
	}

	// The clean form fits the limit as received and as written, but not both together.
	limit := "SecRequestBodyLimit 128\nSecRequestBodyLimitAction "
	for _, tc := range []struct {
		name, rules string
		want        int
	}{
		{"received body and written form beyond SecRequestBodyLimit with ProcessPartial", limit + "ProcessPartial", http.StatusRequestEntityTooLarge},
		{"received body and written form beyond SecRequestBodyLimit with Reject", limit + "Reject", http.StatusRequestEntityTooLarge},
		{"received body and written form beyond SecRequestBodyLimit with Reject after a rule sets DetectionOnly", limit + "Reject\n" + `SecAction "id:1003,phase:1,pass,nolog,ctl:ruleEngine=DetectionOnly"`, http.StatusRequestEntityTooLarge},
		{"control: received body and written form beyond SecRequestBodyLimit in DetectionOnly", limit + "Reject\nSecRuleEngine DetectionOnly", http.StatusOK},
		{"control: received body and written form beyond SecRequestBodyLimit after a rule sets DetectionOnly", limit + "ProcessPartial\n" + `SecAction "id:1003,phase:1,pass,nolog,ctl:ruleEngine=DetectionOnly"`, http.StatusOK},
		{"control: rule engine turned off by a rule", `SecAction "id:1003,phase:1,pass,nolog,ctl:ruleEngine=Off"`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp(t, "RAW", tc.rules)
			if status, got := send(app, form); status != tc.want {
				t.Fatalf("expected status %d, got %d with body %q", tc.want, status, got)
			}
		})
	}
}

func TestEngineMiddlewareBlocksMultipartFormTheRewriteTakesBeyondSecRequestBodyLimit(t *testing.T) {
	// Compact part headers with LF line endings grow when the form is written back.
	body := strings.Repeat("--A\ncontent-disposition:form-data;name=a\n\nX\n", 30) +
		"--A\ncontent-disposition:form-data;name=a\n\n<script>\n--A--\n"
	limit := fmt.Sprintf("SecRequestBodyLimit %d\nSecRequestBodyLimitAction ", len(body)+1)

	for _, tc := range []struct {
		name, rules       string
		stream, readAhead bool
		want              int
	}{
		{"control: no limit", "", false, false, http.StatusForbidden},
		{"ProcessPartial", limit + "ProcessPartial", false, false, http.StatusRequestEntityTooLarge},
		{"streamed with ProcessPartial", limit + "ProcessPartial", true, false, http.StatusRequestEntityTooLarge},
		{"streamed and read ahead with ProcessPartial", limit + "ProcessPartial", true, true, http.StatusRequestEntityTooLarge},
		{"control: body beyond the limit as received", "SecRequestBodyLimit 200\nSecRequestBodyLimitAction ProcessPartial", false, false, http.StatusOK},
		{"control: DetectionOnly", limit + "ProcessPartial\nSecRuleEngine DetectionOnly", false, false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, err := newTestEngineWithRules(t, `SecRuleEngine On
SecRequestBodyAccess On
SecRule ARGS "@contains <script" "id:1001,phase:2,t:none,t:lowercase,deny,status:403"
`+tc.rules)
			if err != nil {
				t.Fatalf("failed to create engine: %v", err)
			}
			app := fiber.New(fiber.Config{BodyLimit: len(body) + 1, StreamRequestBody: tc.stream})
			if tc.readAhead {
				app.Use(func(c fiber.Ctx) error {
					_ = c.FormValue("a")
					return c.Next()
				})
			}
			app.Use(engine.Middleware())
			app.Post("/", func(c fiber.Ctx) error {
				return c.SendStatus(http.StatusOK)
			})

			var status int
			if tc.stream {
				var ctx fasthttp.RequestCtx
				ctx.Request.Header.SetMethod(http.MethodPost)
				ctx.Request.SetRequestURI("/")
				ctx.Request.Header.SetHost("example.com")
				ctx.Request.Header.SetContentType("multipart/form-data; boundary=A")
				ctx.Request.SetBodyStream(strings.NewReader(body), -1)
				app.Handler()(&ctx)
				status = ctx.Response.StatusCode()
			} else {
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=A")
				resp := performRequest(t, app, req)
				defer resp.Body.Close()
				status = resp.StatusCode
			}
			if status != tc.want {
				t.Fatalf("expected status %d, got %d", tc.want, status)
			}
		})
	}
}

func TestNewEngineProvidesInstanceIsolation(t *testing.T) {
	first, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create first engine: %v", err)
	}
	second, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create second engine: %v", err)
	}

	first.SetBlockMessage("blocked by first")
	second.SetBlockMessage("blocked by second")

	firstApp := newInstanceApp(first, MiddlewareConfig{})
	secondApp := newInstanceApp(second, MiddlewareConfig{})

	firstResp := performRequest(t, firstApp, httptest.NewRequest(http.MethodGet, "/?attack=1", nil))
	defer firstResp.Body.Close()
	firstBody, err := io.ReadAll(firstResp.Body)
	if err != nil {
		t.Fatalf("failed to read first response body: %v", err)
	}

	secondResp := performRequest(t, secondApp, httptest.NewRequest(http.MethodGet, "/?attack=1", nil))
	defer secondResp.Body.Close()
	secondBody, err := io.ReadAll(secondResp.Body)
	if err != nil {
		t.Fatalf("failed to read second response body: %v", err)
	}

	if !strings.Contains(string(firstBody), "blocked by first") {
		t.Fatalf("expected first engine response to contain its block message, got %q", string(firstBody))
	}
	if !strings.Contains(string(secondBody), "blocked by second") {
		t.Fatalf("expected second engine response to contain its block message, got %q", string(secondBody))
	}
}

func TestMiddlewareConfigNextBypassesInspection(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{
		Next: func(c fiber.Ctx) bool {
			return c.Query("attack") == "1"
		},
	})

	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?attack=1", nil))
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected skipped request to pass through, got %d", resp.StatusCode)
	}

	metrics := engine.MetricsSnapshot()
	if metrics.TotalRequests != 0 || metrics.BlockedRequests != 0 {
		t.Fatalf("expected skipped request not to affect metrics, got %+v", metrics)
	}
}

func TestMiddlewareConfigCustomBlockHandler(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{
		BlockHandler: func(c fiber.Ctx, details InterruptionDetails) error {
			c.Set("X-Custom-Block", "true")
			return c.Status(http.StatusTeapot).JSON(fiber.Map{
				"rule_id": details.RuleID,
				"status":  details.StatusCode,
			})
		},
	})

	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?attack=1", nil))
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read custom block response body: %v", err)
	}

	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("expected custom block status 418, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Custom-Block") != "true" {
		t.Fatalf("expected custom block header, got %q", resp.Header.Get("X-Custom-Block"))
	}
	if !strings.Contains(string(body), `"rule_id":1001`) {
		t.Fatalf("expected custom block body to include rule id, got %q", string(body))
	}
}

func TestMiddlewareConfigCustomErrorHandler(t *testing.T) {
	engine := newEngine(NewDefaultMetricsCollector())
	app := newInstanceApp(engine, MiddlewareConfig{
		ErrorHandler: func(c fiber.Ctx, mwErr MiddlewareError) error {
			return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{
				"error_code": mwErr.Code,
				"message":    mwErr.Message,
			})
		},
	})

	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/", nil))
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read custom error response body: %v", err)
	}

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected custom error status 503, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"error_code":"waf_not_initialized"`) {
		t.Fatalf("expected custom error code in body, got %q", string(body))
	}
}

func TestEngineMiddlewareTakesCallbacksAMountLeavesNilFromTheConfig(t *testing.T) {
	blockWith := func(status int) BlockHandler {
		return func(c fiber.Ctx, _ InterruptionDetails) error { return c.SendStatus(status) }
	}
	engine := newEngine(nil)
	plain := newInstanceApp(engine, MiddlewareConfig{})
	own := newInstanceApp(engine, MiddlewareConfig{BlockHandler: blockWith(http.StatusTeapot)})
	path := writeRuleFile(t, t.TempDir(), "test.conf", `SecRuleEngine On
SecRule ARGS:deny "@streq 1" "id:1001,phase:1,deny,status:403"`)

	// Mounts follow a later Init.
	for _, status := range []int{http.StatusLocked, http.StatusGone} {
		if err := engine.Init(Config{
			DirectivesFile: []string{path},
			Next:           func(c fiber.Ctx) bool { return c.Query("skip") != "" },
			BlockHandler:   blockWith(status),
			ErrorHandler:   func(c fiber.Ctx, _ MiddlewareError) error { return c.SendStatus(status) },
		}); err != nil {
			t.Fatalf("expected init to succeed, got %v", err)
		}
		for _, tc := range []struct {
			app    *fiber.App
			target string
			want   int
		}{
			{plain, "/?deny=1", status},
			{plain, "/%", status},
			{plain, "/?deny=1&skip=1", http.StatusOK},
			{own, "/?deny=1", http.StatusTeapot},
		} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.URL.Opaque = tc.target
			resp := performRequest(t, tc.app, req)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("%s: expected status %d, got %d", tc.target, tc.want, resp.StatusCode)
			}
		}
	}

	// Also one that runs within Next: the callbacks are of the same Config as the rules.
	status := 450
	reloading := newInstanceApp(engine, MiddlewareConfig{Next: func(fiber.Ctx) bool {
		status++
		now := status
		if err := engine.Init(Config{
			DirectivesFile: []string{path},
			BlockHandler:   blockWith(now),
			ErrorHandler:   func(c fiber.Ctx, _ MiddlewareError) error { return c.SendStatus(now) },
		}); err != nil {
			t.Errorf("expected init to succeed, got %v", err)
		}
		return false
	}})
	for _, target := range []string{"/?deny=1", "/%"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL.Opaque = target
		resp := performRequest(t, reloading, req)
		_ = resp.Body.Close()
		if resp.StatusCode != status {
			t.Errorf("%s: expected status %d, got %d", target, status, resp.StatusCode)
		}
	}
}

func TestEngineReportIncludesLifecycleSnapshot(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	report := engine.Report()
	if !report.Engine.Initialized {
		t.Fatal("expected report to include initialized engine state")
	}
	if report.Engine.InitSuccessTotal != 1 {
		t.Fatalf("expected init success count to be 1, got %d", report.Engine.InitSuccessTotal)
	}
	if len(report.Engine.ConfigFiles) != 1 {
		t.Fatalf("expected one config file in report, got %+v", report.Engine.ConfigFiles)
	}
}

func TestMetricsSnapshotHandlesNilCollectorSnapshot(t *testing.T) {
	engine := newEngine(nilSnapshotCollector{})

	snapshot := engine.MetricsSnapshot()

	if snapshot.TotalRequests != 0 || snapshot.BlockedRequests != 0 || snapshot.BlockRate != 0 || snapshot.RecentLatencyMs != 0 || snapshot.RecentBlockRate != 0 {
		t.Fatalf("expected zero-value metrics snapshot, got %+v", snapshot)
	}
	if snapshot.Timestamp.IsZero() {
		t.Fatal("expected metrics snapshot timestamp to be populated")
	}
}

func TestNewEngineFallsBackToDefaultCollectorForTypedNilMetricsCollector(t *testing.T) {
	var collector MetricsCollector = (*nilPtrSnapshotCollector)(nil)

	engine := newEngine(collector)

	if engine.Metrics() == nil {
		t.Fatal("expected typed-nil metrics collector to fall back to the default collector")
	}

	app := newInstanceApp(engine, MiddlewareConfig{})
	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/", nil))
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected status 500 with uninitialized WAF, got %d", resp.StatusCode)
	}

	snapshot := engine.MetricsSnapshot()
	if snapshot.TotalRequests != 1 {
		t.Fatalf("expected fallback collector to record one request, got %+v", snapshot)
	}
}

func TestEngineInitFailureKeepsLastWorkingWAF(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{})

	allowedBefore := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?name=safe", nil))
	defer allowedBefore.Body.Close()
	if allowedBefore.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 before failed reinit, got %d", allowedBefore.StatusCode)
	}

	err = engine.Init(Config{DirectivesFile: []string{filepath.Join(t.TempDir(), "missing.conf")}})
	if err == nil {
		t.Fatal("expected reinitialization with missing config to fail")
	}

	allowedAfter := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?name=safe", nil))
	defer allowedAfter.Body.Close()
	body, err := io.ReadAll(allowedAfter.Body)
	if err != nil {
		t.Fatalf("failed to read response body after failed reinit: %v", err)
	}

	if allowedAfter.StatusCode != http.StatusOK {
		t.Fatalf("expected last working WAF to continue serving after failed reinit, got %d with body %q", allowedAfter.StatusCode, string(body))
	}

	snapshot := engine.Snapshot()
	if snapshot.LastInitError == "" {
		t.Fatal("expected engine snapshot to retain the last initialization error for observability")
	}
	if len(snapshot.ConfigFiles) != 1 || !strings.HasSuffix(snapshot.ConfigFiles[0], "test.conf") {
		t.Fatalf("expected active config to remain unchanged, got %+v", snapshot.ConfigFiles)
	}
	if len(snapshot.LastAttemptConfigFiles) != 1 || !strings.HasSuffix(snapshot.LastAttemptConfigFiles[0], "missing.conf") {
		t.Fatalf("expected last attempted config to be reported, got %+v", snapshot.LastAttemptConfigFiles)
	}
}

func TestEngineInitClosesPreviousWAFOnSuccess(t *testing.T) {
	engine := newEngine(NewDefaultMetricsCollector())
	oldWAF := &fakeClosableWAF{}

	engine.mu.Lock()
	engine.waf = oldWAF
	engine.state = newRuntimeState(oldWAF)
	engine.mu.Unlock()

	path := writeRuleFile(t, t.TempDir(), "reinit.conf", testRules)
	if err := engine.Init(Config{
		DirectivesFile:    []string{path},
		RequestBodyAccess: true,
	}); err != nil {
		t.Fatalf("expected init to succeed, got %v", err)
	}

	if oldWAF.closeCalls != 1 {
		t.Fatalf("expected previous WAF to be closed once, got %d", oldWAF.closeCalls)
	}
}

func TestMiddlewareFailsClosedWhenWAFPanicOccurs(t *testing.T) {
	engine := newEngine(NewDefaultMetricsCollector())
	engine.mu.Lock()
	engine.waf = fakePanicWAF{}
	engine.state = newRuntimeState(engine.waf)
	engine.mu.Unlock()

	app := newInstanceApp(engine, MiddlewareConfig{})
	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?name=safe", nil))
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read panic recovery response body: %v", err)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected status 500 when WAF panics, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "WAF internal error") {
		t.Fatalf("expected WAF internal error response, got %q", string(body))
	}

	metrics := engine.MetricsSnapshot()
	if metrics.TotalRequests != 1 || metrics.BlockedRequests != 0 {
		t.Fatalf("unexpected metrics after panic recovery: %+v", metrics)
	}
}

func TestEngineSnapshotTracksLifecycleCounters(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	if err := engine.Reload(); err != nil {
		t.Fatalf("expected reload to succeed, got %v", err)
	}

	snapshot := engine.Snapshot()
	if snapshot.ReloadSuccessTotal != 1 {
		t.Fatalf("expected ReloadSuccessTotal=1, got %#v", snapshot.ReloadSuccessTotal)
	}
	if snapshot.InitSuccessTotal != 1 {
		t.Fatalf("expected InitSuccessTotal=1, got %#v", snapshot.InitSuccessTotal)
	}
	if snapshot.ReloadCount != 1 {
		t.Fatalf("expected ReloadCount=1, got %#v", snapshot.ReloadCount)
	}
}

func TestEngineReloadClosesPreviousWAFOnSuccess(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	oldWAF := &fakeClosableWAF{}
	engine.mu.Lock()
	engine.waf = oldWAF
	engine.setWAFOptionsStateLocked(oldWAF)
	engine.state = newRuntimeState(oldWAF)
	engine.mu.Unlock()

	if err := engine.Reload(); err != nil {
		t.Fatalf("expected reload to succeed, got %v", err)
	}

	if oldWAF.closeCalls != 1 {
		t.Fatalf("expected previous WAF to be closed once, got %d", oldWAF.closeCalls)
	}
}

func TestReloadWaitsForInflightRequestsBeforeClosingPreviousWAF(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	requestEntered := make(chan struct{})
	releaseRequest := make(chan struct{})
	oldWAF := &fakeDrainingWAF{
		closed:  make(chan struct{}),
		entered: requestEntered,
		release: releaseRequest,
	}
	engine.mu.Lock()
	engine.waf = oldWAF
	engine.setWAFOptionsStateLocked(oldWAF)
	engine.state = newRuntimeState(oldWAF)
	engine.mu.Unlock()

	app := fiber.New()
	app.Use(engine.Middleware())
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	requestDone := make(chan *http.Response, 1)
	requestErr := make(chan error, 1)
	go func() {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil), fiber.TestConfig{Timeout: 5 * time.Second})
		if err != nil {
			requestErr <- err
			return
		}
		requestDone <- resp
	}()

	// The fake WAF blocks inside inspection; the drain must wait for it.
	select {
	case <-requestEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request to enter WAF inspection")
	}

	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- engine.Reload()
	}()

	select {
	case err := <-reloadDone:
		t.Fatalf("expected reload to wait for inflight request, got early result: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if oldWAF.closeCalls.Load() != 0 {
		t.Fatalf("expected previous WAF to remain open while request is inflight, got %d close calls", oldWAF.closeCalls.Load())
	}

	select {
	case <-oldWAF.closed:
		t.Fatal("expected previous WAF to remain open while request is inflight")
	default:
	}

	close(releaseRequest)

	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("expected reload to succeed after request drain, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reload to complete after request drain")
	}

	select {
	case resp := <-requestDone:
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d", resp.StatusCode)
		}
	case err := <-requestErr:
		t.Fatalf("request failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request to complete")
	}

	select {
	case <-oldWAF.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for previous WAF to close after request drain")
	}

	if oldWAF.closeCalls.Load() != 1 {
		t.Fatalf("expected previous WAF to be closed once after request drain, got %d", oldWAF.closeCalls.Load())
	}
}

func TestReloadFromHandlerBehindMiddlewareDoesNotDeadlock(t *testing.T) {
	engine, err := newTestEngine(t)
	if err != nil {
		t.Fatalf("failed to create engine: %v", err)
	}

	app := fiber.New()
	app.Use(engine.Middleware())
	app.Get("/reload", func(c fiber.Ctx) error {
		// The drain must not wait on this request: its inspection finished
		// before the handler ran. A regression here hangs forever.
		if err := engine.Reload(); err != nil {
			return c.Status(http.StatusInternalServerError).SendString(err.Error())
		}
		return c.SendString("reloaded")
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/reload", nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("reload request failed (deadlock regression?): %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 from reload handler, got %d", resp.StatusCode)
	}
}

func TestEngineInitReplacesMetricsCollectorWhenProvided(t *testing.T) {
	initialCollector := &countingCollector{}
	engine := newEngine(initialCollector)

	path := writeRuleFile(t, t.TempDir(), "collector.conf", testRules)
	replacementCollector := &countingCollector{}

	if err := engine.Init(Config{
		DirectivesFile:    []string{path},
		RequestBodyAccess: true,
		MetricsCollector:  replacementCollector,
	}); err != nil {
		t.Fatalf("expected init to succeed, got %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{})
	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?name=safe", nil))
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 after init, got %d", resp.StatusCode)
	}
	if initialCollector.requests != 0 {
		t.Fatalf("expected initial collector to stop receiving updates, got %d requests", initialCollector.requests)
	}
	if replacementCollector.requests != 1 {
		t.Fatalf("expected replacement collector to record one request, got %d", replacementCollector.requests)
	}
}

func TestEngineInitResetsMetricsCollectorToDefaultWhenOmitted(t *testing.T) {
	initialCollector := &countingCollector{}
	engine, err := NewEngine(Config{
		DirectivesFile: []string{writeRuleFile(t, t.TempDir(), "collector.conf", testRules)},
	}.WithMetricsCollector(initialCollector))
	if err != nil {
		t.Fatalf("failed to create engine with custom collector: %v", err)
	}

	reloadPath := writeRuleFile(t, t.TempDir(), "collector-reload.conf", testRules)
	if err := engine.Init(Config{
		DirectivesFile: []string{reloadPath},
	}); err != nil {
		t.Fatalf("expected reinit without collector to succeed, got %v", err)
	}

	app := newInstanceApp(engine, MiddlewareConfig{})
	resp := performRequest(t, app, httptest.NewRequest(http.MethodGet, "/?name=safe", nil))
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 after collector reset, got %d", resp.StatusCode)
	}
	if initialCollector.requests != 0 {
		t.Fatalf("expected original custom collector to stop receiving updates, got %d requests", initialCollector.requests)
	}

	snapshot := engine.MetricsSnapshot()
	if snapshot.TotalRequests != 1 {
		t.Fatalf("expected default collector to record one request after reset, got %+v", snapshot)
	}
}

func TestReloadWithoutDirectivesSucceeds(t *testing.T) {
	engine, err := NewEngine(Config{
		RequestBodyAccess: true,
	})
	if err != nil {
		t.Fatalf("failed to initialize engine without directives: %v", err)
	}

	if err := engine.Reload(); err != nil {
		t.Fatalf("expected reload without directives to succeed, got %v", err)
	}

	snapshot := engine.Snapshot()
	if snapshot.ReloadSuccessTotal != 1 {
		t.Fatalf("expected ReloadSuccessTotal=1, got %#v", snapshot.ReloadSuccessTotal)
	}
	if snapshot.InitSuccessTotal != 1 {
		t.Fatalf("expected InitSuccessTotal=1, got %#v", snapshot.InitSuccessTotal)
	}
	if snapshot.ReloadCount != 1 {
		t.Fatalf("expected ReloadCount=1, got %#v", snapshot.ReloadCount)
	}
}

func TestNewEngineWildcardDirectivesRequireMatch(t *testing.T) {
	_, err := NewEngine(Config{
		DirectivesFile: []string{filepath.Join(t.TempDir(), "*.conf")},
	})
	if err == nil {
		t.Fatal("expected wildcard directives with no matches to fail")
	}
	if !strings.Contains(err.Error(), "matched no files") {
		t.Fatalf("expected wildcard match error, got %v", err)
	}
}

func TestNewEngineQuestionMarkGlobDirectivesMatch(t *testing.T) {
	rootDir := t.TempDir()
	writeRuleFile(t, rootDir, "rule-1.conf", testRules)

	engine, err := NewEngine(Config{
		DirectivesFile:    []string{filepath.Join(rootDir, "rule-?.conf")},
		RequestBodyAccess: true,
	})
	if err != nil {
		t.Fatalf("expected question mark glob to match directives file, got %v", err)
	}
	if engine == nil || engine.waf == nil {
		t.Fatal("expected engine to initialize from question mark glob")
	}
}

func TestNewEngineCharacterClassGlobDirectivesMatch(t *testing.T) {
	rootDir := t.TempDir()
	writeRuleFile(t, rootDir, "rule-1.conf", testRules)

	engine, err := NewEngine(Config{
		DirectivesFile:    []string{filepath.Join(rootDir, "rule-[12].conf")},
		RequestBodyAccess: true,
	})
	if err != nil {
		t.Fatalf("expected character class glob to match directives file, got %v", err)
	}
	if engine == nil || engine.waf == nil {
		t.Fatal("expected engine to initialize from character class glob")
	}
}

func TestNewEngineWildcardDirectivesWithRootFSRequireMatch(t *testing.T) {
	rootDir := t.TempDir()
	_, err := NewEngine(Config{
		DirectivesFile: []string{"*.conf"},
		RootFS:         os.DirFS(rootDir),
	})
	if err == nil {
		t.Fatal("expected RootFS wildcard directives with no matches to fail")
	}
	if !strings.Contains(err.Error(), "matched no files") {
		t.Fatalf("expected wildcard match error, got %v", err)
	}
}

func TestDefaultMetricsCollectorObserveRequestTracksRecentMetrics(t *testing.T) {
	collector := NewDefaultMetricsCollector().(*defaultMetricsCollector)

	collector.ObserveRequest(time.Millisecond, false)
	first := collector.GetMetrics()
	if first == nil {
		t.Fatal("expected metrics snapshot")
	}
	if first.TotalRequests != 1 || first.BlockedRequests != 0 {
		t.Fatalf("unexpected first snapshot counts: %+v", first)
	}
	if first.BlockRate != 0 {
		t.Fatalf("expected cumulative block rate to be 0, got %v", first.BlockRate)
	}
	if first.RecentLatencyMs != 1 {
		t.Fatalf("expected first recent latency to seed at 1ms, got %v", first.RecentLatencyMs)
	}
	if first.RecentBlockRate != 0 {
		t.Fatalf("expected first recent block rate to seed at 0, got %v", first.RecentBlockRate)
	}

	collector.ObserveRequest(3*time.Millisecond, true)
	second := collector.GetMetrics()
	if second == nil {
		t.Fatal("expected metrics snapshot")
	}
	if second.TotalRequests != 2 || second.BlockedRequests != 1 {
		t.Fatalf("unexpected second snapshot counts: %+v", second)
	}
	if second.BlockRate != 0.5 {
		t.Fatalf("expected cumulative block rate to be 0.5, got %v", second.BlockRate)
	}
	assertFloat64Within(t, second.RecentLatencyMs, 1.4, "recent latency EWMA")
	assertFloat64Within(t, second.RecentBlockRate, 0.2, "recent block rate EWMA")

	collector.ObserveRequest(-time.Millisecond, false)
	third := collector.GetMetrics()
	if third == nil {
		t.Fatal("expected metrics snapshot")
	}
	if third.TotalRequests != 3 || third.BlockedRequests != 1 {
		t.Fatalf("unexpected third snapshot counts: %+v", third)
	}
	if third.BlockRate != (1.0 / 3.0) {
		t.Fatalf("expected cumulative block rate to be 1/3, got %v", third.BlockRate)
	}
	if third.RecentLatencyMs != second.RecentLatencyMs {
		t.Fatalf("expected negative latency sample to leave recent latency unchanged, got %v want %v", third.RecentLatencyMs, second.RecentLatencyMs)
	}
	assertFloat64Within(t, third.RecentBlockRate, 0.16, "recent block rate EWMA")

	collector.Reset()
	afterReset := collector.GetMetrics()
	if afterReset.TotalRequests != 0 || afterReset.BlockedRequests != 0 || afterReset.BlockRate != 0 {
		t.Fatalf("unexpected counts after reset: %+v", afterReset)
	}
	if afterReset.RecentLatencyMs != 0 || afterReset.RecentBlockRate != 0 {
		t.Fatalf("expected recent metrics to be 0 after reset, got %+v", afterReset)
	}

	// The first sample after a reset must seed exactly, not blend against 0.
	collector.ObserveRequest(2*time.Millisecond, true)
	reseeded := collector.GetMetrics()
	if reseeded.RecentLatencyMs != 2 {
		t.Fatalf("expected recent latency to re-seed at 2ms after reset, got %v", reseeded.RecentLatencyMs)
	}
	if reseeded.RecentBlockRate != 1 {
		t.Fatalf("expected recent block rate to re-seed at 1 after reset, got %v", reseeded.RecentBlockRate)
	}
}

func TestDefaultMetricsCollectorConcurrentObserveRequest(t *testing.T) {
	collector := NewDefaultMetricsCollector().(*defaultMetricsCollector)

	const (
		workers            = 8
		requestsPerWorker  = 200
		minLatency         = time.Millisecond
		maxLatency         = 4 * time.Millisecond
		totalRequestsCount = workers * requestsPerWorker
	)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < requestsPerWorker; i++ {
				latency := minLatency + time.Duration(i%4)*time.Millisecond
				collector.ObserveRequest(latency, worker%2 == 0)
			}
		}(w)
	}
	wg.Wait()

	snapshot := collector.GetMetrics()
	if snapshot.TotalRequests != totalRequestsCount {
		t.Fatalf("expected %d total requests, got %d", totalRequestsCount, snapshot.TotalRequests)
	}
	if snapshot.BlockedRequests != totalRequestsCount/2 {
		t.Fatalf("expected %d blocked requests, got %d", totalRequestsCount/2, snapshot.BlockedRequests)
	}
	// The EWMA is a convex combination of samples, so it must stay within the
	// sample envelope regardless of interleaving.
	minMs := float64(minLatency.Milliseconds())
	maxMs := float64(maxLatency.Milliseconds())
	if snapshot.RecentLatencyMs < minMs || snapshot.RecentLatencyMs > maxMs {
		t.Fatalf("expected recent latency within [%v, %v], got %v", minMs, maxMs, snapshot.RecentLatencyMs)
	}
	if snapshot.RecentBlockRate < 0 || snapshot.RecentBlockRate > 1 {
		t.Fatalf("expected recent block rate within [0, 1], got %v", snapshot.RecentBlockRate)
	}
}

func newInstanceApp(engine *Engine, cfg MiddlewareConfig) *fiber.App {
	app := fiber.New()
	app.Use(engine.Middleware(cfg))
	app.All("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})
	return app
}

func newTestEngine(t *testing.T) (*Engine, error) {
	t.Helper()
	return newTestEngineWithRules(t, testRules)
}

func newTestEngineWithRules(t *testing.T, rules string) (*Engine, error) {
	t.Helper()

	path := writeRuleFile(t, t.TempDir(), "test.conf", rules)
	return NewEngine(Config{
		LogLevel:          fiberlog.LevelInfo,
		DirectivesFile:    []string{path},
		RequestBodyAccess: true,
	})
}

func writeRuleFile(t *testing.T, dir, name, contents string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("failed to write directives file: %v", err)
	}

	return path
}

func performRequest(t *testing.T, app *fiber.App, req *http.Request) *http.Response {
	t.Helper()

	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}

	return resp
}

// countingWAF counts the transactions of the WAF it wraps.
type countingWAF struct {
	corazawaf.WAF
	transactions int
}

func (w *countingWAF) NewTransaction() types.Transaction {
	w.transactions++
	return w.WAF.NewTransaction()
}

type localConn struct {
	net.Conn
	addr net.Addr
}

func (c localConn) LocalAddr() net.Addr { return c.addr }
func (localConn) RemoteAddr() net.Addr  { return &net.TCPAddr{} }

type nilSnapshotCollector struct{}

func (nilSnapshotCollector) ObserveRequest(time.Duration, bool) {}
func (nilSnapshotCollector) GetMetrics() *MetricsSnapshot       { return nil }
func (nilSnapshotCollector) Reset()                             {}

type nilPtrSnapshotCollector struct{}

func (*nilPtrSnapshotCollector) ObserveRequest(time.Duration, bool) {}
func (*nilPtrSnapshotCollector) GetMetrics() *MetricsSnapshot       { return nil }
func (*nilPtrSnapshotCollector) Reset()                             {}

type countingCollector struct {
	requests uint64
	blocks   uint64
}

func (c *countingCollector) ObserveRequest(_ time.Duration, blocked bool) {
	c.requests++
	if blocked {
		c.blocks++
	}
}
func (c *countingCollector) GetMetrics() *MetricsSnapshot {
	return &MetricsSnapshot{
		TotalRequests:   c.requests,
		BlockedRequests: c.blocks,
		Timestamp:       time.Now(),
	}
}
func (c *countingCollector) Reset() {
	c.requests = 0
	c.blocks = 0
}

type fakePanicWAF struct{}

func (fakePanicWAF) NewTransaction() types.Transaction {
	return fakePanicTransaction{}
}

func (fakePanicWAF) NewTransactionWithID(string) types.Transaction {
	return fakePanicTransaction{}
}

type fakeClosableWAF struct {
	closeCalls int
}

func (*fakeClosableWAF) NewTransaction() types.Transaction {
	return fakePanicTransaction{}
}

func (*fakeClosableWAF) NewTransactionWithID(string) types.Transaction {
	return fakePanicTransaction{}
}

func (w *fakeClosableWAF) Close() error {
	w.closeCalls++
	return nil
}

type fakeDrainingWAF struct {
	closeCalls atomic.Int32
	closed     chan struct{}
	entered    chan struct{}
	release    chan struct{}
}

func (w *fakeDrainingWAF) NewTransaction() types.Transaction {
	return fakeBlockingTransaction{entered: w.entered, release: w.release}
}

func (w *fakeDrainingWAF) NewTransactionWithID(string) types.Transaction {
	return fakeBlockingTransaction{entered: w.entered, release: w.release}
}

// fakeBlockingTransaction blocks inside inspection so tests can hold a request
// in the WAF while asserting drain behavior.
type fakeBlockingTransaction struct {
	fakeAllowTransaction
	entered chan struct{}
	release chan struct{}
}

func (t fakeBlockingTransaction) ProcessRequestHeaders() *types.Interruption {
	if t.entered != nil {
		close(t.entered)
	}
	if t.release != nil {
		<-t.release
	}
	return nil
}

func (w *fakeDrainingWAF) Close() error {
	if w.closeCalls.Add(1) == 1 && w.closed != nil {
		close(w.closed)
	}
	return nil
}

type fakePanicTransaction struct{}

type fakeAllowTransaction struct {
	fakePanicTransaction
}

func (fakePanicTransaction) ProcessConnection(string, int, string, int)       {}
func (fakePanicTransaction) ProcessURI(string, string, string)                {}
func (fakePanicTransaction) SetServerName(string)                             {}
func (fakePanicTransaction) AddRequestHeader(string, string)                  {}
func (fakePanicTransaction) ProcessRequestHeaders() *types.Interruption       { panic("boom") }
func (fakePanicTransaction) RequestBodyReader() (io.Reader, error)            { return bytes.NewReader(nil), nil }
func (fakePanicTransaction) AddGetRequestArgument(string, string)             {}
func (fakePanicTransaction) AddPostRequestArgument(string, string)            {}
func (fakePanicTransaction) AddPathRequestArgument(string, string)            {}
func (fakePanicTransaction) AddResponseArgument(string, string)               {}
func (fakePanicTransaction) ProcessRequestBody() (*types.Interruption, error) { return nil, nil }
func (fakePanicTransaction) WriteRequestBody([]byte) (*types.Interruption, int, error) {
	return nil, 0, nil
}
func (fakePanicTransaction) ReadRequestBodyFrom(io.Reader) (*types.Interruption, int, error) {
	return nil, 0, nil
}
func (fakePanicTransaction) AddResponseHeader(string, string) {}
func (fakePanicTransaction) ProcessResponseHeaders(int, string) *types.Interruption {
	return nil
}
func (fakePanicTransaction) ResponseBodyReader() (io.Reader, error) { return bytes.NewReader(nil), nil }
func (fakePanicTransaction) ProcessResponseBody() (*types.Interruption, error) {
	return nil, nil
}
func (fakePanicTransaction) WriteResponseBody([]byte) (*types.Interruption, int, error) {
	return nil, 0, nil
}
func (fakePanicTransaction) ReadResponseBodyFrom(io.Reader) (*types.Interruption, int, error) {
	return nil, 0, nil
}
func (fakePanicTransaction) ProcessLogging()                {}
func (fakePanicTransaction) IsRuleEngineOff() bool          { return false }
func (fakePanicTransaction) IsRequestBodyAccessible() bool  { return false }
func (fakePanicTransaction) IsResponseBodyAccessible() bool { return false }
func (fakePanicTransaction) IsResponseBodyProcessable() bool {
	return false
}
func (fakePanicTransaction) IsInterrupted() bool               { return false }
func (fakePanicTransaction) Interruption() *types.Interruption { return nil }
func (fakePanicTransaction) MatchedRules() []types.MatchedRule { return nil }
func (fakePanicTransaction) DebugLogger() debuglog.Logger      { return nil }
func (fakePanicTransaction) ID() string                        { return "panic-tx" }
func (fakePanicTransaction) Close() error                      { return nil }

func (fakeAllowTransaction) ProcessRequestHeaders() *types.Interruption       { return nil }
func (fakeAllowTransaction) ProcessRequestBody() (*types.Interruption, error) { return nil, nil }
