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
	metadata  = "filename YS50eHQ=" // a.txt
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

// listen runs app on a free port. If there are handlers, it mounts them at /files first.
func listen(t *testing.T, app *fiber.App, handlers ...any) server {
	t.Helper()
	if len(handlers) > 0 {
		app.Use(append([]any{"/files"}, handlers...)...)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = app.ShutdownWithTimeout(time.Second) })
	return server{t: t, addr: ln.Addr().String()}
}

// do sends a tus request and checks the status of the answer. headers are names, each followed by its value.
func (s server) do(status int, method, url, body string, headers ...string) (http.Header, string) {
	s.t.Helper()
	return s.send(status, method, url, strings.NewReader(body), headers...)
}

func (s server) send(status int, method, url string, body io.Reader, headers ...string) (http.Header, string) {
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
	require.Equal(s.t, status, res.StatusCode, "%s %s %q: %s", method, url, headers, text)
	return res.Header, string(text)
}

// create starts an upload of size bytes below path and returns its URL.
func (s server) create(path string, size int, headers ...string) string {
	s.t.Helper()
	header, _ := s.do(fiber.StatusCreated, fiber.MethodPost, path, "", append(headers, "Upload-Length", strconv.Itoa(size))...)
	return header.Get("Location")
}

// patch sends the next part of an upload.
func (s server) patch(status int, url string, offset int, body string, headers ...string) (http.Header, string) {
	s.t.Helper()
	return s.do(status, fiber.MethodPatch, url, body, append(headers, "Content-Type", chunkType, "Upload-Offset", strconv.Itoa(offset))...)
}

// patchChunked is patch for a client that does not say how long the part is.
func (s server) patchChunked(status int, url string, offset int, body string) {
	s.t.Helper()
	s.send(status, fiber.MethodPatch, url, io.MultiReader(strings.NewReader(body)), "Content-Type", chunkType, "Upload-Offset", strconv.Itoa(offset))
}

func (s server) offset(url string) int {
	s.t.Helper()
	header, _ := s.do(fiber.StatusOK, fiber.MethodHead, url, "")
	offset, err := strconv.Atoi(header.Get("Upload-Offset"))
	require.NoError(s.t, err)
	return offset
}

// raw sends a request on a connection of its own, for what http.Client cannot do.
func (s server) raw(format string, args ...any) net.Conn {
	s.t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	require.NoError(s.t, err)
	s.t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, format, args...)
	require.NoError(s.t, err)
	return conn
}

// open sends the head of a PATCH of size bytes and the start of its body.
func (s server) open(url string, size int, start []byte) net.Conn {
	s.t.Helper()
	return s.raw("PATCH %s HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\nContent-Type: %s\r\nUpload-Offset: 0\r\nContent-Length: %d\r\n\r\n%s",
		url, chunkType, size, start)
}

// stall sends half of a new upload and waits until it is in dir.
func (s server) stall(dir string) (url string, conn net.Conn) {
	s.t.Helper()
	url = s.create("/files", 2*stalled)
	conn = s.open(url, 2*stalled, make([]byte, stalled))
	waitForSize(s.t, dir, url, stalled)
	return url, conn
}

func id(url string) string { return url[strings.LastIndexByte(url, '/')+1:] }

// stored returns what filestore has of an upload.
func stored(t *testing.T, dir, url string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, id(url)))
	require.NoError(t, err)
	return string(content)
}

func TestUpload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := listen(t, newApp(), New(Config{Store: filestore.New(dir)}))

	url := s.create("/files", 11)
	header, _ := s.patch(fiber.StatusNoContent, url, 0, "hello ")
	require.Equal(t, "6", header.Get("Upload-Offset"))
	require.Equal(t, 6, s.offset(url))
	s.patch(fiber.StatusNoContent, url, 6, "world")
	require.Equal(t, "hello world", stored(t, dir, url))

	s.do(fiber.StatusNoContent, fiber.MethodDelete, url, "")
	s.do(fiber.StatusNotFound, fiber.MethodHead, url, "")
}

