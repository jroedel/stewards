package apiapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jroedel/stewards/app/sdk/page"
	"github.com/jroedel/stewards/business/domain/watering/sources/rachio"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/web"
)

// The water feed is what the house's Home Assistant reads: the irrigation's
// gallons hour by hour, so the kitchen tablet can show the house's own water
// as the city meter less the garden's; the controller's state; and the
// weather station's day and the soil's water deficit. It is read-only, and
// readable with a water key (userbus.WaterKey), which reads nothing else --
// Home Assistant holds that key, and a steward's key has no business on it.
//
// None of it is a tool on /mcp. CLAUDE.md, section 6, names what Claude on
// claude.ai may read through the API, and water is not on that list.
//
// Every time is RFC 3339 with the garden's offset, so the hour that comes
// twice in November is two different hours, and every day is YYYY-MM-DD on
// the garden's clock.

// Water is what the feed needs from the watering rules.
type Water interface {
	Total(ctx context.Context) (float64, time.Time, error)
	Hourly(ctx context.Context, from, to time.Time) ([]wateringbus.Hour, error)
	Runs(ctx context.Context, from, to time.Time) ([]wateringbus.Run, error)
	Open(ctx context.Context, from, to time.Time) ([]wateringbus.Open, error)
	Running(ctx context.Context) (bool, error)
	Status(ctx context.Context) (wateringbus.ControllerStatus, error)
	Deficit(ctx context.Context, from, to time.Time) ([]wateringbus.DeficitDay, error)
	Import(ctx context.Context, events []wateringbus.Event, days []wateringbus.DayTotal) (wateringbus.Imported, error)
}

// Weather is what it needs from the weather record.
type Weather interface {
	Days(ctx context.Context, from, to time.Time) ([]weatherbus.Day, error)
	Stale(ctx context.Context) (bool, time.Time, error)
	Import(ctx context.Context, days []weatherbus.Day) (int, error)
}

// hourlyDefault is the range /hourly gives when it is asked for none: the
// fourteen days Home Assistant re-reads every quarter hour.
const hourlyDefault = 14 * 24 * time.Hour

