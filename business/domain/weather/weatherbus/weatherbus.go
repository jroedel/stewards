// Package weatherbus is the rules about the garden's weather record: one day
// at a time, from the nearest weather station that publishes evapotranspiration,
// the water a well-watered lawn would lose to the air that day (ETo).
//
// Weather is the plainest layer there is. It depends on nothing else in the
// app, and other layers read it: watering, for the soil's water deficit, and
// later the conditions on a place card or fire safety in a dry spell. It is a
// record of the outside world, so nothing here decides anything about the
// garden.
//
// The station is TexasET's Austin (LCRA Redbud), number 73, and how its page
// is read is sources/texaset's business. What matters here is that the site
// shows only the last fourteen days: a gap longer than that cannot be fetched
// again, which is why FetchIfDue keeps trying until yesterday is in and Stale
// says when it has not been.
package weatherbus

import (
	"context"
	"fmt"
	"time"

	"github.com/jroedel/stewards/business/types"
)

// Day is one day's weather at a station. Every value may be missing -- a
// sensor down, a cell the station left empty -- and missing is nil, never 0:
// a day with no rain recorded is not a dry day.
type Day struct {
	Station int

	// Date is the day, as midnight on the garden's clock.
	Date time.Time

	// The station's daily summary.
	EToIn      *float64 // reference evapotranspiration, inches
	MaxTempF   *float64
	MinTempF   *float64
	MinRHPct   *float64 // minimum relative humidity, percent
	SolarMJM2  *float64 // solar radiation, MJ per square metre
	RainIn     *float64
	Wind4amMPH *float64
	Wind4pmMPH *float64
	BatteryV   *float64 // the station's battery, which it reports beside the weather

	// Its detailed crop weather.
	AvgTempF  *float64
	DewPointF *float64
	MaxDewF   *float64
	MinDewF   *float64
	WindRunMi *float64 // miles of wind past the station over the day
	SoilTempF *float64
}

// Source is where days come from: the station's own page.
type Source interface {
	// Daily is every day the station shows now, which for TexasET is the
	// last fourteen.
	Daily(ctx context.Context) ([]Day, error)
}

// Fetch is one attempt to read the station.
type Fetch struct {
	At time.Time

	// Seen is how many days the station showed, and Changed how many of
	// them were new or differed from what was stored.
	Seen    int
	Changed int

	// Error is why it failed, or empty.
	Error string
}

// Storer is what the rules need from storage.
type Storer interface {
	// Upsert stores fetched days, replacing a stored day whose values
	// differ, and reports how many were new or changed.
	Upsert(ctx context.Context, days []Day, at time.Time) (int, error)

	// Import stores days from the sheet's history, never over a day the
	// station gave, and reports how many were new or changed.
	Import(ctx context.Context, days []Day, at time.Time) (int, error)

	// Days is the stored days of a station in [from, to), oldest first.
	Days(ctx context.Context, station int, from, to time.Time) ([]Day, error)

	// Newest is the latest day stored for a station, and false when there
	// is none.
	Newest(ctx context.Context, station int) (time.Time, bool, error)

	// RecordFetch keeps an attempt, and LastFetch is the latest one.
	RecordFetch(ctx context.Context, f Fetch) error
	LastFetch(ctx context.Context) (Fetch, bool, error)

	// PruneFetches removes the attempts made before t.
	PruneFetches(ctx context.Context, before time.Time) error
}

// Station is the TexasET station the garden's weather comes from.
const Station = 73

// When the station is asked. TexasET posts yesterday by the morning; until
// it has, the station is asked once an hour, and once more in the evening,
// because a day it has posted is sometimes corrected later the same day.
const (
	morning = 7
	evening = 18
	retry   = time.Hour
)

// StaleAfter is how old the newest day may be before the record is called
// stale: three days, which leaves eleven of the station's fourteen in which
// to notice and mend whatever stopped the fetch.
const StaleAfter = 3

// FetchesKept is how long the record of attempts is kept.
const FetchesKept = 90 * 24 * time.Hour

// Business applies the rules and then asks the store.
type Business struct {
	store  Storer
	source Source
	now    func() time.Time
}

// NewBusiness constructs one. nil now means the wall clock. source may be nil
// for a reader that never fetches.
func NewBusiness(store Storer, source Source, now func() time.Time) *Business {
	if now == nil {
		now = time.Now
	}

	return &Business{store: store, source: source, now: now}
}