func TestUploadContinuesAfterDroppedConnection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := listen(t, newApp(), New(Config{Store: filestore.New(dir)}))

	const sent = 3 * bodyLimit
	content := make([]byte, 5*bodyLimit)
	_, _ = rand.NewChaCha8([32]byte{}).Read(content)

	url := s.create("/files", len(content))
	conn := s.open(url, len(content), content[:sent])
	waitForSize(t, dir, url, sent)
	require.NoError(t, conn.Close())
	require.Equal(t, sent, s.offset(url))

	s.patch(fiber.StatusNoContent, url, sent, string(content[sent:]))
	require.True(t, stored(t, dir, url) == string(content), "the stored file differs from the one sent")
}

func TestMountedAnywhere(t *testing.T) {
	testMounts(t, fiber.Config{StreamRequestBody: true})
}

// With UnescapePath the path arrives decoded, but clients need URLs.
func TestUnescapePath(t *testing.T) {
	testMounts(t, fiber.Config{StreamRequestBody: true, UnescapePath: true})
}

// testMounts sends a parallel upload to every kind of mount. It arrives as partial uploads,
// which a last request joins by their URLs.
func testMounts(t *testing.T, config fiber.Config) {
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
		"parameter":        {func(app *fiber.App, h fiber.Handler) { app.Use("/:team/files", h) }, "/my%20team/files", "/my%20team/files/"},
		"optional":         {func(app *fiber.App, h fiber.Handler) { app.Use("/files/:team?", h) }, "/files/red", "/files/red/"},
		"sub-app": {func(app *fiber.App, h fiber.Handler) {
			sub := fiber.New()
			sub.Use("/files", h)
			app.Use("/api", sub)
		}, "/api/files", "/api/files/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			app := fiber.New(config)
			test.mount(app, New(Config{Store: filestore.New(dir)}))
			s := listen(t, app)

			var parts []string
			for _, part := range []string{"hello ", "world"} {
				url := s.create(test.path, len(part), "Upload-Concat", "partial")
				require.Equal(t, test.base+id(url), url)
				s.patch(fiber.StatusNoContent, url, 0, part)
				parts = append(parts, url)
			}

			// Clients may send full URLs or paths.
			header, _ := s.do(fiber.StatusCreated, fiber.MethodPost, test.path, "", "Upload-Concat", "final;http://"+s.addr+parts[0]+" "+parts[1])
			url := header.Get("Location")
			require.Equal(t, "hello world", stored(t, dir, url))
			header, _ = s.do(fiber.StatusOK, fiber.MethodHead, url, "")
			require.Equal(t, "final;"+parts[0]+" "+parts[1], strings.TrimSpace(header.Get("Upload-Concat")))
		})
	}
}

// At /files/<id>, the ID would pass for a team, and nobody could continue the upload.
func TestOptionalParameterIsNeeded(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/files/:team?", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)

	_, text := s.do(fiber.StatusInternalServerError, fiber.MethodPost, "/files", "", "Upload-Length", "5")
	require.Contains(t, text, "optional")
}

