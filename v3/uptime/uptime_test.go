package uptime

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httptest"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/contrib/v3/uptime/internal/storage"
	"github.com/gofiber/fiber/v3"
	fiberlog "github.com/gofiber/fiber/v3/log"
	fiberredis "github.com/gofiber/storage/redis/v3"
)

func TestConfigDefaults(t *testing.T) {
	t.Parallel()

	cfg := normalizedTestConfig(t, Config{ServiceID: "api"})

	requireEqual(t, "api", cfg.ServiceName)
	requireEqual(t, defaultSampleInterval, cfg.SampleInterval)
	requireEqual(t, defaultRetentionDays, cfg.RetentionDays)
	requireEqual(t, defaultDaysToShow, cfg.DaysToShow)
	requireEqual(t, defaultStorageKeyPrefix, cfg.StorageKeyPrefix)
	requireEqual(t, defaultUIPath, cfg.UI.Path)
	requireEqual(t, defaultUITitle, cfg.UI.Title)
	requireEqual(t, defaultUIDescription, cfg.UI.Description)
	requireEqual(t, defaultUIFooter, cfg.UI.Footer)
	requireEqual(t, "", cfg.UI.FaviconURL)
	requireEqual(t, defaultGreenThreshold, cfg.UI.GreenThreshold)
	requireEqual(t, defaultYellowThreshold, cfg.UI.YellowThreshold)
	requireEqual(t, LayoutLines, cfg.UI.Layout)
	requireEqual(t, false, cfg.UI.DisableLayoutSwitch)
	requireEqual(t, ConfigDefault.UI.Layout, cfg.UI.Layout)
}

func TestConfigLayouts(t *testing.T) {
	t.Parallel()

	for _, layout := range []Layout{LayoutLines, LayoutBars, LayoutCalendar, LayoutTable, LayoutClassic} {
		cfg := normalizedTestConfig(t, Config{
			ServiceID: "api",
			UI:        UIConfig{Layout: layout, DisableLayoutSwitch: true},
		})
		requireEqual(t, layout, cfg.UI.Layout)
		requireEqual(t, true, cfg.UI.DisableLayoutSwitch)
	}

	// Only the exact values are accepted, so that a typo is noticed at startup.
	for _, layout := range []Layout{"grid", "Lines", " table"} {
		_, err := Config{App: fiber.New(), ServiceID: "api", UI: UIConfig{Layout: layout}}.normalized()
		requireError(t, err)
		requireContains(t, err.Error(), "uptime: ui layout must be")
	}
}

func TestUIConfigStaysComparable(t *testing.T) {
	t.Parallel()

	// Callers may compare UIConfig values, so a slice, map, or func field would
	// be a breaking change.
	requireEqual(t, UIConfig{Layout: LayoutTable}, UIConfig{Layout: LayoutTable})
	requireNotEqual(t, UIConfig{}, UIConfig{Layout: LayoutTable})
}

func TestConfigZeroThresholdsUseDefaults(t *testing.T) {
	t.Parallel()

	cfg := normalizedTestConfig(t, Config{
		ServiceID: "api",
		UI: UIConfig{
			GreenThreshold:  0,
			YellowThreshold: 0,
		},
	})

	requireEqual(t, defaultGreenThreshold, cfg.UI.GreenThreshold)
	requireEqual(t, defaultYellowThreshold, cfg.UI.YellowThreshold)
}

func TestConfigFaviconURLs(t *testing.T) {
	t.Parallel()

	tests := []string{
		"/assets/favicon.svg?v=1",
		"http://127.0.0.1:8080/favicon.ico",
		"https://cdn.example.com/favicon.png",
		"HTTPS://cdn.example.com/favicon.svg",
	}
	for _, faviconURL := range tests {
		faviconURL := faviconURL
		t.Run(faviconURL, func(t *testing.T) {
			t.Parallel()
			cfg := normalizedTestConfig(t, Config{
				ServiceID: "api",
				UI: UIConfig{
					FaviconURL: faviconURL,
				},
			})
			requireEqual(t, faviconURL, cfg.UI.FaviconURL)
		})
	}
}

func TestConfigEndpointDefaults(t *testing.T) {
	t.Parallel()

	headers := map[string]string{"X-Probe": "uptime"}
	cfg := normalizedTestConfig(t, Config{
		Endpoints: []EndpointConfig{
			{
				ID:      "health",
				URL:     "https://example.com/health",
				Headers: headers,
			},
		},
	})

	requireEqual(t, "", cfg.ServiceID)
	requireLen(t, cfg.Endpoints, 1)
	requireEqual(t, "health", cfg.Endpoints[0].Name)
	requireEqual(t, http.MethodGet, cfg.Endpoints[0].Method)
	requireEqual(t, defaultSampleInterval, cfg.Endpoints[0].Interval)
	requireEqual(t, defaultEndpointTimeout, cfg.Endpoints[0].Timeout)
	requireLen(t, cfg.Endpoints[0].ExpectedStatusCodes, 0)

	headers["X-Probe"] = "changed"
	requireEqual(t, "uptime", cfg.Endpoints[0].Headers["X-Probe"])
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		config  Config
		wantErr error
	}{
		{name: "missing app", config: Config{ServiceID: "api"}},
		{name: "missing service id", config: Config{}},
		{
			name: "sample interval too small",
			config: Config{
				ServiceID:      "api",
				SampleInterval: time.Millisecond,
			},
		},
		{
			name: "retention days invalid",
			config: Config{
				ServiceID:     "api",
				RetentionDays: -1,
			},
		},
		{
			name: "days to show invalid",
			config: Config{
				ServiceID:  "api",
				DaysToShow: -1,
			},
		},
		{
			name: "threshold order invalid",
			config: Config{
				ServiceID: "api",
				UI: UIConfig{
					GreenThreshold:  0.90,
					YellowThreshold: 0.95,
				},
			},
		},
		{
			name: "green threshold below range",
			config: Config{
				ServiceID: "api",
				UI: UIConfig{
					GreenThreshold:  -0.1,
					YellowThreshold: 0.9,
				},
			},
		},
		{
			name: "yellow threshold above range",
			config: Config{
				ServiceID: "api",
				UI: UIConfig{
					GreenThreshold:  1,
					YellowThreshold: 1.1,
				},
			},
		},
		{
			name:    "favicon url scheme invalid",
			wantErr: ErrInvalidFaviconURL,
			config: Config{
				ServiceID: "api",
				UI: UIConfig{
					FaviconURL: "javascript:alert(1)",
				},
			},
		},
		{
			name:    "favicon url protocol relative",
			wantErr: ErrInvalidFaviconURL,
			config: Config{
				ServiceID: "api",
				UI: UIConfig{
					FaviconURL: "//example.com/favicon.svg",
				},
			},
		},
		{
			name:    "favicon url backslash authority",
			wantErr: ErrInvalidFaviconURL,
			config: Config{
				ServiceID: "api",
				UI: UIConfig{
					FaviconURL: `/\example.com/favicon.svg`,
				},
			},
		},
		{
			name: "endpoint id missing",
			config: Config{
				Endpoints: []EndpointConfig{{URL: "https://example.com/health"}},
			},
		},
		{
			name: "endpoint url missing",
			config: Config{
				Endpoints: []EndpointConfig{{ID: "health"}},
			},
		},
		{
			name: "endpoint url scheme invalid",
			config: Config{
				Endpoints: []EndpointConfig{{ID: "health", URL: "ftp://example.com/health"}},
			},
		},
		{
			name: "endpoint url host empty",
			config: Config{
				Endpoints: []EndpointConfig{{ID: "api", URL: "http://:8080/health"}},
			},
		},
		{
			name:    "favicon url host empty",
			wantErr: ErrInvalidFaviconURL,
			config: Config{
				ServiceID: "api",
				UI:        UIConfig{FaviconURL: "https://:443/favicon.svg"},
			},
		},
		{
			name: "endpoint interval too small",
			config: Config{
				Endpoints: []EndpointConfig{{ID: "health", URL: "https://example.com/health", Interval: time.Millisecond}},
			},
		},
		{
			name: "endpoint timeout invalid",
			config: Config{
				Endpoints: []EndpointConfig{{ID: "health", URL: "https://example.com/health", Timeout: -time.Second}},
			},
		},
		{
			name: "endpoint expected status invalid",
			config: Config{
				Endpoints: []EndpointConfig{{ID: "health", URL: "https://example.com/health", ExpectedStatusCodes: []int{99}}},
			},
		},
		{
			name: "endpoint duplicates service id",
			config: Config{
				ServiceID: "api",
				Endpoints: []EndpointConfig{
					{ID: "api", URL: "https://example.com/health"},
				},
			},
		},
		{
			name: "endpoint duplicate id",
			config: Config{
				Endpoints: []EndpointConfig{
					{ID: "health", URL: "https://example.com/health"},
					{ID: "health", URL: "https://example.com/ready"},
				},
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.name != "missing app" {
				tt.config.App = fiber.New()
			}
			_, err := tt.config.normalized()
			requireError(t, err)
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestRedisRetentionDays(t *testing.T) {
	t.Parallel()

	for _, days := range []int{0, 1, 90, 106750} {
		cfg := normalizedTestConfig(t, Config{ServiceID: "api", Store: new(fiberredis.Storage), RetentionDays: days})
		redisConfig, err := newRedisStoreConfig(cfg)
		requireNoError(t, err)
		requireEqual(t, time.Duration(cfg.RetentionDays+1)*24*time.Hour, redisConfig.StateTTL)
		_, err = configuredStore(cfg)
		requireNoError(t, err)
	}
	_, err := newRuntime(Config{App: fiber.New(), ServiceID: "api", Store: new(fiberredis.Storage), RetentionDays: 106751})
	if !errors.Is(err, ErrRetentionDaysOverflow) {
		t.Fatalf("error = %v, want ErrRetentionDaysOverflow", err)
	}
}

func TestCustomStoreRetentionDays(t *testing.T) {
	t.Parallel()

	for _, days := range []int{0, 106751, 200000, 1<<31 - 1} {
		u, err := newRuntime(Config{App: fiber.New(), ServiceID: "api", Storage: newSnapshotStore(), RetentionDays: days})
		requireNoError(t, err)
		requireNoError(t, u.close())
		if days == 0 {
			days = defaultRetentionDays
		}
		requireEqual(t, days, u.config.RetentionDays)
	}
}

func TestConfigClampsDaysToShow(t *testing.T) {
	t.Parallel()

	cfg := normalizedTestConfig(t, Config{
		ServiceID:     "api",
		RetentionDays: 7,
		DaysToShow:    30,
	})
	requireEqual(t, 7, cfg.DaysToShow)
}

func TestHandlerDashboardHTML(t *testing.T) {
	t.Parallel()

	up, app := newTestApp(t)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)
	bodyText := string(body)

	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, fiber.MIMETextHTMLCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
	requireContains(t, bodyText, "<title>Fiber Uptime</title>")
	requireContains(t, html.UnescapeString(bodyText), `<link rel="icon" href="`+defaultUIFaviconURL+`">`)
	requireContains(t, bodyText, `const apiPath = "/uptime/api/status";`)
	requireContains(t, bodyText, `id="summary-services"`)
	requireContains(t, bodyText, `id="summary-down"`)
	requireContains(t, bodyText, `id="summary-troubled"`)
	requireContains(t, bodyText, `const refreshMS =`)
	requireContains(t, bodyText, `10000`)
	requireContains(t, bodyText, `date.getFullYear() + "-" + pad(date.getMonth() + 1) + "-" + pad(date.getDate())`)
	requireContains(t, bodyText, `if (isZeroTime(value)) return "Never";`)
	requireContains(t, bodyText, `id="to-top"`)
	requireContains(t, bodyText, `let refreshInFlight = false;`)
	requireContains(t, bodyText, `signal: controller.signal`)
	requireContains(t, bodyText, `.hist:focus-within`)
	requireContains(t, bodyText, `@media (prefers-color-scheme: dark)`)
	requireContains(t, bodyText, up.config.ServiceID)
	requireContains(t, bodyText, `<html lang="en" data-layout="lines">`)
	requireContains(t, bodyText, `data-theme-choice="light"`)
	requireContains(t, bodyText, `data-theme-choice="dark"`)
	requireNotContains(t, bodyText, `data-background=`)
	requireNotContains(t, bodyText, `lang-toggle`)
}

func TestHandlerDashboardCustomFaviconURL(t *testing.T) {
	t.Parallel()

	const faviconURL = "/assets/favicon.svg?v=1"
	up := newSnapshotUptimeWithConfig(newSnapshotStore(), Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
		UI: UIConfig{
			FaviconURL: faviconURL,
		},
	})
	app := newSnapshotApp(up)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)
	requireContains(t, string(body), `<link rel="icon" href="/assets/favicon.svg?v=1">`)
}

