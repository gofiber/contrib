package opa

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/open-policy-agent/opa/v1/rego"
	"github.com/open-policy-agent/opa/v1/util"
)

const evalErrorMessage = "Error evaluating rego policy"

type InputCreationFunc func(c fiber.Ctx) (map[string]any, error)

type Config struct {
	RegoPolicy            io.Reader
	RegoQuery             string
	IncludeHeaders        []string
	IncludeQueryString    bool
	DeniedStatusCode      int
	DeniedResponseMessage string
	InputCreationMethod   InputCreationFunc
	// AllowAmbiguousSlashes makes the middleware leave "%2F", "%5C", "\" and "//" in the
	// path as they are. By default it also evaluates the path with all of them read as
	// separators, as a handler does that uses a route param as a file name.
	// Set it only if the params are opaque ids to every handler and upstream.
	AllowAmbiguousSlashes bool
}

func New(cfg Config) fiber.Handler {
	err := cfg.fillAndValidate()
	if err != nil {
		panic(err)
	}
	readedBytes, err := io.ReadAll(cfg.RegoPolicy)
	if err != nil {
		panic(fmt.Sprint("could not read rego policy %w", err))
	}
	query, err := rego.New(
		rego.Query(cfg.RegoQuery),
		rego.Module("policy.rego", utils.UnsafeString(readedBytes)),
	).PrepareForEval(context.Background())
	if err != nil {
		panic(fmt.Sprint("rego policy error: %w", err))
	}
	return func(c fiber.Ctx) error {
		input, err := cfg.InputCreationMethod(c)
		if err != nil {
			answer(c, fiber.StatusInternalServerError, fmt.Sprintf("Error creating input: %s", err))
			return err
		}
		// A nil map leaves the input null unless query or headers have to go into it.
		if input == nil && (cfg.IncludeQueryString || len(cfg.IncludeHeaders) > 0) {
			input = make(map[string]any)
		}
		if cfg.IncludeQueryString {
			// OPA would pass a map[string][]string through JSON, which merges names that differ in invalid UTF-8.
			queryStringData := make(map[string]any)
			for key, value := range c.Request().URI().QueryArgs().All() {
				k := utils.UnsafeString(key)
				values, _ := queryStringData[k].([]any)
				queryStringData[k] = append(values, utils.UnsafeString(value))
			}
			input["query"] = queryStringData
		}
		if len(cfg.IncludeHeaders) > 0 {
			canonical := !c.App().Config().DisableHeaderNormalizing
			headers := make(map[string]any)
			for _, header := range cfg.IncludeHeaders {
				// Readers pick different lines of a repeated field, so it is refused; Cookie lines form one list.
				if lines := c.GetAll(header); len(lines) > 1 || headerLines(c, header, canonical) > 1 {
					if !utils.EqualFold(header, fiber.HeaderCookie) {
						// No method gets this request through, so an Allow would be empty.
						return cfg.deny(c, func() (string, bool) { return "", true })
					}
					headers[header] = strings.Join(lines, "; ")
					continue
				}
				headers[header] = c.Get(header)
			}
			input["headers"] = headers
		}
		allowed := false
		input, err = copyInput(input)
		if err == nil {
			allowed, err = evaluate(c, query, input, c.Method(), cfg.AllowAmbiguousSlashes)
		}
		if err != nil {
			// OPA errors can quote values the policy computed, so they go to the log, not the client.
			log.Errorf("opa: error evaluating rego policy: %v", err)
			answer(c, fiber.StatusInternalServerError, evalErrorMessage)
			return fiber.NewError(fiber.StatusInternalServerError, evalErrorMessage)
		}

		if !allowed {
			return cfg.deny(c, func() (string, bool) { return allowedMethods(c, query, input, cfg.AllowAmbiguousSlashes) })
		}

		return c.Next()
	}
}