// An app may check who an upload belongs to by its path or its ID, so no other spelling may lead to it.
func TestUploadHasOneSpelling(t *testing.T) {
	t.Parallel()
	s := listen(t, newApp(), New(Config{Store: windowsStore{filestore.New(t.TempDir())}, OnCreate: func(c fiber.Ctx, upload *Upload) error {
		for _, id := range upload.PartialUploads {
			if !strings.HasPrefix(id, "bob/") {
				return fiber.ErrForbidden
			}
		}
		upload.ID = c.Get("X-ID")
		return nil
	}}))
	for _, id := range []string{"ann/a", "bob/b"} {
		s.do(fiber.StatusCreated, fiber.MethodPost, "/files", "hello", "X-ID", id, "Upload-Length", "5", "Upload-Concat", "partial", "Content-Type", chunkType)
	}

	for _, path := range []string{"/files//ann/a", "/files/ann//a", "/files/ann/a/", "/files/bob/..\\ann/a", "/files/ann%2Fa", "/files/%2Fann/a"} {
		conn := s.raw("HEAD %s HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\n\r\n", path)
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
		s.do(status, fiber.MethodPost, "/files", "", "X-ID", "bob/all", "Upload-Concat", "final;"+part)
	}

	// An app may build the ID from a file name that the client sent.
	_, text := s.do(fiber.StatusInternalServerError, fiber.MethodPost, "/files", "", "X-ID", "bob/../ann/a", "Upload-Length", "9")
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
	s := listen(t, newApp(), func(c fiber.Ctx) error {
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

	for _, lines := range []string{"Upload-Length: 5\r\nUpload-Length: 6", "Upload-Length:\r\nUpload-Length: 5"} {
		conn := s.raw("POST /files HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\n%s\r\n\r\n", lines)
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
	s.patch(fiber.StatusNoContent, url, 0, "hello")

	_, text := s.do(fiber.StatusOK, fiber.MethodGet, url, "")
	require.Equal(t, "the app's own download", text)
	res, err := http.Head("http://" + s.addr + url)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, fiber.StatusOK, res.StatusCode)
	require.Equal(t, int64(len("the app's own download")), res.ContentLength)

	// tus lets a client send any method as a POST. tusd must not serve the file that way.
	_, text = s.do(fiber.StatusMethodNotAllowed, fiber.MethodPost, url, "", "X-HTTP-Method-Override", fiber.MethodGet)
	require.NotContains(t, text, "hello")
}

// RFC 9110, section 8.6: Content-Length must be what a GET would send, and GET is up to the app.
func TestHeadHasNoContentLength(t *testing.T) {
	t.Parallel()
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir())}))

	header, _ := s.do(fiber.StatusOK, fiber.MethodHead, s.create("/files", 5), "")
	require.Equal(t, "5", header.Get("Upload-Length"))
	require.NotContains(t, header, "Content-Length")
	header, _ = s.do(fiber.StatusMethodNotAllowed, fiber.MethodHead, "/files", "")
	require.NotContains(t, header, "Content-Length")
}

// RFC 9110, section 15.5.6: Allow lists the methods that the resource supports.
func TestAllowNamesOnlySupportedMethods(t *testing.T) {
	t.Parallel()
	store := filestore.New(t.TempDir())
	app := newApp()
	app.Use("/keep", New(Config{Store: &lateStore{FileStore: store}})) // cannot delete
	s := listen(t, app, New(Config{Store: store}))

	header, _ := s.do(fiber.StatusMethodNotAllowed, fiber.MethodPut, s.create("/files", 5), "")
	require.Equal(t, "HEAD, PATCH, DELETE", header.Get("Allow"))
	header, _ = s.do(fiber.StatusMethodNotAllowed, fiber.MethodDelete, s.create("/keep", 5), "")
	require.Equal(t, "HEAD, PATCH", header.Get("Allow"))
	header, _ = s.do(fiber.StatusMethodNotAllowed, fiber.MethodPut, "/files", "")
	require.Equal(t, "POST", header.Get("Allow"))
}