func (a app) waterEndpoints() []Endpoint {
	rangeFields := func(what string) []Field {
		return []Field{
			{Name: "from", Type: "string", Description: "The start, as 2026-12-01 (midnight on the garden's clock) or RFC 3339. " + what},
			{Name: "to", Type: "string", Description: "The end, not included, in the same forms. Defaults to now."},
		}
	}

	return []Endpoint{
		{
			Method: http.MethodGet, Path: Prefix + "/water/irrigation/total", NeedsKey: true, Water: true,
			Summary: "The irrigation's gallons, all told, as the controller's flow meter counted them; it only ever rises. With when the last run ended, and whether a zone is watering now.",
			Returns: `{"gallons", "last_run_end" (or null), "running"}`, handler: a.waterTotal,
		},
		{
			Method: http.MethodGet, Path: Prefix + "/water/irrigation/hourly", NeedsKey: true, Water: true,
			Summary: "The irrigation's gallons in each hour of the garden's clock, every hour in the range, zeros included. Each run's gallons are spread evenly over the minutes it ran. At most 31 days at a time.",
			Query:   rangeFields("Defaults to 14 days before to. Rounded down to the hour, and to up."),
			Returns: `{"from", "to", "hours": [{"hour", "gallons"}]}`, handler: a.waterHourly,
		},
		{
			Method: http.MethodGet, Path: Prefix + "/water/irrigation/runs", NeedsKey: true, Water: true,
			Summary: "Each zone's runs that ended in the range, latest first, and the zones started in it whose run was not recorded: still watering, or lost when the controller dropped off the network before it could say.",
			Query:   rangeFields("Defaults to 7 days before to."),
			Returns: `{"runs": [{"zone", "zone_name", "start", "end", "gallons" (null when the meter said nothing), "ended", "execution", "flow_status"}], "open": [{"zone", "zone_name", "start", "planned_end", "lost"}]}`,
			handler: a.waterRuns,
		},
		{
			Method: http.MethodGet, Path: Prefix + "/water/controller", NeedsKey: true, Water: true,
			Summary: "Whether the irrigation controller is online, since when, and when it last sent anything. After an offline report, anything the controller itself sends counts as it being back.",
			Returns: `{"known", "online", "since", "last_event", "rssi"}; since and last_event null when not known.`,
			handler: a.waterController,
		},
		{
			Method: http.MethodGet, Path: Prefix + "/water/weather", NeedsKey: true, Water: true,
			Summary: "One day's weather at the TexasET station the garden reads (Austin, LCRA Redbud), every reading it gave; a reading it left empty is null. stale is true when the station's newest day is more than three days old.",
			Query:   []Field{{Name: "day", Type: "string", Description: "The day, as 2026-12-06. Defaults to the newest the station has given."}},
			Returns: `{"day", "eto_in", "max_temp_f", "min_temp_f", "min_rh_pct", "solar_mj_m2", "rain_in", "wind_4am_mph", "wind_4pm_mph", "battery_v", "avg_temp_f", "dew_point_f", "max_dew_f", "min_dew_f", "wind_run_mi", "soil_temp_f", "stale"}`,
			handler: a.waterWeather,
		},
		{
			Method: http.MethodGet, Path: Prefix + "/water/deficit", NeedsKey: true, Water: true,
			Summary: "The soil's water deficit on the drip zone, in inches: what its plants have lost to the air (ETo) and not had back from rain or the zone. With no range, the newest day the weather allows; with one, each day in it.",
			Query:   rangeFields("Give both from and to for a series."),
			Returns: `{"day", "deficit_in", "eto_in", "rain_in", "irrigation_in", "stale"}, or with a range {"days": [that, without stale]}`,
			handler: a.waterDeficit,
		},
		{
			// A steward's key, not a water key: this writes. Not a tool
			// either, and not for an agent: cmd/water-import, run by a
			// person, is what sends it (CLAUDE.md, section 6).
			Method: http.MethodPost, Path: Prefix + "/water/import", NeedsKey: true,
			Summary: "Load the record kept before this app, from the \"Rachio monitor\" Google Sheet: the controller's webhook events, Rachio's own daily totals, and the weather station's days. Sent by cmd/water-import, which a steward runs once; sending the same again changes nothing. Send the events before the days: a day adds only what its recorded runs do not already account for. A day of weather the station has given is never replaced. Keep each request under 64 KB.",
			Body: &Body{Encoding: "json", Fields: []Field{
				{Name: "events", Type: "array of object", Description: "Rachio webhook bodies, exactly as received. Each is read as the webhook reads it, from the configured controller only."},
				{Name: "days", Type: "array of object {day, hours, gallons, saved_hours, saved_gallons}", Description: "Rachio's daily totals, day as 2025-06-25."},
				{Name: "et_days", Type: "array of object", Description: "The station's days, with the fields /water/weather gives, day as 2026-06-12."},
			}},
			Returns: `200 {"events": {"new", "repeated", "refused", "unreadable"}, "days", "et_days"}`,
			handler: a.waterImport,
		},
	}
}

// --- the answers ---------------------------------------------------------

// HourJSON is one hour of irrigation.
type HourJSON struct {
	Hour    string  `json:"hour"`
	Gallons float64 `json:"gallons"`
}

// RunJSON is a run as the feed shows it.
type RunJSON struct {
	Zone       int      `json:"zone"`
	ZoneName   string   `json:"zone_name"`
	Start      string   `json:"start"`
	End        string   `json:"end"`
	Gallons    *float64 `json:"gallons"`
	Ended      string   `json:"ended"`
	Execution  string   `json:"execution"`
	FlowStatus string   `json:"flow_status"`
}

// OpenJSON is a start with no run recorded.
type OpenJSON struct {
	Zone       int    `json:"zone"`
	ZoneName   string `json:"zone_name"`
	Start      string `json:"start"`
	PlannedEnd string `json:"planned_end"`
	Lost       bool   `json:"lost"`
}

// WeatherJSON is a station's day.
type WeatherJSON struct {
	Day        string   `json:"day"`
	EToIn      *float64 `json:"eto_in"`
	MaxTempF   *float64 `json:"max_temp_f"`
	MinTempF   *float64 `json:"min_temp_f"`
	MinRHPct   *float64 `json:"min_rh_pct"`
	SolarMJM2  *float64 `json:"solar_mj_m2"`
	RainIn     *float64 `json:"rain_in"`
	Wind4amMPH *float64 `json:"wind_4am_mph"`
	Wind4pmMPH *float64 `json:"wind_4pm_mph"`
	BatteryV   *float64 `json:"battery_v"`
	AvgTempF   *float64 `json:"avg_temp_f"`
	DewPointF  *float64 `json:"dew_point_f"`
	MaxDewF    *float64 `json:"max_dew_f"`
	MinDewF    *float64 `json:"min_dew_f"`
	WindRunMi  *float64 `json:"wind_run_mi"`
	SoilTempF  *float64 `json:"soil_temp_f"`
	Stale      bool     `json:"stale"`
}

