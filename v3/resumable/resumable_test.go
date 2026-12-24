package resumable

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/stretchr/testify/require"
	"github.com/tus/tusd/v2/pkg/filelocker"
	"github.com/tus/tusd/v2/pkg/filestore"
	"github.com/tus/tusd/v2/pkg/handler"
)

const (
	chunkType = "application/offset+octet-stream"
	bodyLimit = 1 << 20
	stalled   = 10_000 // what a stalled upload has sent. The first 8 KiB arrive before a handler runs.
)

// server is an app on a real port, as deadlines and dropped connections need one.
type server struct {
	t    *testing.T
	addr string
}

func newApp() *fiber.App {
	return fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: bodyLimit})
}

func listen(t *testing.T, app *fiber.App) server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = app.ShutdownWithTimeout(time.Second) })
	return server{t: t, addr: ln.Addr().String()}
}

// do sends a tus request. headers are names, each followed by its value.
func (s server) do(method, url, body string, headers ...string) (*http.Response, string) {
	s.t.Helper()
	return s.send(method, url, strings.NewReader(body), headers...)
}

func (s server) send(method, url string, body io.Reader, headers ...string) (*http.Response, string) {
	s.t.Helper()
	req, err := http.NewRequest(method, "http://"+s.addr+url, body)
	require.NoError(s.t, err)
	req.Header.Set("Tus-Resumable", "1.0.0")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(s.t, err)
	defer res.Body.Close()
	text, err := io.ReadAll(res.Body)
	require.NoError(s.t, err)
	return res, string(text)
}

// create starts an upload of size bytes below path and returns its URL.
func (s server) create(path string, size int) string {
	s.t.Helper()
	res, text := s.do(fiber.MethodPost, path, "", "Upload-Length", strconv.Itoa(size))
	require.Equal(s.t, fiber.StatusCreated, res.StatusCode, text)
	return res.Header.Get("Location")
}

// patch sends the next part of an upload.
func (s server) patch(url string, offset int, body string) (*http.Response, string) {
	s.t.Helper()
	return s.do(fiber.MethodPatch, url, body, "Content-Type", chunkType, "Upload-Offset", strconv.Itoa(offset))
}

// patchChunked is patch for a client that does not say how long the part is.
func (s server) patchChunked(url string, offset int, body string) (*http.Response, string) {
	s.t.Helper()
	return s.send(fiber.MethodPatch, url, io.MultiReader(strings.NewReader(body)), "Content-Type", chunkType, "Upload-Offset", strconv.Itoa(offset))
}

func (s server) offset(url string) int {
	s.t.Helper()
	res, _ := s.do(fiber.MethodHead, url, "")
	require.Equal(s.t, fiber.StatusOK, res.StatusCode)
	offset, err := strconv.Atoi(res.Header.Get("Upload-Offset"))
	require.NoError(s.t, err)
	return offset
}

// dial opens a connection of its own, for what http.Client cannot do.
func (s server) dial() net.Conn {
	s.t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	require.NoError(s.t, err)
	s.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// open sends the head of a PATCH and the start of its body on a connection of its own.
func (s server) open(url string, offset, length int, start []byte) net.Conn {
	s.t.Helper()
	conn := s.dial()
	_, err := fmt.Fprintf(conn, "PATCH %s HTTP/1.1\r\nHost: %s\r\nTus-Resumable: 1.0.0\r\nContent-Type: %s\r\nUpload-Offset: %d\r\nContent-Length: %d\r\n\r\n",
		url, s.addr, chunkType, offset, length)
	require.NoError(s.t, err)
	_, err = conn.Write(start)
	require.NoError(s.t, err)
	return conn
}

func id(url string) string { return url[strings.LastIndexByte(url, '/')+1:] }

func TestUpload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir)}))
	s := listen(t, app)

	url := s.create("/files", 11)
	res, text := s.patch(url, 0, "hello ")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
	require.Equal(t, "6", res.Header.Get("Upload-Offset"))
	require.Equal(t, 6, s.offset(url))
	res, text = s.patch(url, 6, "world")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)

	stored, err := os.ReadFile(filepath.Join(dir, id(url)))
	require.NoError(t, err)
	require.Equal(t, "hello world", string(stored))

	res, text = s.do(fiber.MethodDelete, url, "")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
	res, _ = s.do(fiber.MethodHead, url, "")
	require.Equal(t, fiber.StatusNotFound, res.StatusCode)
}