// RFC 9110, section 10.2.2: Location is a URI reference, even if the client sent a path that is not one.
func TestLocationIsAURIReference(t *testing.T) {
	t.Parallel()
	app := newApp()
	app.Use("/:team?/files", New(Config{Store: filestore.New(t.TempDir())}))
	s := listen(t, app)
	create := func(path string) *http.Response {
		conn := s.raw("POST %s HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\nUpload-Length: 5\r\nUpload-Concat: partial\r\nContent-Length: 0\r\n\r\n", path)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		return res
	}

	for team, want := range map[string]string{
		"m\u00fcller": "m%C3%BCller",
		"a|[b]%2Fc":   "a%7C%5Bb%5D%2Fc",
		"100%":        "100%25",
		"a;b=1,c@d":   "a;b=1,c@d",
	} {
		url := create("/" + team + "/files").Header.Get("Location")
		require.Equal(t, "/"+want+"/files/"+id(url), url)
		s.patch(fiber.StatusNoContent, url, 0, "hello")
		s.do(fiber.StatusCreated, fiber.MethodPost, "/"+want+"/files", "", "Upload-Concat", "final;"+url)
	}

	// A client would take //files/<id> for an upload on the host "files".
	require.Equal(t, fiber.StatusInternalServerError, create("//files").StatusCode)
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

	s.do(fiber.StatusTeapot, fiber.MethodPost, "/files", "", "Upload-Length", "5", "X-Skip", "1")
	s.create("/files", 5)
}

func TestMaxSize(t *testing.T) {
	t.Parallel()
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir()), MaxSize: 5}))

	_, text := s.do(fiber.StatusRequestEntityTooLarge, fiber.MethodPost, "/files", "", "Upload-Length", "6")
	require.Contains(t, text, "maximum size exceeded")

	// A part whose Content-Length is too long must not finish the upload.
	url := s.create("/files", 5)
	s.patch(fiber.StatusRequestEntityTooLarge, url, 0, "123456")
	require.Zero(t, s.offset(url))

	// A client that leaves the size open must not get past the limit either.
	header, _ := s.do(fiber.StatusCreated, fiber.MethodPost, "/files", "", "Upload-Defer-Length", "1")
	s.patch(fiber.StatusRequestEntityTooLarge, header.Get("Location"), 0, "123456")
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

	header, _ := s.do(fiber.StatusCreated, fiber.MethodPost, "/files", "", "Upload-Length", "5", "Origin", "https://other.example.com")
	require.NotContains(t, header, "Access-Control-Allow-Origin")

	header, _ = s.do(fiber.StatusCreated, fiber.MethodPost, "/shared", "", "Upload-Length", "5", "Origin", "https://app.example.com")
	require.Equal(t, []string{"https://app.example.com"}, header.Values("Access-Control-Allow-Origin"))
	require.Equal(t, []string{"Location"}, header.Values("Access-Control-Expose-Headers"))
}

// Without streaming, an upload only fails once a file is larger than BodyLimit, so refuse every request.
func TestStreamRequestBodyIsRequired(t *testing.T) {
	t.Parallel()
	s := listen(t, fiber.New(), New(Config{Store: filestore.New(t.TempDir())}))

	_, text := s.do(fiber.StatusInternalServerError, fiber.MethodPost, "/files", "", "Upload-Length", "5")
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
	s := listen(t, newApp(), func(c fiber.Ctx) error {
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

	_, text := s.do(fiber.StatusUnprocessableEntity, fiber.MethodPost, "/files", "", "Upload-Length", "6", "Upload-Metadata", metadata)
	require.Equal(t, "only a.txt, please", text)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)

	url := s.create("/files", 5, "Upload-Metadata", metadata)
	require.Equal(t, "/files/ann/first", url)
	header, _ := s.do(fiber.StatusOK, fiber.MethodHead, url, "")
	require.Equal(t, "owner YW5u", header.Get("Upload-Metadata"))
	require.FileExists(t, filepath.Join(dir, "elsewhere"))
}

func TestOnCreateCanDropTheMetadata(t *testing.T) {
	t.Parallel()
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir()), OnCreate: func(_ fiber.Ctx, upload *Upload) error {
		upload.MetaData = nil
		return nil
	}}))

	url := s.create("/files", 5, "Upload-Metadata", metadata)
	header, _ := s.do(fiber.StatusOK, fiber.MethodHead, url, "")
	require.Empty(t, header.Get("Upload-Metadata"))
}

