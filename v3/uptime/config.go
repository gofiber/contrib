package uptime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	uptimestorage "github.com/gofiber/contrib/v3/uptime/storage"
	"github.com/gofiber/fiber/v3"
	fiberredis "github.com/gofiber/storage/redis/v3"
	"github.com/gofiber/utils/v2"
)

const (
	defaultSampleInterval   = 3 * time.Second
	defaultRetentionDays    = 90
	defaultDaysToShow       = 30
	defaultGreenThreshold   = 0.999
	defaultYellowThreshold  = 0.99
	defaultUIPath           = "/uptime"
	defaultUITitle          = "Fiber Uptime"
	defaultUIDescription    = "Historical uptime for Fiber services."
	defaultUIFooter         = "Powered by github.com/gofiber/contrib/v3/uptime."
	defaultStorageKeyPrefix = "fiber:uptime"
	defaultEndpointTimeout  = 5 * time.Second
	maintenanceInterval     = time.Minute
)

var (
	// ErrMissingServiceID is returned when neither Config.ServiceID nor Config.Endpoints is set.
	ErrMissingServiceID = errors.New("uptime: service id or endpoint is required")
	// ErrMissingStore is returned when no storage is provided to New, NewRedisStore, or RemoveService.
	ErrMissingStore = errors.New("uptime: storage is required")
	// ErrRetentionDaysOverflow is returned when RetentionDays would overflow the Redis state TTL.
	ErrRetentionDaysOverflow = errors.New("uptime: retention days overflow Redis state TTL")
	// ErrConflictingStorage is returned when Config.Store and Config.Storage are both set.
	ErrConflictingStorage = errors.New("uptime: Store and Storage are mutually exclusive")
	// ErrMissingApp is returned when Config.App is not set.
	ErrMissingApp = errors.New("uptime: fiber app is required")
	// ErrInvalidFaviconURL is returned when UIConfig.FaviconURL is not a supported URL.
	ErrInvalidFaviconURL = errors.New("uptime: favicon url must be a root-relative path or an absolute http(s) url")
)

// Config defines the configuration for the uptime middleware.
type Config struct {
	// App registers a shutdown hook to close the uptime runtime when the Fiber app stops.
	// It is required because New only returns the Fiber handler.
	App *fiber.App

	// Next defines a function to skip this middleware when returned true.
	// Nil falls back to ConfigDefault.Next.
	Next func(c fiber.Ctx) bool

	// ServiceID is the stable logical service identifier for the current process.
	// It is required only when Endpoints is empty.
	ServiceID string
	// ServiceName is the display name shown in the dashboard. It defaults to ServiceID.
	ServiceName string
	// ServiceDescription is optional text shown under the service name.
	ServiceDescription string

	// Endpoints defines optional HTTP endpoints to probe as tracked services.
	Endpoints []EndpointConfig

	// OnProbeResult optionally receives each completed endpoint probe; it requires
	// Endpoints. Calls are synchronous and ordered per endpoint but may run
	// concurrently across endpoints, so return quickly and protect shared state.
	// The context is canceled on shutdown. Panics are recovered.
	OnProbeResult func(context.Context, ProbeResult)

	// SampleInterval is the heartbeat interval and uptime slot size.
	SampleInterval time.Duration
	// RetentionDays controls how many days of heartbeat data are kept.
	// Zero defaults to 90; negative values are invalid. Redis requires at most
	// 106750 days so its expiry backstop fits in time.Duration. Custom Storage
	// backends are not subject to this Redis-specific limit.
	RetentionDays int
	// DaysToShow controls how many days are returned by the API and dashboard, at
	// most RetentionDays.
	DaysToShow int
	// Timezone is used to compute day boundaries. It defaults to time.Local.
	Timezone *time.Location

	// NodeID identifies this node when the default ID generator is used.
	NodeID int64
	// InstanceID overrides the generated process instance ID when non-zero.
	InstanceID int64
	// IDGenerator generates instance IDs when InstanceID is zero.
	IDGenerator IDGenerator

	// Store is the Fiber Redis storage instance used for uptime state.
	// The caller owns the storage lifecycle and should close it when the app stops.
	// Store and Storage are mutually exclusive.
	Store *fiberredis.Storage
	// Storage is an optional custom uptime storage backend.
	//
	// Storage must be ready for use when New is called and safe for concurrent use.
	// The caller owns its lifecycle and should close underlying resources after
	// the Fiber app has shut down. Store and Storage are mutually exclusive.
	Storage uptimestorage.Store
	// StorageKeyPrefix namespaces Redis keys when Store is used. Custom storage
	// backends own their namespacing and configuration.
	StorageKeyPrefix string
	// UI configures the built-in dashboard.
	UI UIConfig
}

