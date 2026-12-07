package wateringbus_test

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
)

// The history's events are recorded as a webhook's are, from any tag but only
// from the controller. Rachio's daily totals add what the runs do not
// already account for: all of a day before the webhook, the rest of the day
// it began, and nothing of a day it covers.
func TestImportCountsNoGallonTwice(t *testing.T) {
	s := newSetup(t)

	// The webhook's first run, on the evening of the 25th: 32 gallons.
	first := run("e1", local(2026, 6, 25, 18, 26), 3, 32)
	first.Tag = "google_sheets_webhook"

	other := run("e2", local(2026, 6, 25, 19, 0), 3, 10)
	other.Device = "the-grounds"

	got, err := s.bus.Import(t.Context(), []wateringbus.Event{first, first, other}, []wateringbus.DayTotal{
		{Date: weatherbus.Date(2026, 6, 24), Hours: 2, Gallons: 931.39},
		{Date: weatherbus.Date(2026, 6, 25), Hours: 0.32, Gallons: 97.95},
		{Date: weatherbus.Date(2026, 6, 26), Hours: 0.1, Gallons: 20}, // all of it recorded already
	})
	if err != nil {
		t.Fatal(err)
	}

	if got.New != 1 || got.Repeated != 1 || got.Refused != 1 || got.Days != 3 {
		t.Errorf("Import = %+v", got)
	}

	// 931.39 + (97.95 - 32) + 32 + max(0, 20 - 0)
	total, _, _ := s.bus.Total(t.Context())
	if want := 931.39 + 97.95 + 20; math.Abs(total-want) > 1e-9 {
		t.Errorf("Total = %v, want %v", total, want)
	}

	// The day before is spread over its hours: 931.39 over 24.
	hours, err := s.bus.Hourly(t.Context(), local(2026, 6, 24, 0, 0), local(2026, 6, 25, 0, 0))
	if err != nil || len(hours) != 24 || math.Abs(hours[5].Gallons-931.39/24) > 1e-9 {
		t.Errorf("Hourly = %d hours, %v; hour 5 %+v", len(hours), err, hours)
	}

	// Again: nothing new, the same total.
	if again, err := s.bus.Import(t.Context(), []wateringbus.Event{first}, []wateringbus.DayTotal{{Date: weatherbus.Date(2026, 6, 25), Gallons: 97.95}}); err != nil || again.New != 0 || again.Repeated != 1 {
		t.Errorf("again: %+v, %v", again, err)
	}

	if again, _, _ := s.bus.Total(t.Context()); math.Abs(again-total) > 1e-9 {
		t.Errorf("Total after importing again = %v, want %v", again, total)
	}
}

// A day the clock goes back on is 25 hours long, and its total is spread over
// all of them.
func TestAnImportedDayIsItsWholeSpan(t *testing.T) {
	s := newSetup(t)

	if _, err := s.bus.Import(t.Context(), nil, []wateringbus.DayTotal{{Date: weatherbus.Date(2025, 11, 2), Gallons: 250}}); err != nil {
		t.Fatal(err)
	}

	hours, err := s.bus.Hourly(t.Context(), local(2025, 11, 2, 0, 0), local(2025, 11, 3, 0, 0))
	if err != nil || len(hours) != 25 {
		t.Fatalf("Hourly = %d hours, %v; want 25", len(hours), err)
	}

	for _, h := range hours {
		if math.Abs(h.Gallons-10) > 1e-9 {
			t.Errorf("%s: %v gallons, want 10", h.Start, h.Gallons)
		}
	}
}

func TestADayThatCannotBeRightIsRefused(t *testing.T) {
	s := newSetup(t)

	for _, d := range []wateringbus.DayTotal{{Gallons: 5}, {Date: weatherbus.Date(2025, 7, 1), Gallons: -1}} {
		if _, err := s.bus.Import(t.Context(), nil, []wateringbus.DayTotal{d}); err == nil {
			t.Errorf("%+v was accepted", d)
		}
	}

}

// With no controller configured an import takes nothing, events or days,
// and says why; a batch of weather alone, which brings neither, goes on.
func TestImportWithNoControllerTakesNothing(t *testing.T) {
	s := newSetup(t)
	bus := wateringbus.NewBusiness(s.store, nil, wateringbus.Config{}, func() time.Time { return *s.clock })

	_, err := bus.Import(t.Context(), []wateringbus.Event{run("e1", local(2026, 6, 25, 18, 26), 3, 32)}, []wateringbus.DayTotal{
		{Date: weatherbus.Date(2026, 6, 24), Hours: 2, Gallons: 931.39},
	})
	if !errors.Is(err, wateringbus.ErrNoController) {
		t.Fatalf("Import = %v, want ErrNoController", err)
	}

	if total, _, _ := bus.Total(t.Context()); total != 0 {
		t.Errorf("Total = %v, want 0: nothing was to be stored", total)
	}

	if _, err := bus.Import(t.Context(), nil, nil); err != nil {
		t.Errorf("an import of nothing: %v", err)
	}
}
