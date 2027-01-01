package opa

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/open-policy-agent/opa/v1/rego"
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
		input, _ = copyStrings(input).(map[string]any)
		allowed, err := evaluate(c, query, input, c.Method())
		if err != nil {
			// OPA errors can quote values the policy computed, so they go to the log, not the client.
			log.Errorf("opa: error evaluating rego policy: %v", err)
			answer(c, fiber.StatusInternalServerError, evalErrorMessage)
			return fiber.NewError(fiber.StatusInternalServerError, evalErrorMessage)
		}

		if !allowed {
			return cfg.deny(c, func() (string, bool) { return allowedMethods(c, query, input) })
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
func allowedMethods(c fiber.Ctx, query rego.PreparedEvalQuery, input map[string]any) (string, bool) {
	if input["method"] != c.Method() {
		return "", false
	}
	var methods []string
	for _, method := range c.App().Config().RequestMethods {
		if method == c.Method() {
			continue
		}
		in := with(input, map[string]any{"method": method})
		if allowed, err := evaluate(c, query, in, method); err == nil && allowed {
			methods = append(methods, method)
		}
	}
	return strings.Join(methods, ", "), true
}

// evaluate reports whether the policy allows input, the input for a request with method.
// The router serves other readings of the request alike, so the policy has to allow those too.
func evaluate(c fiber.Ctx, query rego.PreparedEvalQuery, input map[string]any, method string) (bool, error) {
	for _, in := range routerInputs(c, input, method) {
		if res, err := query.Eval(context.Background(), rego.EvalInput(in)); err != nil || !res.Allowed() {
			return false, err
		}
	}
	return true, nil
}

// routerInputs returns input and a copy of it for each other reading of the request: with each other path spelling,
// if input carries c.Path(), with GET for HEAD, which the router answers with GET handlers unless
// DisableHeadAutoRegister, and with the host and cookies as Fiber reads them.
func routerInputs(c fiber.Ctx, input map[string]any, method string) []map[string]any {
	inputs := []map[string]any{input}
	if input["path"] == c.Path() {
		for _, path := range routerPaths(c) {
			inputs = append(inputs, with(input, map[string]any{"path": path}))
		}
	}
	if method == fiber.MethodHead && input["method"] == method && !c.App().Config().DisableHeadAutoRegister {
		for _, in := range inputs {
			inputs = append(inputs, with(in, map[string]any{"method": fiber.MethodGet}))
		}
	}
	if served := servedValues(c, input); len(served) > 0 {
		for _, in := range inputs {
			inputs = append(inputs, with(in, served))
		}
	}
	return inputs
}

// with returns a copy of input that has these values too.
func with(input, values map[string]any) map[string]any {
	input = maps.Clone(input)
	maps.Copy(input, values)
	return input
}

// servedValues returns the values of input that hold the host or the cookies as they were sent, with the host Domain
// routes match on and the cookies as handlers read them.
func servedValues(c fiber.Ctx, input map[string]any) map[string]any {
	host := utils.CopyString(utilsstrings.ToLower(utils.TrimRight(c.Hostname(), '.')))
	sent := []any{c.Get(fiber.HeaderHost), c.Host(), c.Hostname()}
	served := make(map[string]any)
	for key, value := range input {
		if value != "" && value != host && slices.Contains(sent, value) {
			served[key] = host
		}
	}
	headers, _ := input["headers"].(map[string]any)
	for name, value := range headers {
		read := value
		switch {
		case utils.EqualFold(name, fiber.HeaderHost),
			// From any peer: one that is not trusted is routed by Host, whatever X-Forwarded-Host it sends.
			utils.EqualFold(name, fiber.HeaderXForwardedHost) && c.App().Config().TrustProxy:
			read = host
		case utils.EqualFold(name, fiber.HeaderCookie):
			read = readCookies(c)
		}
		if read != value {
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

// routerPaths returns the other spellings of c.Path() the router works with: slash-trimmed,
// which route params are cut from, and that case-folded, which routes match on.
func routerPaths(c fiber.Ctx) []string {
	path := utils.CopyString(c.Path())
	cfg := c.App().Config()
	var paths []string

	trimmed := path
	if !cfg.StrictRouting && len(trimmed) > 1 {
		trimmed = utils.TrimRight(trimmed, '/')
		// Slashes alone are the root, as in the router.
		if trimmed == "" {
			trimmed = "/"
		}
	}
	if trimmed != path {
		paths = append(paths, trimmed)
	}

	if !cfg.CaseSensitive {
		if routed := utilsstrings.ToLower(trimmed); routed != trimmed {
			paths = append(paths, routed)
		}
	}
	return paths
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

// copyStrings returns v with a copy of each string in it: OPA keeps some, for example as keys of its caches, while
// those of a request change with the next one. Maps and slices of other types reach OPA as JSON, which copies.
func copyStrings(v any) any {
	switch v := v.(type) {
	case string:
		return utils.CopyString(v)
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