// ProbeResult describes one completed HTTP/HTTPS endpoint probe.
type ProbeResult struct {
	// EndpointID is the configured endpoint's stable ID.
	EndpointID string
	// CheckedAt is the probe completion time.
	CheckedAt time.Time
	// Duration is the elapsed probe time, excluding the callback.
	Duration time.Duration
	// Success reports whether the response matched the expected status codes.
	Success bool
	// StatusCode is the HTTP response status, or zero when the request failed.
	StatusCode int
}

// EndpointConfig defines one HTTP endpoint to probe as an uptime service.
type EndpointConfig struct {
	// ID is the stable logical endpoint identifier. It is required.
	ID string
	// Name is the display name shown in the dashboard. It defaults to ID.
	Name string
	// Description is optional text shown under the endpoint name.
	Description string

	// URL is the absolute HTTP or HTTPS URL to probe. It is required.
	URL string
	// Method is the HTTP method used for the probe. It defaults to GET.
	Method string
	// Headers are optional request headers sent with each probe.
	Headers map[string]string
	// ExpectedStatusCodes lists status codes that mark the endpoint up.
	// When empty, any 2xx or 3xx response is considered up.
	ExpectedStatusCodes []int

	// Interval is the endpoint heartbeat interval. It defaults to Config.SampleInterval.
	Interval time.Duration
	// Timeout is the maximum duration for one probe. It defaults to 5 seconds.
	Timeout time.Duration
}

// Layout is one of the built-in dashboard designs.
type Layout string

const (
	// LayoutLines shows each service as a row with its history as a line. The
	// line drops on days with downtime, and further on worse days.
	LayoutLines Layout = "lines"
	// LayoutBars shows one bar per day for each service, across the full page
	// width.
	LayoutBars Layout = "bars"
	// LayoutCalendar shows a card for each service with a dated month calendar.
	LayoutCalendar Layout = "calendar"
	// LayoutTable shows a compact table, with the headline and filters in a side
	// panel. It suits a long list of services.
	LayoutTable Layout = "table"
	// LayoutClassic is the original design of the dashboard: a framed card for
	// each service, with its days as a row of squares.
	LayoutClassic Layout = "classic"
)

// UIConfig controls the built-in status page.
type UIConfig struct {
	// Title is used for the dashboard heading and document title.
	Title string
	// Path is the dashboard mount path. The JSON API is served below Path + "/api/status".
	Path string
	// Description is shown below the dashboard header.
	Description string
	// Footer is shown at the bottom of the dashboard.
	Footer string
	// FaviconURL overrides the built-in dashboard favicon.
	// It must be a root-relative path or an absolute HTTP(S) URL.
	// Empty uses the built-in favicon.
	FaviconURL string

	// Layout is the dashboard layout that opens first. It must be one of the
	// Layout constants; empty uses LayoutLines.
	Layout Layout
	// DisableLayoutSwitch hides the switch that lets visitors choose another
	// layout for themselves. Everyone then sees Layout.
	DisableLayoutSwitch bool

	// GreenThreshold is the minimum uptime ratio for a green day.
	// Configurable values must be in (0, 1]; zero uses the default.
	GreenThreshold float64
	// YellowThreshold is the minimum uptime ratio for a yellow day.
	// Configurable values must be in (0, 1]; zero uses the default.
	YellowThreshold float64
}

// ConfigDefault is the default configuration.
var ConfigDefault = Config{
	SampleInterval:   defaultSampleInterval,
	RetentionDays:    defaultRetentionDays,
	DaysToShow:       defaultDaysToShow,
	Timezone:         time.Local,
	StorageKeyPrefix: defaultStorageKeyPrefix,
	UI: UIConfig{
		Title:           defaultUITitle,
		Path:            defaultUIPath,
		Description:     defaultUIDescription,
		Footer:          defaultUIFooter,
		Layout:          LayoutLines,
		GreenThreshold:  defaultGreenThreshold,
		YellowThreshold: defaultYellowThreshold,
	},
}

func configDefault(config ...Config) Config {
	if len(config) < 1 {
		return ConfigDefault
	}
	cfg := config[0]
	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}
	return cfg
}

