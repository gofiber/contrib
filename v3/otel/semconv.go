package otel

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

var (
	httpProtocolNameAttr = semconv.NetworkProtocolName("http")
	http11VersionAttr    = semconv.NetworkProtocolVersion("1.1")
	http10VersionAttr    = semconv.NetworkProtocolVersion("1.0")
	enduserIDKey         = attribute.Key("enduser.id")
)

// maxIPLength is the longest address appendIP writes, an IPv4-mapped IPv6 one.
const maxIPLength = len("ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255")

// querySlack is room for redacted values shorter than "REDACTED".
const querySlack = 16

// startAttributes returns the attributes known before the handler runs. Request values are
// copied into one buffer, since fasthttp reuses its own once the handler returns.
func (m *middleware) startAttributes(c fiber.Ctx, r *request, settings *appSettings) []attribute.KeyValue {
	request := c.Request()
	host := c.Hostname()
	// Not URI().Path(), which resolves an encoded slash before "..", and so may name another path than the routed one.
	path := c.Path()
	rawQuery := request.URI().QueryString()
	rawUserAgent := request.Header.UserAgent()

	var (
		transport attribute.KeyValue
		peerIP    net.IP
		peerName  string
		peerPort  int
	)
	switch addr := c.RequestCtx().RemoteAddr().(type) {
	case *net.TCPAddr:
		transport = semconv.NetworkTransportTCP
		peerIP, peerPort = addr.IP, addr.Port
	case *net.UnixAddr:
		transport = semconv.NetworkTransportUnix
		// An unnamed peer reads as "@" on Linux.
		if addr.Name != "@" {
			peerName = addr.Name
		}
	}

	size := len(host) + len(path) + len(rawUserAgent)
	if len(rawQuery) > 0 {
		size += len(rawQuery) + querySlack
	}

	// The client is the peer unless a trusted proxy reports it.
	var proxiedIP string
	proxied := false
	if m.clientIP {
		size += maxIPLength + len(peerName)
		if proxied = c.IsProxyTrusted(); proxied {
			proxiedIP = c.IP()
			size += len(proxiedIP)
		}
	}

	buf := make([]byte, 0, size)
	buf = append(buf, host...)
	hostEnd := len(buf)
	buf = append(buf, path...)
	pathEnd := len(buf)
	buf = appendRedactedQuery(buf, rawQuery, m.RedactedQueryParams)
	queryEnd := len(buf)
	buf = append(buf, rawUserAgent...)
	userAgentEnd := len(buf)
	if m.clientIP {
		if peerIP != nil {
			buf = appendIP(buf, peerIP)
		}
		buf = append(buf, peerName...)
	}
	peerEnd := len(buf)
	buf = append(buf, proxiedIP...)
	values := utils.UnsafeString(buf)

	// A Unix peer name is any path, and without EnableIPValidation Fiber returns the proxy header as sent.
	address, urlPath := validString(values[:hostEnd]), validString(values[hostEnd:pathEnd])
	query, userAgent := validString(values[pathEnd:queryEnd]), validString(values[queryEnd:userAgentEnd])
	peer, client := validString(values[userAgentEnd:peerEnd]), validString(values[peerEnd:])
	if !proxied {
		client = peer
	}

	serverPort := m.serverPort(c)
	username, hasUsername := HasBasicAuth(c.Get(fiber.HeaderAuthorization))

	var custom []attribute.KeyValue
	if m.CustomAttributes != nil {
		custom = m.CustomAttributes(c)
	}

	n := 6 + len(m.requestHeaders) + len(custom)
	for _, present := range [...]bool{
		transport.Valid(), serverPort.Valid(), query != "", userAgent != "", peer != "",
		peer != "" && peerPort > 0, client != "", r.requestSizeKnown, hasUsername,
	} {
		if present {
			n++
		}
	}

	attrs := make([]attribute.KeyValue, 0, n)
	attrs = append(attrs,
		semconv.HTTPRequestMethodKey.String(c.Method()),
		semconv.URLScheme(c.Scheme()),
		semconv.URLPath(urlPath),
		semconv.ServerAddress(address),
		httpProtocolNameAttr,
		httpProtocolVersionAttr(c),
	)
	if transport.Valid() {
		attrs = append(attrs, transport)
	}
	if serverPort.Valid() {
		attrs = append(attrs, serverPort)
	}
	if query != "" {
		attrs = append(attrs, semconv.URLQuery(query))
	}
	if userAgent != "" {
		attrs = append(attrs, semconv.UserAgentOriginal(userAgent))
	}
	if peer != "" {
		attrs = append(attrs, semconv.NetworkPeerAddress(peer))
		if peerPort > 0 {
			attrs = append(attrs, semconv.NetworkPeerPort(peerPort))
		}
	}
	if client != "" {
		attrs = append(attrs, semconv.ClientAddress(client))
	}
	if r.requestSizeKnown {
		attrs = append(attrs, semconv.HTTPRequestBodySize(int(r.requestSize)))
	}
	if hasUsername {
		attrs = append(attrs, enduserIDKey.String(validString(username)))
	}

	for _, header := range m.requestHeaders {
		if headerValues := requestHeaderValues(&request.Header, header.name, settings.disableHeaderNormalizing); len(headerValues) > 0 {
			attrs = append(attrs, header.key.StringSlice(headerValues))
		}
	}

	return appendValid(attrs, custom)
}