func TestOnFinish(t *testing.T) {
	t.Parallel()
	var finished []string
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir()), OnFinish: func(c fiber.Ctx, upload Upload) error {
		content, err := os.ReadFile(upload.Storage["Path"])
		finished = append(finished, c.Get("X-User")+" "+upload.ID+" "+string(content))
		c.Set("X-Download", "/downloads/"+upload.ID)
		return err
	}}))

	url := s.create("/files", 11)
	s.patch(fiber.StatusNoContent, url, 0, "hello ")
	require.Empty(t, finished)
	header, _ := s.patch(fiber.StatusNoContent, url, 6, "world", "X-User", "ann")
	require.Equal(t, []string{"ann " + id(url) + " hello world"}, finished)
	require.Equal(t, "/downloads/"+id(url), header.Get("X-Download"))

	// The parts of a parallel upload are not files of their own.
	finished = nil
	var parts []string
	for _, part := range []string{"hello ", "world"} {
		header, _ = s.do(fiber.StatusCreated, fiber.MethodPost, "/files", part, "Upload-Length", strconv.Itoa(len(part)), "Upload-Concat", "partial", "Content-Type", chunkType)
		parts = append(parts, header.Get("Location"))
	}
	require.Empty(t, finished)
	header, _ = s.do(fiber.StatusCreated, fiber.MethodPost, "/files", "", "Upload-Concat", "final;"+strings.Join(parts, " "), "X-User", "bob")
	require.Equal(t, []string{"bob " + id(header.Get("Location")) + " hello world"}, finished)
}

// tusd finishes an upload without content once for being joined and once for being empty.
func TestOnFinishRunsOnceForEmptyParts(t *testing.T) {
	t.Parallel()
	var finished []string
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir()), OnFinish: func(_ fiber.Ctx, upload Upload) error {
		finished = append(finished, upload.ID)
		return nil
	}}))

	part := s.create("/files", 0, "Upload-Concat", "partial")
	header, _ := s.do(fiber.StatusCreated, fiber.MethodPost, "/files", "", "Upload-Concat", "final;"+part)
	require.Equal(t, []string{id(header.Get("Location"))}, finished)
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
	s := listen(t, app, New(Config{Store: filestore.New(dir), OnFinish: func(fiber.Ctx, Upload) error { return errScan }}))
	url := s.create("/files", 5)

	header, text := s.patch(fiber.StatusBadGateway, url, 0, "hello")
	require.Equal(t, "try again later", text)
	require.Equal(t, "1.0.0", header.Get("Tus-Resumable"))
	require.Equal(t, errScan, got)
	got = nil
	s.do(fiber.StatusBadGateway, fiber.MethodPost, "/files", "", "Upload-Concat", "final;"+url)
	require.Equal(t, errScan, got)

	// tusd itself answers a client's mistakes.
	got = nil
	s.patch(fiber.StatusConflict, url, 3, "lo")
	require.NoError(t, got)

	// The store failed.
	require.NoError(t, os.WriteFile(filepath.Join(dir, id(url)+".info"), []byte("damaged"), 0o600))
	for _, method := range []string{fiber.MethodHead, fiber.MethodPatch} {
		got = nil
		s.do(fiber.StatusBadGateway, method, url, "", "Content-Type", chunkType, "Upload-Offset", "5")
		require.ErrorContains(t, got, "invalid character 'd'", method)
	}
}

// tusd logs every request to stderr unless it is told not to.
func TestNothingIsLogged(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir())}))

	s.patch(fiber.StatusConflict, s.create("/files", 5), 3, "lo")
	require.Empty(t, out.String())
}