// DeficitJSON is a day of the deficit. Stale is only on the single day.
type DeficitJSON struct {
	Day          string  `json:"day"`
	DeficitIn    float64 `json:"deficit_in"`
	EToIn        float64 `json:"eto_in"`
	RainIn       float64 `json:"rain_in"`
	IrrigationIn float64 `json:"irrigation_in"`
	Stale        *bool   `json:"stale,omitempty"`
}

func stamp(t time.Time) string { return t.In(types.Garden).Format(time.RFC3339) }

func stampOrNull(t time.Time) *string {
	if t.IsZero() {
		return nil
	}

	s := stamp(t)

	return &s
}

func day(t time.Time) string { return t.In(types.Garden).Format(time.DateOnly) }

// when reads a from or to: a day, as midnight on the garden's clock, or an
// RFC 3339 time. Empty is the zero time, for the caller's default.
func when(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}

	if t, err := time.ParseInLocation(time.DateOnly, s, types.Garden); err == nil {
		return t, nil
	}

	return time.Parse(time.RFC3339, s)
}

// span reads from and to, filling either that is missing: to as now, from
// as back before to.
func (a app) span(w http.ResponseWriter, r *http.Request, back time.Duration) (time.Time, time.Time, bool) {
	from, err := when(r.URL.Query().Get("from"))
	if err != nil {
		web.WriteJSON(w, http.StatusBadRequest, web.Problem("from", "Write from as a day, such as 2026-12-01, or an RFC 3339 time."))
		return time.Time{}, time.Time{}, false
	}

	to, err := when(r.URL.Query().Get("to"))
	if err != nil {
		web.WriteJSON(w, http.StatusBadRequest, web.Problem("to", "Write to as a day, such as 2026-12-08, or an RFC 3339 time."))
		return time.Time{}, time.Time{}, false
	}

	if to.IsZero() {
		to = time.Now()
	}

	if from.IsZero() {
		from = to.Add(-back)
	}

	return from, to, true
}

// refused answers a rule's refusal as the API does, and anything else as our
// failure. It reports whether there was anything to answer.
func (a app) refused(w http.ResponseWriter, r *http.Request, what string, err error) bool {
	if err == nil {
		return false
	}

	if invalid, ok := errors.AsType[wateringbus.Invalid](err); ok {
		web.WriteJSON(w, http.StatusUnprocessableEntity, web.Problem(invalid.Field, page.Sentence(invalid.Problem)))
		return true
	}

	if errors.Is(err, wateringbus.ErrNoController) {
		web.WriteJSON(w, http.StatusConflict, web.Problem("", "The app is not told which Rachio controller is the Fathers'. Put its device_id in the [rachio] section of the server's config, restart the app, and import again."))
		return true
	}

	a.fail(w, r, what, err)

	return true
}

func (a app) waterTotal(w http.ResponseWriter, r *http.Request) {
	gallons, last, err := a.water.Total(r.Context())
	if a.refused(w, r, "adding up the irrigation", err) {
		return
	}

	running, err := a.water.Running(r.Context())
	if a.refused(w, r, "asking whether a zone is running", err) {
		return
	}

	web.WriteJSON(w, http.StatusOK, map[string]any{"gallons": gallons, "last_run_end": stampOrNull(last), "running": running})
}

func (a app) waterHourly(w http.ResponseWriter, r *http.Request) {
	from, to, ok := a.span(w, r, hourlyDefault)
	if !ok {
		return
	}

	hours, err := a.water.Hourly(r.Context(), from, to)
	if a.refused(w, r, "reading the irrigation by the hour", err) {
		return
	}

	out := make([]HourJSON, len(hours))
	for i, h := range hours {
		out[i] = HourJSON{Hour: stamp(h.Start), Gallons: h.Gallons}
	}

	body := map[string]any{"from": nil, "to": nil, "hours": out}
	if len(hours) > 0 {
		body["from"], body["to"] = stamp(hours[0].Start), stamp(hours[len(hours)-1].Start.Add(time.Hour))
	}

	web.WriteJSON(w, http.StatusOK, body)
}

