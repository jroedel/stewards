package wateringbus_test

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/stores/wateringdb"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/foundation/sqldb"
)

// weather is a fake record: the days it was given.
type weather []weatherbus.Day

func (w weather) Days(_ context.Context, from, to time.Time) ([]weatherbus.Day, error) {
	var out []weatherbus.Day
	for _, d := range w {
		if !d.Date.Before(from) && d.Date.Before(to) {
			out = append(out, d)
		}
	}

	return out, nil
}

func num(v float64) *float64 { return &v }

// The sheet's column S, by hand: the deficit grows by ETo, shrinks by rain
// and by the zone's water (its minutes over 37.38), and never goes below
// nothing. Another zone's water does not count, a day the station missed is
// skipped, and an empty rain cell is no rain.
func TestTheDeficitIsTheSheetsRunningSum(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := sqldb.Init(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	if err := wateringdb.Init(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	w := weather{
		{Date: weatherbus.Date(2026, 6, 12), EToIn: num(0.16), RainIn: num(0)},
		{Date: weatherbus.Date(2026, 6, 13), EToIn: num(0.18), RainIn: num(0)},
		{Date: weatherbus.Date(2026, 6, 14), EToIn: num(0.15), RainIn: num(0.18)},
		// 15 June: the station missed it.
		{Date: weatherbus.Date(2026, 6, 16), EToIn: num(0.20)},                 // no rain recorded
		{Date: weatherbus.Date(2026, 6, 17), EToIn: num(0.10), RainIn: num(2)}, // a storm: down to nothing
	}

	bus := wateringbus.NewBusiness(wateringdb.NewStore(db), w, wateringbus.Config{
		Device:  device,
		Deficit: wateringbus.Deficit{Zone: 15, MinutesPerInch: 37.38, From: weatherbus.Date(2026, 6, 12)},
	}, nil)

	drip := run("e1", local(2026, 6, 16, 5, 0), 10, 20)
	drip.Run.Zone = 15

	lawn := run("e2", local(2026, 6, 16, 6, 0), 30, 300) // zone 3
	for _, e := range []wateringbus.Event{drip, lawn} {
		if _, err := bus.Receive(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	days, err := bus.Deficit(t.Context(), weatherbus.Date(2026, 6, 13), weatherbus.Date(2026, 6, 18))
	if err != nil {
		t.Fatal(err)
	}

	irrigation := 10 / 37.38
	want := []float64{
		0.34,                                     // 13th: 0.16 + 0.18, the 12th counted though not asked for
		0.31,                                     // 14th: + 0.15 - 0.18
		0.31 + 0.20 - irrigation,                 // 16th, the 15th skipped
		math.Max(0, 0.31+0.20-irrigation+0.10-2), // 17th
	}

	if len(days) != len(want) {
		t.Fatalf("%d days, want %d: %+v", len(days), len(want), days)
	}

	for i, d := range days {
		if math.Abs(d.DeficitIn-want[i]) > 1e-9 {
			t.Errorf("%s: deficit %.4f, want %.4f", d.Date.Format(time.DateOnly), d.DeficitIn, want[i])
		}
	}

	if d := days[2]; math.Abs(d.IrrigationIn-irrigation) > 1e-9 || d.RainIn != 0 {
		t.Errorf("16 June: %+v, want the drip's %.4f in and no rain", d, irrigation)
	}
}

func TestADeficitNotSetUpSaysSo(t *testing.T) {
	s := newSetup(t)

	_, err := s.bus.Deficit(t.Context(), weatherbus.Date(2026, 6, 13), weatherbus.Date(2026, 6, 18))
	if _, ok := errors.AsType[wateringbus.Invalid](err); !ok {
		t.Errorf("Deficit = %v, want Invalid", err)
	}
}