// tusd starts goroutines that wait for the end of the request's context, even if a hook panics.
func TestNoGoroutinesStayBehind(t *testing.T) {
	s := listen(t, newApp(), recover.New(), newMiddleware(Config{Store: filestore.New(t.TempDir()), OnCreate: func(c fiber.Ctx, _ *Upload) error {
		if c.Get("X-Panic") != "" {
			panic("hook")
		}
		return nil
	}}, handler.Config{GracefulRequestCompletionTimeout: time.Millisecond}))
	url := s.create("/files", 5)

	before := runtime.NumGoroutine()
	for range 50 {
		s.offset(url)
		s.do(fiber.StatusInternalServerError, fiber.MethodPost, "/files", "", "Upload-Length", "5", "X-Panic", "1")
	}
	require.Eventually(t, func() bool { return runtime.NumGoroutine() < before+10 }, 5*time.Second, 10*time.Millisecond)
}

// The server notices a broken connection long after the client does, so the old request
// still holds the upload when the client is back.
func TestReconnectInterruptsStuckRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := listen(t, newApp(), New(Config{Store: filestore.New(dir)}))
	url, conn := s.stall(dir)

	start := time.Now()
	require.Equal(t, stalled, s.offset(url))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, fiber.StatusBadRequest, statusOf(t, conn))
}

func TestStalledRequestEnds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := listen(t, newApp(), newMiddleware(Config{Store: filestore.New(dir)}, handler.Config{NetworkTimeout: 200 * time.Millisecond}))
	url, conn := s.stall(dir)

	require.Equal(t, fiber.StatusInternalServerError, statusOf(t, conn))
	require.Equal(t, stalled, s.offset(url))
}

// tusd limits the time for sending an answer, but starts counting before OnFinish runs or parts are joined.
func TestSlowOnFinishIsAnswered(t *testing.T) {
	t.Parallel()
	s := listen(t, newApp(), newMiddleware(Config{Store: filestore.New(t.TempDir()), OnFinish: func(fiber.Ctx, Upload) error {
		time.Sleep(200 * time.Millisecond)
		return nil
	}}, handler.Config{NetworkTimeout: 50 * time.Millisecond}))

	s.patch(fiber.StatusNoContent, s.create("/files", 5), 0, "hello")
}

// ReadTimeout is for the whole request, which an upload easily exceeds.
func TestUploadOutlivesReadTimeout(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true, ReadTimeout: 200 * time.Millisecond, IdleTimeout: time.Minute})
	s := listen(t, app, New(Config{Store: filestore.New(t.TempDir())}))

	conn := s.open(s.create("/files", 4*stalled), 4*stalled, make([]byte, stalled))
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
	app.Post("/next", func(c fiber.Ctx) error {
		// tusd does this if another request wants the upload just when this one ends.
		_ = exchangeOf(store.ctx).SetReadDeadline(time.Now())
		_, err := io.CopyN(io.Discard, c.Request().BodyStream(), bodyLimit)
		return err
	})
	s := listen(t, app, newMiddleware(Config{Store: store}, handler.Config{NetworkTimeout: timeout}))

	conn := s.raw("POST /files HTTP/1.1\r\nHost: a\r\nTus-Resumable: 1.0.0\r\nUpload-Length: 5\r\nContent-Length: 0\r\n\r\n")
	require.Equal(t, fiber.StatusCreated, statusOf(t, conn))
	time.Sleep(2 * timeout)
	_, err := fmt.Fprintf(conn, "POST /next HTTP/1.1\r\nHost: a\r\nContent-Length: %d\r\n\r\n%s", bodyLimit, make([]byte, bodyLimit))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, statusOf(t, conn))
}

func TestShutdownInterruptsUploads(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := newApp()
	s := listen(t, app, New(Config{Store: filestore.New(dir)}))
	url, conn := s.stall(dir)

	start := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, fiber.StatusServiceUnavailable, statusOf(t, conn))

	// The next process picks the upload up where it stopped.
	s = listen(t, newApp(), New(Config{Store: filestore.New(dir)}))
	require.Equal(t, stalled, s.offset(url))
}