func TestUploadContinuesAfterDroppedConnection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir)}))
	s := listen(t, app)

	const sent = 3 * bodyLimit
	content := make([]byte, 5*bodyLimit)
	_, _ = rand.NewChaCha8([32]byte{}).Read(content)

	url := s.create("/files", len(content))
	path := filepath.Join(dir, id(url))
	conn := s.open(url, 0, len(content), content[:sent])
	waitForSize(t, path, sent)
	require.NoError(t, conn.Close())
	require.Equal(t, sent, s.offset(url))

	res, text := s.patch(url, sent, string(content[sent:]))
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(content, stored), "the stored file differs from the one sent")
}

// A parallel upload arrives as partial uploads, which a last request joins by their URLs.
func TestMountedAnywhere(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		mount func(app *fiber.App, h fiber.Handler)
		path  string // where clients create uploads
		base  string // what upload URLs start with
	}{
		"use":              {func(app *fiber.App, h fiber.Handler) { app.Use("/files", h) }, "/files", "/files/"},
		"use, final slash": {func(app *fiber.App, h fiber.Handler) { app.Use("/files/", h) }, "/files/", "/files/"},
		"root":             {func(app *fiber.App, h fiber.Handler) { app.Use(h) }, "/", "/"},
		"wildcard":         {func(app *fiber.App, h fiber.Handler) { app.All("/files/*", h) }, "/files", "/files/"},
		"plus":             {func(app *fiber.App, h fiber.Handler) { app.Post("/files", h).All("/files/+", h) }, "/files", "/files/"},
		"group":            {func(app *fiber.App, h fiber.Handler) { app.Group("/api").Use("/files", h) }, "/api/files", "/api/files/"},
		"parameter":        {func(app *fiber.App, h fiber.Handler) { app.Use("/:team/files", h) }, "/blue/files", "/blue/files/"},
		"sub-app": {func(app *fiber.App, h fiber.Handler) {
			sub := fiber.New()
			sub.Use("/files", h)
			app.Use("/api", sub)
		}, "/api/files", "/api/files/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			app := newApp()
			test.mount(app, New(Config{Store: filestore.New(dir)}))
			s := listen(t, app)

			var parts []string
			for _, part := range []string{"hello ", "world"} {
				res, text := s.do(fiber.MethodPost, test.path, "", "Upload-Length", strconv.Itoa(len(part)), "Upload-Concat", "partial")
				require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
				url := res.Header.Get("Location")
				require.Equal(t, test.base+id(url), url)
				res, text = s.patch(url, 0, part)
				require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
				parts = append(parts, url)
			}

			// Clients may send full URLs or paths.
			res, text := s.do(fiber.MethodPost, test.path, "", "Upload-Concat", "final;http://"+s.addr+parts[0]+" "+parts[1])
			require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
			url := res.Header.Get("Location")
			stored, err := os.ReadFile(filepath.Join(dir, id(url)))
			require.NoError(t, err)
			require.Equal(t, "hello world", string(stored))

			res, _ = s.do(fiber.MethodHead, url, "")
			require.Equal(t, fiber.StatusOK, res.StatusCode)
			require.Equal(t, "final;"+parts[0]+" "+parts[1], strings.TrimSpace(res.Header.Get("Upload-Concat")))
		})
	}
}

// With UnescapePath the path arrives decoded, but clients need URLs.
func TestUnescapePath(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true, UnescapePath: true})
	app.Use("/:team/files", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)

	res, text := s.do(fiber.MethodPost, "/my%20team/files", "hello", "Upload-Length", "5", "Upload-Concat", "partial", "Content-Type", chunkType)
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	url := res.Header.Get("Location")
	require.Equal(t, "/my%20team/files/"+id(url), url)
	require.Equal(t, 5, s.offset(url))
	res, text = s.do(fiber.MethodPost, "/my%20team/files", "", "Upload-Concat", "final;"+url)
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
}

