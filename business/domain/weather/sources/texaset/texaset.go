// Package texaset reads a TexasET weather station's daily summary page
// (texaset.tamu.edu, Texas A&M AgriLife) into weatherbus days.
//
// TexasET has no feed. The page is what the "Rachio monitor" Google Sheet
// scraped, by hand from a menu, and it is what this reads, every day: two
// tables of class "weatherdata", the daily summary (ETo, temperatures,
// humidity, solar radiation, rain, wind, the station's battery) and the
// detailed crop weather (average temperature, dew points, wind run, soil
// temperature), one row per day for the last fourteen days. The page has two
// more weatherdata tables, heat units and chill hours, which are not read.
//
// Read with the standard library rather than an HTML parser, because there
// is none in go.mod and two flat tables do not need one: the tables, their
// rows and their cells are found by their tags, each cell's markup stripped
// and its entities decoded. Columns are found by their header text, never by
// position, and a header this needs that the page no longer has is an error:
// a redesign of the site should stop the record, not fill it with the wrong
// column's numbers.
package texaset

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/business/types"
)

// Client reads one station.
type Client struct {
	// BaseURL replaces the site's address, for a test. Empty is the site.
	BaseURL string

	// HTTP is the client to ask with. nil is one with a 20 s timeout.
	HTTP *http.Client

	// Station is TexasET's number for the station. 0 is weatherbus.Station.
	Station int
}

const (
	site = "https://texaset.tamu.edu"

	// userAgent says what is asking, and names no person.
	userAgent = "stewards (garden irrigation; one request a few times a day)"

	// maxPage bounds what is read. The page is about 800 kB, most of it
	// the site's script; four times that is room for it to grow, and not
	// room for a fault at the other end to fill the memory of a host that
	// kills the process at about 300 MB.
	maxPage = 4 << 20
)

var _ weatherbus.Source = (*Client)(nil)

// Daily fetches the page and reads its days.
func (c *Client) Daily(ctx context.Context) ([]weatherbus.Day, error) {
	base, station, hc := c.BaseURL, c.Station, c.HTTP
	if base == "" {
		base = site
	}

	if station == 0 {
		station = weatherbus.Station
	}

	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}

	url := fmt.Sprintf("%s/DataSummary/Daily/%d?daysInSummary=14", base, station)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("asking TexasET: %w", err)
	}

	req.Header.Set("User-Agent", userAgent)

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asking TexasET: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TexasET answered %s", resp.Status)
	}

	page, err := io.ReadAll(io.LimitReader(resp.Body, maxPage))
	if err != nil {
		return nil, fmt.Errorf("reading TexasET's page: %w", err)
	}

	return Parse(string(page), station)
}

// columns is the header text of every reading, and where it goes. The text
// is the header cell's with its markup removed and its spaces collapsed:
// "ETo<br>(in)" on the page is "ETo (in)" here.
var columns = map[string]func(*weatherbus.Day) **float64{
	"ETo (in)":             func(d *weatherbus.Day) **float64 { return &d.EToIn },
	"Max Temp (f)":         func(d *weatherbus.Day) **float64 { return &d.MaxTempF },
	"Min Temp (f)":         func(d *weatherbus.Day) **float64 { return &d.MinTempF },
	"Min RH (%)":           func(d *weatherbus.Day) **float64 { return &d.MinRHPct },
	"Solar Rad. (MJ/m2)":   func(d *weatherbus.Day) **float64 { return &d.SolarMJM2 },
	"Rainfall (in)":        func(d *weatherbus.Day) **float64 { return &d.RainIn },
	"Wind 4am (mph)":       func(d *weatherbus.Day) **float64 { return &d.Wind4amMPH },
	"Wind 4pm (mph)":       func(d *weatherbus.Day) **float64 { return &d.Wind4pmMPH },
	"Battery (v)":          func(d *weatherbus.Day) **float64 { return &d.BatteryV },
	"Average Temp (f)":     func(d *weatherbus.Day) **float64 { return &d.AvgTempF },
	"Dew Point (f)":        func(d *weatherbus.Day) **float64 { return &d.DewPointF },
	"Max Dewpoint (f)":     func(d *weatherbus.Day) **float64 { return &d.MaxDewF },
	"Min Dewpoint (f)":     func(d *weatherbus.Day) **float64 { return &d.MinDewF },
	"Wind Run (miles/day)": func(d *weatherbus.Day) **float64 { return &d.WindRunMi },
	"Soil Temp (f)":        func(d *weatherbus.Day) **float64 { return &d.SoilTempF },
}