// serverPort is the configured port, or else the one the Host header names.
func (m *middleware) serverPort(c fiber.Ctx) attribute.KeyValue {
	if m.Port == nil {
		if port, ok := hostPort(c.Host()); ok {
			return semconv.ServerPort(port)
		}
	}

	return m.serverPortAttr
}

// hostPort returns the port a Host header value names, if it names one.
func hostPort(host string) (int, bool) {
	_, port, ok := utils.SplitHostPort(utils.TrimSpace(host))
	if !ok {
		return 0, false
	}

	parsed, err := utils.ParseUint16(port)
	if err != nil || parsed == 0 {
		return 0, false
	}

	return int(parsed), true
}

type capturedHeader struct {
	name string
	key  attribute.Key
}

// capturedHeaders maps header names to attribute keys, dropping blanks and duplicates.
func capturedHeaders(prefix string, names []string) []capturedHeader {
	headers := make([]capturedHeader, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}

		key := attribute.Key(prefix + strings.ToLower(name))
		if slices.ContainsFunc(headers, func(header capturedHeader) bool { return header.key == key }) {
			continue
		}
		headers = append(headers, capturedHeader{name: name, key: key})
	}

	return headers
}

// requestHeaderValues copies the header's values; folding matches names case-insensitively.
func requestHeaderValues(header *fasthttp.RequestHeader, name string, folding bool) []string {
	if !folding {
		return validStrings(copyValues(header.PeekAll(name)))
	}

	var values []string
	for key, value := range header.All() {
		if utils.EqualFold(utils.UnsafeString(key), name) {
			values = append(values, validString(string(value)))
		}
	}

	return values
}

func responseHeaderValues(header *fasthttp.ResponseHeader, name string, folding bool) []string {
	if !folding {
		return validStrings(copyValues(header.PeekAll(name)))
	}

	var values []string
	for key, value := range header.All() {
		if utils.EqualFold(utils.UnsafeString(key), name) {
			values = append(values, validString(string(value)))
		}
	}

	return values
}

// validString replaces invalid UTF-8, which protobuf refuses, failing the OTLP export of
// every span batched with this one. ASCII, the common case, is settled by the SIMD scan.
func validString(value string) string {
	if utils.IsASCII(value) || utf8.ValidString(value) {
		return value
	}

	return strings.ToValidUTF8(value, "�")
}

// maxExceptionMessage limits exception.message, in bytes: an error may quote the decompressed request
// body, processors keep the text until the next export, and the SDK cuts no attribute of a span event.
const maxExceptionMessage = 4096

// exceptionAttributes is RecordError's event for err, its message cut, validated and copied off request buffers.
func exceptionAttributes(err error) []attribute.KeyValue {
	// Cut before it is copied, or the rest would be kept too, and again as validString can make it longer.
	message := cutMessage(validString(cutMessage(err.Error())))

	return []attribute.KeyValue{
		semconv.ExceptionType(exceptionType(err)),
		semconv.ExceptionMessage(utils.CopyString(message)),
	}
}

// cutMessage cuts message to maxExceptionMessage, or a little shorter rather than in the middle of a rune.
func cutMessage(message string) string {
	end := min(len(message), maxExceptionMessage)
	for end < len(message) && end > maxExceptionMessage-utf8.UTFMax && !utf8.RuneStart(message[end]) {
		end--
	}

	return message[:end]
}

