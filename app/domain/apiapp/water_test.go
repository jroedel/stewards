package apiapp_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/business/types"
)

// A water key reads the water feed and nothing else; a steward's key reads
// the feed too; no key reads nothing.
func TestAWaterKeyReadsTheWaterFeedAndNothingElse(t *testing.T) {
	s := serve(t)
	water := s.makeKeyOf("home assistant", "water")

	for _, path := range []string{
		"/api/v1/water/irrigation/total",
		"/api/v1/water/irrigation/hourly",
		"/api/v1/water/irrigation/runs",
		"/api/v1/water/controller",
	} {
		for who, key := range map[string]string{"a water key": water, "a steward's key": s.key} {
			if w := s.api(http.MethodGet, path, key, nil, ""); w.Code != http.StatusOK {
				t.Errorf("%s on %s: %d\n%s", who, path, w.Code, w.Body.String())
			}
		}

		if w := s.api(http.MethodGet, path, "", nil, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("no key on %s: %d, want 401", path, w.Code)
		}
	}

	for _, req := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/places", ""},
		{http.MethodGet, "/api/v1/species", ""},
		{http.MethodPut, "/api/v1/species/winecup", `{"common":{"en":"Winecup"},"status":"native"}`},
		{http.MethodGet, "/api/v1/inbox", ""},
		{http.MethodGet, "/api/v1/translations", ""},
	} {
		w := s.api(req.method, req.path, water, strings.NewReader(req.body), "application/json")
		if w.Code != http.StatusForbidden {
			t.Errorf("a water key on %s %s: %d, want 403\n%s", req.method, req.path, w.Code, w.Body.String())
		}
	}
}

// The index marks the feed, and none of it is a tool on /mcp: CLAUDE.md
// does not list water among what Claude on claude.ai may read.
func TestTheIndexMarksTheWaterFeedAndOffersNoTool(t *testing.T) {
	s := serve(t)

	idx := decode[struct {
		Endpoints []struct {
			Path  string `json:"path"`
			Water bool   `json:"water_key"`
			Tool  string `json:"tool"`
		} `json:"endpoints"`
	}](t, s.api(http.MethodGet, "/api/v1", "", nil, ""))

	n := 0
	for _, e := range idx.Endpoints {
		inFeed := strings.HasPrefix(e.Path, "/api/v1/water/") && e.Path != "/api/v1/water/import"
		if inFeed != e.Water {
			t.Errorf("%s: water_key %v", e.Path, e.Water)
		}

		if inFeed {
			n++
			if e.Tool != "" {
				t.Errorf("%s is the MCP tool %q", e.Path, e.Tool)
			}
		}
	}

	if n != 6 {
		t.Errorf("%d water endpoints in the index, want 6", n)
	}
}

// Every hour in the range, zeros included, each with the garden's offset:
// the November hour that comes twice is two hours, -05:00 then -06:00.
func TestHourlyGivesEveryHourWithItsOffset(t *testing.T) {
	s := serve(t)

	start := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC) // 00:30 CDT
	if _, err := s.watering.Receive(t.Context(), wateringbus.Event{
		ID: "e1", Device: "controller-1", Raw: []byte("{}"),
		Run: &wateringbus.Run{Zone: 3, Start: start, End: start.Add(2 * time.Hour), Gallons: 120, Measured: true, Ended: wateringbus.Completed},
	}); err != nil {
		t.Fatal(err)
	}

	got := decode[struct {
		From  string `json:"from"`
		Hours []struct {
			Hour    string  `json:"hour"`
			Gallons float64 `json:"gallons"`
		} `json:"hours"`
	}](t, s.api(http.MethodGet, "/api/v1/water/irrigation/hourly?from=2026-11-01&to=2026-11-01T03:00:00-06:00", s.key, nil, ""))

	want := []struct {
		hour    string
		gallons float64
	}{
		{"2026-11-01T00:00:00-05:00", 30},
		{"2026-11-01T01:00:00-05:00", 60},
		{"2026-11-01T01:00:00-06:00", 30},
		{"2026-11-01T02:00:00-06:00", 0},
	}

	if len(got.Hours) != len(want) {
		t.Fatalf("%d hours, want %d: %+v", len(got.Hours), len(want), got.Hours)
	}

	for i, h := range got.Hours {
		if h.Hour != want[i].hour || h.Gallons != want[i].gallons {
			t.Errorf("hour %d = %+v, want %+v", i, h, want[i])
		}
	}
}

