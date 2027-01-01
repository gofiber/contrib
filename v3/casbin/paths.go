package casbin

import (
	"cmp"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// maxPaths is the most spellings of its path a request is enforced with. One that has more is refused.
const maxPaths = 16

var (
	// plainPath matches a path that the router and every handler read as it is, apart from its letter case.
	plainPath = regexp.MustCompile(`^(?:/|(?:/[\w.~!$&'()*+,;=:@-]+)+)$`)
	// anyPath matches every path, as a Use on the root does.
	anyPath = regexp.MustCompile("^(?:/(.*))?$")
	// groups turns the placeholders of routePattern into groups. A param in front of a slash ends there, any
	// other can hold slashes, as in "/:name.:ext".
	groups = strings.NewReplacer("%00/", "([^/]*?)/", "%00", "(.*?)", "%01", "(.*)")
	// patterns holds what routePattern has compiled.
	patterns sync.Map
	// slashes turns what a handler may take for a slash into one.
	slashes = strings.NewReplacer("%2F", "/", "%5C", "/", `\`, "/")
	// rawDelims undoes url.PathEscape for the bytes a path may hold as they are.
	rawDelims = strings.NewReplacer("%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*", "%2C", ",", "%3B", ";")
)

// routePaths returns the path as sent and every other spelling of it that the router or a handler may work with:
// as each route serves it, without trailing slashes and in lower case. The policy has to allow all of them. It
// reports false for a path that the policy cannot judge.
func routePaths(c fiber.Ctx, allowAmbiguousSlashes bool) ([]string, bool) {
	cfg := c.App().Config()
	fold := utilsstrings.ToLower
	if cfg.CaseSensitive {
		fold = func(s string) string { return s }
	}
	// The enforcer may keep the path, so it must not view the pooled path buffer.
	path := utils.CopyString(c.Path())
	if plainPath.MatchString(path) && fold(path) == path {
		return []string{path}, true
	}
	// The "." of a regular expression, and so the "*" of keyMatch2 to keyMatch5, does not match a line feed.
	if strings.Contains(path, "\n") {
		return nil, false
	}

	sent := []string{path}
	if !cfg.UnescapePath {
		sent = appendNew(sent, respell(path))
	}
	paths := []string{path}
	serve := func(route *regexp.Regexp) bool {
		for _, path := range sent {
			served, ok := servedPaths(route, utils.TrimRight(path, '/'), fold, allowAmbiguousSlashes)
			if paths = appendNew(paths, served...); !ok || len(paths) > maxPaths {
				return false
			}
		}
		return true
	}
	if !serve(anyPath) {
		return nil, false
	}
	// Endpoint leaves out the handlers of a Use and what runs after a Next, so every route is looked at.
	endpoint, slashed := c.Endpoint(), path+"/"
	for _, route := range c.App().Stack()[slices.Index(cfg.RequestMethods, c.Method())] {
		// Most routes differ from the path before their first param already.
		lead := route.Path
		if i := strings.IndexAny(lead, `:*+\`); i >= 0 {
			lead = lead[:i]
		}
		if route.Path == "/" || !utils.HasPrefixFold(slashed, lead) {
			continue
		}
		// A Use in front of the endpoint is its middleware, which leaves the path to it.
		if route.IsMiddleware() && endpoint != nil && strings.HasPrefix(endpoint.Path, route.Path) {
			continue
		}
		if pattern, err := routePattern(route); err != nil || !serve(pattern) {
			return nil, false
		}
	}

	end := path
	if !allowAmbiguousSlashes {
		// "%2F." ends in a directory just as "%2F" does.
		end = strings.TrimSuffix(slashes.Replace(path), ".")
	}
	if strings.HasSuffix(end, "/") {
		for _, path := range paths {
			paths = appendNew(paths, utils.TrimRight(path, '/')+"/")
		}
	}
	// On a strict router, a route that ends in a slash does not serve the path without it. All others do.
	if cfg.StrictRouting && endpoint != nil && strings.HasSuffix(path, "/") && strings.HasSuffix(endpoint.Path, "/") {
		paths = slices.DeleteFunc(paths, func(path string) bool { return !strings.HasSuffix(path, "/") })
	}
	for _, path := range paths {
		paths = appendNew(paths, fold(path))
	}
	// keyMatch5 stops reading at a "?", so the bytes next to it stand in for it as well.
	for _, path := range paths {
		paths = appendNew(paths, strings.ReplaceAll(path, "?", "="), strings.ReplaceAll(path, "?", "@"))
	}
	return paths, len(paths) <= maxPaths
}

// routePattern returns an expression for the paths a route matches, with a group for each param and, on a Use
// prefix, for the rest of the path.
func routePattern(route *fiber.Route) (*regexp.Regexp, error) {
	params := make(fiber.Map, len(route.Params))
	for _, param := range route.Params {
		params[param] = "\x00"
		if strings.IndexAny(param, "*+") == 0 {
			params[param] = "\x01"
		}
	}
	// URL writes the constant parts as the router compares them.
	link, err := route.URL(params)
	if err != nil {
		return nil, err
	}
	expression := regexp.QuoteMeta(utils.TrimRight(link, '/'))
	if route.IsMiddleware() {
		expression += "(?:/(.*))?"
	}
	expression = "^" + groups.Replace(expression+"/*$")
	if pattern, ok := patterns.Load(expression); ok {
		return pattern.(*regexp.Regexp), nil
	}
	pattern, err := regexp.Compile(expression)
	if err == nil {
		patterns.Store(expression, pattern)
	}
	return pattern, err
}

// servedPaths returns path as the route serves it: with the constant parts folded and every param as sent and,
// unless allowAmbiguousSlashes is set, as its clean name. A path the route does not match counts as constant.
func servedPaths(route *regexp.Regexp, path string, fold func(string) string, allowAmbiguousSlashes bool) ([]string, bool) {
	params := route.FindStringSubmatchIndex(fold(path))
	if params == nil {
		// Optional params at the end can be missing together with the slash in front of them.
		path += strings.Repeat("/", route.NumSubexp())
		params = route.FindStringSubmatchIndex(fold(path))
	}
	served, at := []string{""}, 0
	for i := 2; i < len(params) && params[i] >= 0; i += 2 {
		param := path[params[i]:params[i+1]]
		name, ok := cleanName(param)
		if allowAmbiguousSlashes {
			name, ok = param, true
		}
		for j, start := range served {
			start += fold(path[at:params[i]])
			served[j] = start + param
			if name != param {
				served = append(served, start+name)
			}
		}
		if !ok || len(served) > maxPaths {
			return nil, false
		}
		at = params[i+1]
	}
	for i, start := range served {
		served[i] = cmp.Or(utils.TrimRight(start+fold(path[at:]), '/'), "/")
	}
	return served, true
}

// respell writes the escapes of path one way: raw where a path may hold the byte, escaped elsewhere.
func respell(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		if name, err := url.PathUnescape(segment); err == nil {
			segments[i] = rawDelims.Replace(url.PathEscape(name))
		}
	}
	return strings.Join(segments, "/")
}

// cleanName returns param as the name that SendFile, filepath.Join and the file system see: all separators are
// slashes, and empty and "." segments are gone. It reports false for a "..", as only the handler knows where it
// leads.
func cleanName(param string) (string, bool) {
	names := strings.Split(slashes.Replace(param), "/")
	names = slices.DeleteFunc(names, func(name string) bool { return name == "" || name == "." })
	return strings.Join(names, "/"), !slices.Contains(names, "..")
}

// appendNew appends those of more that paths does not hold yet.
func appendNew(paths []string, more ...string) []string {
	for _, path := range more {
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths
}