func (c Config) normalized() (Config, error) {
	if c.App == nil {
		return Config{}, ErrMissingApp
	}
	if c.SampleInterval == 0 {
		c.SampleInterval = defaultSampleInterval
	}
	if c.SampleInterval < time.Second {
		return Config{}, errors.New("uptime: sample interval must be at least 1s")
	}
	if c.ServiceID == "" && len(c.Endpoints) == 0 {
		return Config{}, ErrMissingServiceID
	}
	if c.ServiceID != "" && c.ServiceName == "" {
		c.ServiceName = c.ServiceID
	}
	endpoints, err := normalizeEndpoints(c.ServiceID, c.Endpoints, c.SampleInterval)
	if err != nil {
		return Config{}, err
	}
	c.Endpoints = endpoints
	c.RetentionDays, err = normalizeRetentionDays(c.RetentionDays)
	if err != nil {
		return Config{}, err
	}
	if c.DaysToShow == 0 {
		c.DaysToShow = defaultDaysToShow
	}
	if c.DaysToShow < 1 {
		return Config{}, errors.New("uptime: days to show must be positive")
	}
	if c.DaysToShow > c.RetentionDays {
		c.DaysToShow = c.RetentionDays
	}
	if c.Timezone == nil {
		c.Timezone = time.Local
	}
	if c.UI.Path == "" {
		c.UI.Path = defaultUIPath
	}
	c.UI.Path = normalizePath(c.UI.Path)
	if c.UI.Title == "" {
		c.UI.Title = defaultUITitle
	}
	if c.UI.Description == "" {
		c.UI.Description = defaultUIDescription
	}
	if c.UI.Footer == "" {
		c.UI.Footer = defaultUIFooter
	}
	faviconURL, err := normalizeFaviconURL(c.UI.FaviconURL)
	if err != nil {
		return Config{}, err
	}
	c.UI.FaviconURL = faviconURL
	switch c.UI.Layout {
	case "":
		c.UI.Layout = LayoutLines
	case LayoutLines, LayoutBars, LayoutCalendar, LayoutTable, LayoutClassic:
	default:
		return Config{}, errors.New(`uptime: ui layout must be "lines", "bars", "calendar", "table", or "classic"`)
	}
	if c.UI.GreenThreshold == 0 {
		c.UI.GreenThreshold = defaultGreenThreshold
	}
	if c.UI.YellowThreshold == 0 {
		c.UI.YellowThreshold = defaultYellowThreshold
	}
	if c.UI.GreenThreshold < 0 || c.UI.GreenThreshold > 1 {
		return Config{}, errors.New("uptime: green threshold must be greater than 0 and less than or equal to 1")
	}
	if c.UI.YellowThreshold < 0 || c.UI.YellowThreshold > 1 {
		return Config{}, errors.New("uptime: yellow threshold must be greater than 0 and less than or equal to 1")
	}
	if c.UI.GreenThreshold < c.UI.YellowThreshold {
		return Config{}, errors.New("uptime: green threshold must be greater than or equal to yellow threshold")
	}
	if c.StorageKeyPrefix == "" {
		c.StorageKeyPrefix = defaultStorageKeyPrefix
	}
	return c, nil
}

func normalizeRetentionDays(days int) (int, error) {
	if days == 0 {
		return defaultRetentionDays, nil
	}
	if days < 1 {
		return 0, errors.New("uptime: retention days must be positive")
	}
	return days, nil
}

func normalizeFaviconURL(rawURL string) (string, error) {
	rawURL = utils.TrimSpace(rawURL)
	if rawURL == "" {
		return "", nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", ErrInvalidFaviconURL
	}
	if strings.HasPrefix(rawURL, "/") && !strings.HasPrefix(rawURL, "//") && !strings.HasPrefix(rawURL, "/\\") && parsed.Scheme == "" && parsed.Host == "" {
		return rawURL, nil
	}
	if (utils.EqualFold(parsed.Scheme, "http") || utils.EqualFold(parsed.Scheme, "https")) && parsed.Hostname() != "" && parsed.User == nil {
		return rawURL, nil
	}
	return "", ErrInvalidFaviconURL
}

func normalizeEndpoints(serviceID string, endpoints []EndpointConfig, sampleInterval time.Duration) ([]EndpointConfig, error) {
	if len(endpoints) == 0 {
		return nil, nil
	}

	seen := make(map[string]struct{}, len(endpoints)+1)
	if serviceID != "" {
		seen[serviceID] = struct{}{}
	}
	normalized := make([]EndpointConfig, len(endpoints))
	for i, endpoint := range endpoints {
		endpoint.ID = strings.TrimSpace(endpoint.ID)
		if endpoint.ID == "" {
			return nil, errors.New("uptime: endpoint id is required")
		}
		if _, ok := seen[endpoint.ID]; ok {
			return nil, errors.New("uptime: endpoint id must be unique")
		}
		seen[endpoint.ID] = struct{}{}

		endpoint.URL = strings.TrimSpace(endpoint.URL)
		if endpoint.URL == "" {
			return nil, errors.New("uptime: endpoint url is required")
		}
		if endpoint.Name == "" {
			endpoint.Name = endpoint.ID
		}
		if endpoint.Method == "" {
			endpoint.Method = http.MethodGet
		}
		endpoint.Method = strings.ToUpper(endpoint.Method)
		if !validHTTPMethod(endpoint.Method) {
			return nil, errors.New("uptime: endpoint method is invalid")
		}
		endpointURL, err := normalizeEndpointURL(endpoint.URL, endpoint.Method)
		if err != nil {
			return nil, err
		}
		endpoint.URL = endpointURL
		if err := validateEndpointHeaders(endpoint); err != nil {
			return nil, err
		}
		if endpoint.Interval == 0 {
			endpoint.Interval = sampleInterval
		}
		if endpoint.Interval < time.Second {
			return nil, errors.New("uptime: endpoint interval must be at least 1s")
		}
		if endpoint.Timeout == 0 {
			endpoint.Timeout = defaultEndpointTimeout
		}
		if endpoint.Timeout < time.Millisecond {
			return nil, errors.New("uptime: endpoint timeout must be at least 1ms")
		}
		for _, statusCode := range endpoint.ExpectedStatusCodes {
			if statusCode < 100 || statusCode > 599 {
				return nil, errors.New("uptime: endpoint expected status code must be between 100 and 599")
			}
		}
		endpoint.Headers = copyStringMap(endpoint.Headers)
		endpoint.ExpectedStatusCodes = append([]int(nil), endpoint.ExpectedStatusCodes...)
		normalized[i] = endpoint
	}
	return normalized, nil
}

