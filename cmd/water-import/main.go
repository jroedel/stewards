// Command water-import loads the record the "Rachio monitor" Google Sheet
// kept before this app into the garden stewards' app, through its API: the
// irrigation controller's webhook events from 26 June 2026, Rachio's own
// daily totals before them, and the TexasET station's days from 12 June 2026.
//
//	STEWARDS_API_KEY=stw_… go run ./cmd/water-import "Rachio monitor.xlsx"
//	go run ./cmd/water-import -dry "Rachio monitor.xlsx"
//
// The file is the sheet as File > Download > Microsoft Excel gives it. -dry
// reads it and says what it would send, sending nothing.
//
// A person runs this, with their own steward's key -- not an agent
// (CLAUDE.md, section 6). Running it again sends the same and changes
// nothing: every event is kept once by its id, and a day replaces itself.
//
// What it sends, in this order, because the order matters: the events
// first, then Rachio's daily totals, which add only what the recorded runs
// do not already account for (wateringbus.Import), then the weather, which
// never replaces a day the station itself gave. Each request is kept under
// the API's 64 KB.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultURL = "https://stewards.schoenstatt-fathers.us"

	// batchBytes is the most one request carries, under the API's 64 KB
	// with room for the envelope.
	batchBytes = 56 << 10
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "water-import:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("water-import", flag.ContinueOnError)
	base := fs.String("url", defaultURL, "the app's address")
	dry := fs.Bool("dry", false, "read the file and say what would be sent, sending nothing")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if fs.NArg() != 1 {
		return errors.New(`name the sheet's download: water-import [-dry] "Rachio monitor.xlsx"`)
	}

	h, err := read(fs.Arg(0))
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "read %d controller events, %d daily totals (%s to %s), %d days of weather (%s to %s)\n",
		len(h.events), len(h.days), first(h.days), last(h.days), len(h.weather), first(h.weather), last(h.weather))

	if *dry {
		return nil
	}

	key := os.Getenv("STEWARDS_API_KEY")
	if key == "" {
		return errors.New("set STEWARDS_API_KEY to a steward's key, from the API keys screen (not a water key: this writes)")
	}

	c := client{base: strings.TrimRight(*base, "/"), key: key, http: &http.Client{Timeout: time.Minute}}

	var total result

	for _, part := range []struct {
		field string
		items []json.RawMessage
	}{
		{"events", h.events},
		{"days", h.days},
		{"et_days", h.weather},
	} {
		for _, batch := range batches(part.items) {
			got, err := c.send(part.field, batch)
			if err != nil {
				return err
			}

			total.add(got)
		}
	}

	fmt.Fprintf(out, "events: %d new, %d already there, %d refused, %d unreadable\n",
		total.Events.New, total.Events.Repeated, total.Events.Refused, total.Events.Unreadable)
	fmt.Fprintf(out, "daily totals stored: %d\nweather days new or changed: %d\n", total.Days, total.ETDays)

	return nil
}

// history is what the sheet holds, each item ready to send.
type history struct {
	events, days, weather []json.RawMessage
}

func read(file string) (history, error) {
	f, err := os.Open(file)
	if err != nil {
		return history{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return history{}, err
	}

	wb, err := openWorkbook(f, info.Size())
	if err != nil {
		return history{}, err
	}

	var h history

	if h.events, err = events(wb); err != nil {
		return history{}, err
	}

	if h.days, err = days(wb); err != nil {
		return history{}, err
	}

	if h.weather, err = weather(wb); err != nil {
		return history{}, err
	}

	return h, nil
}

// events is the "Rachio log" sheet's second column: each webhook's body as
// the Apps Script received it.
func events(wb *workbook) ([]json.RawMessage, error) {
	rows, err := wb.rows("Rachio log")
	if err != nil {
		return nil, err
	}

	var out []json.RawMessage

	for i, row := range rows {
		if i == 0 || len(row) < 2 || !strings.HasPrefix(strings.TrimSpace(row[1]), "{") {
			continue
		}

		if !json.Valid([]byte(row[1])) {
			return nil, fmt.Errorf("row %d of the Rachio log is not a whole event", i+1)
		}

		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(row[1])); err != nil {
			return nil, err
		}

		out = append(out, compact.Bytes())
	}

	return out, nil
}

// days is the "Historical Usage" sheet: Rachio's daily totals.
func days(wb *workbook) ([]json.RawMessage, error) {
	return table(wb, "Historical Usage", map[string]string{
		"Hours": "hours", "Gallons": "gallons", "Savings Hours": "saved_hours", "Savings Gallons": "saved_gallons",
	}, "Gallons")
}