// The total, a run with no volume shown as null, and a start whose end never
// came shown as open and lost.
func TestTotalRunsAndALostRun(t *testing.T) {
	s := serve(t)
	now := time.Now().UTC().Truncate(time.Minute)
	ran := now.Add(-3 * time.Hour)

	for _, e := range []wateringbus.Event{
		{ID: "e1", Device: "controller-1", Run: &wateringbus.Run{Zone: 3, ZoneName: "Example bed", Start: ran, End: ran.Add(10 * time.Minute), Gallons: 20, Measured: true, Ended: wateringbus.Completed}},
		{ID: "e2", Device: "controller-1", Run: &wateringbus.Run{Zone: 4, Start: ran, End: ran.Add(time.Minute), Ended: wateringbus.Stopped}},
		{ID: "e3", Device: "controller-1", Start: &wateringbus.Start{Zone: 5, At: ran, PlannedEnd: ran.Add(10 * time.Minute)}},
	} {
		if _, err := s.watering.Receive(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	total := decode[struct {
		Gallons    float64 `json:"gallons"`
		LastRunEnd string  `json:"last_run_end"`
		Running    bool    `json:"running"`
	}](t, s.api(http.MethodGet, "/api/v1/water/irrigation/total", s.key, nil, ""))

	if total.Gallons != 20 || total.Running || !strings.HasSuffix(total.LastRunEnd, "-06:00") {
		t.Errorf("total = %+v", total)
	}

	runs := decode[struct {
		Runs []struct {
			Zone    int      `json:"zone"`
			Gallons *float64 `json:"gallons"`
		} `json:"runs"`
		Open []struct {
			Zone int  `json:"zone"`
			Lost bool `json:"lost"`
		} `json:"open"`
	}](t, s.api(http.MethodGet, "/api/v1/water/irrigation/runs", s.key, nil, ""))

	if len(runs.Runs) != 2 || len(runs.Open) != 1 || runs.Open[0].Zone != 5 || !runs.Open[0].Lost {
		t.Fatalf("runs = %+v", runs)
	}

	for _, r := range runs.Runs {
		if (r.Zone == 4) != (r.Gallons == nil) {
			t.Errorf("zone %d: gallons %v; only the unmeasured run is null", r.Zone, r.Gallons)
		}
	}
}

// The newest day of weather and of the deficit, as Home Assistant's
// sensors read them, and a range of the deficit.
func TestTheNewestWeatherAndDeficit(t *testing.T) {
	s := serve(t)

	today := time.Now().In(types.Garden)
	yesterday := weatherbus.Date(today.Year(), today.Month(), today.Day()).AddDate(0, 0, -1)
	eto, rain := 0.09, 0.01

	if _, err := s.wstore.Upsert(t.Context(), []weatherbus.Day{{Station: weatherbus.Station, Date: yesterday, EToIn: &eto, RainIn: &rain}}, time.Now()); err != nil {
		t.Fatal(err)
	}

	weather := decode[map[string]any](t, s.api(http.MethodGet, "/api/v1/water/weather", s.key, nil, ""))
	if weather["day"] != yesterday.Format(time.DateOnly) || weather["eto_in"] != 0.09 || weather["battery_v"] != nil || weather["stale"] != false {
		t.Errorf("weather = %v", weather)
	}

	deficit := decode[map[string]any](t, s.api(http.MethodGet, "/api/v1/water/deficit", s.key, nil, ""))
	if deficit["day"] != yesterday.Format(time.DateOnly) || deficit["deficit_in"] != 0.08 || deficit["stale"] != false {
		t.Errorf("deficit = %v", deficit)
	}

	series := decode[struct {
		Days []map[string]any `json:"days"`
	}](t, s.api(http.MethodGet, "/api/v1/water/deficit?from="+yesterday.Format(time.DateOnly)+"&to="+yesterday.AddDate(0, 0, 1).Format(time.DateOnly), s.key, nil, ""))
	if len(series.Days) != 1 || series.Days[0]["stale"] != nil {
		t.Errorf("series = %+v", series)
	}

	if w := s.api(http.MethodGet, "/api/v1/water/weather?day=2026-01-01", s.key, nil, ""); w.Code != http.StatusNotFound {
		t.Errorf("a day the station never gave: %d, want 404", w.Code)
	}

	if w := s.api(http.MethodGet, "/api/v1/water/irrigation/hourly?from=soon", s.key, nil, ""); w.Code != http.StatusBadRequest {
		t.Errorf("a from that is no time: %d, want 400", w.Code)
	}
}

// The sheet's history goes in with a steward's key, never a water key:
// events first, then Rachio's days, then the weather. Sent twice, it changes
// nothing.
func TestTheHistoryIsImportedWithAStewardsKey(t *testing.T) {
	s := serve(t)

	body := `{
 "events": [
  {"id":"e1","deviceId":"controller-1","externalId":"google_sheets_webhook","type":"ZONE_STATUS","subType":"ZONE_COMPLETED",
   "timestamp":"2026-06-25T23:29:06Z","zoneNumber":15,"duration":180,"flowVolume":32.0,
   "zoneRunStatus":{"startTime":"2026-06-25T23:26:07Z","endTime":"2026-06-25T23:29:07Z"}},
  {"id":"e2","deviceId":"the-grounds","type":"ZONE_STATUS","subType":"ZONE_COMPLETED","timestamp":"2026-06-25T23:29:06Z"},
  "not an event"
 ],
 "days": [{"day":"2026-06-24","hours":2,"gallons":900},{"day":"2026-06-25","hours":0.3,"gallons":98}],
 "et_days": [{"day":"2026-06-12","eto_in":0.16,"rain_in":0}]
}`

	type answer struct {
		Events struct{ New, Repeated, Refused, Unreadable int } `json:"events"`
		Days   int                                              `json:"days"`
		ETDays int                                              `json:"et_days"`
	}

	if w := s.api(http.MethodPost, "/api/v1/water/import", s.makeKeyOf("ha", "water"), strings.NewReader(body), "application/json"); w.Code != http.StatusForbidden {
		t.Errorf("a water key: %d, want 403", w.Code)
	}

	w := s.api(http.MethodPost, "/api/v1/water/import", s.key, strings.NewReader(body), "application/json")
	got := decode[answer](t, w)

	if w.Code != http.StatusOK || got.Events.New != 1 || got.Events.Refused != 1 || got.Events.Unreadable != 1 || got.Days != 2 || got.ETDays != 1 {
		t.Fatalf("%d %+v", w.Code, got)
	}

	total := decode[struct{ Gallons float64 }](t, s.api(http.MethodGet, "/api/v1/water/irrigation/total", s.key, nil, ""))
	if total.Gallons != 900+98 {
		t.Errorf("total = %v, want 998: the run is part of its day's 98", total.Gallons)
	}

	again := decode[answer](t, s.api(http.MethodPost, "/api/v1/water/import", s.key, strings.NewReader(body), "application/json"))
	if again.Events.New != 0 || again.Events.Repeated != 1 || again.ETDays != 0 {
		t.Errorf("again: %+v", again)
	}
}
