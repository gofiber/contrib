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
	// maxReadings is the most readings of a path by one route that are told apart.
	maxReadings = 4 * maxPaths
	// maxParams is the most params a route of Fiber can have.
	maxParams = 30
)

var (
	// padding is put behind a path, as optional params at its end can be missing along with the slash in front.
	padding = strings.Repeat("/", maxParams)
	// plainPath matches a path that the router and every handler read as it is, apart from its letter case. A dot
	// needs another byte of the name behind it, as a param could be a dot segment otherwise. And a segment has to start
	// with a letter or digit: ":from" ends in a slash if the route "/:from-:to" serves "/a/-b".
	plainPath = regexp.MustCompile(`^(?:/|(?:/[a-zA-Z0-9](?:\.?[\w~!$&'()*+,;=:@-])*)+)$`)
	// slashes turns what a handler may take for a slash into one.
	slashes = strings.NewReplacer("%2F", "/", "%5C", "/", `\`, "/")
	// rawDelims undoes url.PathEscape for the bytes a path may hold as they are.
	rawDelims = strings.NewReplacer("%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*", "%2C", ",", "%3B", ";")
	// textInParam is set for the versions of Fiber that take the text behind a constraint for a part of the param.
	textInParam = !fiber.RoutePatternMatch("/1x", "/:n<int>x")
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
	routes := c.App().Stack()[slices.Index(cfg.RequestMethods, c.Method())]
	if plainPath.MatchString(path) && fold(path) == path && !slices.ContainsFunc(routes, func(route *fiber.Route) bool {
		return len(route.Params) > 0 && mayServe(route, path) && sharesSegment(route)
	}) {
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
	endpoint, host := c.Endpoint(), servedHost(c)
	exact := cfg
	exact.CaseSensitive = true
	for _, route := range routes {
		if !mayServe(route, path) || !servesHost(route, host) {
			continue
		}
		known := len(paths)
		pattern, ok := routePattern(route, fold)
		if !ok || !serve(pattern...) {
			return nil, false
		}
		if route.IsMiddleware() {
			pattern[len(pattern)-1] += "/"
			if !serve(append(pattern, "+")...) {
				return nil, false
			}
			// A Use on "/apiV1" in front of "/apiV1/getUser" asks for "/apiv1/getUser", which no policy names. So
			// that is left out if the path is spelled as registered. Otherwise it may be what answers the request.
			if len(paths) > known && endpoint != nil && strings.HasPrefix(endpoint.Path, route.Path) &&
				fiber.RoutePatternMatch(path, endpoint.Path, exact) {
				paths = paths[:known]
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

// mayServe reports whether the route can serve the path. Most routes differ from it before their first param already.
func mayServe(route *fiber.Route, path string) bool {
	lead := utils.TrimRight(route.Path, '/')
	if i := strings.IndexAny(lead, `:*+\`); i >= 0 {
		lead = lead[:i]
	}
	if len(lead) == len(path)+1 {
		lead = strings.TrimSuffix(lead, "/") // "/docs/:id?" serves "/docs"
	}
	return lead != "" && utils.HasPrefixFold(path, lead)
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

// routePattern returns the folded path of the route, cut in front of every param. Those parts begin with ":", "~" if the
// param is optional or "+" for a wildcard. It reports false if Fiber finds another number of params.
func routePattern(route *fiber.Route, fold func(string) string) ([]string, bool) {
	rest := fold(route.Path)
	parts := []string{""}
	for rest != "" {
		start := nextParam(rest)
		parts[len(parts)-1] += fiber.RemoveEscapeChar(rest[:start])
		if rest = rest[start:]; rest == "" {
			break
		}
		kind, end := "+", 1
		if rest[0] == ':' {
			if kind, end = ":", paramEnd(rest); rest[end-1] == '?' {
				kind = "~"
			}
		}
		parts, rest = append(parts, kind), rest[end:]
	}
	parts[len(parts)-1] = utils.TrimRight(parts[len(parts)-1], '/')
	return parts, len(parts)-1 == len(route.Params)
}

// sharesSegment reports whether a param of the route has more than a slash behind it in its segment. Such a param can be
// a dot or hold a slash where the path looks plain, and its clean name is another one.
func sharesSegment(route *fiber.Route) bool {
	rest, params := route.Path, 0
	for {
		if rest = rest[nextParam(rest):]; rest == "" {
			return params != len(route.Params)
		}
		params++
		end := 1
		if rest[0] == ':' {
			end = paramEnd(rest)
		}
		if rest = rest[end:]; rest != "" && rest[0] != '/' {
			return true
		}
	}
}

// nextParam returns where the first param of the pattern starts. Behind a constant part, only the last one of several
// start characters in a row starts a param, unless the first of them is a "*".
func nextParam(pattern string) int {
	for i := range len(pattern) {
		if !isParamStart(pattern[i]) || i > 0 && pattern[i-1] == '\\' {
			continue
		}
		for first := pattern[i]; i > 0 && first != '*' && i+1 < len(pattern) && isParamStart(pattern[i+1]); {
			i++
		}
		return i
	}
	return len(pattern)
}

func isParamStart(b byte) bool {
	return b == ':' || b == '*' || b == '+'
}

// paramEnd returns where the named param at the start of the pattern ends, with its constraints and its "?".
func paramEnd(pattern string) int {
	opened, closed, end := 0, 0, 1
	for ; end < len(pattern); end++ {
		escaped := end > 1 && pattern[end-1] == '\\'
		if opened == 0 && pattern[end] == '<' && !escaped {
			opened = end
		} else if opened > 0 && pattern[end] == '>' && !escaped {
			closed = end
		} else if (opened == 0) == (closed == 0) && strings.IndexByte(`/-.:\?`, pattern[end]) >= 0 {
			break
		}
	}
	if closed > 0 && !textInParam {
		end = closed + 1
	}
	if end < len(pattern) && pattern[end] == '?' {
		end++
	}
	return end
}

// servedPaths returns the padded path as a route with the pattern can serve it: the constant parts folded, and every
// param as sent and, unless allowAmbiguousSlashes is set, as its clean name. It returns none if the pattern does not
// match, and reports false if the enforcer cannot judge the path.
func servedPaths(pattern []string, path, folded string, allowAmbiguousSlashes bool) ([]string, bool) {
	var paths []string
	sent := len(path) - len(padding)
	for end := sent; end <= min(sent+len(pattern), len(path)); end++ {
		for i, way := range readings(pattern, path[:end], folded[:end], allowAmbiguousSlashes) {
			if !way.judged {
				return nil, false
			}
			paths = appendNew(paths, cmp.Or(utils.TrimRight(way.served, '/'), "/"))
			if i == 0 && !allowAmbiguousSlashes {
				// An empty param leaves two slashes in a row, so the path as a whole has a clean name too.
				name, _ := cleanName(way.served)
				paths = appendNew(paths, "/"+name)
			}
		}
	}
	return paths, true
}

// reading is a way for a route to read a path up to a place in it: what it serves there so far, and whether the
// enforcer can judge that.
type reading struct {
	served string
	at     int
	judged bool
}

// readings returns the ways in which the router may find the pattern in path, which has as much of the padding as it may
// need. Those that come to the same are one, so that many optional params next to each other do not multiply them.
func readings(pattern []string, path, folded string, allowAmbiguousSlashes bool) []reading {
	if !strings.HasPrefix(folded, pattern[0]) || len(pattern) == 1 && folded != pattern[0] {
		return nil
	}
	unpadded, ways := len(utils.TrimRight(path, '/')), []reading{{served: pattern[0], at: len(pattern[0]), judged: true}}
	for i := 1; i < len(pattern); i++ {
		constant := pattern[i][1:]
		var longer []reading
		for _, way := range ways {
			for _, length := range paramLengths(pattern[i:], folded[way.at:]) {
				param, next := path[way.at:way.at+length], reading{at: way.at + length + len(constant)}
				if !strings.HasPrefix(folded[way.at+length:], constant) || i == len(pattern)-1 && next.at != len(path) {
					continue
				}
				name, ok := param, true
				if !allowAmbiguousSlashes {
					if name, ok = cleanName(param); pattern[i][0] == '+' {
						name = withSlashes(way.served, param, name, constant)
					}
				}
				if next.judged = way.judged && ok && len(longer) < maxReadings; !next.judged {
					longer = appendNew(longer, next)
					continue
				}
				for _, param := range []string{param, name} {
					next.served = way.served + param + constant
					if next.at >= unpadded {
						next.served = utils.TrimRight(next.served, '/')
					}
					longer = appendNew(longer, next)
				}
			}
		}
		ways = longer
	}
	return ways
}

// paramLengths returns how long the first param of the pattern can be in path, the way the router looks for its end.
func paramLengths(pattern []string, path string) []int {
	wildcard := pattern[0][0] == '+'
	inFront := len(pattern) > 1 && pattern[0][1:] == "" // of another param
	// A param ends at the next constant part, also if other params are in front of that.
	var next string
	for _, part := range pattern {
		if next = part[1:]; next != "" {
			break
		}
	}
	find := func(text string) int {
		if at := strings.Index(path, text); at >= 0 {
			return at
		}
		return len(path)
	}
	text := cmp.Or(utils.TrimRight(next, '/'), next) // what the router looks for
	switch {
	case wildcard && next != "":
		var lengths []int
		for _, path := range []string{path, utils.TrimRight(path, '/')} {
			length, count := find(text), strings.Count(path, text)
			if count > 1 {
				// From the right, as often as the rest of the pattern has the text.
				length = len(path)
				for range min(count, strings.Count(strings.Join(pattern, ""), text)) {
					length = strings.LastIndex(path[:length], text)
				}
			}
			lengths = appendNew(lengths, length, max(strings.LastIndex(path, next), 0)) // or where the text ends a segment
		}
		return lengths
	case wildcard:
		return []int{len(path)}
	case inFront:
		lengths := []int{min(len(path), 1)}
		if pattern[1][0] == '+' {
			// It ends with its segment, in front of the text at the end of that or where the text is found first.
			segment, _, _ := strings.Cut(path, "/")
			tail, _, _ := strings.Cut(text, "/")
			lengths = appendNew([]int{len(segment)}, len(strings.TrimSuffix(segment, tail)), find(text))
		}
		if pattern[0] == "~" {
			lengths = appendNew(lengths, 0) // left out if the rest does not match otherwise
		}
		return lengths
	case next == "" || next[0] == '/':
		return []int{find("/")}
	default:
		return []int{find(next)}
	}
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

// withSlashes returns the clean name of a wildcard that is between before and after. It keeps one slash where the param
// has any at an end that is inside a segment, as "/files*" serves "/files/a".
func withSlashes(before, param, name, after string) string {
	param = slashes.Replace(param)
	if name != "" && strings.HasSuffix(param, "/") && !strings.HasPrefix(after, "/") {
		name += "/"
	}
	if strings.HasPrefix(param, "/") && !strings.HasSuffix(before, "/") {
		name = "/" + name
	}
	return name
}

// appendNew appends those of more that list does not hold yet.
func appendNew[T comparable](list []T, more ...T) []T {
	for _, value := range more {
		if !slices.Contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}
