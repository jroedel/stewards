package texaset_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jroedel/stewards/business/domain/weather/sources/texaset"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
)

func page(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile("testdata/daily-73.html")
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func is(v *float64, want float64) bool { return v != nil && *v == want }

// The station's page as it was on 7 December 2026: fourteen days, the two
// tables read and joined by date, the heat units and chill hours not.
func TestTheStationsPageReadsAsFourteenDays(t *testing.T) {
	days, err := texaset.Parse(page(t), 73)
	if err != nil {
		t.Fatal(err)
	}

	if len(days) != 14 {
		t.Fatalf("%d days, want 14", len(days))
	}

	d := days[0]
	if !d.Date.Equal(weatherbus.Date(2026, 12, 6)) || d.Station != 73 {
		t.Fatalf("the first day is %s at station %d, want 6 December at 73", d.Date, d.Station)
	}

	for name, ok := range map[string]bool{
		"ETo":        is(d.EToIn, 0.09),
		"max temp":   is(d.MaxTempF, 74),
		"min temp":   is(d.MinTempF, 57),
		"min RH":     is(d.MinRHPct, 27),
		"solar":      is(d.SolarMJM2, 12.67),
		"rain":       is(d.RainIn, 0.01),
		"wind 4am":   is(d.Wind4amMPH, 0.98),
		"wind 4pm":   is(d.Wind4pmMPH, 4.49),
		"avg temp":   is(d.AvgTempF, 67),
		"dew point":  is(d.DewPointF, 53),
		"max dew":    is(d.MaxDewF, 74),
		"min dew":    is(d.MinDewF, 41),
		"wind run":   is(d.WindRunMi, 78),
		"soil temp":  is(d.SoilTempF, 0),
		"no battery": d.BatteryV == nil,
	} {
		if !ok {
			t.Errorf("6 December's %s is wrong: %+v", name, d)
		}
	}

	if last := days[13]; !last.Date.Equal(weatherbus.Date(2026, 11, 23)) || last.EToIn == nil || last.AvgTempF == nil {
		t.Errorf("the last day is %+v, want 23 November with both tables", last)
	}
}

// A column moved is still found by its header.
func TestAColumnMovedIsFoundByItsHeader(t *testing.T) {
	moved := strings.Replace(page(t), "Max Temp<br>", "Maximum<br>", 1)
	if _, err := texaset.Parse(moved, 73); !errors.Is(err, texaset.ErrChanged) || !strings.Contains(err.Error(), "Max Temp (f)") {
		t.Errorf("a renamed header: %v, want ErrChanged naming it", err)
	}

	// Swap the first two columns of the summary, header and cells alike:
	// the readings follow their headers, not their places.
	days, err := texaset.Parse(swapped, 73)
	if err != nil {
		t.Fatal(err)
	}

	if !is(days[0].EToIn, 0.09) || !is(days[0].MaxTempF, 74) {
		t.Errorf("after the swap, ETo %v and max temp %v", *days[0].EToIn, *days[0].MaxTempF)
	}
}

// swapped is the page's first day with its ETo and Max Temp columns
// exchanged, header and cells alike.
const swapped = `<table class="weatherdata"><tr><td>Date</td><td>Max Temp<br>(f)</td><td>ETo<br>(in)</td>
<td>Min Temp (f)</td><td>Min RH (%)</td><td>Solar Rad. (MJ/m2)</td><td>Rainfall (in)</td><td>Wind 4am (mph)</td>
<td>Wind 4pm (mph)</td><td>Battery (v)</td></tr>
<tr><td>Dec 06, 2026 - Sun</td><td>74</td><td>0.09</td><td>57</td><td>27</td><td>12.67</td><td>0.01</td><td>0.98</td><td>4.49</td><td></td></tr></table>
<table class="weatherdata" style="margin-top: 10px;"><tr><td>Date</td><td>Average Temp (f)</td><td>Dew Point (f)</td>
<td>Max Dewpoint (f)</td><td>Min Dewpoint (f)</td><td>Wind Run (miles/day)</td><td>Soil Temp (f)</td></tr>
<tr><td>Dec 06, 2026 - Sun</td><td>67</td><td>53</td><td>74</td><td>41</td><td>78</td><td>0</td></tr></table>`

func TestAPageThatIsNotTheStationsIsAnError(t *testing.T) {
	for name, body := range map[string]string{
		"no tables":          `<html><body>Down for maintenance</body></html>`,
		"words for a number": strings.Replace(page(t), ">0.09<", ">rain<", 1),
	} {
		if _, err := texaset.Parse(body, 73); !errors.Is(err, texaset.ErrChanged) {
			t.Errorf("%s: %v, want ErrChanged", name, err)
		}
	}
}

func TestDailyAsksForTheStationsFourteenDays(t *testing.T) {
	var asked *http.Request

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r
		w.Write([]byte(page(t)))
	}))
	t.Cleanup(srv.Close)

	c := texaset.Client{BaseURL: srv.URL, HTTP: srv.Client()}

	days, err := c.Daily(t.Context())
	if err != nil || len(days) != 14 {
		t.Fatalf("Daily = %d days, %v", len(days), err)
	}

	if asked.URL.Path != "/DataSummary/Daily/73" || asked.URL.Query().Get("daysInSummary") != "14" {
		t.Errorf("asked for %s", asked.URL)
	}

	if ua := asked.Header.Get("User-Agent"); !strings.HasPrefix(ua, "stewards") {
		t.Errorf("User-Agent %q", ua)
	}
}

func TestAnErrorFromTheSiteIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	c := texaset.Client{BaseURL: srv.URL, HTTP: srv.Client()}

	if _, err := c.Daily(t.Context()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("Daily = %v, want the 503", err)
	}
}