// An app may check who an upload belongs to by its path or its ID, so no other spelling may lead to it.
func TestUploadHasOneSpelling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", New(Config{Store: windowsStore{filestore.New(dir)}, OnCreate: func(c fiber.Ctx, upload *Upload) error {
		for _, id := range upload.PartialUploads {
			if !strings.HasPrefix(id, "bob/") {
				return fiber.ErrForbidden
			}
		}
		upload.ID = c.Get("X-ID")
		return nil
	}}))
	s := listen(t, app)
	for _, id := range []string{"ann/a", "bob/b"} {
		res, text := s.do(fiber.MethodPost, "/files", "hello", "X-ID", id, "Upload-Length", "5", "Upload-Concat", "partial", "Content-Type", chunkType)
		require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	}

	for _, path := range []string{"/files//ann/a", "/files/ann//a", "/files/ann/a/", "/files/bob/..\\ann/a", "/files/ann%2Fa", "/files/%2Fann/a"} {
		conn := s.dial()
		_, err := fmt.Fprintf(conn, "HEAD %s HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\n\r\n", path)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusNotFound, statusOf(t, conn), path)
	}
	for part, status := range map[string]int{
		"/files/bob/b":                     fiber.StatusCreated,
		"/files/ann/a":                     fiber.StatusForbidden,
		"/files/bob/../ann/a":              fiber.StatusNotFound,
		"/files/bob/b /files/bob/../ann/a": fiber.StatusNotFound,
		"/files/bob/./b":                   fiber.StatusNotFound,
		"/files/bob//b":                    fiber.StatusNotFound,
		"/files/bob/..\\ann/a":             fiber.StatusNotFound,
		"/files/bob/%2E%2E/ann/a":          fiber.StatusNotFound,
		"bob/b":                            fiber.StatusNotFound,
		"http://[/files/bob/b":             fiber.StatusNotFound,
	} {
		res, _ := s.do(fiber.MethodPost, "/files", "", "X-ID", "bob/all", "Upload-Concat", "final;"+part)
		require.Equal(t, status, res.StatusCode, part)
	}

	// An app may build the ID from a file name that the client sent.
	res, text := s.do(fiber.MethodPost, "/files", "", "X-ID", "bob/../ann/a", "Upload-Length", "9")
	require.Equal(t, fiber.StatusInternalServerError, res.StatusCode)
	require.Contains(t, text, "bob/../ann/a")
	require.Equal(t, 5, s.offset("/files/ann/a"))
}

// windowsStore finds files the way Windows does.
type windowsStore struct{ filestore.FileStore }

func (store windowsStore) UseIn(composer *handler.StoreComposer) {
	store.FileStore.UseIn(composer)
	composer.UseCore(store)
}

