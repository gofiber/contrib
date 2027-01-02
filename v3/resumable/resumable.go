// Package resumable adds uploads to Fiber that continue after a dropped connection.
// It runs tusd, the reference server of the tus protocol.
package resumable

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/tus/tusd/v2/pkg/handler"
	"github.com/valyala/fasthttp"
	"golang.org/x/exp/slog"
)

// tusdURL is what tusd puts in front of an upload's ID in the URLs it sends.
// serve replaces it with the path of the uploads, which depends on the route.
const tusdURL = "http://tusd/"

var (
	errNotStreaming = errors.New("resumable: StreamRequestBody must be true in fiber.Config")
	errBodyRead     = errors.New("resumable: a handler in front has read the body, and may not have got all of it")
	errParamMissing = errors.New("resumable: uploads need every parameter in the path, optional ones too")
)

// pathEscapes finds the escapes in a path, and what RFC 3986 allows only as an escape.
var pathEscapes = regexp.MustCompile(`%[0-9A-Fa-f]{2}|[^/0-9A-Za-z._~!$&'()*+,;=:@-]`)

// New returns a middleware that takes resumable uploads.
// It panics if config has no Store, and in a prefork process if it has no Locker.
func New(config Config) fiber.Handler {
	return newMiddleware(config, handler.Config{})
}

// newMiddleware also takes tusd's config, for tests that need short timeouts.
func newMiddleware(config Config, tus handler.Config) fiber.Handler {
	cfg := configDefault(config)
	tus.StoreComposer = handler.NewStoreComposer()
	cfg.Store.UseIn(tus.StoreComposer)
	tus.StoreComposer.UseLocker(cfg.Locker)
	tus.BasePath = tusdURL
	tus.MaxSize = cfg.MaxSize
	tus.DisableDownload = true
	tus.Cors = &handler.CorsConfig{Disable: true}
	tus.Logger = slog.New(failureLog{})
	if cfg.OnCreate != nil {
		tus.PreUploadCreateCallback = func(event handler.HookEvent) (handler.HTTPResponse, handler.FileInfoChanges, error) {
			x, upload := exchangeOf(event.Context), &event.Upload
			x.err = cfg.OnCreate(x.c, upload)
			if x.err == nil && !isCanonical(upload.ID) {
				x.err = fmt.Errorf("resumable: OnCreate must not set an ID like %q", upload.ID)
			}
			if upload.MetaData == nil {
				upload.MetaData = handler.MetaData{} // nil would keep what the client sent
			}
			return handler.HTTPResponse{}, handler.FileInfoChanges{ID: upload.ID, MetaData: upload.MetaData, Storage: upload.Storage}, x.err
		}
	}
	if cfg.OnFinish != nil {
		tus.PreFinishResponseCallback = func(event handler.HookEvent) (handler.HTTPResponse, error) {
			if event.Upload.IsPartial {
				return handler.HTTPResponse{}, nil
			}
			x := exchangeOf(event.Context)
			if x.finished { // tusd finishes an upload twice if it joins empty parts
				return handler.HTTPResponse{}, nil
			}
			x.finished = true
			x.err = cfg.OnFinish(x.c, event.Upload)
			return handler.HTTPResponse{}, x.err
		}
	}
	tusd, err := handler.NewHandler(tus)
	if err != nil {
		panic("resumable: " + err.Error())
	}
	allow := "HEAD, PATCH" // GET is up to the app
	if tus.StoreComposer.UsesTerminater {
		allow += ", DELETE"
	}

	return func(c fiber.Ctx) error {
		if isDownload(c) || (cfg.Next != nil && cfg.Next(c)) {
			return c.Next()
		}
		if !c.App().Config().StreamRequestBody {
			return errNotStreaming
		}
		// Fiber also runs middleware for a request that the server has refused, with the status set.
		if c.Response().StatusCode() >= fiber.StatusBadRequest {
			return nil
		}
		base, id, err := splitPath(c)
		if err != nil {
			return err
		}
		if !isCanonical(id) {
			return fiber.ErrNotFound
		}
		err = serve(c, tusd, base, id)
		// tusd names every method, even those that it refuses.
		if err == nil && id != "" && c.Response().StatusCode() == fiber.StatusMethodNotAllowed {
			c.Set(fiber.HeaderAllow, allow)
		}
		return err
	}
}

