package weatherbus_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/weather/stores/weatherdb"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/sqldb"
)

// station is a fake TexasET: it shows the fourteen days up to its newest,
// and counts how often it is asked.
type station struct {
	newest time.Time
	asked  int
	fail   bool
}

func (s *station) Daily(context.Context) ([]weatherbus.Day, error) {
	s.asked++
	if s.fail {
		return nil, errors.New("the station is down")
	}

	var days []weatherbus.Day
	for i := range 14 {
		eto := 0.1
		days = append(days, weatherbus.Day{Station: weatherbus.Station, Date: s.newest.AddDate(0, 0, -i), EToIn: &eto})
	}

	return days, nil
}

type setup struct {
	bus     *weatherbus.Business
	station *station
	clock   *time.Time
}

func newSetup(t *testing.T, now time.Time) setup {
	t.Helper()

	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := sqldb.Init(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	if err := weatherdb.Init(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	clock := now
	st := &station{newest: weatherbus.Date(now.Year(), now.Month(), now.Day()).AddDate(0, 0, -2)}

	return setup{
		bus:     weatherbus.NewBusiness(weatherdb.NewStore(db), st, func() time.Time { return clock }),
		station: st,
		clock:   &clock,
	}
}

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, types.Garden)
}

// try asks whether a fetch is due, as the loop does every half hour, and
// reports whether it fetched.
func (s setup) try(t *testing.T, now time.Time) bool {
	t.Helper()

	*s.clock = now

	f, fetched, err := s.bus.FetchIfDue(t.Context())
	if err != nil {
		t.Fatalf("FetchIfDue at %s: %v", now.Format("Jan 2 15:04"), err)
	}

	if fetched && f.Error != "" && !s.station.fail {
		t.Fatalf("the fetch at %s failed: %s", now.Format("Jan 2 15:04"), f.Error)
	}

	return fetched
}

// A day of the loop, every half hour, with the station posting yesterday at
// 09:00: a fetch at first start, none before seven, hourly from seven until
// yesterday is in, then nothing until the evening's one.
func TestTheStationIsAskedWhenItIsDueAndOnlyThen(t *testing.T) {
	s := newSetup(t, at(8, 0, 10))

	if !s.try(t, at(8, 0, 10)) {
		t.Fatal("nothing stored, and no fetch")
	}

	// The record now ends the day before yesterday: behind by one day.
	if s.try(t, at(8, 0, 40)) || s.try(t, at(8, 6, 40)) {
		t.Error("fetched before seven while one day behind")
	}

	var fetchedAt []string
	for m := 7 * 60; m < 24*60; m += 30 {
		now := at(8, m/60, m%60)

		if m == 9*60 {
			s.station.newest = weatherbus.Date(2026, 12, 7)
		}

		if s.try(t, now) {
			fetchedAt = append(fetchedAt, now.Format("15:04"))
		}
	}

	want := []string{"07:00", "08:00", "09:00", "18:00"}
	if len(fetchedAt) != len(want) {
		t.Fatalf("fetched at %v, want %v", fetchedAt, want)
	}

	for i := range want {
		if fetchedAt[i] != want[i] {
			t.Errorf("fetched at %v, want %v", fetchedAt, want)
			break
		}
	}
}

// A server that was down for days catches up at whatever hour it comes back.
func TestARecordDaysBehindIsFetchedAtAnyHour(t *testing.T) {
	s := newSetup(t, at(8, 2, 0))
	s.station.newest = weatherbus.Date(2026, 12, 3)

	if !s.try(t, at(8, 2, 0)) {
		t.Fatal("no first fetch")
	}

	s.station.newest = weatherbus.Date(2026, 12, 7)

	if !s.try(t, at(8, 3, 0)) {
		t.Error("four days behind at three in the morning, and no fetch")
	}
}

// A failed fetch is recorded and retried an hour later, not sooner.
func TestAFailureIsRetriedAnHourLater(t *testing.T) {
	s := newSetup(t, at(8, 7, 0))
	s.station.fail = true

	if !s.try(t, at(8, 7, 0)) {
		t.Fatal("no fetch")
	}

	if s.try(t, at(8, 7, 30)) {
		t.Error("retried after half an hour")
	}

	if !s.try(t, at(8, 8, 0)) {
		t.Error("not retried after an hour")
	}

	if s.station.asked != 2 {
		t.Errorf("the station was asked %d times, want 2", s.station.asked)
	}
}

func TestStaleIsThreeDaysBehind(t *testing.T) {
	s := newSetup(t, at(8, 7, 0))

	if stale, _, err := s.bus.Stale(t.Context()); err != nil || !stale {
		t.Errorf("an empty record: stale %v, %v", stale, err)
	}

	s.try(t, at(8, 7, 0)) // stores up to 6 December

	for day, want := range map[int]bool{8: false, 9: false, 10: true} {
		*s.clock = at(day, 12, 0)

		if stale, _, _ := s.bus.Stale(t.Context()); stale != want {
			t.Errorf("on the %dth, newest the 6th: stale %v, want %v", day, stale, want)
		}
	}
}
