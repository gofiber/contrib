package opa

import (
	"math/rand/v2"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// routePart is a constant part of a route, or a param of the kind ":", "?", "*" or "+".
type routePart struct {
	text, kind string
}

func randomRoute(r *rand.Rand) ([]routePart, string) {
	texts, constraint := []string{"/", "/a", "/a/", "/Ed/", "-", "-a", ".", ".js", "/5%/", "/:s"}, ""
	if !textInParam {
		texts, constraint = append(texts, "a", "x/"), "<minLen(1)>"
	}
	parts, route := []routePart{{text: "/"}}, "/"
	for i := range 2 + r.IntN(5) {
		last := parts[len(parts)-1]
		if last.kind != "" && r.IntN(5) < 2 {
			text := texts[r.IntN(len(texts))]
			parts, route = append(parts, routePart{text: text}), route+strings.ReplaceAll(text, ":", `\:`)
			continue
		}
		kind := []string{":", "?", ":", "?", "*", "+"}[r.IntN(6)]
		switch {
		case last.kind == "+" && parts[len(parts)-2].kind == "":
			continue // "/+:a" holds a literal "+"
		case kind == ":" || kind == "?":
			route += ":p" + strconv.Itoa(i) + constraint + strings.Trim(kind, ":")
		case last.kind == ":" && constraint == "":
			continue // "/:a*" is one param
		default:
			route += kind
		}
		parts = append(parts, routePart{kind: kind})
	}
	return parts, route
}

func randomPath(r *rand.Rand, parts []routePart) string {
	values := []string{"a", "X", "1", "x", "/", "-", ".", "..", "%2F", "%40", "/a", "/ed", "ed", ".js", "a-"}
	path := ""
	for _, part := range parts {
		text := strings.ReplaceAll(part.text, "%", "%25")
		if r.IntN(6) == 0 {
			text = strings.ToUpper(text)
		}
		path += text
		if part.kind != "" {
			for range r.IntN(4) {
				path += values[r.IntN(len(values))]
			}
		}
	}
	return path
}

// spell returns the path that the params spell in the route, as they are and with their clean names.
func spell(t *testing.T, parts []routePart, params []string) (string, string) {
	t.Helper()
	raw, clean := "", ""
	for i, part := range parts {
		if part.kind == "" {
			raw, clean = raw+part.text, clean+part.text
			continue
		}
		param := params[0]
		params = params[1:]
		name, ok := cleanName(param)
		if !ok {
			t.Errorf("the param %q was let through", param)
		}
		if part.kind == "*" || part.kind == "+" {
			after := ""
			if i+1 < len(parts) {
				after = parts[i+1].text
			}
			name = withSlashes(clean, param, name, after)
		}
		raw, clean = raw+param, clean+name
	}
	return raw, clean
}

// However Fiber splits a path into params, the policy has to be asked for what they spell.
func TestRoutePathsHoldTheParams(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	trim := func(path string) string { return utils.TrimRight(path, '/') }
	// An empty name leaves slashes in a row, which the policy is asked about as one.
	join := func(path string) string {
		return trim(strings.ReplaceAll(strings.ReplaceAll(path, "//", "/"), "//", "/"))
	}
	served := 0
	for range 4000 {
		if t.Failed() {
			return
		}
		cfg := fiber.Config{StrictRouting: r.IntN(2) == 0, CaseSensitive: r.IntN(2) == 0, UnescapePath: r.IntN(3) == 0}
		parts, route := randomRoute(r)
		folded := slices.Clone(parts)
		for i := range folded {
			if !cfg.CaseSensitive {
				folded[i].text = strings.ToLower(folded[i].text)
			}
		}

		var asked []string
		app := fiber.New(cfg)
		app.Use(func(c fiber.Ctx) error {
			var ok bool
			if asked, ok = routePaths(c, c.Method(), false); !ok {
				return c.SendStatus(fiber.StatusForbidden)
			}
			return c.Next()
		})
		prefix := r.IntN(3) == 0
		handler := func(c fiber.Ctx) error {
			served++
			var params []string
			for _, name := range c.Route().Params {
				params = append(params, c.Params(name))
			}
			raw, clean := spell(t, folded, params)
			if prefix {
				raw, clean = trim(raw), trim(clean)
				rest := c.Path()[min(len(raw), len(c.Path())):]
				raw, clean = raw+rest, clean+rest
			}
			if !slices.ContainsFunc(asked, func(path string) bool { return trim(path) == trim(raw) }) ||
				!slices.ContainsFunc(asked, func(path string) bool { return join(path) == join(clean) }) {
				t.Errorf("%q serves %q as %q and %q, the policy is asked for %q", route, c.Path(), raw, clean, asked)
			}
			return nil
		}
		if prefix {
			app.Use(route, handler)
		} else {
			app.Get(route, handler)
		}

		for range 25 {
			if _, err := app.Test(httptest.NewRequest(fiber.MethodGet, randomPath(r, parts), nil)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if served < 10000 {
		t.Errorf("only %d requests reached a handler", served)
	}
}