// weather is the "Soil moisture" sheet's first sixteen columns: both of
// TexasET's tables, joined by date, as the sheet's script scraped them. Its
// headers are the station's own.
func weather(wb *workbook) ([]json.RawMessage, error) {
	return table(wb, "Soil moisture", map[string]string{
		"ETo (in)": "eto_in", "Max Temp (f)": "max_temp_f", "Min Temp (f)": "min_temp_f", "Min RH (%)": "min_rh_pct",
		"Solar Rad. (MJ/m2)": "solar_mj_m2", "Rainfall (in)": "rain_in", "Wind 4am (mph)": "wind_4am_mph",
		"Wind 4pm (mph)": "wind_4pm_mph", "Battery (v)": "battery_v", "Average Temp (f)": "avg_temp_f",
		"Dew Point (f)": "dew_point_f", "Max Dewpoint (f)": "max_dew_f", "Min Dewpoint (f)": "min_dew_f",
		"Wind Run (miles/day)": "wind_run_mi", "Soil Temp (f)": "soil_temp_f",
	}, "ETo (in)")
}

// table reads a sheet whose first column is a date and whose first row
// names the rest, as one object per dated row: "day", and each named column
// as its field, left out when the cell is empty. A row without a date, or
// without the column it cannot do without, is not a day.
func table(wb *workbook, sheet string, fields map[string]string, needed string) ([]json.RawMessage, error) {
	rows, err := wb.rows(sheet)
	if err != nil {
		return nil, err
	}

	if len(rows) == 0 {
		return nil, fmt.Errorf("the %s sheet is empty", sheet)
	}

	where := map[string]int{}
	for i, h := range rows[0] {
		where[strings.TrimSpace(h)] = i
	}

	for h := range fields {
		if _, ok := where[h]; !ok {
			return nil, fmt.Errorf("the %s sheet has no column %q", sheet, h)
		}
	}

	var out []json.RawMessage

	for i, row := range rows[1:] {
		if len(row) == 0 {
			continue
		}

		date, ok := serialDay(row[0])
		if !ok || where[needed] >= len(row) || strings.TrimSpace(row[where[needed]]) == "" {
			continue
		}

		obj := map[string]any{"day": date.Format(time.DateOnly)}

		for h, field := range fields {
			col := where[h]
			if col >= len(row) || strings.TrimSpace(row[col]) == "" {
				continue
			}

			v, err := strconv.ParseFloat(strings.TrimSpace(row[col]), 64)
			if err != nil {
				return nil, fmt.Errorf("%s row %d, %s, reads %q, not a number", sheet, i+2, h, row[col])
			}

			obj[field] = v
		}

		b, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}

		out = append(out, b)
	}

	return out, nil
}

// batches splits items into requests under batchBytes.
func batches(items []json.RawMessage) [][]json.RawMessage {
	var (
		out  [][]json.RawMessage
		cur  []json.RawMessage
		size int
	)

	for _, it := range items {
		if len(cur) > 0 && size+len(it)+1 > batchBytes {
			out = append(out, cur)
			cur, size = nil, 0
		}

		cur = append(cur, it)
		size += len(it) + 1
	}

	if len(cur) > 0 {
		out = append(out, cur)
	}

	return out
}

type result struct {
	Events struct {
		New        int `json:"new"`
		Repeated   int `json:"repeated"`
		Refused    int `json:"refused"`
		Unreadable int `json:"unreadable"`
	} `json:"events"`
	Days   int `json:"days"`
	ETDays int `json:"et_days"`
}

func (r *result) add(o result) {
	r.Events.New += o.Events.New
	r.Events.Repeated += o.Events.Repeated
	r.Events.Refused += o.Events.Refused
	r.Events.Unreadable += o.Events.Unreadable
	r.Days += o.Days
	r.ETDays += o.ETDays
}

type client struct {
	base, key string
	http      *http.Client
}

func (c client) send(field string, items []json.RawMessage) (result, error) {
	body, err := json.Marshal(map[string][]json.RawMessage{field: items})
	if err != nil {
		return result{}, err
	}

	req, err := http.NewRequest(http.MethodPost, c.base+"/api/v1/water/import", bytes.NewReader(body))
	if err != nil {
		return result{}, err
	}

	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return result{}, fmt.Errorf("sending %s: %w", field, err)
	}
	defer resp.Body.Close()

	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return result{}, fmt.Errorf("sending %s, the app answered %s: %s", field, resp.Status, strings.TrimSpace(string(answer)))
	}

	var got result
	if err := json.Unmarshal(answer, &got); err != nil {
		return result{}, fmt.Errorf("sending %s, the answer was not the app's: %w", field, err)
	}

	return got, nil
}

// first and last are the days a list of dated items covers, for the report.
func first(items []json.RawMessage) string { return dayOf(items, 0) }
func last(items []json.RawMessage) string  { return dayOf(items, len(items)-1) }

func dayOf(items []json.RawMessage, i int) string {
	if i < 0 || i >= len(items) {
		return "-"
	}

	var d struct {
		Day string `json:"day"`
	}

	_ = json.Unmarshal(items[i], &d)

	return d.Day
}