func TestRenderDashboardHTMLSanitizesCustomFaviconURL(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(Config{
		UI: UIConfig{FaviconURL: "javascript:alert(1)"},
	}, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)
	requireContains(t, body, `<link rel="icon" href="#ZgotmplZ">`)
}

func TestHandlerHeadDashboard(t *testing.T) {
	t.Parallel()

	_, app := newTestApp(t)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)

	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, fiber.MIMETextHTMLCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
	requireNotEqual(t, "", resp.Header.Get(fiber.HeaderContentLength))
	requireNotEqual(t, "0", resp.Header.Get(fiber.HeaderContentLength))
	requireEqual(t, 0, len(body))
}

func TestHandlerHeadDashboardSurfacesSnapshotError(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.fail = true
	app := newSnapshotApp(newSnapshotUptime(store))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)

	requireEqual(t, fiber.StatusInternalServerError, resp.StatusCode)
	requireEqual(t, 0, len(body))
}

func TestHandlerStatusJSON(t *testing.T) {
	t.Parallel()

	_, app := newTestApp(t)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/uptime/api/status", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, fiber.MIMEApplicationJSONCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))

	var status StatusResponse
	requireNoError(t, json.NewDecoder(resp.Body).Decode(&status))
	requireLen(t, status.Services, 1)
	requireEqual(t, "api", status.Services[0].ID)
	requireEqual(t, "ok", status.Storage.Status)
}

func TestHandlerStatusJSONRedactsStorageError(t *testing.T) {
	t.Parallel()

	const sensitiveDetail = "postgres://app_user:secret@db-internal.prod.local/customerdb"
	u := newSnapshotUptime(newSnapshotStore())
	u.setLastError(errors.New(sensitiveDetail))
	app := newSnapshotApp(u)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/uptime/api/status", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)
	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireNotContains(t, string(body), sensitiveDetail)
	requireContains(t, string(body), `"last_error":"`+storageErrorPublicLabel+`"`)
}

func TestHandlerStatusHead(t *testing.T) {
	t.Parallel()

	_, app := newTestApp(t)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/uptime/api/status", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)

	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, fiber.MIMEApplicationJSONCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
	requireNotEqual(t, "", resp.Header.Get(fiber.HeaderContentLength))
	requireNotEqual(t, "0", resp.Header.Get(fiber.HeaderContentLength))
	requireEqual(t, 0, len(body))
}

func TestHandlerStatusHeadSurfacesSnapshotError(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.fail = true
	app := newSnapshotApp(newSnapshotUptime(store))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/uptime/api/status", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)

	requireEqual(t, fiber.StatusInternalServerError, resp.StatusCode)
	requireEqual(t, 0, len(body))
}

func TestHandlerMethodNotAllowed(t *testing.T) {
	t.Parallel()

	_, app := newTestApp(t)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	requireEqual(t, fiber.StatusMethodNotAllowed, resp.StatusCode)
	requireEqual(t, "GET, HEAD", resp.Header.Get(headerAllow))
}

func TestHandlerPassesThroughUnknownUIPath(t *testing.T) {
	t.Parallel()

	up := newSnapshotUptimeWithConfig(newSnapshotStore(), Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
	})

	app := fiber.New()
	app.Use(up.handler())
	app.Get("/uptime/custom", func(c fiber.Ctx) error {
		return c.SendString("custom")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/uptime/custom", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)

	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, "custom", string(body))
}

func TestHandlerPassesOnRefusedRequest(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/uptime", "/uptime/api/status"} {
		store := newSnapshotStore()
		passedOn := false
		app := fiber.New(fiber.Config{BodyLimit: 1})
		app.Use(newSnapshotUptime(store).handler(), func(c fiber.Ctx) error {
			passedOn = c.GetRespHeader(headerCacheControl) == ""
			return c.Next()
		})

		// For a request the server could not read, Test returns the read error and no response.
		_, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, strings.NewReader("too large")))
		requireError(t, err)
		requireEqual(t, true, passedOn)
		requireEqual(t, 0, store.listServicesCalls)
	}
}

func TestHandlerNext(t *testing.T) {
	t.Parallel()

	up := newSnapshotUptimeWithConfig(newSnapshotStore(), Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
		Next: func(fiber.Ctx) bool {
			return true
		},
	})

	app := fiber.New()
	app.All("/uptime", up.handler())

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	requireEqual(t, fiber.StatusNotFound, resp.StatusCode)
}

func TestHandlerPassesThroughOutsideUIPath(t *testing.T) {
	t.Parallel()

	up := newSnapshotUptimeWithConfig(newSnapshotStore(), Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
	})

	app := fiber.New()
	app.Use(up.handler())
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)

	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, "ok", string(body))
}

func TestHandlerWorksUnderGroupMount(t *testing.T) {
	t.Parallel()

	up := newSnapshotUptime(newSnapshotStore())
	app := fiber.New()
	group := app.Group("/admin")
	group.Use(up.handler())

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/admin/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })

	body, err := io.ReadAll(resp.Body)
	requireNoError(t, err)
	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireContains(t, string(body), `const apiPath = "/admin/uptime/api/status";`)

	resp, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/admin/uptime/api/status", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })
	requireEqual(t, fiber.StatusOK, resp.StatusCode)
	requireEqual(t, fiber.MIMEApplicationJSONCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
}

func TestHandlerWorksUnderPrefixMount(t *testing.T) {
	t.Parallel()

	up := newSnapshotUptime(newSnapshotStore())
	app := fiber.New()
	app.Use("/admin", up.handler())

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/admin/uptime", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })
	requireEqual(t, fiber.StatusOK, resp.StatusCode)

	resp, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/admin/uptime/api/status", nil))
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, resp.Body.Close()) })
	requireEqual(t, fiber.StatusOK, resp.StatusCode)
}

