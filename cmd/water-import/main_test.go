package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// book writes a small .xlsx the way a Google Sheet's download is laid out:
// a workbook, its relationships, shared strings, and one file per sheet.
// Everything in it is invented.
func book(t *testing.T, sheets map[string][][]string) string {
	t.Helper()

	var buf bytes.Buffer
	z := zip.NewWriter(&buf)

	put := func(name, body string) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}

		io.WriteString(w, body)
	}

	var shared []string
	index := map[string]int{}
	var wbSheets, rels strings.Builder
	n := 0

	for name, rows := range sheets {
		n++
		fmt.Fprintf(&wbSheets, `<sheet name=%q sheetId="%d" r:id="rId%d"/>`, name, n, n)
		fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="worksheet" Target="worksheets/sheet%d.xml"/>`, n, n)

		var data strings.Builder
		for r, row := range rows {
			fmt.Fprintf(&data, `<row r="%d">`, r+1)

			for c, cell := range row {
				ref := fmt.Sprintf("%c%d", 'A'+c, r+1)

				switch {
				case cell == "":
					// an empty cell is not written, as Sheets leaves it out
				case strings.HasPrefix(cell, "#"): // a number
					fmt.Fprintf(&data, `<c r="%s"><v>%s</v></c>`, ref, cell[1:])
				default:
					if _, ok := index[cell]; !ok {
						index[cell] = len(shared)
						shared = append(shared, cell)
					}

					fmt.Fprintf(&data, `<c r="%s" t="s"><v>%d</v></c>`, ref, index[cell])
				}
			}

			data.WriteString(`</row>`)
		}

		put(fmt.Sprintf("xl/worksheets/sheet%d.xml", n),
			`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`+data.String()+`</sheetData></worksheet>`)
	}

	put("xl/workbook.xml", `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>`+wbSheets.String()+`</sheets></workbook>`)
	put("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+rels.String()+`</Relationships>`)

	var sst strings.Builder
	for _, s := range shared {
		var esc bytes.Buffer
		_ = xmlEscape(&esc, s)
		fmt.Fprintf(&sst, `<si><t>%s</t></si>`, esc.String())
	}

	put("xl/sharedStrings.xml", `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`+sst.String()+`</sst>`)

	if err := z.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "monitor.xlsx")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func xmlEscape(w io.Writer, s string) error {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	_, err := io.WriteString(w, r.Replace(s))

	return err
}

const event = `{
  "id" : "e1", "deviceId" : "controller-1", "type" : "ZONE_STATUS", "subType" : "ZONE_COMPLETED",
  "flowVolume" : 32.0
}`

// The three sheets the import reads, laid out as the real one is: dates as
// day counts (46200 is 2026-06-27), the weather's columns by the station's
// headers, and rows the sheet's formulas leave blank at the bottom.
func monitor(t *testing.T) string {
	return book(t, map[string][][]string{
		"Rachio log": {
			{"Timestamp", "Payload", "Processed at"},
			{"#46200.25", event, ""},
			{"#46200.26", "No payload received", ""},
		},
		"Historical Usage": {
			{"Date", "Hours", "Gallons", "", "Savings Hours", "Savings Gallons"},
			{"#46197", "#2.53", "#823.06", "", "#0", "#0"},
			{"#46198", "#4.48", "#1409.67", "", "#1.08", "#495.74"},
		},
		"Soil moisture": {
			{"Date", "ETo (in)", "Max Temp (f)", "Min Temp (f)", "Min RH (%)", "Solar Rad. (MJ/m2)", "Rainfall (in)",
				"Wind 4am (mph)", "Wind 4pm (mph)", "Battery (v)", "Average Temp (f)", "Dew Point (f)",
				"Max Dewpoint (f)", "Min Dewpoint (f)", "Wind Run (miles/day)", "Soil Temp (f)", "2gph drip (min)"},
			{"#46185", "#0.16", "#93", "#79", "#59", "#17.07", "#0", "#2.31", "#2.57", "", "#86", "#81", "#88", "#78", "#56", "#0", "#0"},
			{"", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", ""},
		},
	})
}

func TestADryRunReadsTheSheetAndSendsNothing(t *testing.T) {
	var out bytes.Buffer

	if err := run([]string{"-dry", monitor(t)}, &out); err != nil {
		t.Fatal(err)
	}

	want := "read 1 controller events, 2 daily totals (2026-06-24 to 2026-06-25), 1 days of weather (2026-06-12 to 2026-06-12)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("said %q, want %q", out.String(), want)
	}
}

func TestTheSheetIsReadAsTheAPITakesIt(t *testing.T) {
	h, err := read(monitor(t))
	if err != nil {
		t.Fatal(err)
	}

	var e map[string]any
	if err := json.Unmarshal(h.events[0], &e); err != nil || e["id"] != "e1" || e["flowVolume"] != 32.0 {
		t.Errorf("the event is %s", h.events[0])
	}

	var d map[string]any
	_ = json.Unmarshal(h.days[1], &d)
	if d["day"] != "2026-06-25" || d["gallons"] != 1409.67 || d["saved_gallons"] != 495.74 {
		t.Errorf("the day is %s", h.days[1])
	}

	var w map[string]any
	_ = json.Unmarshal(h.weather[0], &w)
	if w["day"] != "2026-06-12" || w["eto_in"] != 0.16 || w["soil_temp_f"] != 0.0 {
		t.Errorf("the weather is %s", h.weather[0])
	}

	if _, ok := w["battery_v"]; ok {
		t.Error("an empty cell was sent as a number")
	}
}

// Events go first, then the days, then the weather, each request under the
// API's 64 KB, with the key; and what the app says is added up.
func TestItSendsInOrderInBatchesWithTheKey(t *testing.T) {
	var fields []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		if r.URL.Path != "/api/v1/water/import" || r.Header.Get("Authorization") != "Bearer stw_test" || len(body) > 64<<10 {
			http.Error(w, "wrong", http.StatusBadRequest)
			return
		}

		var in map[string][]json.RawMessage
		_ = json.Unmarshal(body, &in)

		for f, items := range in {
			fields = append(fields, f)
			switch f {
			case "events":
				fmt.Fprintf(w, `{"events":{"new":%d}}`, len(items))
			case "days":
				fmt.Fprintf(w, `{"days":%d}`, len(items))
			default:
				fmt.Fprintf(w, `{"et_days":%d}`, len(items))
			}
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("STEWARDS_API_KEY", "stw_test")

	var out bytes.Buffer
	if err := run([]string{"-url", srv.URL, monitor(t)}, &out); err != nil {
		t.Fatal(err)
	}

	if strings.Join(fields, ",") != "events,days,et_days" {
		t.Errorf("sent %v", fields)
	}

	if !strings.Contains(out.String(), "events: 1 new") || !strings.Contains(out.String(), "daily totals stored: 2") {
		t.Errorf("reported %q", out.String())
	}
}

func TestBatchesStayUnderTheLimit(t *testing.T) {
	item := json.RawMessage(`"` + strings.Repeat("x", 3000) + `"`)
	items := make([]json.RawMessage, 100)

	for i := range items {
		items[i] = item
	}

	got := batches(items)
	n := 0

	for _, b := range got {
		size := 0
		for _, it := range b {
			size += len(it) + 1
		}

		if size > batchBytes {
			t.Errorf("a batch of %d bytes", size)
		}

		n += len(b)
	}

	if n != 100 || len(got) < 2 {
		t.Errorf("%d items in %d batches", n, len(got))
	}
}

func TestWithoutAKeyNothingIsSent(t *testing.T) {
	t.Setenv("STEWARDS_API_KEY", "")

	if err := run([]string{"-url", "http://127.0.0.1:1", monitor(t)}, io.Discard); err == nil || !strings.Contains(err.Error(), "STEWARDS_API_KEY") {
		t.Errorf("run = %v", err)
	}
}
