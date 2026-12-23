package monitor

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"html/template"
	"os"
	"runtime"
)

const maxSetTimeoutMilliseconds int64 = 1<<31 - 1

const defaultMonitorFaviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
<rect width="64" height="64" rx="14" fill="#035f74"/>
<path d="M8 34h13l6-17 11 32 7-20 4 5h7" fill="none" stroke="#fff" stroke-width="6" stroke-linecap="round" stroke-linejoin="round"/>
</svg>`

var defaultMonitorFaviconURL = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(defaultMonitorFaviconSVG))

//go:embed dashboard.gohtml
var dashboardHTML string

// dashboardTemplate is parsed once per package and executed once per middleware
// instance. Dashboard requests serve the pre-rendered string and never perform
// template work on the request path.
var dashboardTemplate = template.Must(template.New("monitor").Parse(dashboardHTML))

type dashboardPage struct {
	Title           string
	Description     string
	Footer          string
	FaviconURL      any
	RefreshMS       int64
	DescriptorLabel string
	PID             int
	// RecordsHTTP is false for a route-only mount, which never sees application
	// traffic. The page then explains the app-wide mount instead of charting
	// empty HTTP metrics.
	RecordsHTTP bool
	GCPauses    bool
}

func renderDashboard(config Config) (string, error) {
	var faviconURL any = config.FaviconURL
	if config.FaviconURL == "" {
		faviconURL = template.URL(defaultMonitorFaviconURL) // #nosec G203 -- package-owned embedded SVG.
	}
	descriptorLabel := "FDs"
	if runtime.GOOS == "windows" {
		descriptorLabel = "Handles"
	}
	page := dashboardPage{
		Title:           config.Title,
		Description:     config.Description,
		Footer:          config.Footer,
		FaviconURL:      faviconURL,
		RefreshMS:       min(max(config.Refresh.Milliseconds(), minimumRefresh.Milliseconds()), maxSetTimeoutMilliseconds),
		DescriptorLabel: descriptorLabel,
		PID:             os.Getpid(),
		RecordsHTTP:     config.Next != nil,
		GCPauses:        config.EnableGCPauseMetrics,
	}
	var output bytes.Buffer
	if err := dashboardTemplate.Execute(&output, page); err != nil {
		return "", err
	}
	return output.String(), nil
}