func (store windowsStore) GetUpload(ctx context.Context, id string) (handler.Upload, error) {
	return store.FileStore.GetUpload(ctx, strings.ReplaceAll(id, `\`, "/"))
}

// An app that checks a header with c.Get must see the line that tusd goes by.
func TestRepeatedHeader(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", func(c fiber.Ctx) error {
		if c.Get("Upload-Length") != "5" {
			return fiber.ErrForbidden
		}
		return c.Next()
	}, New(Config{Store: filestore.New(t.TempDir()), OnCreate: func(_ fiber.Ctx, upload *Upload) error {
		if upload.Size != 5 {
			return fiber.ErrTeapot
		}
		return nil
	}}))
	s := listen(t, app)

	for _, lines := range []string{"Upload-Length: 5\r\nUpload-Length: 6", "Upload-Length:\r\nUpload-Length: 5"} {
		conn := s.dial()
		_, err := conn.Write([]byte("POST /files HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\n" + lines + "\r\n\r\n"))
		require.NoError(t, err)
		require.Equal(t, fiber.StatusCreated, statusOf(t, conn), lines)
	}
}

func TestDownloadsGoToTheNextHandler(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir())}))
	app.Get("/files/:id", func(c fiber.Ctx) error { return c.SendString("the app's own download") })
	s := listen(t, app)
	url := s.create("/files", 5)
	res, text := s.patch(url, 0, "hello")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)

	res, text = s.do(fiber.MethodGet, url, "")
	require.Equal(t, fiber.StatusOK, res.StatusCode)
	require.Equal(t, "the app's own download", text)
	res, err := http.Head("http://" + s.addr + url)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, fiber.StatusOK, res.StatusCode)
	require.Equal(t, int64(len("the app's own download")), res.ContentLength)

	// tus lets a client send any method as a POST. tusd must not serve the file that way.
	res, text = s.do(fiber.MethodPost, url, "", "X-HTTP-Method-Override", fiber.MethodGet)
	require.Equal(t, fiber.StatusMethodNotAllowed, res.StatusCode)
	require.NotContains(t, text, "hello")
}

func TestNext(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", New(Config{
		Store: filestore.New(t.TempDir()),
		Next:  func(c fiber.Ctx) bool { return c.Get("X-Skip") != "" },
	}))
	app.Post("/files", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTeapot) })
	s := listen(t, app)

	res, _ := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "X-Skip", "1")
	require.Equal(t, fiber.StatusTeapot, res.StatusCode)
	s.create("/files", 5)
}

func TestMaxSize(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir()), MaxSize: 5}))
	s := listen(t, app)

	s.create("/files", 5)
	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "6")
	require.Equal(t, fiber.StatusRequestEntityTooLarge, res.StatusCode)
	require.Contains(t, text, "maximum size exceeded")

	// A part whose Content-Length is too long must not finish the upload.
	url := s.create("/files", 5)
	res, _ = s.patch(url, 0, "123456")
	require.Equal(t, fiber.StatusRequestEntityTooLarge, res.StatusCode)
	require.Zero(t, s.offset(url))

	// A client that leaves the size open must not get past the limit either.
	res, text = s.do(fiber.MethodPost, "/files", "", "Upload-Defer-Length", "1")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	res, _ = s.patch(res.Header.Get("Location"), 0, "123456")
	require.Equal(t, fiber.StatusRequestEntityTooLarge, res.StatusCode)
}

// tusd allows every origin unless it is told not to, which would overrule the app's own cors.
func TestCorsIsLeftToTheApp(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir())}))
	app.Use("/shared", cors.New(cors.Config{
		AllowOrigins:  []string{"https://app.example.com"},
		ExposeHeaders: []string{"Location"},
	}), New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)

	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "Origin", "https://other.example.com")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	require.NotContains(t, res.Header, "Access-Control-Allow-Origin")

	res, text = s.do(fiber.MethodPost, "/shared", "", "Upload-Length", "5", "Origin", "https://app.example.com")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	require.Equal(t, []string{"https://app.example.com"}, res.Header.Values("Access-Control-Allow-Origin"))
	require.Equal(t, []string{"Location"}, res.Header.Values("Access-Control-Expose-Headers"))
}

// Without streaming, an upload only fails once a file is larger than BodyLimit, so refuse every request.
func TestStreamRequestBodyIsRequired(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)

	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5")
	require.Equal(t, fiber.StatusInternalServerError, res.StatusCode)
	require.Contains(t, text, "StreamRequestBody")
}

func TestStoreIsRequired(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "resumable: Store is required", func() { New(Config{}) })
}

// The default locker does not see the locks of the other prefork processes.
func TestPreforkNeedsLocker(t *testing.T) {
	t.Setenv("FASTHTTP_PREFORK_CHILD", "1")
	require.True(t, fiber.IsChild())
	store := filestore.New(t.TempDir())
	require.Panics(t, func() { New(Config{Store: store}) })
	require.NotPanics(t, func() { New(Config{Store: store, Locker: filelocker.New(t.TempDir())}) })
}

func TestOnCreate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", func(c fiber.Ctx) error {
		c.Locals("user", "ann")
		return c.Next()
	}, New(Config{Store: filestore.New(dir), OnCreate: func(c fiber.Ctx, upload *Upload) error {
		if upload.Size > 5 || upload.MetaData["filename"] != "a.txt" {
			return fiber.NewError(fiber.StatusUnprocessableEntity, "only a.txt, please")
		}
		upload.ID = c.Locals("user").(string) + "/first"
		upload.MetaData = map[string]string{"owner": c.Locals("user").(string)}
		upload.Storage = map[string]string{"Path": "elsewhere"} // as filestore defines it
		return nil
	}}))
	s := listen(t, app)

	const metadata = "filename YS50eHQ=" // a.txt
	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "6", "Upload-Metadata", metadata)
	require.Equal(t, fiber.StatusUnprocessableEntity, res.StatusCode)
	require.Equal(t, "only a.txt, please", text)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)

	res, text = s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "Upload-Metadata", metadata)
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	url := "/files/ann/first"
	require.Equal(t, url, res.Header.Get("Location"))
	res, _ = s.do(fiber.MethodHead, url, "")
	require.Equal(t, fiber.StatusOK, res.StatusCode)
	require.Equal(t, "owner YW5u", res.Header.Get("Upload-Metadata"))
	require.FileExists(t, filepath.Join(dir, "elsewhere"))
}

func TestOnCreateCanDropTheMetadata(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir()), OnCreate: func(_ fiber.Ctx, upload *Upload) error {
		upload.MetaData = nil
		return nil
	}}))
	s := listen(t, app)

	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "Upload-Metadata", "filename YS50eHQ=")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	res, _ = s.do(fiber.MethodHead, res.Header.Get("Location"), "")
	require.Empty(t, res.Header.Get("Upload-Metadata"))
}

func TestOnFinish(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var finished []string
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir), OnFinish: func(c fiber.Ctx, upload Upload) error {
		stored, err := os.ReadFile(upload.Storage["Path"])
		finished = append(finished, c.Get("X-User")+" "+upload.ID+" "+string(stored))
		c.Set("X-Download", "/downloads/"+upload.ID)
		return err
	}}))
	s := listen(t, app)

	url := s.create("/files", 11)
	_, _ = s.patch(url, 0, "hello ")
	require.Empty(t, finished)
	res, text := s.do(fiber.MethodPatch, url, "world", "Content-Type", chunkType, "Upload-Offset", "6", "X-User", "ann")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
	require.Equal(t, []string{"ann " + id(url) + " hello world"}, finished)
	require.Equal(t, "/downloads/"+id(url), res.Header.Get("X-Download"))

	// The parts of a parallel upload are not files of their own.
	finished = nil
	var parts []string
	for _, part := range []string{"hello ", "world"} {
		res, text = s.do(fiber.MethodPost, "/files", part, "Upload-Length", strconv.Itoa(len(part)), "Upload-Concat", "partial", "Content-Type", chunkType)
		require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
		parts = append(parts, res.Header.Get("Location"))
	}
	require.Empty(t, finished)
	res, text = s.do(fiber.MethodPost, "/files", "", "Upload-Concat", "final;"+strings.Join(parts, " "), "X-User", "bob")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	require.Equal(t, []string{"bob " + id(res.Header.Get("Location")) + " hello world"}, finished)
}

// tusd finishes an upload without content once for being joined and once for being empty.
func TestOnFinishRunsOnceForEmptyParts(t *testing.T) {
	t.Parallel()
	var finished []string
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir()), OnFinish: func(_ fiber.Ctx, upload Upload) error {
		finished = append(finished, upload.ID)
		return nil
	}}))
	s := listen(t, app)

	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "0", "Upload-Concat", "partial")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	res, text = s.do(fiber.MethodPost, "/files", "", "Upload-Concat", "final;"+res.Header.Get("Location"))
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	require.Equal(t, []string{id(res.Header.Get("Location"))}, finished)
}

// tusd puts the reason for a failure in the response. In Fiber, that is up to the app's ErrorHandler.
func TestErrorsGoToTheErrorHandler(t *testing.T) {
	t.Parallel()
	errScan := errors.New("scanner is down")
	dir := t.TempDir()
	var got error
	app := fiber.New(fiber.Config{StreamRequestBody: true, ErrorHandler: func(c fiber.Ctx, err error) error {
		got = err
		return c.Status(fiber.StatusBadGateway).SendString("try again later")
	}})
	app.Use("/files", New(Config{Store: filestore.New(dir), OnFinish: func(fiber.Ctx, Upload) error { return errScan }}))
	s := listen(t, app)
	url := s.create("/files", 5)

	res, text := s.patch(url, 0, "hello")
	require.Equal(t, fiber.StatusBadGateway, res.StatusCode)
	require.Equal(t, "try again later", text)
	require.Equal(t, "1.0.0", res.Header.Get("Tus-Resumable"))
	require.Equal(t, errScan, got)
	got = nil
	res, _ = s.do(fiber.MethodPost, "/files", "", "Upload-Concat", "final;"+url)
	require.Equal(t, fiber.StatusBadGateway, res.StatusCode)
	require.Equal(t, errScan, got)

	// tusd itself answers a client's mistakes.
	got = nil
	res, _ = s.patch(url, 3, "lo")
	require.Equal(t, fiber.StatusConflict, res.StatusCode)
	require.NoError(t, got)

	// The store failed.
	require.NoError(t, os.WriteFile(filepath.Join(dir, id(url)+".info"), []byte("damaged"), 0o600))
	for _, method := range []string{fiber.MethodHead, fiber.MethodPatch} {
		got = nil
		res, _ = s.do(method, url, "", "Content-Type", chunkType, "Upload-Offset", "5")
		require.Equal(t, fiber.StatusBadGateway, res.StatusCode, method)
		require.ErrorContains(t, got, "invalid character 'd'", method)
	}
}

// tusd logs every request to stderr unless it is told not to.
func TestNothingIsLogged(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)
	url := s.create("/files", 5)
	res, _ := s.patch(url, 3, "lo")
	require.Equal(t, fiber.StatusConflict, res.StatusCode)
	require.Empty(t, out.String())
}

// tusd starts goroutines that wait for the end of the request's context, even if a hook panics.
func TestNoGoroutinesStayBehind(t *testing.T) {
	app := newApp()
	app.Use(recover.New())
	app.Use("/files", newMiddleware(Config{Store: filestore.New(t.TempDir()), OnCreate: func(c fiber.Ctx, _ *Upload) error {
		if c.Get("X-Panic") != "" {
			panic("hook")
		}
		return nil
	}}, handler.Config{GracefulRequestCompletionTimeout: time.Millisecond}))
	s := listen(t, app)
	url := s.create("/files", 5)

	before := runtime.NumGoroutine()
	for range 50 {
		s.offset(url)
		res, _ := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "X-Panic", "1")
		require.Equal(t, fiber.StatusInternalServerError, res.StatusCode)
	}
	require.Eventually(t, func() bool { return runtime.NumGoroutine() < before+10 }, 5*time.Second, 10*time.Millisecond)
}

// The server notices a broken connection long after the client does, so the old request
// still holds the upload when the client is back.
func TestReconnectInterruptsStuckRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir)}))
	s := listen(t, app)
	url := s.create("/files", 2*stalled)
	conn := s.open(url, 0, 2*stalled, make([]byte, stalled))
	waitForSize(t, filepath.Join(dir, id(url)), stalled)

	start := time.Now()
	require.Equal(t, stalled, s.offset(url))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, fiber.StatusBadRequest, statusOf(t, conn))
}

func TestStalledRequestEnds(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", newMiddleware(Config{Store: filestore.New(t.TempDir())}, handler.Config{NetworkTimeout: 200 * time.Millisecond}))
	s := listen(t, app)
	url := s.create("/files", 2*stalled)
	conn := s.open(url, 0, 2*stalled, make([]byte, stalled))

	require.Equal(t, fiber.StatusInternalServerError, statusOf(t, conn))
	require.Equal(t, stalled, s.offset(url))
}

// tusd limits the time for sending an answer, but starts counting before OnFinish runs or parts are joined.
func TestSlowOnFinishIsAnswered(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", newMiddleware(Config{Store: filestore.New(t.TempDir()), OnFinish: func(fiber.Ctx, Upload) error {
		time.Sleep(200 * time.Millisecond)
		return nil
	}}, handler.Config{NetworkTimeout: 50 * time.Millisecond}))
	s := listen(t, app)

	res, text := s.patch(s.create("/files", 5), 0, "hello")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
}

// ReadTimeout is for the whole request, which an upload easily exceeds.
func TestUploadOutlivesReadTimeout(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true, ReadTimeout: 200 * time.Millisecond, IdleTimeout: time.Minute})
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)
	url := s.create("/files", 4*stalled)

	conn := s.open(url, 0, 4*stalled, make([]byte, stalled))
	for range 3 {
		time.Sleep(100 * time.Millisecond)
		_, err := conn.Write(make([]byte, stalled))
		require.NoError(t, err)
	}
	require.Equal(t, fiber.StatusNoContent, statusOf(t, conn))
}

// tusd moves the connection's deadline, which must not cut off a later request on that connection.
func TestDeadlinesEndWithTheRequest(t *testing.T) {
	t.Parallel()
	const timeout = 50 * time.Millisecond
	store := &lateStore{FileStore: filestore.New(t.TempDir())}
	app := newApp()
	app.Use("/files", newMiddleware(Config{Store: store}, handler.Config{NetworkTimeout: timeout}))
	app.Post("/next", func(c fiber.Ctx) error {
		// tusd does this if another request wants the upload just when this one ends.
		_ = exchangeOf(store.ctx).SetReadDeadline(time.Now())
		n, err := io.Copy(io.Discard, c.Request().BodyStream())
		return c.SendString(fmt.Sprint(n, err))
	})
	s := listen(t, app)
	conn := s.dial()
	r := bufio.NewReader(conn)

	_, err := conn.Write([]byte("POST /files HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\nUpload-Length: 5\r\nContent-Length: 0\r\n\r\n"))
	require.NoError(t, err)
	res, err := http.ReadResponse(r, nil)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusCreated, res.StatusCode)

	time.Sleep(2 * timeout)
	_, err = fmt.Fprintf(conn, "POST /next HTTP/1.1\r\nHost: a\r\nContent-Length: %d\r\n\r\n%s", bodyLimit, make([]byte, bodyLimit))
	require.NoError(t, err)
	res, err = http.ReadResponse(r, nil)
	require.NoError(t, err)
	text, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprint(bodyLimit, nil), string(text))
}

func TestShutdownInterruptsUploads(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir)}))
	s := listen(t, app)
	url := s.create("/files", 2*stalled)
	conn := s.open(url, 0, 2*stalled, make([]byte, stalled))
	waitForSize(t, filepath.Join(dir, id(url)), stalled)

	start := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, fiber.StatusServiceUnavailable, statusOf(t, conn))

	// The next process picks the upload up where it stopped.
	app = newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir)}))
	s = listen(t, app)
	require.Equal(t, stalled, s.offset("/files/"+id(url)))
}

// A shutdown may start before tusd reads the body, such as during OnCreate. Another handler stands in for tusd,
// because 2.10.4 has a data race when it interrupts a request that early: https://github.com/tus/tusd/issues/1407
func TestShutdownBeforeTheBodyIsRead(t *testing.T) {
	t.Parallel()
	running := make(chan struct{})
	app := newApp()
	app.Patch("/files/1", func(c fiber.Ctx) error {
		return serve(c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(running)
			<-r.Context().Done()
			n, err := r.Body.Read(make([]byte, 1))
			_, _ = fmt.Fprint(w, n, err)
		}), "/files/", "1")
	})
	s := listen(t, app)
	conn := s.open("/files/1", 0, 2*stalled, make([]byte, stalled))
	<-running
	require.NoError(t, app.ShutdownWithTimeout(5*time.Second))

	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	text, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprint(0, handler.ErrServerShutdown), string(text))
}

// Fiber runs middleware again for a request the server refused, and then answers it with the error.
func TestRefusedRequestCreatesNoUpload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(dir)}))
	s := listen(t, app)
	conn := s.dial()

	_, err := conn.Write([]byte("POST /files HTTP/1.1\r\nHost: not valid\r\nTus-Resumable: 1.0.0\r\nUpload-Length: 5\r\n\r\n"))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusBadRequest, statusOf(t, conn))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// Fiber and fasthttp reuse the memory of a finished request, which a store written for net/http does not expect.
func TestStoreMayKeepWhatItWasGiven(t *testing.T) {
	t.Parallel()
	store := &lateStore{FileStore: filestore.New(t.TempDir())}
	app := newApp()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace 1"))
		return c.Next()
	})
	app.Use("/files", New(Config{Store: store}))
	s := listen(t, app)
	res, text := s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "Upload-Metadata", "filename YS50eHQ=")
	require.Equal(t, fiber.StatusCreated, res.StatusCode, text)
	require.Equal(t, "trace 1", store.ctx.Value(traceKey{}))
	url := res.Header.Get("Location")

	res, text = s.patch(url, 0, "hello")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
	require.Equal(t, "0", res.Header.Get("Upload-Offset"))
	<-store.read
	n, err := store.body.Read(make([]byte, 5))
	require.Zero(t, n)
	require.Equal(t, io.EOF, err)

	kept := store.info.MetaData
	for range 10 {
		s.do(fiber.MethodPost, "/files", "", "Upload-Length", "5", "Upload-Metadata", "xxxxxxxx eHh4eHg=")
	}
	require.Equal(t, handler.MetaData{"filename": "a.txt"}, kept)
}

type traceKey struct{}

// lateStore does not read the body in time, and keeps what it was given.
type lateStore struct {
	filestore.FileStore
	ctx  context.Context
	info handler.FileInfo
	body io.Reader
	read chan struct{} // closed after a first read of body
}

func (store *lateStore) UseIn(composer *handler.StoreComposer) { composer.UseCore(store) }

func (store *lateStore) NewUpload(ctx context.Context, info handler.FileInfo) (handler.Upload, error) {
	store.ctx, store.info = ctx, info
	return store.FileStore.NewUpload(ctx, info)
}

func (store *lateStore) GetUpload(ctx context.Context, id string) (handler.Upload, error) {
	upload, err := store.FileStore.GetUpload(ctx, id)
	return lateUpload{upload, store}, err
}

type lateUpload struct {
	handler.Upload
	store *lateStore
}

func (upload lateUpload) WriteChunk(ctx context.Context, _ int64, body io.Reader) (int64, error) {
	upload.store.body, upload.store.read = body, make(chan struct{})
	go func() {
		defer close(upload.store.read)
		_ = exchangeOf(ctx).SetReadDeadline(time.Time{})
		_, _ = body.Read(make([]byte, 1)) // a store may return while it still reads
	}()
	return 0, nil
}

func TestBodyReadByAnEarlierHandler(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(c fiber.Ctx){
		"fiber":    func(c fiber.Ctx) { _ = c.Body() },
		"fasthttp": func(c fiber.Ctx) { _ = c.Request().Body() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			app := fiber.New(fiber.Config{StreamRequestBody: true, ReadTimeout: 200 * time.Millisecond, IdleTimeout: time.Minute})
			app.Use("/files", func(c fiber.Ctx) error {
				read(c)
				return c.Next()
			}, New(Config{Store: filestore.New(dir)}))
			s := listen(t, app)
			url := s.create("/files", 2*stalled)
			stored := func() string {
				content, err := os.ReadFile(filepath.Join(dir, id(url)))
				require.NoError(t, err)
				return string(content)
			}

			// The handler cannot read it all, and fasthttp puts the text of the error in its place.
			conn := s.open(url, 0, 2*stalled, make([]byte, stalled))
			require.Equal(t, fiber.StatusInternalServerError, statusOf(t, conn))
			require.Empty(t, stored())

			res, text := s.patch(url, 0, "hello")
			require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
			require.Equal(t, "hello", stored())

			// Without a length, the middleware cannot tell whether the handler got all of it.
			res, _ = s.patchChunked(url, 5, " world")
			require.Equal(t, fiber.StatusInternalServerError, res.StatusCode)
			require.Equal(t, "hello", stored())
		})
	}
}

func TestChunkedBody(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)
	url := s.create("/files", 5)

	res, text := s.patchChunked(url, 0, "hello")
	require.Equal(t, fiber.StatusNoContent, res.StatusCode, text)
	require.Equal(t, 5, s.offset(url))
}

// statusOf reads the start of the response to a request on a connection of its own.
func statusOf(t *testing.T, conn net.Conn) int {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	return res.StatusCode
}

// waitForSize waits until the server has stored size bytes, without asking it.
//
// It reads the file because the race detector takes that for synchronization with the upload. tusd 2.10.4
// has none when it interrupts one: https://github.com/tus/tusd/issues/1407
func waitForSize(t *testing.T, path string, size int) {
	t.Helper()
	require.Eventually(t, func() bool {
		content, err := os.ReadFile(path)
		return err == nil && len(content) == size
	}, 5*time.Second, time.Millisecond)
}