// Middleware that an application registers for the path of the page must not miss
// it, so no mount point serves the page at a second path.
func TestHandlerServesOnePathPerMount(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		mount, uiPath     string
		served, notServed []string
		caseSensitive     bool
	}{
		{"/api", "", []string{"/api/uptime", "/api/uptime/", "/api/uptime/api/status"}, []string{"/api//uptime", "/api//uptime/api/status"}, false},
		{"/api/", "", []string{"/api/uptime"}, []string{"/api//uptime"}, false},
		{"/api", "/api/uptime", []string{"/api/uptime", "/api/uptime/api/status"}, []string{"/api/api/uptime", "/api//api/uptime"}, false},
		{"/Api", "/api/uptime", []string{"/api/uptime"}, []string{"/Api/api/uptime", "/Api//api/uptime"}, false},
		{"/uptime", "", []string{"/uptime", "/uptime/api/status"}, []string{"/uptime/uptime"}, false},
		{"/up", "", []string{"/up/uptime"}, []string{"/uptime"}, false},
		{"/uptime/api/status", "", []string{"/uptime/api/status"}, []string{"/uptime/api/status/uptime"}, false},
		{"/ops/:region", "/ops/eu/uptime", []string{"/ops/eu/uptime"}, []string{"/ops/:region/ops/eu/uptime"}, false},
		{"/", "/", []string{"/", "/api/status"}, []string{"//api/status"}, false},
		{"/api", "/", []string{"/api", "/api/", "/api/api/status"}, []string{"/api/status", "/api//api/status"}, false},
		{"/api", "/API/uptime", []string{"/api/API/uptime"}, []string{"/API/uptime", "/api/uptime"}, true},
	} {
		handler := newSnapshotUptimeWithConfig(newSnapshotStore(), Config{
			ServiceID:      "api",
			SampleInterval: time.Second,
			UI:             UIConfig{Path: tt.uiPath},
		}).handler()
		subApp := fiber.New()
		subApp.Use(handler)
		for name, mounted := range map[string]any{"prefix": handler, "sub-app": subApp} {
			app := fiber.New(fiber.Config{CaseSensitive: tt.caseSensitive})
			app.Use(tt.mount, mounted)
			for status, paths := range map[int][]string{fiber.StatusOK: tt.served, fiber.StatusNotFound: tt.notServed} {
				for _, path := range paths {
					resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "http://example.com"+path, nil))
					requireNoError(t, err)
					requireNoError(t, resp.Body.Close())
					if resp.StatusCode != status {
						t.Errorf("%s %q with UI.Path %q: GET %s = %d, want %d", name, tt.mount, tt.uiPath, path, resp.StatusCode, status)
					}
				}
			}
		}
	}
}

func TestNewPanicsOnInvalidConfig(t *testing.T) {
	t.Parallel()

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	_ = New(Config{})
}

func TestNewPanicsWithoutApp(t *testing.T) {
	t.Parallel()

	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("expected panic")
		}
		if !strings.Contains(fmt.Sprint(recovered), ErrMissingApp.Error()) {
			t.Fatalf("panic = %v, want %v", recovered, ErrMissingApp)
		}
	}()
	_ = New(Config{ServiceID: "api"})
}

func TestNewPanicsWithoutStore(t *testing.T) {
	t.Parallel()

	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("expected panic")
		}
		if !strings.Contains(fmt.Sprint(recovered), ErrMissingStore.Error()) {
			t.Fatalf("panic = %v, want %v", recovered, ErrMissingStore)
		}
	}()
	_ = New(Config{App: fiber.New(), ServiceID: "api"})
}

func TestConfiguredStoreSelection(t *testing.T) {
	t.Parallel()

	redisStorage := new(fiberredis.Storage)

	selected, err := configuredStore(Config{Store: redisStorage})
	requireNoError(t, err)
	if _, ok := selected.(*storage.RedisStore); !ok {
		t.Fatalf("store = %T, want *storage.RedisStore", selected)
	}

	custom := newSnapshotStore()
	selected, err = configuredStore(Config{Storage: custom})
	requireNoError(t, err)
	requireNoError(t, selected.Init(context.Background()))
	requireNoError(t, selected.Close())
	requireEqual(t, 0, custom.initCalls)
	requireEqual(t, 0, custom.closeCalls)

	_, err = configuredStore(Config{Store: redisStorage, Storage: custom})
	if !errors.Is(err, ErrConflictingStorage) {
		t.Fatalf("error = %v, want %v", err, ErrConflictingStorage)
	}
	_, err = newRuntime(Config{
		App:       fiber.New(),
		Store:     redisStorage,
		Storage:   custom,
		ServiceID: "api",
	})
	if !errors.Is(err, ErrConflictingStorage) {
		t.Fatalf("newRuntime error = %v, want %v", err, ErrConflictingStorage)
	}

	_, err = configuredStore(Config{})
	if !errors.Is(err, ErrMissingStore) {
		t.Fatalf("error = %v, want %v", err, ErrMissingStore)
	}
}

func TestSnapshotBuildsFreshStatus(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)

	first, err := u.buildStatus(context.Background(), time.Now())
	requireNoError(t, err)
	requireLen(t, first.Services, 1)

	store.services[0].Name = "Updated API"
	second, err := u.buildStatus(context.Background(), time.Now())
	requireNoError(t, err)
	requireLen(t, second.Services, 1)
	requireEqual(t, "API", first.Services[0].Name)
	requireEqual(t, "Updated API", second.Services[0].Name)
}

func TestHandlerReusesSnapshotWithinSampleInterval(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.services[0].SampleInterval = time.Minute
	app := newSnapshotApp(newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Minute,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	}))

	for range 3 {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/uptime/api/status", nil))
		requireNoError(t, err)
		requireNoError(t, resp.Body.Close())
		requireEqual(t, fiber.StatusOK, resp.StatusCode)
	}
	requireEqual(t, 1, store.listServicesCalls)
}

// TestCachedSnapshotExpiresWithFastestService pins that a service probed faster
// than Config.SampleInterval sets the cache lifetime. Serving the global
// interval would report it up long after currentStatus turned it down.
func TestCachedSnapshotExpiresWithFastestService(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.services = append(store.services, storage.Service{
		ID:             "checkout",
		Name:           "Checkout",
		CreatedAt:      store.now.Add(-time.Hour),
		LastSeenAt:     store.now,
		SampleInterval: time.Second,
	})
	u := newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	_, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, time.Second, u.snapshotTTL)

	// Just inside the fastest interval the cache still answers; just outside it
	// the store is consulted again, well before the configured hour is up.
	u.snapshotCachedAt = time.Now().Add(-time.Millisecond)
	_, err = u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, 1, store.listServicesCalls)

	u.snapshotCachedAt = time.Now().Add(-time.Second)
	_, err = u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, 2, store.listServicesCalls)
}

func TestCachedSnapshotServesStaleStatusAfterRefreshError(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)
	first, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)

	u.snapshotCachedAt = time.Now().Add(-u.snapshotTTL)
	store.fail = true
	stale, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, first.GeneratedAt, stale.GeneratedAt)
	requireEqual(t, "degraded", stale.Storage.Status)
	// The backend's own message goes to the log, not to the public payload.
	requireEqual(t, storageErrorPublicLabel, stale.Storage.LastError)
}

// TestCachedSnapshotThrottlesFailedRefreshes pins that a failed refresh restarts
// the cache lifetime. Without it every request past the expiry would queue on
// snapshotMu behind another synchronous call to the store that is already down.
func TestCachedSnapshotThrottlesFailedRefreshes(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)
	_, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, 1, store.listServicesCalls)

	u.snapshotCachedAt = time.Now().Add(-u.snapshotTTL)
	store.fail = true
	first, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, 2, store.listServicesCalls)

	// The store stays broken, but the expiry has been pushed out, so the next
	// requests are answered from the degraded copy without touching it.
	for range 3 {
		stale, err := u.cachedSnapshot(context.Background())
		requireNoError(t, err)
		requireEqual(t, "degraded", stale.Storage.Status)
		requireEqual(t, first.GeneratedAt, stale.GeneratedAt)
	}
	requireEqual(t, 2, store.listServicesCalls)
}

func TestCachedSnapshotThrottlesFailedRefreshesWithoutCache(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.fail = true
	u := newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	for range 4 {
		_, err := u.cachedSnapshot(context.Background())
		requireError(t, err)
		requireContains(t, err.Error(), "store failed")
	}
	requireEqual(t, 1, store.listServicesCalls)
	requireEqual(t, 5*time.Second, u.snapshotTTL)

	u.snapshotCachedAt = time.Now().Add(-u.snapshotTTL)
	store.fail = false
	snapshot, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, 1, len(snapshot.Services))
	requireEqual(t, 2, store.listServicesCalls)
}

func TestCachedSnapshotDoesNotHoldCallerContextError(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.fail = true
	// A long interval gives the held error the 5s cap, so a slow run cannot outlast it.
	u := newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := u.cachedSnapshot(ctx)
	requireError(t, err)
	for range 3 {
		_, err = u.cachedSnapshot(context.Background())
		requireError(t, err)
		requireContains(t, err.Error(), "store failed")
	}
	requireEqual(t, 1, store.listServicesCalls)
	requireEqual(t, 5*time.Second, u.snapshotTTL)
}

