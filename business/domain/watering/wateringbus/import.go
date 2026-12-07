package wateringbus

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jroedel/stewards/business/types"
)

// The record before this app: the "Rachio monitor" Google Sheet kept every
// webhook from 26 June 2026, and before that Rachio's own daily totals from
// 25 June 2025. Import loads both, once, by a person, through the API
// (cmd/water-import). The events are the controller's own and are read the
// way the webhook reads them; the daily totals have no hours, so they are
// kept as days.

// DayTotal is Rachio's own figure for a day's watering, from its daily
// export.
type DayTotal struct {
	// Date is the day, as midnight on the garden's clock.
	Date time.Time

	Hours   float64
	Gallons float64

	// SavedHours and SavedGallons are what Rachio reckons its weather
	// skips saved. Kept as given.
	SavedHours   float64
	SavedGallons float64
}

// StoredDay is a DayTotal as kept: Gallons is what the day adds to the
// record, which is Rachio's figure less the runs already recorded that day.
type StoredDay struct {
	DayTotal

	Reported float64
}

// Imported is what an import did.
type Imported struct {
	// New and Repeated count the events stored and the events that were
	// already there; Refused, those from another controller or that could
	// not be right.
	New      int
	Repeated int
	Refused  int

	// Days is how many daily totals were stored.
	Days int
}

// Import records events from the history and Rachio's daily totals.
//
// An event is recorded as a webhook's would be, except that who sent it is
// not asked: the history's events carry the Google Sheet's tag, and the
// steward's key that sends them is the authority. Which controller it is
// from is still asked. A refused event is counted, not fatal: one odd row
// in six months of log should not stop the rest.
//
// A day adds what its runs do not already account for: Rachio's figure less
// the gallons of the runs recorded as ending that day, and never less than
// nothing. For a day before the webhook that is the whole figure; for the
// day the webhook began, the part before its first run; for a day it fully
// covers, nothing, or the little it missed. So the events go first -- a day
// imported before its runs would count them twice -- and the API sends them
// in that order.
//
// With no controller configured nothing is imported, and the error is
// ErrNoController; a call with neither events nor days (a batch of weather
// alone) is no import and is not refused.
func (b *Business) Import(ctx context.Context, events []Event, days []DayTotal) (Imported, error) {
	var out Imported

	if b.cfg.Device == "" && len(events)+len(days) > 0 {
		return out, ErrNoController
	}

	for _, e := range events {
		fresh, err := b.record(ctx, FromImport, e)

		_, invalid := errors.AsType[Invalid](err)

		switch {
		case errors.Is(err, ErrOtherDevice), invalid:
			out.Refused++
		case err != nil:
			return out, err
		case fresh:
			out.New++
		default:
			out.Repeated++
		}
	}

	for _, d := range days {
		if math.IsNaN(d.Gallons) || math.IsInf(d.Gallons, 0) || d.Gallons < 0 || d.Date.IsZero() {
			return out, Invalid{Field: "days", Problem: fmt.Sprintf("the day %s has no date or no count of gallons", d.Date.Format(time.DateOnly))}
		}

		start := d.Date.In(types.Garden)
		start = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, types.Garden)

		runs, err := b.store.Runs(ctx, start, start.AddDate(0, 0, 1))
		if err != nil {
			return out, err
		}

		recorded := 0.0
		for _, r := range runs {
			if r.Measured {
				recorded += r.Gallons
			}
		}

		stored := StoredDay{DayTotal: d, Reported: d.Gallons}
		stored.Date = start
		stored.Gallons = max(0, d.Gallons-recorded)

		if err := b.store.UpsertDay(ctx, stored); err != nil {
			return out, err
		}

		out.Days++
	}

	return out, nil
}
