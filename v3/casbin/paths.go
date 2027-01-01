package casbin

import (
	"cmp"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

const (
	// maxPaths is the most spellings of its path a request is enforced with. One that has more is refused.
	maxPaths = 16
	// maxParams is the most params a route of Fiber can have.
	maxParams = 30
)

var (
	// padding is put behind a path, as optional params at its end can be missing along with the slash in front.
	padding = strings.Repeat("/", maxParams)
	// plainPath matches a path that the router and every handler read as it is, apart from its letter case. A dot
	// needs another byte of the name behind it, as a param could be a dot segment otherwise.
	plainPath = regexp.MustCompile(`^(?:/|(?:/(?:\.?[\w~!$&'()*+,;=:@-])+)+)$`)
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
	folded := make([]string, len(sent))
	for i, path := range sent {
		sent[i] = utils.TrimRight(path, '/') + padding
		folded[i] = fold(sent[i])
	}
	paths := []string{path}
	serve := func(pattern ...string) bool {
		for i, path := range sent {
			served, ok := servedPaths(pattern, path, folded[i], allowAmbiguousSlashes)
			if paths = appendNew(paths, served...); !ok || len(paths) > maxPaths {
				return false
			}
		}
		return true
	}
	// Any path, as a Use on the root serves it.
	if !serve("/", "+") {
		return nil, false
	}
	// Endpoint leaves out the handlers of a Use and what runs after a Next, so every route is looked at.
	endpoint, slashed, host := c.Endpoint(), path+"/", servedHost(c)
	registered := endpoint != nil && asRegistered(endpoint, sent[0], folded[0])
	for _, route := range c.App().Stack()[slices.Index(cfg.RequestMethods, c.Method())] {
		// Most routes differ from the path before their first param already.
		lead := route.Path
		if i := strings.IndexAny(lead, `:*+\`); i >= 0 {
			lead = lead[:i]
		}
		if route.Path == "/" || !utils.HasPrefixFold(slashed, lead) || !servesHost(route, host) {
			continue
		}
		// A Use on "/apiV1" in front of "/apiV1/getUser" would ask for "/apiv1/getUser", which no policy names. So
		// it is left out if the path is spelled as registered. Otherwise it may be what answers the request.
		if registered && route.IsMiddleware() && strings.HasPrefix(endpoint.Path, route.Path) {
			continue
		}
		pattern, err := routePattern(route)
		if err != nil || !serve(pattern...) {
			return nil, false
		}
		if route.IsMiddleware() {
			pattern[len(pattern)-1] += "/"
			if !serve(append(pattern, "+")...) {
				return nil, false
			}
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

// servedHost returns the host as Domain routes match it.
func servedHost(c fiber.Ctx) string {
	return utilsstrings.ToLower(utils.TrimRight(c.Hostname(), '.'))
}

// servesHost reports whether the route can serve the host: it is behind no Domain, or all of them match. A param of a
// Domain matches any label here, also one that the router rejects, as no route may be left out by mistake.
func servesHost(route *fiber.Route, host string) bool {
	for _, domain := range route.Domains() {
		if !slices.EqualFunc(strings.Split(domain, "."), strings.Split(host, "."), func(part, label string) bool {
			return part == label || strings.HasPrefix(part, ":")
		}) {
			return false
		}
	}
	return true
}

// routePattern returns the path of the route as the router compares it, cut in front of every param. The parts behind
// the first one begin with ":" for a param or "+" for a wildcard.
func routePattern(route *fiber.Route) ([]string, error) {
	params := make(fiber.Map, len(route.Params))
	for _, param := range route.Params {
		params[param] = "\x00:"
		if strings.IndexAny(param, "*+") == 0 {
			params[param] = "\x00+"
		}
	}
	link, err := route.URL(params)
	return strings.Split(utils.TrimRight(link, '/'), "%00"), err
}

// asRegistered reports whether the padded path has the constant parts of the route in the letter case they are
// registered in.
func asRegistered(route *fiber.Route, path, folded string) bool {
	pattern, err := routePattern(route)
	cuts, rest, found := cutPath(pattern, folded), fiber.RemoveEscapeChar(route.Path), err == nil
	for i := 0; i < len(cuts) && found; i += 2 {
		_, rest, found = strings.Cut(rest, path[cuts[i]:cuts[i+1]])
	}
	return found && cuts != nil
}

// servedPaths returns the padded path as a route with the pattern serves it: the constant parts folded, and every
// param as sent and, unless allowAmbiguousSlashes is set, as its clean name. It returns none if the pattern does not
// match, and reports false if the policy cannot judge the path.
func servedPaths(pattern []string, path, folded string, allowAmbiguousSlashes bool) ([]string, bool) {
	cuts := cutPath(pattern, folded)
	if cuts == nil {
		return nil, true
	}

	served := []string{folded[:cuts[1]]}
	for i := 2; i < len(cuts); i += 2 {
		param, constant := path[cuts[i-1]:cuts[i]], folded[cuts[i]:cuts[i+1]]
		name, ok := cleanName(param)
		if allowAmbiguousSlashes {
			name, ok = param, true
		}
		for j, start := range served {
			served[j] = start + param + constant
			if name != param {
				served = append(served, start+name+constant)
			}
		}
		if !ok || len(served) > maxPaths {
			return nil, false
		}
	}
	for i, path := range served {
		served[i] = cmp.Or(utils.TrimRight(path, '/'), "/")
	}
	if !allowAmbiguousSlashes {
		// An empty param leaves two slashes in a row, so the path as a whole has a clean name too.
		name, _ := cleanName(served[0])
		served = append(served, "/"+name)
	}
	return served, true
}

// cutPath returns where each constant part of the pattern starts and ends in the padded path, with a param between
// two of them. It returns none if the pattern does not match.
func cutPath(pattern []string, path string) []int {
	end := len(path) - len(padding)
	for last := min(end+len(pattern), len(path)); end <= last; end++ {
		if cuts := findParams(pattern, path[:end]); cuts != nil {
			return cuts
		}
	}
	return nil
}

// findParams is cutPath for a path without padding. It finds the params the way the router does it.
func findParams(pattern []string, path string) []int {
	if !strings.HasPrefix(path, pattern[0]) {
		return nil
	}
	at := len(pattern[0])
	cuts := append(make([]int, 0, 2*len(pattern)), 0, at)
	for i, part := range pattern[1:] {
		wildcard, text := strings.HasPrefix(part, "+"), part[min(1, len(part)):]
		rest, behind := path[at:], pattern[i+2:]
		end := len(rest)
		switch {
		case wildcard && text != "":
			// From the right, as often as the rest of the pattern has the text.
			for range min(strings.Count(strings.Join(pattern[i+1:], ""), text), strings.Count(rest, text)) {
				end = strings.LastIndex(rest[:end], text)
			}
		case wildcard:
		case text == "" && len(behind) > 0:
			// In front of another param it has one byte, and none in front of a wildcard.
			end = min(end, 1)
			if strings.HasPrefix(behind[0], "+") {
				end = 0
			}
		case text == "" || text[0] == '/':
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				end = slash
			}
		default:
			end = strings.Index(rest, text)
		}
		if end < 0 || !strings.HasPrefix(rest[end:], text) {
			return nil
		}
		cuts = append(cuts, at+end, at+end+len(text))
		at += end + len(text)
	}
	if at != len(path) {
		return nil
	}
	return cuts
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