// isDownload reports whether a request is for a download, which the app may offer at the same URLs.
// tus has no GET, and its HEAD names the protocol version.
func isDownload(c fiber.Ctx) bool {
	return c.Method() == fiber.MethodGet || (c.Method() == fiber.MethodHead && c.Get("Tus-Resumable") == "")
}

// splitPath splits the path of the request into the path the middleware is
// mounted on, with a slash at the end, and the ID of the upload. The base is
// spelled as in a URL, even if UnescapePath has decoded the path or the client did not escape it.
func splitPath(c fiber.Ctx) (base, id string, err error) {
	defer func() {
		if c.App().Config().UnescapePath {
			base = (&url.URL{Path: base}).EscapedPath()
		}
		base = pathEscapes.ReplaceAllStringFunc(base, func(s string) string {
			if len(s) == 3 && s[0] == '%' {
				return s
			}
			return url.PathEscape(s)
		})
	}()
	n := strings.Count(strings.TrimRight(c.Route().Path, "/*+"), "/") + 1
	parts := strings.SplitN(c.Path(), "/", n+1)
	if len(parts) < n || (n > 1 && parts[1] == "") { // a URL that starts with // names a host
		return "", "", errParamMissing
	}
	if len(parts) == n {
		return c.Path() + "/", "", nil
	}
	return strings.Join(parts[:n], "/") + "/", parts[n], nil
}

