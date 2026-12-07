package wateringbus

import (
	"context"
	"time"

	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/business/types"
)

// Weather is what the deficit needs from the weather record: its days. The
// interface is declared here, by the reader, so weatherbus knows nothing of
// watering.
type Weather interface {
	Days(ctx context.Context, from, to time.Time) ([]weatherbus.Day, error)
}

// Deficit is how the soil's water deficit is reckoned for one zone: the
// water the plants it waters have lost to the air and not had back, in
// inches.
//
// It is the "Soil moisture" sheet's column S, carried over as it was: every
// day the deficit grows by the station's ETo and shrinks by the rain and by
// the zone's watering, and it never goes below nothing -- soil that is full
// cannot be fuller. The zone's watering is its minutes that day over
// MinutesPerInch, which for the drip on zone 15 was measured at 37.38
// minutes to the inch. The sheet starts the trigger for the new plants'
// schedule at 1.5 inches; that trigger is still the sheet's.
type Deficit struct {
	Zone           int
	MinutesPerInch float64

	// From is the first day of the running sum. A deficit depends on every
	// day before it, so it is always reckoned from here.
	From time.Time
}

// DeficitDay is one day of the running deficit.
type DeficitDay struct {
	Date         time.Time
	EToIn        float64
	RainIn       float64
	IrrigationIn float64

	// DeficitIn is the deficit at the end of the day.
	DeficitIn float64
}

// Deficit is the zone's running water deficit for each day in [from, to)
// that the weather record has.
//
// Computed when asked, never stored: it is a sum over a few hundred days,
// cheap to add up, and a stored one would be wrong after every correction
// the station makes to a day. A day the station did not record is left out
// and the deficit carries over it, as it did in the sheet, which had no row
// for such a day; a day it recorded without an ETo or a rain figure counts
// that figure as nothing, as the sheet's formula did. Which day a run
// belongs to is the day it ended, as in the sheet's log.
//
// A run's minutes are the time it ran, from its own start and end, where the
// sheet took Rachio's durationInMinutes, a whole number. Checked against the
// sheet's six months: with the sheet's own minutes this sum is the sheet's
// column S to the last digit; with a run's real minutes it differs on four
// days -- short drips stopped by hand on two days (1.95 and 1.18 minutes, which
// the sheet counted as 3), and one run the sheet put on the wrong day, its
// first rows being twelve hours out -- and by at most 0.08 inches.
func (b *Business) Deficit(ctx context.Context, from, to time.Time) ([]DeficitDay, error) {
	d := b.cfg.Deficit

	switch {
	case b.weather == nil || d.MinutesPerInch <= 0 || d.From.IsZero():
		return nil, Invalid{Field: "deficit", Problem: "the deficit is not set up: it needs a zone, its minutes to the inch and a first day"}
	case !to.After(from):
		return nil, Invalid{Field: "to", Problem: "the end of the range must come after its start"}
	}

	start := d.From.In(types.Garden)
	if !to.After(start) {
		return nil, nil
	}

	days, err := b.weather.Days(ctx, start, to)
	if err != nil {
		return nil, err
	}

	runs, err := b.store.Runs(ctx, start, to)
	if err != nil {
		return nil, err
	}

	minutes := map[string]float64{}
	for _, r := range runs {
		if r.Zone == d.Zone {
			minutes[r.End.In(types.Garden).Format(time.DateOnly)] += r.End.Sub(r.Start).Minutes()
		}
	}

	var (
		out     []DeficitDay
		deficit float64
	)

	for _, w := range days {
		day := DeficitDay{
			Date:         w.Date,
			EToIn:        value(w.EToIn),
			RainIn:       value(w.RainIn),
			IrrigationIn: minutes[w.Date.Format(time.DateOnly)] / d.MinutesPerInch,
		}

		deficit = max(0, deficit+day.EToIn-day.RainIn-day.IrrigationIn)
		day.DeficitIn = deficit

		if !w.Date.Before(from) {
			out = append(out, day)
		}
	}

	return out, nil
}

func value(v *float64) float64 {
	if v == nil {
		return 0
	}

	return *v
}