// deny answers with DeniedStatusCode and the header RFC 9110 requires with it, unless the response
// already has that: a challenge in a 401 (Section 15.5.2) and a 407 (Section 15.5.8), and Allow in
// a 405 (Section 15.5.6), which allow returns if it is known.
func (c *Config) deny(ctx fiber.Ctx, allow func() (string, bool)) error {
	const challenge = `Bearer realm="Restricted"`
	header := &ctx.Response().Header
	switch c.DeniedStatusCode {
	case fiber.StatusUnauthorized:
		if len(header.Peek(fiber.HeaderWWWAuthenticate)) == 0 {
			ctx.Set(fiber.HeaderWWWAuthenticate, challenge)
		}
	case fiber.StatusProxyAuthRequired:
		if len(header.Peek(fiber.HeaderProxyAuthenticate)) == 0 {
			ctx.Set(fiber.HeaderProxyAuthenticate, challenge)
		}
	case fiber.StatusMethodNotAllowed:
		if len(header.PeekAll(fiber.HeaderAllow)) == 0 {
			if methods, ok := allow(); ok {
				ctx.Set(fiber.HeaderAllow, methods)
			}
		}
	}
	answer(ctx, c.DeniedStatusCode, c.DeniedResponseMessage)
	return nil
}

// answer writes a response in place of the handler. It is about this request and not about the URL, so a cache must
// not store it, whatever an earlier middleware has set.
func answer(c fiber.Ctx, status int, body string) {
	c.Set(fiber.HeaderCacheControl, "no-store")
	c.Response().SetStatusCode(status)
	c.Response().SetBodyString(body)
}

// allowedMethods lists the methods the policy allows for the request. It reports false
// if input does not carry c.Method(), as the policy cannot be asked about another one then.
func allowedMethods(c fiber.Ctx, query rego.PreparedEvalQuery, input map[string]any, allowAmbiguousSlashes bool) (string, bool) {
	if input["method"] != c.Method() {
		return "", false
	}
	var methods []string
	for _, method := range c.App().Config().RequestMethods {
		if method == c.Method() {
			continue
		}
		in := with(input, map[string]any{"method": method})
		if allowed, err := evaluate(c, query, in, method, allowAmbiguousSlashes); err == nil && allowed {
			methods = append(methods, method)
		}
	}
	return strings.Join(methods, ", "), true
}

// evaluate reports whether the policy allows input, the input for a request with method.
// The router and handlers may read the request in other ways too, so the policy has to allow those as well.
func evaluate(c fiber.Ctx, query rego.PreparedEvalQuery, input map[string]any, method string, allowAmbiguousSlashes bool) (bool, error) {
	inputs, ok := routerInputs(c, input, method, allowAmbiguousSlashes)
	if !ok {
		return false, nil
	}
	for _, in := range inputs {
		if res, err := query.Eval(context.Background(), rego.EvalInput(in)); err != nil || !res.Allowed() {
			return false, err
		}
	}
	return true, nil
}

// routerInputs returns input and a copy of it for each other reading of the request, at most sixteen times maxPaths:
// with every spelling of the path, if input carries c.Path(), with GET for HEAD, which the router answers with GET
// handlers unless DisableHeadAutoRegister, and with the hosts and cookies as Fiber reads them, one by one and together,
// as the policy may expect one as it is read and another as it was sent. It reports false if the policy cannot judge
// the path.
func routerInputs(c fiber.Ctx, input map[string]any, method string, allowAmbiguousSlashes bool) ([]map[string]any, bool) {
	inputs := []map[string]any{input}
	if input["path"] == c.Path() {
		paths, ok := routePaths(c, method, allowAmbiguousSlashes)
		if !ok {
			return nil, false
		}
		for _, path := range paths[1:] {
			inputs = append(inputs, with(input, map[string]any{"path": path}))
		}
	}
	if method == fiber.MethodHead && input["method"] == method && !c.App().Config().DisableHeadAutoRegister {
		for _, in := range inputs {
			inputs = append(inputs, with(in, map[string]any{"method": fiber.MethodGet}))
		}
	}
	for _, header := range []string{fiber.HeaderHost, fiber.HeaderXForwardedHost, fiber.HeaderCookie} {
		for _, in := range inputs {
			if values := servedValues(c, in, header); len(values) > 0 {
				inputs = append(inputs, with(in, values))
			}
		}
	}
	return inputs, true
}

// with returns a copy of input that has these values too.
func with(input, values map[string]any) map[string]any {
	input = maps.Clone(input)
	maps.Copy(input, values)
	return input
}