// exceptionType names err's type as the SDK's RecordError does.
func exceptionType(err error) string {
	t := reflect.TypeOf(err)
	if t.PkgPath() == "" && t.Name() == "" {
		return t.String()
	}

	return t.PkgPath() + "." + t.Name()
}

// validStrings is validString over a slice the caller owns.
func validStrings(values []string) []string {
	for i, value := range values {
		values[i] = validString(value)
	}

	return values
}

// appendValid appends what a callback returned, replacing invalid UTF-8 in the appended copies. Prometheus
// refuses every scrape with such a label, and a metric series keeps its attributes.
func appendValid(dst, attrs []attribute.KeyValue) []attribute.KeyValue {
	for _, attr := range attrs {
		dst = append(dst, attribute.KeyValue{Key: attribute.Key(validString(string(attr.Key))), Value: validValue(attr.Value)})
	}

	return dst
}

// validValue is validString over each string in value, nested ones too; the As* accessors return copies.
func validValue(value attribute.Value) attribute.Value {
	switch value.Type() {
	case attribute.STRING:
		return attribute.StringValue(validString(value.AsString()))
	case attribute.STRINGSLICE:
		return attribute.StringSliceValue(validStrings(value.AsStringSlice()))
	case attribute.SLICE:
		values := value.AsSlice()
		for i := range values {
			values[i] = validValue(values[i])
		}
		return attribute.SliceValue(values...)
	case attribute.MAP:
		return attribute.MapValue(appendValid(nil, value.AsMap())...)
	default:
		return value
	}
}

func httpProtocolVersionAttr(c fiber.Ctx) attribute.KeyValue {
	if c.Request().Header.IsHTTP11() {
		return http11VersionAttr
	}

	return http10VersionAttr
}

// appendIP appends ip as net.IP.String formats it.
func appendIP(dst []byte, ip net.IP) []byte {
	if addr, ok := netip.AddrFromSlice(ip); ok {
		return addr.Unmap().AppendTo(dst)
	}

	return append(dst, ip.String()...)
}

// requestBodySize returns the request body size and whether it is known.
func requestBodySize(c fiber.Ctx) (int64, bool) {
	request := c.Request()
	switch {
	case !c.HasBody():
		return 0, true
	case request.IsBodyStream():
		// Content-Length may over-declare a stream fasthttp has only partly read.
		return bodyStreamSize(request.BodyStream())
	}

	// A limit of one byte parses nothing and leaves the form to the handler and its own limit. No error
	// means that something in front parsed it: Body would write a form that was read off a stream back
	// into memory, files included. ErrBodyTooLarge is for one fasthttp parsed itself or left in the body.
	_, formErr := request.MultipartFormWithLimit(1)
	switch contentLength := request.Header.ContentLength(); {
	case contentLength > 0:
		if formErr == nil || errors.Is(formErr, fasthttp.ErrBodyTooLarge) || len(request.Body()) > 0 {
			return int64(contentLength), true
		}
		// Fiber also runs the chain for a request fasthttp rejected unread (over BodyLimit, invalid URI).
		return 0, false
	case formErr == nil:
		return 0, false
	default:
		return int64(len(request.Body())), true
	}
}

// responseBodySize returns the response body size and whether it is known.
func responseBodySize(method string, response *fasthttp.Response) (int64, bool) {
	if responseBodySuppressed(method, response) {
		return 0, true
	}

	if !response.IsBodyStream() {
		return int64(len(response.Body())), true
	}

	if contentLength := response.Header.ContentLength(); contentLength >= 0 {
		return int64(contentLength), true
	}

	// Measuring a chunked stream would mean replacing it, which truncates it (#1734).
	return bodyStreamSize(response.BodyStream())
}

// bodyStreamSize reports stream's exact remaining length, without reading it.
func bodyStreamSize(stream io.Reader) (int64, bool) {
	switch reader := stream.(type) {
	case *io.LimitedReader:
		if reader.N >= 0 {
			return reader.N, true
		}
	case *bytes.Reader:
		return int64(reader.Len()), true
	case *bytes.Buffer:
		return int64(reader.Len()), true
	case *strings.Reader:
		return int64(reader.Len()), true
	}

	return 0, false
}

// responseBodySuppressed mirrors fasthttp's mustSkipBody, and Fiber, which drops a 205's body: only headers are sent.
func responseBodySuppressed(method string, response *fasthttp.Response) bool {
	if method == fiber.MethodHead || response.SkipBody {
		return true
	}

	// 1xx, 204, 205 and 304 responses must not include a message body.
	status := response.StatusCode()

	return (status >= 100 && status < 200) || status == fiber.StatusNoContent ||
		status == fiber.StatusResetContent || status == fiber.StatusNotModified
}

