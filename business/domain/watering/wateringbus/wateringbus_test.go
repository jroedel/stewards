package wateringbus_test

import (
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/stores/wateringdb"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/sqldb"
)

const device = "controller-1"

type setup struct {
	bus   *wateringbus.Business
	store *wateringdb.Store
	clock *time.Time
}

func newSetup(t *testing.T) setup {
	t.Helper()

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

	clock := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := wateringdb.NewStore(db)

	return setup{
		bus:   wateringbus.NewBusiness(store, nil, wateringbus.Config{Device: device}, func() time.Time { return clock }),
		store: store,
		clock: &clock,
	}
}

func run(id string, start time.Time, minutes int, gallons float64) wateringbus.Event {
	end := start.Add(time.Duration(minutes) * time.Minute)

	return wateringbus.Event{
		ID: id, Device: device, Type: "ZONE_STATUS", SubType: "ZONE_COMPLETED", OccurredAt: end,
		Raw: []byte(`{"id":"` + id + `"}`),
		Run: &wateringbus.Run{Device: device, Zone: 3, Start: start, End: end, Gallons: gallons, Measured: true, Ended: wateringbus.Completed},
	}
}

func local(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, types.Garden)
}

func TestARepeatedEventIsRecordedOnce(t *testing.T) {
	s := newSetup(t)
	e := run("e1", local(2026, 7, 10, 5, 0), 10, 20)

	for i, want := range []bool{true, false} {
		fresh, err := s.bus.Receive(t.Context(), e)
		if err != nil || fresh != want {
			t.Fatalf("delivery %d: Receive = %v, %v; want %v", i+1, fresh, err, want)
		}
	}

	total, last, err := s.bus.Total(t.Context())
	if err != nil || total != 20 || !last.Equal(e.Run.End) {
		t.Errorf("Total = %v, %v, %v; want 20 ending %v", total, last, err, e.Run.End)
	}
}

// The grounds have a controller of their own, and its water is not the
// house's.
func TestAnotherControllersEventIsRefused(t *testing.T) {
	s := newSetup(t)
	e := run("e1", local(2026, 7, 10, 5, 0), 10, 20)
	e.Device = "the-grounds"

	if _, err := s.bus.Receive(t.Context(), e); !errors.Is(err, wateringbus.ErrOtherDevice) {
		t.Errorf("Receive = %v, want ErrOtherDevice", err)
	}

	if total, _, _ := s.bus.Total(t.Context()); total != 0 {
		t.Errorf("Total = %v after a refused event", total)
	}
}

// Each of these would put something wrong into the record rather than
// nothing, so the rules refuse it.
func TestARunThatCannotBeRightIsRefused(t *testing.T) {
	s := newSetup(t)
	start := local(2026, 7, 10, 5, 0)

	for name, change := range map[string]func(*wateringbus.Event){
		"no id":               func(e *wateringbus.Event) { e.ID = "" },
		"ending before start": func(e *wateringbus.Event) { e.Run.End = start.Add(-time.Minute) },
		"negative gallons":    func(e *wateringbus.Event) { e.Run.Gallons = -1 },
		"gallons not a number": func(e *wateringbus.Event) {
			e.Run.Gallons = math.NaN()
		},
		"a status with no time": func(e *wateringbus.Event) {
			e.Run, e.Status = nil, &wateringbus.Status{State: wateringbus.Online}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := run("e1", start, 10, 20)
			change(&e)

			if _, err := s.bus.Receive(t.Context(), e); err == nil {
				t.Error("accepted")
			} else if _, ok := errors.AsType[wateringbus.Invalid](err); !ok {
				t.Errorf("Receive = %v, want Invalid", err)
			}
		})
	}
}

