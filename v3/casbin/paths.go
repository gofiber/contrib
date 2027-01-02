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
	// needs another byte of the name behind it, as a param could be a dot segment otherwise.
	plainPath = regexp.MustCompile(`^(?:/|(?:/(?:\.?[\w~!$&'()*+,;=:@-])+)+)$`)
	// escaped matches what stands for itself in the path of a route, as the colon in `/v1\:run` does.
	escaped = regexp.MustCompile(`\\.`)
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
	registered := endpoint != nil && asRegistered(endpoint, sent[0])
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
// the first one begin with ":" for a param, "~" for one that may be optional or "+" for a wildcard.
func routePattern(route *fiber.Route) ([]string, error) {
	params, rest := make(fiber.Map, len(route.Params)), escaped.ReplaceAllString(route.Path, "")
	for _, param := range route.Params {
		kind := "\x00:"
		if strings.IndexAny(param, "*+") == 0 {
			kind = "\x00+"
		} else if _, rest, _ = strings.Cut(rest, ":"+param); strings.HasPrefix(rest, "?") ||
			strings.HasPrefix(rest, "<") && strings.Contains(rest, ">?") || params[param] == "\x00~" {
			kind = "\x00~"
		}
		params[param] = kind
	}
	link, err := route.URL(params)
	return strings.Split(utils.TrimRight(link, '/'), "%00"), err
}

// asRegistered reports whether the padded path has the constant parts of the route in the letter case they are
// registered in.
func asRegistered(route *fiber.Route, path string) bool {
	pattern, err := routePattern(route)
	rest := fiber.RemoveEscapeChar(route.Path)
	for i, part := range pattern {
		kind, text := part[:min(i, 1)], part[min(i, 1):]
		at := strings.Index(utilsstrings.ToLower(rest), utilsstrings.ToLower(text))
		if at < 0 {
			return false
		}
		pattern[i] = kind + rest[at:at+len(text)]
		rest = rest[at+len(text):]
	}
	served, _ := servedPaths(pattern, path, path, true)
	return err == nil && served != nil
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
				name, ok := cleanName(param)
				if allowAmbiguousSlashes {
					name, ok = param, true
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
		lengths := []int{max(strings.LastIndex(path, next), 0)} // in a prefix, where the text ends a segment
		for _, path := range []string{path, utils.TrimRight(path, '/')} {
			length, count := find(text), strings.Count(path, text)
			if count > 1 {
				// From the right, as often as the rest of the pattern has the text.
				length = len(path)
				for range min(count, strings.Count(strings.Join(pattern, ""), text)) {
					length = strings.LastIndex(path[:length], text)
				}
			}
			lengths = appendNew(lengths, length)
		}
		return lengths
	case wildcard:
		return []int{len(path)}
	case inFront:
		length := 0
		if pattern[1][0] != '+' {
			length = min(len(path), 1)
		} else if next != "" {
			length = find(text)
		}
		if pattern[0] == "~" {
			return appendNew([]int{length}, 0) // left out if the rest does not match otherwise
		}
		return []int{length}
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

// appendNew appends those of more that list does not hold yet.
func appendNew[T comparable](list []T, more ...T) []T {
	for _, value := range more {
		if !slices.Contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}
