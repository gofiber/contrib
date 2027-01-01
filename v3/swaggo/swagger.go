package swaggo

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"path"
	"reflect"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	swaggerFiles "github.com/swaggo/files/v2"
	"github.com/swaggo/swag"
)

const (
	defaultDocURL         = "doc.json"
	defaultIndex          = "index.html"
	headerForwardedPrefix = "X-Forwarded-Prefix"
)

// HandlerDefault serves ConfigDefault as it is when a request arrives: an application
// can change it only after this package is initialized.
var HandlerDefault = newHandler(&ConfigDefault)

// New returns custom handler
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	return newHandler(&cfg)
}

func newHandler(cfg *Config) fiber.Handler {
	index, err := template.New("swagger_index.html").Parse(indexTmpl)
	if err != nil {
		panic(fmt.Errorf("fiber: swagger middleware error -> %w", err))
	}

	return func(c fiber.Ctx) error {
		// No route guarding the page ran for a refused request, and the headers set for the page
		// would be sent with Fiber's answer to the refusal.
		if refused(c) {
			return c.Next()
		}

		p := utils.CopyString(c.Params("*"))

		// The route's path is a pattern, so take the prefix from the request.
		prefix := c.Path()
		if p != "" && !strings.HasSuffix(p, "/") {
			// The router drops a trailing slash from p, but not from the path.
			prefix = strings.TrimRight(prefix, "/")
		}
		prefix = escapePath(strings.TrimSuffix(prefix, p), c.App().Config().UnescapePath)

		forwardedPrefix := getForwardedPrefix(c)
		if forwardedPrefix != "" {
			prefix = forwardedPrefix + prefix
		}

		cfgCopy := *cfg
		if len(cfgCopy.URL) == 0 {
			cfgCopy.URL = path.Join(prefix, defaultDocURL)
		}

		// The pages load assets by relative URL, which a browser resolves against the path as sent.
		// An escape in its last segment can be a slash only the router decodes (UnescapePath).
		// A middleware or proxy in front may have replaced that path, so index.html checks it too.
		if p != "" && lastSegmentEscaped(c.Request().URI().PathOriginal()) {
			return fiber.ErrNotFound
		}

		switch p {
		case defaultIndex:
			setForwardedPrefixCaching(c)
			c.Type("html")
			return index.Execute(c, cfgCopy)
		case defaultDocURL:
			var doc string
			if doc, err = swag.ReadDoc(cfgCopy.InstanceName); err != nil {
				return err
			}
			return c.Type("json").SendString(doc)
		case "", "/":
			setForwardedPrefixCaching(c)
			return c.Redirect().Status(fiber.StatusMovedPermanently).To(path.Join(prefix, defaultIndex))
		default:
			filePath := path.Clean("/" + p)
			filePath = strings.TrimPrefix(filePath, "/")
			// The embedded index.html is the demo page of Swagger UI, which does not check its location.
			if filePath == "" || filePath == defaultIndex {
				return fiber.ErrNotFound
			}

			file, err := swaggerFiles.FS.Open(filePath)
			if err != nil {
				// A name that is not valid UTF-8 is reported as invalid.
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
					return fiber.ErrNotFound
				}
				return err
			}
			defer func() {
				cerr := file.Close()
				if cerr != nil && err == nil {
					err = cerr
				}
			}()

			info, err := file.Stat()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return fiber.ErrNotFound
				}
				return err
			}

			if info.IsDir() {
				return fiber.ErrNotFound
			}

			data, err := io.ReadAll(file)
			if err != nil {
				return err
			}

			if ext := strings.TrimPrefix(path.Ext(filePath), "."); ext != "" {
				c.Type(ext)
			}

			return c.Send(data)
		}
	}
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refused reports whether the server refused this request while reading it. Fiber runs the Use
// chain for such a request all the same, with the routes skipped, discards the error and the body
// the chain produced, and sends its own answer with the headers the chain left.
func refused(c fiber.Ctx) (marked bool) {
	c.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		marked = marked || (key != nil && reflect.TypeOf(key).PkgPath() == replayPackage)
	})
	return marked
}

func lastSegmentEscaped(rawPath []byte) bool {
	return bytes.IndexByte(rawPath[bytes.LastIndexByte(rawPath, '/')+1:], '%') >= 0
}

// getForwardedPrefix honors the header only from a trusted proxy, like Fiber's
// other X-Forwarded-* handling.
func getForwardedPrefix(c fiber.Ctx) string {
	if !c.IsProxyTrusted() {
		return ""
	}

	header := c.GetAll(headerForwardedPrefix)

	if len(header) == 0 {
		return ""
	}

	var prefix strings.Builder

	for _, rawPrefix := range header {
		endIndex := len(rawPrefix)
		for endIndex > 1 && rawPrefix[endIndex-1] == '/' {
			endIndex--
		}

		prefix.WriteString(rawPrefix[:endIndex])
	}

	return sanitizeForwardedPrefix(prefix.String())
}

// sanitizeForwardedPrefix keeps the prefix a same-origin path, since browsers
// resolve "\\host", "/\host" and "//host" to another origin.
func sanitizeForwardedPrefix(prefix string) string {
	if len(prefix) < 2 || prefix[0] != '/' || prefix[1] == '/' {
		return ""
	}
	for i := 0; i < len(prefix); i++ {
		if ch := prefix[i]; ch == '\\' || ch == '?' || ch == '#' || ch <= ' ' || ch == 0x7f {
			return ""
		}
	}
	return escapePath(path.Clean(prefix), false)
}

// escapePath percent-encodes the bytes RFC 3986 Section 3.3 does not allow in a
// path. The escapes p already has are kept, unless p is decoded.
func escapePath(p string, decoded bool) string {
	const upperHex = "0123456789ABCDEF"

	var escaped strings.Builder
	start := 0
	for i := 0; i < len(p); i++ {
		ch := p[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' ||
			strings.IndexByte("/-._~!$&'()*+,;=:@", ch) >= 0 ||
			ch == '%' && !decoded && i+2 < len(p) && isHex(p[i+1]) && isHex(p[i+2]) {
			continue
		}
		escaped.WriteString(p[start:i])
		escaped.Write([]byte{'%', upperHex[ch>>4], upperHex[ch&0x0F]})
		start = i + 1
	}
	if start == 0 {
		return p
	}
	escaped.WriteString(p[start:])
	return escaped.String()
}

func isHex(ch byte) bool {
	return ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F'
}

// setForwardedPrefixCaching marks the responses that embed the prefix. Caches key
// on the header but not on proxy trust, so any request carrying it gets private.
func setForwardedPrefixCaching(c fiber.Ctx) {
	c.Vary(headerForwardedPrefix)
	if c.HasHeader(headerForwardedPrefix) {
		c.Append(fiber.HeaderCacheControl, "private")
	}
}