// The snapshot is shared, so a request that has no time left must not fail the
// refresh for the requests after it.
func TestHandlerStatusIgnoresDeadlineOfOtherRequest(t *testing.T) {
	t.Parallel()

	u := newSnapshotUptime(newSnapshotStore())
	u.store = &contextStore{Store: u.store}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if c.Query("late") != "" {
			ctx, cancel := context.WithTimeout(c.Context(), 0)
			defer cancel()
			c.SetContext(ctx)
		}
		return c.Next()
	}, u.handler())
	get := func(path string) (status Snapshot) {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil))
		requireNoError(t, err)
		requireEqual(t, fiber.StatusOK, resp.StatusCode)
		requireNoError(t, json.NewDecoder(resp.Body).Decode(&status))
		requireNoError(t, resp.Body.Close())
		requireEqual(t, "ok", status.Storage.Status)
		return status
	}

	first := get("/uptime/api/status")
	u.snapshotCachedAt = time.Time{}
	get("/uptime/api/status?late=1")
	next := get("/uptime/api/status")
	requireEqual(t, true, next.GeneratedAt.After(first.GeneratedAt))
}

func TestCachedSnapshotLimitsWaitForHangingStore(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Minute) // Lets a refresh end that a failed test leaves behind.
		u := newSnapshotUptime(newSnapshotStore())
		store := &contextStore{Store: u.store}
		u.store = store
		first, err := u.cachedSnapshot(context.Background())
		requireNoError(t, err)

		store.hangs.Store(true)
		time.Sleep(u.snapshotTTL)
		started := time.Now()
		ask := func(ctx context.Context, answeredAfter time.Duration, storage string) Snapshot {
			t.Helper()
			stale, err := u.cachedSnapshot(ctx)
			requireNoError(t, err)
			requireEqual(t, first.GeneratedAt, stale.GeneratedAt)
			requireEqual(t, answeredAfter, time.Since(started))
			requireEqual(t, storage, stale.Storage.Status)
			return stale
		}
		short, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ask(short, time.Second, "ok")

		answers := make(chan time.Duration)
		for range snapshotMaxWaiting {
			go func() {
				_, _ = u.cachedSnapshot(context.Background())
				answers <- time.Since(started)
			}()
		}
		synctest.Wait()
		ask(context.Background(), time.Second, "ok") // No more may wait.
		for range snapshotMaxWaiting {
			requireEqual(t, snapshotRefreshWait, <-answers)
		}
		time.Sleep(time.Second)
		late := ask(context.Background(), snapshotRefreshWait+time.Second, "degraded")
		requireEqual(t, snapshotRefreshWait, late.Storage.LastErrorAt.Sub(started))

		// The refresh ends by itself, so a store that works again is used again.
		store.hangs.Store(false)
		time.Sleep(snapshotRefreshTimeout)
		next, err := u.cachedSnapshot(context.Background())
		requireNoError(t, err)
		requireEqual(t, true, next.GeneratedAt.After(first.GeneratedAt))
	})
}

// The application may close its store as soon as the shutdown is over.
func TestCloseEndsSnapshotRefresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Minute) // Lets a refresh end that a failed test leaves behind.
		store := &contextStore{Store: newSnapshotStore()}
		u, err := newWithStore(normalizedTestConfig(t, Config{ServiceID: "worker", SampleInterval: time.Hour}), store, time.Now())
		requireNoError(t, err)
		first, err := u.cachedSnapshot(context.Background())
		requireNoError(t, err)

		store.hangs.Store(true)
		time.Sleep(u.snapshotTTL)
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = u.cachedSnapshot(ended) // Leaves the refresh behind.
		requireNoError(t, err)
		synctest.Wait()
		started := time.Now()
		requireNoError(t, u.close())
		requireEqual(t, 2, store.returned.Load())
		requireEqual(t, true, time.Since(started) < time.Second)

		// Requests that are still open get the last snapshot.
		last, err := u.cachedSnapshot(context.Background())
		requireNoError(t, err)
		requireEqual(t, first.GeneratedAt, last.GeneratedAt)
		requireEqual(t, "ok", last.Storage.Status)
		requireEqual(t, 2, store.calls.Load())
	})
}

// A store that ignores its context, such as a Redis client without timeouts, must not hold up the shutdown.
func TestCloseGivesUpOnHangingStore(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Hour) // Lets the refresh end.
		store := &slowListStore{snapshotStore: newSnapshotStore()}
		u, err := newWithStore(normalizedTestConfig(t, Config{ServiceID: "worker", SampleInterval: 2 * time.Hour}), store, time.Now())
		requireNoError(t, err)
		store.delay = time.Hour
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = u.cachedSnapshot(ended) // Leaves the refresh behind.
		requireError(t, err)
		started := time.Now()
		requireError(t, u.close())
		requireEqual(t, shutdownWait, time.Since(started))
	})
}

func TestCachedSnapshotContainsStorePanic(t *testing.T) {
	t.Parallel()

	u := newSnapshotUptime(nil) // A nil store panics.
	_, err := u.cachedSnapshot(context.Background())
	requireError(t, err)
}

func TestCachedSnapshotLifetimeStartsAfterRefresh(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)
	u.store = &slowListStore{snapshotStore: store, delay: 1100 * time.Millisecond}

	_, err := u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, time.Second, u.snapshotTTL)
	_, err = u.cachedSnapshot(context.Background())
	requireNoError(t, err)
	requireEqual(t, 1, store.listServicesCalls)
}

func TestEnsureStoreReadyStopsWaitingAtCallerDeadline(t *testing.T) {
	t.Parallel()

	store := &blockingInitStore{snapshotStore: newSnapshotStore(), entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(store.release) })
	u := newSnapshotUptime(store.snapshotStore)
	u.store = store

	go func() { _ = u.ensureStoreReady(context.Background()) }()
	<-store.entered

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- u.ensureStoreReady(ctx) }()
	select {
	case err := <-done:
		requireError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("ensureStoreReady waited for another caller's Init past its own deadline")
	}
	requireEqual(t, int32(1), store.inits.Load())
}

func TestSnapshotReturnsStoreError(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)
	store.fail = true

	_, err := u.buildStatus(context.Background(), time.Now())
	requireError(t, err)
	requireContains(t, err.Error(), "store failed")
}

func TestBuildStatusPassesKnownServiceIDsToQueries(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)

	_, err := u.buildStatus(context.Background(), store.now)
	requireNoError(t, err)

	requireEqual(t, 1, store.listServicesCalls)
	requireLen(t, store.queryDailyOptions.ServiceIDs, 1)
	requireEqual(t, "api", store.queryDailyOptions.ServiceIDs[0])
	requireLen(t, store.queryTodayOptions.ServiceIDs, 1)
	requireEqual(t, "api", store.queryTodayOptions.ServiceIDs[0])
}

func TestBuildStatusSortsServicesByID(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.services = []storage.Service{
		{ID: "z", Name: "Z", CreatedAt: store.now.Add(-time.Hour), LastSeenAt: store.now, SampleInterval: time.Second},
		{ID: "a", Name: "A", CreatedAt: store.now.Add(-time.Hour), LastSeenAt: store.now, SampleInterval: time.Second},
	}
	u := newSnapshotUptime(store)

	status, err := u.buildStatus(context.Background(), store.now)
	requireNoError(t, err)
	requireLen(t, status.Services, 2)
	requireEqual(t, "a", status.Services[0].ID)
	requireEqual(t, "z", status.Services[1].ID)
}

func TestDayStatusUsesServiceCreatedAtForToday(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 16, 0, 0, 0, time.UTC)
	createdAt := time.Date(2026, 6, 26, 15, 0, 0, 0, time.UTC)
	store := newSnapshotStore()
	store.services = []storage.Service{
		{
			ID:             "api",
			Name:           "API",
			CreatedAt:      createdAt,
			LastSeenAt:     now,
			SampleInterval: time.Minute,
		},
	}
	store.today = []storage.TodaySampleStatus{
		{ServiceID: "api", Day: dayOf(now, time.UTC), UpSlots: 61},
	}
	u := newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Minute,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	status, err := u.buildStatus(context.Background(), now)
	requireNoError(t, err)
	requireLen(t, status.Services, 1)
	requireLen(t, status.Services[0].Daily, 1)

	day := status.Services[0].Daily[0]
	requireEqual(t, 60, day.ExpectedSlots)
	requireEqual(t, 60, day.UpSlots)
	requireEqual(t, "green", day.Status)
}

func TestTodayStatusIsGrayBeforeFirstSlotCompletes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 0, 0, 1, 0, time.UTC)
	createdAt := time.Date(2026, 6, 25, 23, 59, 0, 0, time.UTC)
	store := newSnapshotStore()
	store.services = []storage.Service{
		{
			ID:             "api",
			Name:           "API",
			CreatedAt:      createdAt,
			LastSeenAt:     now,
			SampleInterval: 3 * time.Second,
		},
	}
	store.today = []storage.TodaySampleStatus{
		{ServiceID: "api", Day: dayOf(now, time.UTC), UpSlots: 1},
	}
	u := newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: 3 * time.Second,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	status, err := u.buildStatus(context.Background(), now)
	requireNoError(t, err)
	requireLen(t, status.Services, 1)
	requireLen(t, status.Services[0].Daily, 1)

	day := status.Services[0].Daily[0]
	requireEqual(t, 0, day.ExpectedSlots)
	requireEqual(t, 0, day.UpSlots)
	requireEqual(t, false, day.HasData)
	requireEqual(t, "gray", day.Status)
}