// ErrChanged is a page that no longer looks like the one this was written
// for.
var ErrChanged = errors.New("TexasET's page has changed")

var (
	tableRe = regexp.MustCompile(`(?is)<table[^>]*\bclass\s*=\s*["'][^"']*\bweatherdata\b[^"']*["'][^>]*>(.*?)</table\s*>`)
	rowRe   = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr\s*>`)
	cellRe  = regexp.MustCompile(`(?is)<t[dh]\b[^>]*>(.*?)</t[dh]\s*>`)
	tagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
	spaceRe = regexp.MustCompile(`\s+`)

	// dateRe is a day's first cell: "Dec 06, 2026 - Sun".
	dateRe = regexp.MustCompile(`^([A-Z][a-z]{2} \d{2}, \d{4})\s*-`)
)

// Parse reads the days from a page, joining the tables' rows by date. It is
// exported for the import of the sheet's history and for tests; Daily is
// how the app calls it.
func Parse(page string, station int) ([]weatherbus.Day, error) {
	tables := tableRe.FindAllStringSubmatch(page, -1)
	if len(tables) == 0 {
		return nil, fmt.Errorf("%w: it has no weatherdata table", ErrChanged)
	}

	byDate := map[string]*weatherbus.Day{}
	var order []string
	found := map[string]bool{}

	for _, table := range tables {
		var header []string

		for _, row := range rowRe.FindAllStringSubmatch(table[1], -1) {
			cells := cellsOf(row[1])
			if len(cells) == 0 {
				continue
			}

			if cells[0] == "Date" {
				header = cells
				for _, h := range header {
					if columns[h] != nil {
						found[h] = true
					}
				}

				continue
			}

			m := dateRe.FindStringSubmatch(cells[0])
			if m == nil || header == nil {
				continue // a title, the summary row, or a table this does not read
			}

			date, err := time.ParseInLocation("Jan 02, 2006", m[1], types.Garden)
			if err != nil {
				return nil, fmt.Errorf("%w: a day reads %q", ErrChanged, cells[0])
			}

			key := date.Format(time.DateOnly)
			d := byDate[key]

			if d == nil {
				d = &weatherbus.Day{Station: station, Date: date}
				byDate[key] = d
				order = append(order, key)
			}

			for i, h := range header {
				field := columns[h]
				if field == nil || i >= len(cells) {
					continue
				}

				v, err := number(cells[i])
				if err != nil {
					return nil, fmt.Errorf("%w: %s on %s reads %q", ErrChanged, h, key, cells[i])
				}

				*field(d) = v
			}
		}
	}

	var missing []string
	for h := range columns {
		if !found[h] {
			missing = append(missing, h)
		}
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: it has no column %s", ErrChanged, strings.Join(missing, ", "))
	}

	days := make([]weatherbus.Day, 0, len(order))
	for _, key := range order {
		days = append(days, *byDate[key])
	}

	return days, nil
}

// cellsOf is a row's cells as text.
func cellsOf(row string) []string {
	var cells []string

	for _, m := range cellRe.FindAllStringSubmatch(row, -1) {
		text := html.UnescapeString(tagRe.ReplaceAllString(m[1], " "))
		cells = append(cells, strings.TrimSpace(spaceRe.ReplaceAllString(text, " ")))
	}

	return cells
}

// number is a cell's value: nil when the station left it empty.
func number(cell string) (*float64, error) {
	if cell == "" || cell == "-" || strings.EqualFold(cell, "N/A") {
		return nil, nil
	}

	v, err := strconv.ParseFloat(cell, 64)
	if err != nil {
		return nil, err
	}

	return &v, nil
}