// servedValues returns the values of input that come from the header and that Fiber reads another way than they were
// sent: with the host Domain routes match on, or the cookies as handlers read them.
func servedValues(c fiber.Ctx, input map[string]any, header string) map[string]any {
	host, sent := utils.CopyString(servedHost(c)), c.Get(fiber.HeaderHost)
	served := make(map[string]any)
	for key, value := range input {
		source := ""
		switch value {
		case "":
		case sent:
			source = fiber.HeaderHost
		case c.Host(), c.Hostname():
			source = fiber.HeaderXForwardedHost
			if c.Host() == sent {
				source = fiber.HeaderHost
			}
		}
		// A host can have the name of the method.
		if source == header && key != "method" && value != host {
			served[key] = host
		}
	}
	headers, _ := input["headers"].(map[string]any)
	for name, value := range headers {
		value, ok := value.(string)
		if !ok {
			continue // as InputCreationMethod made it
		}
		source, read := "", value
		switch {
		case utils.EqualFold(name, fiber.HeaderHost):
			source, read = fiber.HeaderHost, host
		// From any peer: one that is not trusted is routed by Host, whatever X-Forwarded-Host it sends.
		case utils.EqualFold(name, fiber.HeaderXForwardedHost) && c.App().Config().TrustProxy:
			source, read = fiber.HeaderXForwardedHost, host
			if value == sent {
				source = fiber.HeaderHost // the proxy passes it on, and a policy may compare the two
			}
		case utils.EqualFold(name, fiber.HeaderCookie):
			source, read = fiber.HeaderCookie, readCookies(c)
		}
		if source == header && read != value {
			headers = with(headers, map[string]any{name: read})
			served["headers"] = headers
		}
	}
	return served
}

// readCookies returns the Cookie header as handlers read it with c.Cookies: names and values are trimmed, the quotes
// around a value are gone, and so are cookies with any other quote or a backslash.
func readCookies(c fiber.Ctx) string {
	var cookies []string
	for name, value := range c.Request().Header.Cookies() {
		cookies = append(cookies, string(name)+"="+string(value))
	}
	return strings.Join(cookies, "; ")
}

func (c *Config) fillAndValidate() error {
	if c.RegoQuery == "" {
		return fmt.Errorf("rego query can not be empty")
	}

	if c.DeniedStatusCode == 0 {
		c.DeniedStatusCode = fiber.StatusBadRequest
	}
	if c.DeniedResponseMessage == "" {
		c.DeniedResponseMessage = fiber.ErrBadRequest.Error()
	}
	if c.IncludeHeaders == nil {
		c.IncludeHeaders = []string{}
	}
	if c.InputCreationMethod == nil {
		c.InputCreationMethod = defaultInput
	}
	return nil
}

func defaultInput(ctx fiber.Ctx) (map[string]any, error) {
	input := map[string]any{
		"method": ctx.Method(),
		"path":   ctx.Path(),
	}
	return input, nil
}

// copyInput returns input as OPA would convert it, with a copy of each string: OPA keeps some, for example as keys of
// its caches, while those of a request change with the next one. A map or slice that contains itself is an error.
func copyInput(input map[string]any) (map[string]any, error) {
	var v any = input
	if err := util.RoundTripFast(&v); err != nil {
		return nil, err
	}
	input, _ = copyStrings(v).(map[string]any)
	return input, nil
}

// copyStrings expects what util.RoundTripFast returns, which has no other types that hold strings and no cycles.
func copyStrings(v any) any {
	switch v := v.(type) {
	case string:
		return utils.CopyString(v)
	case json.Number:
		return json.Number(utils.CopyString(v.String()))
	case []any:
		v = slices.Clone(v)
		for i, value := range v {
			v[i] = copyStrings(value)
		}
		return v
	case map[string]any:
		if v == nil {
			return v // null, which an empty map is not
		}
		copied := make(map[string]any, len(v))
		for key, value := range v {
			copied[utils.CopyString(key)] = copyStrings(value)
		}
		return copied
	}
	return v
}

// headerLines counts the lines of a header in any letter case, empty ones included.
func headerLines(c fiber.Ctx, name string, canonical bool) int {
	if canonical {
		// Parsing normalized every spelling; PeekAll leaves the Cookie lines as received.
		return len(c.Request().Header.PeekAll(name))
	}
	n := 0
	for key := range c.Request().Header.All() {
		if utils.EqualFold(utils.UnsafeString(key), name) {
			n++
		}
	}
	return n
}
