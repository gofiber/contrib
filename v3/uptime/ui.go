package uptime

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"slices"
	"time"
)

const defaultUIFaviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
<rect width="64" height="64" rx="14" fill="#0f172a"/>
<path d="M8 34h13l6-17 11 32 7-20 4 5h7" fill="none" stroke="#67e8f9" stroke-width="6" stroke-linecap="round" stroke-linejoin="round"/>
</svg>`

var defaultUIFaviconURL = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(defaultUIFaviconSVG))

type dashboardPage struct {
	Title       string
	Description string
	Footer      string
	FaviconURL  any
	Layout      Layout
	LayoutFixed bool
	Plain       plainPage
	APIPathJSON template.JS
	RefreshMS   int64
	StatusJSON  template.JS
}

// plainPage is what a browser shows when JavaScript is off.
type plainPage struct {
	Generated   string
	StorageNote string
	// Answer says whether anything is down. Down has the names of the first few
	// services that are down, and MoreDown counts the rest.
	Answer   string
	Down     []string
	MoreDown int
	Services []plainService
}

// plainService is one row of the table on a plainPage.
type plainService struct {
	Name        string
	Description string
	Up          bool
	Uptime      string
	Downtime    string
	LastSeen    string
}

// The browser gets a single document. Its styles and script are in separate files
// so that editors and linters recognize them.
//
//go:embed dashboard.gohtml dashboard.css dashboard.js
var dashboardFiles embed.FS

var dashboardTemplate = template.Must(template.ParseFS(dashboardFiles, "dashboard.gohtml", "dashboard.css", "dashboard.js"))

func renderDashboardHTML(config Config, status StatusResponse, apiPath string) (string, error) {
	var faviconURL any = config.UI.FaviconURL
	if config.UI.FaviconURL == "" {
		faviconURL = template.URL(defaultUIFaviconURL) // #nosec G203 -- this is the package-owned embedded favicon.
	}
	layout := config.UI.Layout
	if layout == "" {
		layout = LayoutLines
	}
	statusJSON, err := json.Marshal(status)
	if err != nil {
		return "", err
	}
	apiPathJSON, err := json.Marshal(apiPath)
	if err != nil {
		return "", err
	}
	page := dashboardPage{
		Title:       config.UI.Title,
		Description: config.UI.Description,
		Footer:      config.UI.Footer,
		FaviconURL:  faviconURL,
		Layout:      layout,
		LayoutFixed: config.UI.DisableLayoutSwitch,
		Plain:       newPlainPage(status, config.Timezone),
		APIPathJSON: template.JS(string(apiPathJSON)),
		RefreshMS:   max(int64(config.SampleInterval/time.Millisecond), 10000),
		StatusJSON:  template.JS(string(statusJSON)),
	}
	var buf bytes.Buffer
	if err := dashboardTemplate.Execute(&buf, page); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func newPlainPage(status StatusResponse, loc *time.Location) plainPage {
	page := plainPage{
		Generated:   plainTime(status.GeneratedAt, loc),
		StorageNote: plainStorageNote(status.Storage, loc),
		Services:    plainServices(status.Services, loc),
	}
	// The services that are down come first in the table.
	down := slices.IndexFunc(page.Services, func(service plainService) bool { return service.Up })
	if down < 0 {
		down = len(page.Services)
	}
	page.Answer = plainAnswer(down, len(page.Services), page.StorageNote != "")
	named := down
	if down > 5 {
		named = 4
	}
	for _, service := range page.Services[:named] {
		page.Down = append(page.Down, service.Name)
	}
	page.MoreDown = down - named
	return page
}

// plainAnswer says in a few words whether anything is down, in the past tense if
// the results may be old. It is empty if there are no services.
func plainAnswer(down, total int, old bool) string {
	is, are := "is", "are"
	if old {
		is, are = "was", "were"
	}
	switch {
	case total == 0:
		return ""
	case down == 0:
		return "All services " + are + " up"
	case total == 1:
		return "1 service " + is + " down"
	case down == 1:
		return fmt.Sprintf("1 of %d services %s down", total, is)
	default:
		return fmt.Sprintf("%d of %d services %s down", down, total, are)
	}
}

// plainStorageNote describes a storage problem in the same words as the script. It
// is empty while the store works.
func plainStorageNote(store StorageResponse, loc *time.Location) string {
	if store.Status == "ok" {
		return ""
	}
	note := "The store behind this page reported a problem"
	if store.LastErrorAt != nil && !store.LastErrorAt.IsZero() {
		note += " at " + plainTime(*store.LastErrorAt, loc)
	}
	if store.Driver != "" {
		note += " (" + store.Driver + ": " + cmp.Or(store.LastError, store.Status) + ")"
	}
	return note + ". Results may be out of date or wrong until it recovers."
}

// plainServices lists the services that are down first, starting with the one that
// was seen last.
func plainServices(services []ServiceStatus, loc *time.Location) []plainService {
	sorted := slices.Clone(services)
	slices.SortStableFunc(sorted, func(a, b ServiceStatus) int {
		switch aUp, bUp := a.CurrentStatus == statusUp, b.CurrentStatus == statusUp; {
		case aUp && bUp:
			return 0
		case aUp:
			return 1
		case bUp:
			return -1
		default:
			return b.LastSeenAt.Compare(a.LastSeenAt)
		}
	})
	rows := make([]plainService, 0, len(sorted))
	for _, service := range sorted {
		row := plainService{
			Name:        service.Name,
			Description: service.Description,
			Up:          service.CurrentStatus == statusUp,
			Uptime:      "No data",
			Downtime:    "No data",
			LastSeen:    plainTime(service.LastSeenAt, loc),
		}
		if service.Summary.HasData {
			row.Uptime = plainPercent(service.Summary.AvailabilityRate)
			row.Downtime = plainDuration(service.Summary.EstimatedDowntimeSeconds)
		}
		rows = append(rows, row)
	}
	return rows
}

// plainPercent rounds down, so only a perfect record reads as 100%.
func plainPercent(rate float64) string {
	if rate >= 1 {
		return "100%"
	}
	return fmt.Sprintf("%.2f%%", math.Floor(rate*10000+1e-6)/100)
}

// plainDuration formats a duration like the script does, for example "1 h 39 min".
func plainDuration(seconds int64) string {
	const minute, hour, day = 60, 60 * 60, 24 * 60 * 60
	two := func(count int64, unit string, rest int64, restUnit string) string {
		if rest == 0 {
			return fmt.Sprintf("%d %s", count, unit)
		}
		return fmt.Sprintf("%d %s %d %s", count, unit, rest, restUnit)
	}
	switch {
	case seconds <= 0:
		return "None"
	case seconds < minute:
		return fmt.Sprintf("%d s", seconds)
	case seconds < hour:
		return fmt.Sprintf("%d min", seconds/minute)
	case seconds < day:
		return two(seconds/hour, "h", seconds%hour/minute, "min")
	default:
		return two(seconds/day, "d", seconds%day/hour, "h")
	}
}

func plainTime(at time.Time, loc *time.Location) string {
	if at.IsZero() {
		return "Never"
	}
	if loc != nil {
		at = at.In(loc)
	}
	return at.Format("2006-01-02 15:04:05 MST")
}