func TestRollupExpectedSlotsUsesServiceCreatedAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 10, 0, 0, 0, time.UTC)
	createdAt := time.Date(2026, 6, 25, 15, 0, 0, 0, time.UTC)
	store := newSnapshotStore()
	store.services = []storage.Service{
		{
			ID:             "api",
			Name:           "API",
			CreatedAt:      createdAt,
			LastSeenAt:     now,
			SampleInterval: time.Minute,
		},
	}
	u := newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Minute,
		DaysToShow:     2,
		RetentionDays:  2,
		Timezone:       time.UTC,
	})

	requireNoError(t, u.runMaintenance(context.Background(), now, true))
	requireEqual(t, 1, store.rollupCalls)
	if store.rollupOptions.ExpectedSlots == nil {
		t.Fatal("service-aware expected slots callback is nil")
	}

	requireEqual(t, 540, store.rollupOptions.ExpectedSlots(store.services[0], "2026-06-25"))
	requireEqual(t, 0, store.rollupOptions.ExpectedSlots(store.services[0], "2026-06-24"))
}

func TestBuildStatusDoesNotClearRuntimeError(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	u := newSnapshotUptime(store)
	runtimeErr := errors.New("write heartbeat failed")
	u.setLastError(runtimeErr)

	status, err := u.buildStatus(context.Background(), store.now)
	requireNoError(t, err)
	requireEqual(t, "degraded", status.Storage.Status)
	requireEqual(t, storageErrorPublicLabel, status.Storage.LastError)

	_, lastErr := u.lastError()
	if !errors.Is(lastErr, runtimeErr) {
		t.Fatalf("last error = %v, want %v", lastErr, runtimeErr)
	}
}

func TestNewStartsDegradedWhenInitialHeartbeatFails(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.writeHeartbeatErr = errors.New("write heartbeat failed")
	cfg := normalizedTestConfig(t, Config{
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, store, store.now)
	requireNoError(t, err)
	if up == nil {
		t.Fatal("runtime instance should not be nil")
	}
	t.Cleanup(func() { requireNoError(t, up.close()) })

	_, lastErr := up.lastError()
	requireError(t, lastErr)
	requireContains(t, lastErr.Error(), "initial heartbeat")
	requireEqual(t, 0, store.closeCalls)
}

func TestNewStartsDegradedWhenInitFailsAndRecovers(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.initErr = errors.New("init failed")
	cfg := normalizedTestConfig(t, Config{
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, store, store.now)
	requireNoError(t, err)
	if up == nil {
		t.Fatal("runtime instance should not be nil")
	}
	t.Cleanup(func() { requireNoError(t, up.close()) })

	_, lastErr := up.lastError()
	requireError(t, lastErr)
	requireContains(t, lastErr.Error(), "init store")
	requireEqual(t, 0, store.closeCalls)

	store.initErr = nil
	requireNoError(t, up.recordTarget(context.Background(), up.targets[0], store.now.Add(time.Minute)))

	_, lastErr = up.lastError()
	requireNoError(t, lastErr)
}

func TestNewInitializesStoreBeforeRegisteringTargets(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.requireInitBeforeWrite = true
	cfg := normalizedTestConfig(t, Config{
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, store, store.now)
	requireNoError(t, err)
	if up == nil {
		t.Fatal("runtime instance should not be nil")
	}
	t.Cleanup(func() { requireNoError(t, up.close()) })

	requireEqual(t, 1, store.initCalls)
	requireEqual(t, 1, store.upsertServiceCalls)
	requireEqual(t, 1, store.upsertInstanceCalls)
}

func TestRuntimeRecordsInitialHeartbeat(t *testing.T) {
	t.Parallel()

	store := newSnapshotStore()
	store.services = nil
	store.today = nil
	cfg := normalizedTestConfig(t, Config{
		ServiceID:      "api",
		ServiceName:    "API",
		SampleInterval: time.Second,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, store, store.now)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, up.close()) })

	status, err := up.buildStatus(context.Background(), store.now)
	requireNoError(t, err)
	requireLen(t, status.Services, 1)
	requireEqual(t, "api", status.Services[0].ID)
	requireEqual(t, "up", status.Services[0].CurrentStatus)
	if len(status.Services[0].Daily) == 0 {
		t.Fatal("daily status is empty")
	}
}

func TestNewRegistersShutdownHook(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	store := newSnapshotStore()
	cfg := normalizedTestConfig(t, Config{
		App:            app,
		ServiceID:      "api",
		SampleInterval: time.Hour,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, store, store.now)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, up.close()) })

	requireNoError(t, app.Shutdown())
	select {
	case <-up.done:
	case <-time.After(time.Second):
		t.Fatal("runtime did not stop after app shutdown")
	}
	requireEqual(t, 1, store.closeCalls)
}

func TestEndpointProbeWritesHeartbeatOnExpectedStatus(t *testing.T) {
	t.Parallel()

	seen := make(chan [2]string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- [2]string{r.Method, r.Header.Get("X-Probe")}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	store := newSnapshotStore()
	service := storage.Service{
		ID:             "health",
		Name:           "Health",
		CreatedAt:      store.now.Add(-time.Hour),
		SampleInterval: time.Second,
	}
	store.services = []storage.Service{service}
	store.today = nil
	cfg := normalizedTestConfig(t, Config{
		Endpoints: []EndpointConfig{
			{
				ID:                  "health",
				Name:                "Health",
				URL:                 server.URL,
				Method:              http.MethodHead,
				Headers:             map[string]string{"X-Probe": "uptime"},
				ExpectedStatusCodes: []int{http.StatusNoContent},
				Interval:            time.Second,
				Timeout:             time.Second,
			},
		},
		DaysToShow:    1,
		RetentionDays: 1,
		Timezone:      time.UTC,
	})

	u := newSnapshotUptimeWithConfig(store, cfg)
	u.httpClient = server.Client()
	target := recordTarget{
		service:  service,
		instance: storage.Instance{ID: 7, ServiceID: "health"},
		interval: service.SampleInterval,
		probe:    newEndpointProbe(cfg.Endpoints[0]),
	}

	requireNoError(t, u.recordTarget(context.Background(), target, store.now))
	got := <-seen
	requireEqual(t, http.MethodHead, got[0])
	requireEqual(t, "uptime", got[1])

	status, err := u.buildStatus(context.Background(), store.now)
	requireNoError(t, err)
	requireLen(t, status.Services, 1)
	requireEqual(t, "health", status.Services[0].ID)
	requireEqual(t, statusUp, status.Services[0].CurrentStatus)
}

func TestEndpointProbeRequestTarget(t *testing.T) {
	tests := []struct {
		name, method, url, wantTarget, wantHost string
	}{
		{"plain", "GET", "http://example.com?q=a%20b&r=1/?:@#top", "/?q=a%20b&r=1/?:@", "example.com"},
		{"query", "GET", "http://example.com/?q=a b&r[]=é&s=100%", "/?q=a%20b&r%5B%5D=%C3%A9&s=100%25", "example.com"},
		{"path", "GET", "http://example.com/a[1]/b%2Fc", "/a%5B1%5D/b%2Fc", "example.com"},
		{"connect", "CONNECT", "http://example.com/health?q=1", "example.com:80", "example.com:80"},
		{"connect https", "CONNECT", "https://example.com", "example.com:443", "example.com:443"},
		{"connect ipv6", "CONNECT", "http://[::1]/", "[::1]:80", "[::1]:80"},
		{"connect port", "CONNECT", "http://example.com:3128/", "example.com:3128", "example.com:3128"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoints, err := normalizeEndpoints("", []EndpointConfig{{ID: "api", Method: tt.method, URL: tt.url}}, time.Second)
			requireNoError(t, err)
			var wire bytes.Buffer
			up := &runtime{httpClient: &http.Client{Transport: probeResultTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, req.Write(&wire)
			})}}
			requireEqual(t, true, up.probeEndpoint(t.Context(), newEndpointProbe(endpoints[0])))
			requireContains(t, wire.String(), tt.method+" "+tt.wantTarget+" HTTP/1.1\r\nHost: "+tt.wantHost+"\r\n")
		})
	}
}

func TestConfigEndpointHeaders(t *testing.T) {
	tests := []struct {
		name, method, url string
		headers           map[string]string
		valid             bool
	}{
		{"expect", "POST", "http://example.com", map[string]string{"expect": "100-Continue"}, false},
		{"te", "GET", "http://example.com", map[string]string{"te": "trailers", "Connection": "close"}, false},
		{"te with connection", "GET", "http://example.com", map[string]string{"TE": "trailers", "connection": "close, te"}, true},
		{"te over https", "GET", "https://example.com", map[string]string{"TE": "trailers"}, true},
		{"upgrade", "GET", "https://example.com", map[string]string{"Upgrade": "websocket"}, false},
		{"upgrade with connection", "GET", "http://example.com", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"}, true},
		{"trace with userinfo", "TRACE", "http://user:pass@example.com", nil, false},
		{"trace with authorization", "TRACE", "http://example.com", map[string]string{"authorization": "Bearer x"}, false},
		{"trace with proxy authorization", "TRACE", "http://example.com", map[string]string{"Proxy-Authorization": "Basic x"}, false},
		{"trace with cookie", "TRACE", "http://example.com", map[string]string{"Cookie": "a=b"}, false},
		{"trace", "TRACE", "http://example.com", map[string]string{"X-Probe": "uptime"}, true},
		{"credentials", "GET", "http://user:pass@example.com", map[string]string{"Cookie": "a=b"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := normalizeEndpoints("", []EndpointConfig{{ID: "api", Method: tt.method, URL: tt.url, Headers: tt.headers}}, time.Second)
			requireEqual(t, tt.valid, err == nil)
		})
	}
}

func TestEndpointProbeDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/target", http.StatusMovedPermanently)
	}))
	t.Cleanup(server.Close)

	store := newSnapshotStore()
	service := storage.Service{
		ID:             "redirect",
		Name:           "Redirect",
		CreatedAt:      store.now.Add(-time.Hour),
		SampleInterval: time.Second,
	}
	store.services = []storage.Service{service}
	store.today = nil
	cfg := normalizedTestConfig(t, Config{
		Endpoints: []EndpointConfig{
			{
				ID:                  "redirect",
				URL:                 server.URL,
				ExpectedStatusCodes: []int{http.StatusMovedPermanently},
				Interval:            time.Second,
				Timeout:             time.Second,
			},
		},
		DaysToShow:    1,
		RetentionDays: 1,
		Timezone:      time.UTC,
	})

	u := newSnapshotUptimeWithConfig(store, cfg)
	target := recordTarget{
		service:  service,
		instance: storage.Instance{ID: 7, ServiceID: "redirect"},
		interval: service.SampleInterval,
		probe:    newEndpointProbe(cfg.Endpoints[0]),
	}

	requireNoError(t, u.recordTarget(context.Background(), target, store.now))
	requireLen(t, store.today, 1)
	requireEqual(t, 1, store.today[0].UpSlots)
}