// FetchIfDue reads the station when the stored record says it is time, and
// reports whether it did. It is meant to be called often -- every half hour
// -- and decides from what is stored rather than from how long the process
// has been running, so a restart, or a deploy, never asks the station again
// before it is due.
//
// Due is:
//   - nothing stored yet: now, and hourly until something is;
//   - yesterday missing: from 07:00 on the garden's clock, hourly until it
//     arrives -- or at any hour, when the day before is missing too, which
//     is the server catching up after being down;
//   - yesterday in: once after 18:00, for the corrections.
func (b *Business) FetchIfDue(ctx context.Context) (Fetch, bool, error) {
	if b.source == nil {
		return Fetch{}, false, nil
	}

	now := b.now().In(types.Garden)

	last, tried, err := b.store.LastFetch(ctx)
	if err != nil {
		return Fetch{}, false, err
	}

	newest, have, err := b.store.Newest(ctx, Station)
	if err != nil {
		return Fetch{}, false, err
	}

	if !due(now, last.At, tried, newest, have) {
		return Fetch{}, false, nil
	}

	return b.fetch(ctx, now), true, nil
}

func due(now, last time.Time, tried bool, newest time.Time, have bool) bool {
	today := midnight(now)
	yesterday := today.AddDate(0, 0, -1)
	waited := !tried || now.Sub(last) >= retry

	switch {
	case !have:
		return waited
	case newest.Before(yesterday):
		behind := newest.Before(yesterday.AddDate(0, 0, -1))
		return waited && (now.Hour() >= morning || behind)
	default:
		at := time.Date(now.Year(), now.Month(), now.Day(), evening, 0, 0, 0, types.Garden)
		return !now.Before(at) && (!tried || last.Before(at))
	}
}

// fetch reads the station, stores what it showed, and keeps a record of the
// attempt whatever happened. A failure is returned in Fetch.Error rather
// than as an error: it is the station's or the network's, the next attempt
// is the remedy, and the caller has only to log it.
func (b *Business) fetch(ctx context.Context, now time.Time) Fetch {
	f := Fetch{At: now}

	days, err := b.source.Daily(ctx)
	if err == nil {
		f.Seen = len(days)
		f.Changed, err = b.store.Upsert(ctx, days, now)
	}

	if err != nil {
		f.Error = err.Error()
	}

	if rerr := b.store.RecordFetch(ctx, f); rerr != nil && f.Error == "" {
		f.Error = fmt.Sprintf("the days were stored, but the attempt was not recorded: %v", rerr)
	}

	return f
}

// Import keeps days from the "Rachio monitor" Google Sheet, which scraped
// the same station by hand from 12 June 2026: the record before this app,
// and the only one for days the station no longer shows. A day the station
// has given is never written over; a day imported again is.
func (b *Business) Import(ctx context.Context, days []Day) (int, error) {
	for i := range days {
		if days[i].Station == 0 {
			days[i].Station = Station
		}

		if days[i].Date.IsZero() {
			return 0, fmt.Errorf("day %d of the import has no date", i+1)
		}
	}

	return b.store.Import(ctx, days, b.now())
}

// Days is the stored days in [from, to), oldest first.
func (b *Business) Days(ctx context.Context, from, to time.Time) ([]Day, error) {
	return b.store.Days(ctx, Station, from, to)
}

// Stale is whether the newest stored day is more than StaleAfter days before
// today, and the newest day, zero when there is none.
func (b *Business) Stale(ctx context.Context) (bool, time.Time, error) {
	newest, have, err := b.store.Newest(ctx, Station)
	if err != nil || !have {
		return true, time.Time{}, err
	}

	today := midnight(b.now().In(types.Garden))

	return newest.Before(today.AddDate(0, 0, -StaleAfter)), newest, nil
}

// Prune removes the record of attempts older than FetchesKept.
func (b *Business) Prune(ctx context.Context) error {
	return b.store.PruneFetches(ctx, b.now().Add(-FetchesKept))
}

// midnight is the start of t's day on the garden's clock.
func midnight(t time.Time) time.Time {
	t = t.In(types.Garden)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, types.Garden)
}

// Date is the day as midnight on the garden's clock: how a Day's Date is
// made, by a source or a store.
func Date(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, types.Garden)
}