// serverErrorTypes are the precomputed error.type attributes of 5xx statuses.
var serverErrorTypes = func() (types [100]attribute.KeyValue) {
	for i := range types {
		types[i] = semconv.ErrorTypeKey.String(strconv.Itoa(fiber.StatusInternalServerError + i))
	}

	return types
}()

func statusErrorType(status int) attribute.KeyValue {
	if status >= fiber.StatusInternalServerError && status < fiber.StatusInternalServerError+len(serverErrorTypes) {
		return serverErrorTypes[status-fiber.StatusInternalServerError]
	}

	return semconv.ErrorTypeKey.String(strconv.Itoa(status))
}

// routePattern returns the matched route's pattern, or "" when no route matched.
func routePattern(c fiber.Ctx) string {
	if !c.Matched() {
		return ""
	}

	// A registered route always carries a handler; the synthetic one does not. After a timeout the handler may
	// be routing on, and this is the route it moved on to: a pointer to data that does not change.
	route := c.Route()
	if route == nil || len(route.Handlers) == 0 {
		return ""
	}

	return route.Path
}

// sensitiveQueryParams are the parameters semconv redacts from url.query.
var sensitiveQueryParams = [...]string{
	"AWSAccessKeyId",
	"Signature",
	"sig",
	"X-Goog-Signature",
	"X-Amz-Signature",
	"X-Amz-Credential",
	"X-Amz-Security-Token",
}

const redactedQueryValue = "REDACTED"

// appendRedactedQuery appends query with sensitive and extra parameter values redacted.
func appendRedactedQuery(dst, query []byte, extra []string) []byte {
	if len(query) == 0 {
		return dst
	}

	for {
		pair, rest, more := bytes.Cut(query, []byte{'&'})
		if key, value, ok := bytes.Cut(pair, []byte{'='}); ok && len(value) > 0 && isSensitiveQueryParam(key, extra) {
			dst = append(dst, key...)
			dst = append(dst, '=')
			dst = append(dst, redactedQueryValue...)
		} else {
			dst = append(dst, pair...)
		}

		if !more {
			return dst
		}
		dst = append(dst, '&')
		query = rest
	}
}

// isKeyNotation reports the characters Fiber's binder takes a query key apart at, as in auth[token].
func isKeyNotation(r rune) bool {
	return r == '[' || r == ']' || r == '.'
}

// isSensitiveQueryParam matches the name as Fiber decodes it, case-sensitively, as semconv specifies.
// A nested key is matched by its parts, as an index or a map key may be among them; the binder drops
// empty brackets.
func isSensitiveQueryParam(key []byte, extra []string) bool {
	if bytes.ContainsAny(key, "%+") {
		var decoded [64]byte
		key = fasthttp.AppendUnquotedArg(decoded[:0], key)
	}
	matches := func(name string) bool { return string(key) == name }
	if bytes.ContainsFunc(key, isKeyNotation) {
		parts := strings.FieldsFunc(strings.ReplaceAll(string(key), "[]", ""), isKeyNotation)
		matches = func(name string) bool {
			found := false
			for part := range strings.FieldsFuncSeq(name, isKeyNotation) {
				if found = slices.Contains(parts, part); !found {
					break
				}
			}
			return found || string(key) == name
		}
	}

	return slices.ContainsFunc(sensitiveQueryParams[:], matches) || slices.ContainsFunc(extra, matches)
}

// HasBasicAuth returns the username of a Basic Authorization header value, if it is one.
func HasBasicAuth(auth string) (string, bool) {
	if auth == "" {
		return "", false
	}

	// Check if the Authorization header is Basic.
	// Auth schemes are case-insensitive.
	if len(auth) < 6 || !utils.EqualFold(auth[:6], "Basic ") {
		return "", false
	}

	// Decode the header contents, which one or more spaces separate from the scheme.
	raw, err := base64.StdEncoding.DecodeString(strings.TrimLeft(auth[6:], " "))
	if err != nil {
		return "", false
	}

	// Check if the decoded credentials are in the correct form
	// which is "username:password".
	before, _, ok := bytes.Cut(raw, []byte{':'})
	if !ok {
		return "", false
	}

	// Get the username
	return string(before), true
}