func TestEndpointProbeSkipsHeartbeatOnUnexpectedStatus(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	store := newSnapshotStore()
	service := storage.Service{
		ID:             "health",
		Name:           "Health",
		CreatedAt:      store.now.Add(-time.Hour),
		SampleInterval: time.Second,
	}
	store.services = []storage.Service{service}
	store.today = nil
	cfg := normalizedTestConfig(t, Config{
		Endpoints: []EndpointConfig{
			{
				ID:       "health",
				URL:      server.URL,
				Interval: time.Second,
				Timeout:  time.Second,
			},
		},
		DaysToShow:    1,
		RetentionDays: 1,
		Timezone:      time.UTC,
	})

	u := newSnapshotUptimeWithConfig(store, cfg)
	u.httpClient = server.Client()
	target := recordTarget{
		service:  service,
		instance: storage.Instance{ID: 7, ServiceID: "health"},
		interval: service.SampleInterval,
		probe:    newEndpointProbe(cfg.Endpoints[0]),
	}

	requireNoError(t, u.recordTarget(context.Background(), target, store.now))
	if len(store.today) != 0 {
		t.Fatalf("endpoint failure wrote heartbeat rows: %+v", store.today)
	}
	requireEqual(t, 2, store.upsertServiceCalls)
}

func TestEndpointProbeFailureReportsServiceRefreshError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	store := newSnapshotStore()
	service := storage.Service{
		ID:             "health",
		Name:           "Health",
		CreatedAt:      store.now.Add(-time.Hour),
		SampleInterval: time.Second,
	}
	store.services = []storage.Service{service}
	store.today = nil
	cfg := normalizedTestConfig(t, Config{
		Endpoints: []EndpointConfig{
			{
				ID:       "health",
				URL:      server.URL,
				Interval: time.Second,
				Timeout:  time.Second,
			},
		},
		DaysToShow:    1,
		RetentionDays: 1,
		Timezone:      time.UTC,
	})

	u := newSnapshotUptimeWithConfig(store, cfg)
	u.httpClient = server.Client()
	target := recordTarget{
		service:  service,
		instance: storage.Instance{ID: 7, ServiceID: "health"},
		interval: service.SampleInterval,
		probe:    newEndpointProbe(cfg.Endpoints[0]),
	}
	// Registration already happened, so only the post-probe refresh fails.
	u.registeredTargets = map[string]struct{}{service.ID: {}}
	upsertErr := errors.New("upsert service failed")
	store.upsertServiceErr = upsertErr

	err := u.recordTarget(context.Background(), target, store.now)
	if !errors.Is(err, upsertErr) {
		t.Fatalf("recordTarget error = %v, want %v", err, upsertErr)
	}
	requireEqual(t, 0, store.rollupCalls)

	_, lastErr := u.lastError()
	if !errors.Is(lastErr, upsertErr) {
		t.Fatalf("last error = %v, want %v", lastErr, upsertErr)
	}
	status, statusErr := u.buildStatus(context.Background(), store.now)
	requireNoError(t, statusErr)
	requireEqual(t, "degraded", status.Storage.Status)
	requireEqual(t, storageErrorPublicLabel, status.Storage.LastError)
}

func TestEndpointProbeFailureDoesNotClearStorageErrorWhenMaintenanceSkipped(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	store := newSnapshotStore()
	service := storage.Service{
		ID:             "health",
		Name:           "Health",
		CreatedAt:      store.now.Add(-time.Hour),
		SampleInterval: time.Second,
	}
	store.services = []storage.Service{service}
	store.today = nil
	cfg := normalizedTestConfig(t, Config{
		Endpoints: []EndpointConfig{
			{
				ID:       "health",
				URL:      server.URL,
				Interval: time.Second,
				Timeout:  time.Second,
			},
		},
		DaysToShow:    1,
		RetentionDays: 1,
		Timezone:      time.UTC,
	})

	u := newSnapshotUptimeWithConfig(store, cfg)
	u.httpClient = server.Client()
	u.lastMaintenance = store.now
	u.lastMaintenanceDay = dayOf(store.now, cfg.Timezone)
	storageErr := errors.New("write heartbeat failed")
	u.setLastError(storageErr)
	target := recordTarget{
		service:  service,
		instance: storage.Instance{ID: 7, ServiceID: "health"},
		interval: service.SampleInterval,
		probe:    newEndpointProbe(cfg.Endpoints[0]),
	}

	requireNoError(t, u.recordTarget(context.Background(), target, store.now))
	requireEqual(t, 0, store.rollupCalls)
	requireEqual(t, 0, store.cleanupCalls)

	_, lastErr := u.lastError()
	if !errors.Is(lastErr, storageErr) {
		t.Fatalf("last error = %v, want %v", lastErr, storageErr)
	}
	status, err := u.buildStatus(context.Background(), store.now)
	requireNoError(t, err)
	requireEqual(t, "degraded", status.Storage.Status)
	requireEqual(t, storageErrorPublicLabel, status.Storage.LastError)
}

func TestProbeResultTimeoutAndCancellation(t *testing.T) {
	t.Parallel()
	for _, cancelParent := range []bool{false, true} {
		name := "probe timeout"
		if cancelParent {
			name = "shutdown cancellation"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
			}))
			t.Cleanup(server.Close)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			var results []ProbeResult
			u := &runtime{config: Config{OnProbeResult: func(hookCtx context.Context, result ProbeResult) {
				if hookCtx != ctx || hookCtx.Err() != nil {
					t.Error("hook did not receive the live parent context")
				}
				results = append(results, result)
			}}}
			timeout := 250 * time.Millisecond
			if cancelParent {
				timeout = 5 * time.Second
			}
			probe := newEndpointProbe(EndpointConfig{ID: "health", URL: server.URL, Timeout: timeout})
			done := make(chan bool, 1)
			go func() { done <- u.probeEndpoint(ctx, probe) }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("probe did not start")
			}
			if cancelParent {
				cancel()
			}
			select {
			case success := <-done:
				requireEqual(t, false, success)
			case <-time.After(5 * time.Second):
				t.Fatal("probe did not stop")
			}
			if cancelParent {
				requireEqual(t, 0, len(results))
			} else {
				requireEqual(t, 1, len(results))
				requireEqual(t, false, results[0].Success)
				requireEqual(t, 0, results[0].StatusCode)
			}
		})
	}
}

// The target reads nothing after the TLS handshake, so the client waits in a
// write, which the context of a request does not interrupt.
func TestEndpointProbeClosesStuckConnection(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(nil)
	t.Cleanup(server.Close)
	for _, tt := range []struct {
		dialFunc string
		shutdown bool
	}{{"DialContext", false}, {"DialContext", true}, {"Dial", false}, {"DialTLSContext", false}, {"DialTLS", false}} {
		t.Run(fmt.Sprintf("%s shutdown %t", tt.dialFunc, tt.shutdown), func(t *testing.T) {
			t.Parallel()

			connected, closed := make(chan struct{}), make(chan struct{})
			config := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			config.NextProtos = []string{"h2"}
			config.ServerName = "example.com"
			dial := func(string, string) (net.Conn, error) {
				near, far := net.Pipe() // has no buffer
				t.Cleanup(func() { _ = far.Close() })
				go func() {
					defer close(closed)
					target := tls.Server(far, &tls.Config{Certificates: server.TLS.Certificates, NextProtos: []string{"h2"}})
					err := target.Handshake()
					close(connected)
					for err == nil {
						_, err = target.Write([]byte("\x00\x00\x00\x04\x00\x00\x00\x00\x00")) // SETTINGS
					}
				}()
				return near, nil
			}
			dialTLS := func(network, address string) (net.Conn, error) {
				conn, err := dial(network, address)
				return tls.Client(conn, config), err
			}
			transport := &http.Transport{TLSClientConfig: config, ForceAttemptHTTP2: true}
			switch tt.dialFunc {
			case "DialContext":
				transport.DialContext = func(_ context.Context, network, address string) (net.Conn, error) { return dial(network, address) }
			case "Dial":
				transport.Dial = dial
			case "DialTLSContext":
				transport.DialTLSContext = func(_ context.Context, network, address string) (net.Conn, error) { return dialTLS(network, address) }
			case "DialTLS":
				transport.DialTLS = dialTLS
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := 250 * time.Millisecond
			if tt.shutdown {
				timeout = time.Minute
				go func() {
					<-connected
					cancel()
				}()
			}
			u := &runtime{httpClient: &http.Client{Transport: transport}}
			requireEqual(t, false, u.probeEndpoint(ctx, newEndpointProbe(EndpointConfig{ID: "health", URL: server.URL, Timeout: timeout})))
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("the connection outlived the probe")
			}
		})
	}
}