func (a app) waterRuns(w http.ResponseWriter, r *http.Request) {
	from, to, ok := a.span(w, r, 7*24*time.Hour)
	if !ok {
		return
	}

	runs, err := a.water.Runs(r.Context(), from, to)
	if a.refused(w, r, "reading the runs", err) {
		return
	}

	open, err := a.water.Open(r.Context(), from, to)
	if a.refused(w, r, "reading the runs not recorded", err) {
		return
	}

	rs := make([]RunJSON, len(runs))
	for i, x := range runs {
		rs[i] = RunJSON{
			Zone: x.Zone, ZoneName: x.ZoneName, Start: stamp(x.Start), End: stamp(x.End),
			Ended: string(x.Ended), Execution: x.Execution, FlowStatus: x.FlowStatus,
		}

		if x.Measured {
			g := x.Gallons
			rs[i].Gallons = &g
		}
	}

	opens := make([]OpenJSON, len(open))
	for i, o := range open {
		opens[i] = OpenJSON{Zone: o.Zone, ZoneName: o.ZoneName, Start: stamp(o.At), PlannedEnd: stamp(o.PlannedEnd), Lost: o.Lost}
	}

	web.WriteJSON(w, http.StatusOK, map[string]any{"runs": rs, "open": opens})
}

func (a app) waterController(w http.ResponseWriter, r *http.Request) {
	st, err := a.water.Status(r.Context())
	if a.refused(w, r, "reading the controller's state", err) {
		return
	}

	body := map[string]any{
		"known": st.Known, "online": st.Known && st.State.IsOnline(),
		"since": nil, "last_event": stampOrNull(st.LastEvent), "rssi": nil,
	}

	if st.Known {
		body["since"] = stampOrNull(st.Since)
	}

	if st.RSSI != 0 {
		body["rssi"] = st.RSSI
	}

	web.WriteJSON(w, http.StatusOK, body)
}

func (a app) waterWeather(w http.ResponseWriter, r *http.Request) {
	stale, newest, err := a.weather.Stale(r.Context())
	if a.refused(w, r, "reading the weather", err) {
		return
	}

	d := newest
	if s := r.URL.Query().Get("day"); s != "" {
		if d, err = time.ParseInLocation(time.DateOnly, s, types.Garden); err != nil {
			web.WriteJSON(w, http.StatusBadRequest, web.Problem("day", "Write the day as 2026-12-06."))
			return
		}
	}

	var days []weatherbus.Day
	if !d.IsZero() {
		if days, err = a.weather.Days(r.Context(), d, d.AddDate(0, 0, 1)); a.refused(w, r, "reading the weather", err) {
			return
		}
	}

	if len(days) == 0 {
		web.WriteJSON(w, http.StatusNotFound, web.Problem("day", "The station has given nothing for that day."))
		return
	}

	x := days[0]
	web.WriteJSON(w, http.StatusOK, WeatherJSON{
		Day: day(x.Date), EToIn: x.EToIn, MaxTempF: x.MaxTempF, MinTempF: x.MinTempF, MinRHPct: x.MinRHPct,
		SolarMJM2: x.SolarMJM2, RainIn: x.RainIn, Wind4amMPH: x.Wind4amMPH, Wind4pmMPH: x.Wind4pmMPH,
		BatteryV: x.BatteryV, AvgTempF: x.AvgTempF, DewPointF: x.DewPointF, MaxDewF: x.MaxDewF,
		MinDewF: x.MinDewF, WindRunMi: x.WindRunMi, SoilTempF: x.SoilTempF, Stale: stale,
	})
}