// normalizeEndpointURL returns rawURL in a form that net/http turns into a valid
// request-target (RFC 9112 Section 3.2).
func normalizeEndpointURL(rawURL, method string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.New("uptime: endpoint url is invalid")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("uptime: endpoint url must use http or https")
	}
	if parsed.Hostname() == "" {
		return "", errors.New("uptime: endpoint url host is required")
	}
	if method == http.MethodConnect {
		// The target is only the host and port, and the port is never left out.
		// net/http sends that form when the path is empty.
		parsed.Path, parsed.RawPath = "", ""
		if parsed.Port() == "" {
			port := ":80"
			if parsed.Scheme == "https" {
				port = ":443"
			}
			parsed.Host = strings.TrimSuffix(parsed.Host, ":") + port
		}
		return parsed.String(), nil
	}
	// net/http sends the query, and brackets in the path, as they are.
	if parsed.RawPath == "" {
		parsed.RawPath = parsed.EscapedPath()
	}
	parsed.RawPath = escapeURLPart(parsed.RawPath)
	parsed.RawQuery = escapeURLPart(parsed.RawQuery)
	return parsed.String(), nil
}

// validateEndpointHeaders refuses headers that RFC 9110 does not allow in a probe.
func validateEndpointHeaders(endpoint EndpointConfig) error {
	parsed, err := url.Parse(endpoint.URL)
	if err != nil {
		return errors.New("uptime: endpoint url is invalid")
	}
	header := make(http.Header, len(endpoint.Headers))
	for key, value := range endpoint.Headers {
		header.Set(key, value)
	}
	has := func(key string) bool { return len(header[key]) > 0 }
	switch {
	case headerHasToken(header, "Expect", "100-continue"):
		return errors.New("uptime: endpoint header Expect: 100-continue needs a request with content")
	// HTTP/2 allows TE and forbids Connection, and an https probe may use it.
	case has("Te") && parsed.Scheme == "http" && !headerHasToken(header, "Connection", "TE"):
		return errors.New("uptime: endpoint header TE needs Connection: TE")
	case has("Upgrade") && !headerHasToken(header, "Connection", "Upgrade"):
		return errors.New("uptime: endpoint header Upgrade needs Connection: Upgrade")
	case endpoint.Method == http.MethodTrace &&
		(parsed.User != nil || has("Authorization") || has("Proxy-Authorization") || has("Cookie")):
		return errors.New("uptime: endpoint method TRACE must not send credentials")
	}
	return nil
}

func headerHasToken(header http.Header, key, token string) bool {
	for part := range strings.SplitSeq(header.Get(key), ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// escapeURLPart percent-encodes what RFC 3986 does not allow in a path or query.
func escapeURLPart(part string) string {
	var out strings.Builder
	for i := 0; i < len(part); i++ {
		c := part[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			strings.IndexByte("-._~!$&'()*+,;=:@/?", c) >= 0,
			c == '%' && i+2 < len(part) && isHexDigit(part[i+1]) && isHexDigit(part[i+2]):
			out.WriteByte(c)
		default:
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	return out.String()
}

func isHexDigit(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func validHTTPMethod(method string) bool {
	if method == "" {
		return false
	}
	for _, r := range method {
		if r <= ' ' || r >= 127 || strings.ContainsRune("()<>@,;:\\\"/[]?={}", r) {
			return false
		}
	}
	return true
}

func copyStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	maps.Copy(out, values)
	return out
}

func normalizePath(path string) string {
	if path == "" {
		return defaultUIPath
	}
	if path[0] != '/' {
		path = "/" + path
	}
	for len(path) > 1 && path[len(path)-1] == '/' {
		path = path[:len(path)-1]
	}
	return path
}