func TestEndpointProbeLimitsResponseHeaders(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		configured int64
		size       int
		up         bool
	}{
		{0, 100 << 10, true},
		{0, probeMaxHeaderBytes, false},
		{1 << 20, probeMaxHeaderBytes, false},
		{8 << 10, 100 << 10, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Long", strings.Repeat("a", tt.size))
		}))
		t.Cleanup(server.Close)
		u := &runtime{httpClient: &http.Client{Transport: &http.Transport{MaxResponseHeaderBytes: tt.configured}}}
		probe := newEndpointProbe(EndpointConfig{ID: "health", URL: server.URL, Timeout: 5 * time.Second})
		requireEqual(t, tt.up, u.probeEndpoint(context.Background(), probe))
	}
}

// A transport that uses HTTP/2 only because it is a plain one must not lose it.
func TestProbeTransportKeepsHTTP2(t *testing.T) {
	t.Parallel()

	transport := probeTransport(context.Background(), new(http.Transport)).(*http.Transport)
	transport.CloseIdleConnections() // sets up HTTP/2
	requireEqual(t, true, transport.TLSNextProto["h2"] != nil)
}

// A probe speaks the protocols of the application's transport, but HTTP/2 on a connection of its own.
func TestEndpointProbeKeepsProtocols(t *testing.T) {
	t.Parallel()

	for _, protocol := range []string{"h2", "custom"} {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 2 {
				w.WriteHeader(http.StatusHTTPVersionNotSupported)
			}
		}))
		server.EnableHTTP2, server.TLS = true, &tls.Config{NextProtos: []string{protocol}}
		server.StartTLS()
		t.Cleanup(server.Close)

		config := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		config.NextProtos = []string{"custom"}
		answer := func(status int) func(string, *tls.Conn) http.RoundTripper {
			return func(string, *tls.Conn) http.RoundTripper {
				return probeResultTransport(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				})
			}
		}
		u := &runtime{httpClient: &http.Client{Transport: &http.Transport{
			TLSClientConfig: config,
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{
				"h2":     answer(http.StatusInternalServerError),
				"custom": answer(http.StatusOK),
			},
		}}}
		probe := newEndpointProbe(EndpointConfig{ID: "health", URL: server.URL, Timeout: 5 * time.Second})
		if !u.probeEndpoint(context.Background(), probe) {
			t.Errorf("the probe of a target that speaks %s failed", protocol)
		}
	}
}

func TestProbeResultRecordTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		status    int
		initFails bool
		panicHook bool
	}{
		{name: "success", status: http.StatusOK},
		{name: "unexpected status", status: http.StatusServiceUnavailable},
		{name: "initialization failure", status: http.StatusOK, initFails: true},
		{name: "callback panic", status: http.StatusOK, panicHook: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(server.Close)
			store := newSnapshotStore()
			store.services, store.today = nil, nil
			cfg := normalizedTestConfig(t, Config{Endpoints: []EndpointConfig{{ID: "health", URL: server.URL}}})
			target := buildRecordTargets(cfg, store.now, 7)[0]
			var results []ProbeResult
			var panicFormatted atomic.Bool
			cfg.OnProbeResult = func(_ context.Context, result ProbeResult) {
				results = append(results, result)
				if tc.panicHook {
					panic(probeResultPanicValue{formatted: &panicFormatted})
				}
			}
			u := &runtime{config: cfg, store: store}
			failure := errors.New("test storage failure")
			if tc.initFails {
				store.initErr = failure
			}
			err := u.recordTarget(context.Background(), target, store.now)
			if tc.initFails {
				if !errors.Is(err, failure) {
					t.Fatalf("record error = %v, want storage failure", err)
				}
				requireEqual(t, 0, len(results))
				return
			}
			requireNoError(t, err)
			requireEqual(t, 1, len(results))
			requireEqual(t, "health", results[0].EndpointID)
			requireEqual(t, tc.status == http.StatusOK, results[0].Success)
			requireEqual(t, tc.status, results[0].StatusCode)
			wantHeartbeats := 0
			if tc.status == http.StatusOK {
				wantHeartbeats = 1
			}
			requireEqual(t, wantHeartbeats, len(store.today))
			requireEqual(t, false, panicFormatted.Load())
		})
	}
}

type probeResultPanicValue struct {
	formatted *atomic.Bool
}

func (p probeResultPanicValue) String() string {
	p.formatted.Store(true)
	return "sensitive panic value"
}

func TestProbeResultResponseSurvivesShutdown(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			var results []ProbeResult
			u := &runtime{
				config: Config{OnProbeResult: func(hookCtx context.Context, result ProbeResult) {
					if hookCtx != ctx || !errors.Is(hookCtx.Err(), context.Canceled) {
						t.Error("completed response did not receive the canceled parent context")
					}
					results = append(results, result)
				}},
				httpClient: &http.Client{Transport: probeResultTransport(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: status,
						Body: &probeResultCancelBody{
							ReadCloser: io.NopCloser(strings.NewReader("")), cancel: cancel,
						},
					}, nil
				})},
			}
			probe := newEndpointProbe(EndpointConfig{ID: "health", URL: "http://example.invalid", Timeout: time.Second})
			requireEqual(t, status == http.StatusOK, u.probeEndpoint(ctx, probe))
			requireEqual(t, 1, len(results))
			requireEqual(t, status, results[0].StatusCode)
			requireEqual(t, status == http.StatusOK, results[0].Success)
		})
	}
}

type probeResultTransport func(*http.Request) (*http.Response, error)

func (transport probeResultTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

type probeResultCancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *probeResultCancelBody) Close() error {
	// Cancel after Do has returned a response but before the hook runs.
	body.cancel()
	return body.ReadCloser.Close()
}

func TestProbeResultAbnormalExitLogs(t *testing.T) {
	// Keep this test serial while capturing the shared Fiber logger's output.
	logger := fiberlog.DefaultLogger[*stdlog.Logger]().Logger()
	previousOutput := logger.Writer()
	var output bytes.Buffer
	logger.SetOutput(&output)
	t.Cleanup(func() { logger.SetOutput(previousOutput) })
	for _, exit := range []string{"return", "panic", "Goexit"} {
		t.Run(exit, func(t *testing.T) {
			output.Reset()
			endpointID := "health\n\r\t\x00\x1b\u2028"
			var formatted, returned atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				reportProbeResult(context.Background(), func(context.Context, ProbeResult) {
					switch exit {
					case "panic":
						panic(probeResultPanicValue{formatted: &formatted})
					case "Goexit":
						goruntime.Goexit()
					}
				}, ProbeResult{EndpointID: endpointID})
				returned.Store(true)
			}()
			<-done
			requireEqual(t, exit != "Goexit", returned.Load())
			requireEqual(t, false, formatted.Load())
			message := output.String()
			if exit == "return" {
				requireEqual(t, "", message)
				return
			}
			if !strings.Contains(message, "uptime: probe result hook did not return normally: endpoint="+fmt.Sprintf("%q", endpointID)) {
				t.Fatalf("missing safe endpoint diagnostic: %q", message)
			}
			requireEqual(t, 1, strings.Count(message, "\n"))
			if strings.ContainsAny(message, "\r\t\x00\x1b\u2028") || strings.Contains(message, "sensitive panic value") {
				t.Fatalf("unsafe hook diagnostic: %q", message)
			}
		})
	}
}

func TestProbeResultDuration(t *testing.T) {
	t.Parallel()
	const probeDelay = 25 * time.Millisecond
	responseAt := make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(probeDelay)
		responseAt <- time.Now()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	var result ProbeResult
	u := &runtime{config: Config{OnProbeResult: func(_ context.Context, r ProbeResult) {
		result = r
	}}}
	probe := newEndpointProbe(EndpointConfig{ID: "health", URL: server.URL, Timeout: time.Second})
	started := time.Now()
	requireEqual(t, true, u.probeEndpoint(context.Background(), probe))
	if result.Duration < probeDelay || result.Duration > time.Since(started) {
		t.Fatalf("probe duration = %s, want at least server delay %s within elapsed probe time", result.Duration, probeDelay)
	}
	if result.CheckedAt.Before(<-responseAt) || result.CheckedAt.After(time.Now()) {
		t.Fatal("CheckedAt does not reflect response completion")
	}
}

func TestProbeResultIgnoresProcessHeartbeat(t *testing.T) {
	t.Parallel()
	store := newSnapshotStore()
	calls := 0
	cfg := normalizedTestConfig(t, Config{ServiceID: "process", OnProbeResult: func(context.Context, ProbeResult) { calls++ }})
	u := &runtime{config: cfg, store: store}
	target := buildRecordTargets(cfg, store.now, 7)[0]
	requireNoError(t, u.recordTarget(context.Background(), target, store.now))
	requireEqual(t, 0, calls)
}

func TestCustomIDGenerator(t *testing.T) {
	t.Parallel()

	cfg := normalizedTestConfig(t, Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
		IDGenerator:    staticIDGenerator{value: 42},
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, newSnapshotStore(), time.Now())
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, up.close()) })

	requireEqual(t, int64(42), up.targets[0].instance.ID)
}