func TestEachRunsGallonsAreSpreadOverTheMinutesItRan(t *testing.T) {
	s := newSetup(t)

	// 20 minutes either side of 11:00: half the water in each hour.
	for _, e := range []wateringbus.Event{
		run("e1", local(2026, 7, 10, 10, 50), 20, 20),
		run("e2", local(2026, 7, 10, 12, 15), 30, 9),
	} {
		if _, err := s.bus.Receive(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	hours, err := s.bus.Hourly(t.Context(), local(2026, 7, 10, 10, 0), local(2026, 7, 10, 13, 0))
	if err != nil {
		t.Fatal(err)
	}

	want := []float64{10, 10, 9}
	if len(hours) != len(want) {
		t.Fatalf("%d hours, want %d", len(hours), len(want))
	}

	for i, h := range hours {
		if math.Abs(h.Gallons-want[i]) > 1e-9 {
			t.Errorf("hour %s: %v gallons, want %v", h.Start, h.Gallons, want[i])
		}

		if h.Start.Location() != types.Garden {
			t.Errorf("hour %d is in %s, want the garden's zone", i, h.Start.Location())
		}
	}

	total, _, _ := s.bus.Total(t.Context())
	if sum := want[0] + want[1] + want[2]; total != sum {
		t.Errorf("Total = %v, but the hours add up to %v", total, sum)
	}
}

// On the first Sunday of November the clock goes from 1:59 back to 1:00, so
// the garden's day has 25 hours and 1 am comes twice. A run across it is
// spread over both.
func TestAnHourTheClockRepeatsIsTwoHours(t *testing.T) {
	s := newSetup(t)

	// 00:30 CDT to 01:30 CST is two hours of real time.
	start := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	if _, err := s.bus.Receive(t.Context(), run("e1", start, 120, 120)); err != nil {
		t.Fatal(err)
	}

	hours, err := s.bus.Hourly(t.Context(), local(2026, 11, 1, 0, 0), local(2026, 11, 1, 3, 0))
	if err != nil {
		t.Fatal(err)
	}

	// 00, 01 CDT, 01 CST, 02: four hours between midnight and three.
	want := []float64{30, 60, 30, 0}
	if len(hours) != len(want) {
		t.Fatalf("%d hours, want %d: %+v", len(hours), len(want), hours)
	}

	for i, h := range hours {
		if math.Abs(h.Gallons-want[i]) > 1e-9 {
			t.Errorf("hour %s: %v gallons, want %v", h.Start, h.Gallons, want[i])
		}
	}

	if hours[1].Start.Hour() != 1 || hours[2].Start.Hour() != 1 {
		t.Errorf("1 am does not come twice: %s, %s", hours[1].Start, hours[2].Start)
	}
}

func TestAnHourlyRangeIsBounded(t *testing.T) {
	s := newSetup(t)
	from := local(2026, 7, 1, 0, 0)

	if _, err := s.bus.Hourly(t.Context(), from, from); err == nil {
		t.Error("an empty range was accepted")
	}

	if _, err := s.bus.Hourly(t.Context(), from, from.AddDate(0, 0, 32)); err == nil {
		t.Error("32 days were accepted")
	}

	// From the middle of an hour to the middle of another: whole hours.
	hours, err := s.bus.Hourly(t.Context(), from.Add(10*time.Minute), from.Add(70*time.Minute))
	if err != nil || len(hours) != 2 || !hours[0].Start.Equal(from) {
		t.Errorf("Hourly = %+v, %v", hours, err)
	}
}

// The raw events are a window; the runs are the record. Pruning one must
// never take water out of the total Home Assistant has counted.
func TestPruningOldEventsKeepsTheirRuns(t *testing.T) {
	s := newSetup(t)

	if _, err := s.bus.Receive(t.Context(), run("e1", local(2026, 7, 10, 5, 0), 10, 20)); err != nil {
		t.Fatal(err)
	}

	*s.clock = s.clock.Add(wateringbus.EventsKept + time.Hour)

	if err := s.bus.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}

	if events, _ := s.store.Events(t.Context(), "", 10); len(events) != 0 {
		t.Errorf("%d events left after the prune", len(events))
	}

	if total, _, _ := s.bus.Total(t.Context()); total != 20 {
		t.Errorf("Total = %v after the prune, want 20", total)
	}
}

func TestTheControllersLatestState(t *testing.T) {
	s := newSetup(t)

	st, err := s.bus.Status(t.Context())
	if err != nil || st.Known {
		t.Fatalf("Status before any event = %+v, %v", st, err)
	}

	off := local(2026, 7, 10, 3, 0)
	for _, e := range []wateringbus.Event{
		{ID: "e2", Device: device, Status: &wateringbus.Status{State: wateringbus.Offline, At: off}},
		{ID: "e1", Device: device, Status: &wateringbus.Status{State: wateringbus.Online, At: off.Add(-time.Hour), RSSI: -70}},
	} {
		if _, err := s.bus.Receive(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	st, err = s.bus.Status(t.Context())
	if err != nil || !st.Known || st.State.IsOnline() || !st.Since.Equal(off) || st.LastEvent.IsZero() {
		t.Errorf("Status = %+v, %v; want offline since %s", st, err, off)
	}
}

// A change in what is read from an event reaches the events stored before
// it. Here the change is that the run was 30 gallons, not 20.
func TestRederiveReadsTheStoredEventsAgain(t *testing.T) {
	s := newSetup(t)
	e := run("e1", local(2026, 7, 10, 5, 0), 10, 20)

	if _, err := s.bus.Receive(t.Context(), e); err != nil {
		t.Fatal(err)
	}

	read, added, err := s.bus.Rederive(t.Context(), func(raw []byte) (wateringbus.Event, error) {
		again := e
		r := *e.Run
		r.Gallons = 30
		again.Run = &r

		return again, nil
	})
	if err != nil || read != 1 || added != 10 {
		t.Fatalf("Rederive = %d, %v, %v; want 1 event read and 10 gallons added", read, added, err)
	}

	if total, _, _ := s.bus.Total(t.Context()); total != 30 {
		t.Errorf("Total = %v after rederiving, want 30", total)
	}

	runs, err := s.bus.Runs(t.Context(), local(2026, 7, 10, 0, 0), local(2026, 7, 11, 0, 0))
	if err != nil || len(runs) != 1 || runs[0].EventID != "e1" {
		t.Errorf("Runs = %+v, %v; want the one run, rewritten", runs, err)
	}
}

// An OFFLINE is not the state on its own: a run reported after it shows the
// controller reached the cloud, so it counts as back from the run's time,
// with or without an ONLINE. An event the cloud writes by itself does not.
func TestAControllerHeardFromAfterAnOfflineIsOnline(t *testing.T) {
	s := newSetup(t)
	off := local(2026, 7, 10, 3, 0)

	offline := wateringbus.Event{ID: "e1", Device: device, OccurredAt: off, Status: &wateringbus.Status{State: wateringbus.Offline, At: off}}
	skip := wateringbus.Event{ID: "e2", Device: device, OccurredAt: off.Add(time.Hour)}

	for _, e := range []wateringbus.Event{offline, skip} {
		if _, err := s.bus.Receive(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	if st, err := s.bus.Status(t.Context()); err != nil || st.State.IsOnline() {
		t.Fatalf("Status = %+v, %v; want offline while nothing has been heard", st, err)
	}

	r := run("e3", off.Add(2*time.Hour), 10, 5)
	r.Heard = true

	if _, err := s.bus.Receive(t.Context(), r); err != nil {
		t.Fatal(err)
	}

	st, err := s.bus.Status(t.Context())
	if err != nil || !st.State.IsOnline() || !st.Since.Equal(r.OccurredAt) {
		t.Errorf("Status = %+v, %v; want online since the run, %s", st, err, r.OccurredAt)
	}
}

// A run with no volume is kept, with its times, and adds nothing to the
// total or the hours.
func TestAnUnmeasuredRunIsKeptAndCountsAsNothing(t *testing.T) {
	s := newSetup(t)
	e := run("e1", local(2026, 8, 1, 7, 0), 10, 0)
	e.Run.Measured = false

	if _, err := s.bus.Receive(t.Context(), e); err != nil {
		t.Fatal(err)
	}

	if total, _, _ := s.bus.Total(t.Context()); total != 0 {
		t.Errorf("Total = %v, want 0", total)
	}

	runs, err := s.bus.Runs(t.Context(), local(2026, 8, 1, 0, 0), local(2026, 8, 2, 0, 0))
	if err != nil || len(runs) != 1 || runs[0].Measured {
		t.Errorf("Runs = %+v, %v; want the run, unmeasured", runs, err)
	}

	hours, err := s.bus.Hourly(t.Context(), local(2026, 8, 1, 7, 0), local(2026, 8, 1, 8, 0))
	if err != nil || len(hours) != 1 || hours[0].Gallons != 0 {
		t.Errorf("Hourly = %+v, %v", hours, err)
	}
}

// A start matched by its run is not open. One with no run is a zone still
// watering until an hour past its planned end, and lost after.
func TestAStartWithNoRunIsOpenThenLost(t *testing.T) {
	s := newSetup(t)
	at := local(2026, 7, 24, 5, 49)

	matched := run("e1", at, 10, 20)
	for _, e := range []wateringbus.Event{
		{ID: "s1", Device: device, Start: &wateringbus.Start{Zone: 3, At: at.Add(2 * time.Second), PlannedEnd: at.Add(10 * time.Minute)}},
		matched,
		{ID: "s2", Device: device, Start: &wateringbus.Start{Zone: 5, At: at, PlannedEnd: at.Add(10 * time.Minute)}},
	} {
		if _, err := s.bus.Receive(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	*s.clock = at.Add(5 * time.Minute)

	open, err := s.bus.Open(t.Context(), at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil || len(open) != 1 || open[0].Zone != 5 || open[0].Lost {
		t.Fatalf("Open = %+v, %v; want zone 5, running", open, err)
	}

	if running, _ := s.bus.Running(t.Context()); !running {
		t.Error("not running five minutes into a ten-minute run")
	}

	*s.clock = at.Add(10*time.Minute + wateringbus.LostAfter + time.Second)

	open, _ = s.bus.Open(t.Context(), at.Add(-time.Hour), at.Add(time.Hour))
	if len(open) != 1 || !open[0].Lost {
		t.Errorf("Open = %+v; want zone 5, lost", open)
	}

	if running, _ := s.bus.Running(t.Context()); running {
		t.Error("still running an hour after its planned end")
	}
}