// A shutdown may start before tusd reads the body, such as during OnCreate. Another handler stands in for tusd,
// because 2.10.4 has a data race when it interrupts a request that early: https://github.com/tus/tusd/issues/1407
func TestShutdownBeforeTheBodyIsRead(t *testing.T) {
	t.Parallel()
	running, read := make(chan struct{}), make(chan error, 1)
	app := newApp()
	app.Patch("/files/1", func(c fiber.Ctx) error {
		return serve(c, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(running)
			<-r.Context().Done()
			_, err := r.Body.Read(make([]byte, 1))
			read <- err
		}), "/files/", "1")
	})
	s := listen(t, app)
	s.open("/files/1", 2*stalled, make([]byte, stalled))
	<-running
	require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
	require.ErrorIs(t, <-read, handler.ErrServerShutdown)
}

// Fiber runs middleware again for a request the server refused, and then answers it with the error.
func TestRefusedRequestCreatesNoUpload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := listen(t, newApp(), New(Config{Store: filestore.New(dir)}))

	conn := s.raw("POST /files HTTP/1.1\r\nHost: not valid\r\nTus-Resumable: 1.0.0\r\nUpload-Length: 5\r\n\r\n")
	require.Equal(t, fiber.StatusBadRequest, statusOf(t, conn))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// Fiber and fasthttp reuse the memory of a finished request, which a store written for net/http does not expect.
func TestStoreMayKeepWhatItWasGiven(t *testing.T) {
	t.Parallel()
	store := &lateStore{FileStore: filestore.New(t.TempDir())}
	s := listen(t, newApp(), func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace 1"))
		return c.Next()
	}, New(Config{Store: store}))
	url := s.create("/files", 5, "Upload-Metadata", metadata)
	require.Equal(t, "trace 1", store.ctx.Value(traceKey{}))

	header, _ := s.patch(fiber.StatusNoContent, url, 0, "hello")
	require.Equal(t, "0", header.Get("Upload-Offset"))
	<-store.read
	n, err := store.body.Read(make([]byte, 5))
	require.Zero(t, n)
	require.Equal(t, io.EOF, err)

	kept := store.info.MetaData
	for range 10 {
		s.create("/files", 5, "Upload-Metadata", "xxxxxxxx eHh4eHg=")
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
			s := listen(t, app, func(c fiber.Ctx) error {
				read(c)
				return c.Next()
			}, New(Config{Store: filestore.New(dir)}))
			url := s.create("/files", 2*stalled)

			// The handler cannot read it all, and fasthttp puts the text of the error in its place.
			conn := s.open(url, 2*stalled, make([]byte, stalled))
			require.Equal(t, fiber.StatusInternalServerError, statusOf(t, conn))
			require.Empty(t, stored(t, dir, url))

			s.patch(fiber.StatusNoContent, url, 0, "hello")
			require.Equal(t, "hello", stored(t, dir, url))

			// Without a length, the middleware cannot tell whether the handler got all of it.
			s.patchChunked(fiber.StatusInternalServerError, url, 5, " world")
			require.Equal(t, "hello", stored(t, dir, url))
		})
	}
}

func TestChunkedBody(t *testing.T) {
	t.Parallel()
	s := listen(t, newApp(), New(Config{Store: filestore.New(t.TempDir())}))
	url := s.create("/files", 5)

	s.patchChunked(fiber.StatusNoContent, url, 0, "hello")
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

// waitForSize waits until the server has stored size bytes of an upload, without asking it.
//
// It reads the file because the race detector takes that for synchronization with the upload. tusd 2.10.4
// has none when it interrupts one: https://github.com/tus/tusd/issues/1407
func waitForSize(t *testing.T, dir, url string, size int) {
	t.Helper()
	require.Eventually(t, func() bool {
		content, err := os.ReadFile(filepath.Join(dir, id(url)))
		return err == nil && len(content) == size
	}, 5*time.Second, time.Millisecond)
}