func TestCloseIsIdempotent(t *testing.T) {
	t.Parallel()

	cfg := normalizedTestConfig(t, Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})

	up, err := newWithStore(cfg, newSnapshotStore(), time.Now())
	requireNoError(t, err)

	requireNoError(t, up.close())
	requireNoError(t, up.close())
}

func TestCloseAllowsNilAndZeroValue(t *testing.T) {
	t.Parallel()

	var nilUptime *runtime
	requireNoError(t, nilUptime.close())

	var zero runtime
	requireNoError(t, zero.close())
}

func TestLastErrorAllowsNilReceiver(t *testing.T) {
	t.Parallel()

	var nilUptime *runtime
	at, err := nilUptime.lastError()
	if err != nil {
		t.Fatalf("last error = %v, want nil", err)
	}
	if !at.IsZero() {
		t.Fatalf("last error time = %v, want zero", at)
	}
}

func newTestApp(t *testing.T) (*runtime, *fiber.App) {
	t.Helper()

	up := newSnapshotUptimeWithConfig(newSnapshotStore(), Config{
		ServiceID:      "api",
		ServiceName:    "API",
		SampleInterval: time.Second,
	})

	app := fiber.New()
	app.All("/uptime", up.handler())
	app.All("/uptime/*", up.handler())
	return up, app
}

func newSnapshotApp(up *runtime) *fiber.App {
	app := fiber.New()
	app.All("/uptime", up.handler())
	app.All("/uptime/*", up.handler())
	return app
}

func newSnapshotUptime(store *snapshotStore) *runtime {
	return newSnapshotUptimeWithConfig(store, Config{
		ServiceID:      "api",
		SampleInterval: time.Second,
		DaysToShow:     1,
		RetentionDays:  1,
		Timezone:       time.UTC,
	})
}

func normalizedTestConfig(t *testing.T, config Config) Config {
	t.Helper()
	if config.App == nil {
		config.App = fiber.New()
	}
	cfg, err := config.normalized()
	requireNoError(t, err)
	return cfg
}

func newSnapshotUptimeWithConfig(store *snapshotStore, config Config) *runtime {
	if config.App == nil {
		config.App = fiber.New()
	}
	if config.UI.GreenThreshold == 0 {
		config.UI.GreenThreshold = defaultGreenThreshold
	}
	if config.UI.YellowThreshold == 0 {
		config.UI.YellowThreshold = defaultYellowThreshold
	}
	cfg, _ := config.normalized()
	return &runtime{
		config: cfg,
		store:  store,
		ctx:    context.Background(),
	}
}

type snapshotStore struct {
	fail                   bool
	initErr                error
	initialized            bool
	requireInitBeforeWrite bool
	now                    time.Time
	services               []storage.Service
	daily                  []storage.DailyStatus
	today                  []storage.TodaySampleStatus
	sampleSlots            map[string]map[int64]struct{}
	writeHeartbeatErr      error
	upsertServiceErr       error
	initCalls              int
	upsertServiceCalls     int
	upsertInstanceCalls    int
	listServicesCalls      int
	queryDailyOptions      storage.QueryDailyOptions
	queryTodayOptions      storage.QueryTodaySamplesOptions
	rollupCalls            int
	cleanupCalls           int
	rollupOptions          storage.RollupOptions
	closeCalls             int
}

type slowListStore struct {
	*snapshotStore
	delay time.Duration
}

func (s *slowListStore) ListServices(ctx context.Context) ([]storage.Service, error) {
	time.Sleep(s.delay)
	return s.snapshotStore.ListServices(ctx)
}

// contextStore fails when the context of a call has ended, as a Redis client does.
type contextStore struct {
	storage.Store
	hangs           atomic.Bool
	calls, returned atomic.Int32
}

func (s *contextStore) ListServices(ctx context.Context) ([]storage.Service, error) {
	s.calls.Add(1)
	defer s.returned.Add(1)
	if s.hangs.Load() {
		<-ctx.Done()
		time.Sleep(time.Millisecond)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Store.ListServices(ctx)
}

type blockingInitStore struct {
	*snapshotStore
	inits   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (s *blockingInitStore) Init(ctx context.Context) error {
	if s.inits.Add(1) == 1 {
		close(s.entered)
	}
	<-s.release
	return s.snapshotStore.Init(ctx)
}

func newSnapshotStore() *snapshotStore {
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	return &snapshotStore{
		now: now,
		services: []storage.Service{
			{
				ID:             "api",
				Name:           "API",
				CreatedAt:      now.Add(-time.Hour),
				LastSeenAt:     now,
				SampleInterval: time.Second,
			},
		},
		today: []storage.TodaySampleStatus{
			{ServiceID: "api", Day: dayOf(now, time.UTC), UpSlots: 1},
		},
	}
}

func (s *snapshotStore) Init(context.Context) error {
	s.initCalls++
	if s.initErr != nil {
		return s.initErr
	}
	s.initialized = true
	return nil
}
func (s *snapshotStore) UpsertService(_ context.Context, service storage.Service) error {
	s.upsertServiceCalls++
	if s.requireInitBeforeWrite && !s.initialized {
		return errors.New("store used before init")
	}
	if s.upsertServiceErr != nil {
		return s.upsertServiceErr
	}
	for i := range s.services {
		if s.services[i].ID == service.ID {
			s.services[i] = service
			return nil
		}
	}
	s.services = append(s.services, service)
	return nil
}
func (s *snapshotStore) UpsertInstance(context.Context, storage.Instance) error {
	s.upsertInstanceCalls++
	if s.requireInitBeforeWrite && !s.initialized {
		return errors.New("store used before init")
	}
	return nil
}
func (s *snapshotStore) WriteHeartbeat(_ context.Context, heartbeat storage.Heartbeat) error {
	if s.writeHeartbeatErr != nil {
		return s.writeHeartbeatErr
	}
	for i := range s.services {
		if s.services[i].ID == heartbeat.ServiceID && s.services[i].LastSeenAt.Before(heartbeat.SeenAt) {
			s.services[i].LastSeenAt = heartbeat.SeenAt
		}
	}
	if s.sampleSlots == nil {
		s.sampleSlots = make(map[string]map[int64]struct{})
	}
	key := heartbeat.ServiceID + "\x00" + heartbeat.Day
	slots := s.sampleSlots[key]
	if slots == nil {
		slots = make(map[int64]struct{})
		s.sampleSlots[key] = slots
	}
	slots[heartbeat.Slot] = struct{}{}
	for i := range s.today {
		if s.today[i].ServiceID == heartbeat.ServiceID && s.today[i].Day == heartbeat.Day {
			s.today[i].UpSlots = len(slots)
			return nil
		}
	}
	s.today = append(s.today, storage.TodaySampleStatus{
		ServiceID: heartbeat.ServiceID,
		Day:       heartbeat.Day,
		UpSlots:   len(slots),
	})
	return nil
}
func (s *snapshotStore) RollupDaily(_ context.Context, options storage.RollupOptions) error {
	s.rollupCalls++
	s.rollupOptions = options
	return nil
}
func (s *snapshotStore) Cleanup(context.Context, storage.CleanupOptions) error {
	s.cleanupCalls++
	return nil
}
func (s *snapshotStore) ListServices(context.Context) ([]storage.Service, error) {
	s.listServicesCalls++
	if s.fail {
		return nil, errors.New("store failed")
	}
	return append([]storage.Service(nil), s.services...), nil
}
func (s *snapshotStore) QueryDaily(_ context.Context, options storage.QueryDailyOptions) ([]storage.DailyStatus, error) {
	s.queryDailyOptions = options
	var statuses []storage.DailyStatus
	serviceIDs := stringSet(options.ServiceIDs)
	for _, status := range s.daily {
		if options.ServiceIDs != nil {
			if _, ok := serviceIDs[status.ServiceID]; !ok {
				continue
			}
		}
		if options.FromDay != "" && status.Day < options.FromDay {
			continue
		}
		if options.ToDay != "" && status.Day > options.ToDay {
			continue
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}
func (s *snapshotStore) QueryTodaySamples(_ context.Context, options storage.QueryTodaySamplesOptions) ([]storage.TodaySampleStatus, error) {
	s.queryTodayOptions = options
	var statuses []storage.TodaySampleStatus
	serviceIDs := stringSet(options.ServiceIDs)
	for _, status := range s.today {
		if options.ServiceIDs != nil {
			if _, ok := serviceIDs[status.ServiceID]; !ok {
				continue
			}
		}
		if options.Day != "" && status.Day != options.Day {
			continue
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}
func (s *snapshotStore) Close() error {
	s.closeCalls++
	return nil
}

func stringSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

type staticIDGenerator struct {
	value int64
}

func (g staticIDGenerator) NextID() int64 {
	return g.value
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func requireError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
}

func requireEqual[T comparable](t *testing.T, want, got T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func requireNotEqual[T comparable](t *testing.T, notWant, got T) {
	t.Helper()
	if got == notWant {
		t.Fatalf("got %v, want a different value", got)
	}
}

func requireLen[T any](t *testing.T, values []T, want int) {
	t.Helper()
	if len(values) != want {
		t.Fatalf("len = %d, want %d", len(values), want)
	}
}

func requireContains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("%q does not contain %q", got, want)
	}
}

func requireNotContains(t *testing.T, got, want string) {
	t.Helper()
	if strings.Contains(got, want) {
		t.Fatalf("%q contains %q", got, want)
	}
}