// isCanonical reports whether id is spelled the one way that is accepted. A store may find the same
// upload as a//b, a/b/ or x/../a/b, and those would get past an app's own checks.
func isCanonical(id string) bool {
	return path.Clean("/"+id) == "/"+id && !strings.Contains(id, `\`)
}

// serve answers a request with tusd.
func serve(c fiber.Ctx, tusd http.Handler, base, id string) error {
	header, err := requestHeader(c, base)
	if err != nil {
		return err
	}
	shutdown := c.App().ShutdownSignal()
	body, err := newRequestBody(c.Request(), shutdown)
	if err != nil {
		return err
	}

	// Fiber reuses c and the body once the handler has returned, but tusd's goroutines may still hold them.
	defer func() { _ = body.Close() }()
	x := &exchange{c: c, conn: c.RequestCtx(), header: make(http.Header), status: http.StatusOK}
	defer x.end()
	ctx, cancel := context.WithCancelCause(context.WithValue(c.Context(), exchangeKey{}, x))
	defer cancel(nil)
	go func() {
		select {
		case <-shutdown:
			cancel(handler.ErrServerShutdown)
		case <-ctx.Done():
		}
	}()
	r := &http.Request{
		Method:        c.Method(),
		URL:           &url.URL{Path: "/" + id},
		Header:        header,
		Body:          body,
		ContentLength: int64(c.Request().Header.ContentLength()), // negative if unknown
	}
	tusd.ServeHTTP(x, r.WithContext(ctx))

	if c.Method() == fiber.MethodHead {
		// Content-Length would have to be that of a GET, which is up to the app. tusd sends the size of the upload.
		x.header.Del(fiber.HeaderContentLength)
		x.body.Reset()
	}
	for name, values := range x.header {
		c.Set(name, strings.ReplaceAll(strings.Join(values, ", "), tusdURL, base))
	}
	if x.err != nil {
		return x.err
	}
	return c.Status(x.status).Send(x.body.Bytes())
}

// requestHeader copies the headers of the request. Upload-Concat lists uploads by their URLs,
// which become the paths that tusd knows them by.
func requestHeader(c fiber.Ctx, base string) (http.Header, error) {
	header := make(http.Header)
	for name, value := range c.Request().Header.All() {
		if len(value) > 0 { // c.Get skips empty lines, too
			header.Add(string(name), string(value))
		}
	}
	urls, ok := strings.CutPrefix(header.Get("Upload-Concat"), "final;")
	if !ok {
		return header, nil
	}
	parts := strings.Fields(urls)
	for i, part := range parts {
		u, err := url.Parse(part)
		if err != nil {
			return nil, fiber.ErrNotFound
		}
		id, ok := strings.CutPrefix(u.EscapedPath(), base)
		if !ok || !isCanonical(id) {
			return nil, fiber.ErrNotFound
		}
		parts[i] = (&url.URL{Path: "/" + id}).EscapedPath() // tusd decodes it again
	}
	header.Set("Upload-Concat", "final;"+strings.Join(parts, " "))
	return header, nil
}

// requestBody is the body of a request until it is closed.
type requestBody struct {
	shutdown <-chan struct{}

	mu     sync.Mutex
	reader io.Reader
}

func newRequestBody(req *fasthttp.Request, shutdown <-chan struct{}) (*requestBody, error) {
	if req.IsBodyStream() {
		return &requestBody{shutdown: shutdown, reader: req.BodyStream()}, nil
	}
	// If a handler in front could not read all of the body, fasthttp puts the text of the error in its place.
	body := req.Body()
	if len(body) > 0 && len(body) != req.Header.ContentLength() {
		return nil, errBodyRead
	}
	return &requestBody{shutdown: shutdown, reader: bytes.NewReader(body)}, nil
}

func (b *requestBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reader == nil {
		return 0, http.ErrBodyReadAfterClose
	}
	// tusd 2.10.4 interrupts a body only if it is already reading it when the shutdown starts.
	select {
	case <-b.shutdown:
		return 0, handler.ErrServerShutdown
	default:
	}
	return b.reader.Read(p)
}

// Close waits for a Read that is still running.
func (b *requestBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reader = nil
	return nil
}

// exchange is a request on its way through tusd, and the http.ResponseWriter for the answer.
type exchange struct {
	c        fiber.Ctx
	err      error // what a hook returned, or why the store failed
	finished bool  // OnFinish has run
	header   http.Header
	body     bytes.Buffer
	status   int

	mu   sync.Mutex
	conn *fasthttp.RequestCtx
}

type exchangeKey struct{}

// exchangeOf returns the exchange of the request that a hook runs for.
func exchangeOf(ctx context.Context) *exchange {
	return ctx.Value(exchangeKey{}).(*exchange)
}

func (x *exchange) Header() http.Header { return x.header }

func (x *exchange) WriteHeader(status int) { x.status = status }

func (x *exchange) Write(p []byte) (int, error) { return x.body.Write(p) }

// SetReadDeadline is called by tusd, through http.ResponseController, to end a stalled or interrupted upload.
//
// There is no SetWriteDeadline on purpose. tusd would set it before OnFinish runs or parts are joined,
// and the answer after a slow one would be lost. Fiber's WriteTimeout starts with the answer.
func (x *exchange) SetReadDeadline(deadline time.Time) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil {
		return nil
	}
	return x.conn.SetReadDeadline(deadline)
}

// end leaves the deadline of the connection to the next request on it.
func (x *exchange) end() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.conn = nil
}

// failureLog is tusd's logger. It hands the reason for a failure to the exchange
// and drops the rest, which only repeats what the response says.
type failureLog struct{}

func (failureLog) Enabled(_ context.Context, level slog.Level) bool { return level == slog.LevelError }

func (failureLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message != "InternalServerError" {
		return nil
	}
	if x, ok := ctx.Value(exchangeKey{}).(*exchange); ok && x.err == nil {
		record.Attrs(func(attr slog.Attr) bool {
			x.err = errors.New("resumable: " + attr.Value.String())
			return true
		})
	}
	return nil
}

func (l failureLog) WithAttrs([]slog.Attr) slog.Handler { return l }

func (l failureLog) WithGroup(string) slog.Handler { return l }