func (a app) waterDeficit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	if q.Get("from") != "" || q.Get("to") != "" {
		from, to, ok := a.span(w, r, 0)
		if !ok {
			return
		}

		days, err := a.water.Deficit(r.Context(), from, to)
		if a.refused(w, r, "reckoning the deficit", err) {
			return
		}

		out := make([]DeficitJSON, len(days))
		for i, d := range days {
			out[i] = deficitJSON(d)
		}

		web.WriteJSON(w, http.StatusOK, map[string]any{"days": out})

		return
	}

	// The newest day: the deficit is reckoned up to tomorrow, and the last
	// day the weather allows is the answer.
	now := time.Now()

	days, err := a.water.Deficit(r.Context(), now.AddDate(0, 0, -14), now.AddDate(0, 0, 1))
	if a.refused(w, r, "reckoning the deficit", err) {
		return
	}

	if len(days) == 0 {
		web.WriteJSON(w, http.StatusNotFound, web.Problem("", "There is no weather for the last fourteen days to reckon the deficit from."))
		return
	}

	stale, _, err := a.weather.Stale(r.Context())
	if a.refused(w, r, "reading the weather", err) {
		return
	}

	out := deficitJSON(days[len(days)-1])
	out.Stale = &stale

	web.WriteJSON(w, http.StatusOK, out)
}

func deficitJSON(d wateringbus.DeficitDay) DeficitJSON {
	return DeficitJSON{Day: day(d.Date), DeficitIn: d.DeficitIn, EToIn: d.EToIn, RainIn: d.RainIn, IrrigationIn: d.IrrigationIn}
}

// WaterImport is the body of POST /water/import.
type WaterImport struct {
	Events []json.RawMessage `json:"events"`
	Days   []DayTotalJSON    `json:"days"`
	ETDays []WeatherJSON     `json:"et_days"`
}

// DayTotalJSON is one of Rachio's daily totals.
type DayTotalJSON struct {
	Day          string  `json:"day"`
	Hours        float64 `json:"hours"`
	Gallons      float64 `json:"gallons"`
	SavedHours   float64 `json:"saved_hours"`
	SavedGallons float64 `json:"saved_gallons"`
}

func (a app) waterImport(w http.ResponseWriter, r *http.Request) {
	var in WaterImport
	if err := web.ReadJSON(r, &in); err != nil {
		web.WriteJSON(w, http.StatusBadRequest, web.Problem("", page.Sentence(err.Error())))
		return
	}

	// An event that is not one is counted, as a refused one is: the
	// history is six months of somebody else's log, read as it is.
	var events []wateringbus.Event
	unreadable := 0

	for _, raw := range in.Events {
		e, err := rachio.Parse(raw)
		if err != nil {
			unreadable++
			continue
		}

		events = append(events, e)
	}

	days := make([]wateringbus.DayTotal, len(in.Days))
	for i, d := range in.Days {
		date, err := time.ParseInLocation(time.DateOnly, d.Day, types.Garden)
		if err != nil {
			web.WriteJSON(w, http.StatusUnprocessableEntity, web.Problem("days", "Write each day as 2025-06-25."))
			return
		}

		days[i] = wateringbus.DayTotal{Date: date, Hours: d.Hours, Gallons: d.Gallons, SavedHours: d.SavedHours, SavedGallons: d.SavedGallons}
	}

	weather := make([]weatherbus.Day, len(in.ETDays))
	for i, d := range in.ETDays {
		date, err := time.ParseInLocation(time.DateOnly, d.Day, types.Garden)
		if err != nil {
			web.WriteJSON(w, http.StatusUnprocessableEntity, web.Problem("et_days", "Write each day as 2026-06-12."))
			return
		}

		weather[i] = weatherbus.Day{
			Station: weatherbus.Station, Date: date,
			EToIn: d.EToIn, MaxTempF: d.MaxTempF, MinTempF: d.MinTempF, MinRHPct: d.MinRHPct, SolarMJM2: d.SolarMJM2,
			RainIn: d.RainIn, Wind4amMPH: d.Wind4amMPH, Wind4pmMPH: d.Wind4pmMPH, BatteryV: d.BatteryV,
			AvgTempF: d.AvgTempF, DewPointF: d.DewPointF, MaxDewF: d.MaxDewF, MinDewF: d.MinDewF,
			WindRunMi: d.WindRunMi, SoilTempF: d.SoilTempF,
		}
	}

	got, err := a.water.Import(r.Context(), events, days)
	if a.refused(w, r, "importing the watering record", err) {
		return
	}

	etDays, err := a.weather.Import(r.Context(), weather)
	if a.refused(w, r, "importing the weather record", err) {
		return
	}

	web.WriteJSON(w, http.StatusOK, map[string]any{
		"events":  map[string]int{"new": got.New, "repeated": got.Repeated, "refused": got.Refused, "unreadable": unreadable},
		"days":    got.Days,
		"et_days": etDays,
	})
}
