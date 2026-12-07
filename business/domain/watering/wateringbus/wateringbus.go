// Package wateringbus is the rules about the garden's watering: what the
// Fathers' Rachio controller has run, how much water its flow meter counted,
// and whether the controller is online.
//
// Watering is a layer over places, not a level under them
// (phase-1-plan.md, "independent layers"): one zone waters several places
// and a place may have several zones or none. Nothing here names a place
// yet. The zone-to-place map is a later table beside these, not a column on
// a run.
//
// The only record of the gallons is the controller's webhooks. Rachio's
// public API has no flow data, so an event this package does not keep is
// water nobody can count again. That is why every event is kept raw as well
// as read (Rederive reads them again after a change in what is read from
// them), and why a run, once recorded, is never removed: the raw events are
// pruned after EventsKept, and the runs are the record that stays.
//
// Rachio's wire format is not read here. sources/rachio turns a webhook's
// body into an Event, so this package knows a run and a status, never a
// JSON field name.
package wateringbus

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jroedel/stewards/business/types"
)

// Event is one webhook from the controller, as sources/rachio reads it.
type Event struct {
	// ID is Rachio's own id for the event, the same on every delivery of
	// it, so a delivery repeated is recognised and stored once.
	ID string

	// Device is the controller it came from, and Tag the label given when
	// the webhook was registered (Rachio's externalId).
	Device string
	Tag    string

	// Type and SubType are Rachio's names for what happened, kept so that
	// an event read as neither a run nor a status is still findable.
	Type    string
	SubType string

	// OccurredAt is when the controller says it happened. Zero means it did
	// not say, and the time it arrived is used instead.
	OccurredAt time.Time

	// Raw is the body exactly as it arrived, for Rederive.
	Raw []byte

	// Heard is whether the event shows the controller itself reached
	// Rachio's cloud when it happened: a zone or schedule reporting, or
	// the controller saying it is back. Not an offline notice, which the
	// cloud writes about a controller it has stopped hearing, and not a
	// weather skip, which the cloud decides on its own. See Status.
	Heard bool

	// Run is set when the event is a zone finishing, Start when it is a
	// zone starting, and Status when it is the controller going on- or
	// offline. None, for everything else: a soak, a schedule, a skip for
	// rain.
	Run    *Run
	Start  *Start
	Status *Status
}

// Start is a zone beginning to water. Kept because the event that ends a
// run can be lost: a controller that drops off the Wi-Fi while a zone runs
// never sends it again, and the start is then the only trace of the run.
type Start struct {
	EventID  string
	Zone     int
	ZoneID   string
	ZoneName string

	// At is when it began, and PlannedEnd when it was set to stop.
	At         time.Time
	PlannedEnd time.Time
}

// Open is a start with no run to match it: a zone still watering, or one
// whose end was never heard.
type Open struct {
	Start

	// Lost is true once its planned end is LostAfter behind: the run
	// happened and its water was not counted. False is a zone still
	// running, or running late.
	Lost bool
}

// LostAfter is how long after a start's planned end its run is given up
// for lost. The end arrives within minutes when it arrives at all.
const LostAfter = time.Hour

// matchWindow is how close a run's own start must be to a start event's for
// the two to be one run: the controller stamps both, to the millisecond, a
// second or two apart. Over the sheet's 778 starts the answer is the same at
// five seconds as at sixty: four are left unmatched, each a run whose end
// never came.
const matchWindow = time.Minute

// Run is one zone watering once: one cycle, for a cycle-and-soak schedule,
// which sends one event per cycle with its own start, end and gallons.
type Run struct {
	// EventID is the event the run was read from. Set by the store.
	EventID string
	Device  string

	Zone     int
	ZoneID   string
	ZoneName string

	Start time.Time
	End   time.Time

	// Gallons is what the flow meter counted over the run, and Measured
	// whether the event said at all. A run with no volume in its event is
	// water nobody knows, which is not the same as none: it counts as
	// nothing in a total, and is kept so a person can see it.
	//
	// A zero that was measured is a reading, and FlowStatus says so
	// (FLOW_ZERO_READING): in the sheet's log, every one was a short
	// manual run stopped by hand, the longest five minutes, and Rachio's
	// own daily totals credit some of them with water the meter did not
	// report. Which of those is right is not this package's to decide.
	Gallons  float64
	Measured bool

	// Ended is how: it ran its time, or somebody stopped it.
	Ended Ending

	// Execution is Rachio's word for what started it: SCHEDULED, MANUAL,
	// and so on. Kept as given; nothing decides on it yet.
	Execution string

	// FlowStatus is the flow meter's own verdict on the reading, such as
	// FLOW_POSITIVE_READING. Kept so a run with no water can be told from
	// a run with no meter.
	FlowStatus string
}

// Ending is how a run ended.
type Ending string

// The two ways a run ends.
const (
	Completed Ending = "completed"
	Stopped   Ending = "stopped"
)

// Status is the controller changing state.
type Status struct {
	EventID string
	Device  string
	State   State
	At      time.Time

	// RSSI is the Wi-Fi signal the controller reported, in dBm, or 0 when
	// it reported none. A weak signal is the usual reason it goes offline.
	RSSI int
}

// State is the controller's state.
type State string

// The states a status event reports. Rebooted means it lost power and came
// back, which leaves it online.
const (
	Online   State = "online"
	Offline  State = "offline"
	Rebooted State = "rebooted"
)

// IsOnline is whether the controller can be reached in this state.
func (s State) IsOnline() bool { return s == Online || s == Rebooted }

// Usage is water over an interval: a run, as the hourly series and the
// total see it.
type Usage struct {
	From    time.Time
	To      time.Time
	Gallons float64
}

// Hour is the water used in one hour of the garden's clock.
type Hour struct {
	Start   time.Time
	Gallons float64
}

// Config is what the rules are told about this garden.
type Config struct {
	// Device is the Fathers' controller. Events from any other are
	// refused: the grounds have a controller of their own, and its water
	// is not the house's.
	Device string

	// Deficit is how the soil's water deficit is reckoned. Zero means it
	// is not, and Deficit says so.
	Deficit Deficit
}

// EventsKept is how long a raw event is kept. A year and a month, so a
// change in what is read from them can still be replayed over a whole
// season; the runs read from them are kept for good.
const EventsKept = 400 * 24 * time.Hour

// MaxHourlyRange is the longest series Hourly gives in one call: a month,
// which is what Home Assistant asks for when it fills a gap.
const MaxHourlyRange = 31 * 24 * time.Hour

// ErrOtherDevice is an event from a controller that is not the configured
// one.
var ErrOtherDevice = errors.New("the event is from another controller")

// ErrNoController is an import into an app told of no controller. Every
// event would be refused as another controller's, and every day stored
// whole with no runs to net it against, so nothing is taken: the first
// import into production did exactly that, and its answer -- 2,663 events
// refused -- read like a bad sheet rather than a missing setting.
var ErrNoController = errors.New("no controller is configured")

// Invalid is an event or a request the rules refuse, with what is wrong.
type Invalid struct {
	Field   string
	Problem string
}

func (e Invalid) Error() string { return fmt.Sprintf("%s: %s", e.Field, e.Problem) }

// Origin is how an event reached the store.
type Origin string

// The two ways in: the live webhook, and the one-off import of the history
// the Google Sheet holds.
const (
	FromHook   Origin = "hook"
	FromImport Origin = "import"
)

// Stored is an event as the store holds it, for Rederive.
type Stored struct {
	ID         string
	ReceivedAt time.Time
	Body       []byte
}

// Storer is what the rules need from storage.
type Storer interface {
	// Record stores the event and, in the same transaction, its run or
	// status. It reports false, and changes nothing, when the event is
	// already stored.
	Record(ctx context.Context, origin Origin, e Event, receivedAt time.Time) (bool, error)

	// Rerecord writes the run or status read from an event already stored,
	// replacing what was read from it before. It never removes a run.
	Rerecord(ctx context.Context, e Event) error

	// Events is up to limit stored events after the given id, in id order,
	// for reading them all again a page at a time.
	Events(ctx context.Context, after string, limit int) ([]Stored, error)

	// Usage is every run, and every imported day, that overlaps [from, to):
	// a day as its whole span on the garden's clock.
	Usage(ctx context.Context, from, to time.Time) ([]Usage, error)

	// UpsertDay keeps an imported day, replacing one kept before.
	UpsertDay(ctx context.Context, d StoredDay) error

	// Runs is every run that ended in [from, to), latest first.
	Runs(ctx context.Context, from, to time.Time) ([]Run, error)

	// Total is the gallons of every run and imported day, and when the
	// latest run ended.
	Total(ctx context.Context) (float64, time.Time, error)

	// LatestStatus is the latest status change, and false when there has
	// been none.
	LatestStatus(ctx context.Context) (Status, bool, error)

	// LastEvent is when the latest event of any kind arrived.
	LastEvent(ctx context.Context) (time.Time, error)

	// Unmatched is the zone starts in [from, to) with no run of the same
	// zone whose own start is within window of theirs.
	Unmatched(ctx context.Context, from, to time.Time, window time.Duration) ([]Start, error)

	// FirstHeardAfter is the earliest time after t at which an event
	// shows the controller was heard from, and false when none does.
	FirstHeardAfter(ctx context.Context, t time.Time) (time.Time, bool, error)

	// PruneEvents removes the raw events that arrived before t. Never the
	// runs or statuses read from them.
	PruneEvents(ctx context.Context, before time.Time) (int64, error)
}

// Business applies the rules and then asks the store.
type Business struct {
	store   Storer
	weather Weather
	cfg     Config
	now     func() time.Time
}

// NewBusiness constructs one. weather is the weather record the deficit is
// reckoned from; nil, for a test not about it, means no deficit. nil now
// means the wall clock.
func NewBusiness(store Storer, weather Weather, cfg Config, now func() time.Time) *Business {
	if now == nil {
		now = time.Now
	}

	return &Business{store: store, weather: weather, cfg: cfg, now: now}
}

// Receive records an event from the webhook. It reports whether the event
// was new; a delivery Rachio repeats is false, and not an error.
//
// Who sent it -- the address's token and the registration's tag -- is the
// webhook's to check, before this. Which controller it is about is a rule
// about the garden, and is checked here.
func (b *Business) Receive(ctx context.Context, e Event) (bool, error) {
	return b.record(ctx, FromHook, e)
}

func (b *Business) record(ctx context.Context, origin Origin, e Event) (bool, error) {
	if e.Device != b.cfg.Device || b.cfg.Device == "" {
		return false, ErrOtherDevice
	}

	if err := check(e); err != nil {
		return false, err
	}

	received := b.now()
	if e.OccurredAt.IsZero() {
		e.OccurredAt = received
	}

	return b.store.Record(ctx, origin, e, received)
}

// check refuses an event that would store something wrong rather than
// nothing: a run that ends before it starts would spread negative water
// over the hours, and a gallon count that is not a number would poison
// every total it was added to.
func check(e Event) error {
	if e.ID == "" {
		return Invalid{Field: "id", Problem: "the event has no id, so a repeat of it could not be recognised"}
	}

	if r := e.Run; r != nil {
		switch {
		case r.Start.IsZero() || r.End.IsZero():
			return Invalid{Field: "run", Problem: "the run has no start or no end"}
		case r.End.Before(r.Start):
			return Invalid{Field: "run", Problem: "the run ends before it starts"}
		case math.IsNaN(r.Gallons) || math.IsInf(r.Gallons, 0) || r.Gallons < 0:
			return Invalid{Field: "gallons", Problem: fmt.Sprintf("%v is not a count of gallons", r.Gallons)}
		}
	}

	if s := e.Status; s != nil && s.At.IsZero() {
		return Invalid{Field: "status", Problem: "the status change has no time"}
	}

	if s := e.Start; s != nil && (s.At.IsZero() || s.PlannedEnd.Before(s.At)) {
		return Invalid{Field: "start", Problem: "the zone's start has no time, or ends before it begins"}
	}

	return nil
}

// Rederive reads every stored event again with parse and writes what it
// finds, so a change in what is read from an event reaches the events that
// arrived before it. Runs are written over, never removed: an event that no
// longer reads as a run leaves its old run in place, for a person to look
// at, rather than taking water out of a total Home Assistant has already
// counted.
//
// It reports how many events were read and how much the total changed. The
// change is for whoever ran it to say out loud: Home Assistant counts any
// rise in the total as water used in the hour it sees the rise, so gallons
// found in old events after it started reading land as one large irrigation
// hour today, and a fall is a total going down, which its sensor reads as a
// meter reset.
func (b *Business) Rederive(ctx context.Context, parse func([]byte) (Event, error)) (int, float64, error) {
	const page = 500

	before, _, err := b.store.Total(ctx)
	if err != nil {
		return 0, 0, err
	}

	read, err := b.rederive(ctx, parse, page)
	if err != nil {
		return read, 0, err
	}

	after, _, err := b.store.Total(ctx)
	if err != nil {
		return read, 0, err
	}

	return read, after - before, nil
}

func (b *Business) rederive(ctx context.Context, parse func([]byte) (Event, error), page int) (int, error) {
	read, after := 0, ""

	for {
		events, err := b.store.Events(ctx, after, page)
		if err != nil {
			return read, err
		}

		for _, s := range events {
			after = s.ID

			e, err := parse(s.Body)
			if err != nil {
				continue
			}

			e.ID = s.ID
			if e.OccurredAt.IsZero() {
				e.OccurredAt = s.ReceivedAt
			}

			if check(e) != nil {
				continue
			}

			if err := b.store.Rerecord(ctx, e); err != nil {
				return read, err
			}

			read++
		}

		if len(events) < page {
			return read, nil
		}
	}
}

// Total is the gallons the controller has counted, all told, and when the
// latest run ended. It never goes down -- runs are never removed -- which is
// what Home Assistant's total_increasing sensor needs of it.
func (b *Business) Total(ctx context.Context) (float64, time.Time, error) {
	return b.store.Total(ctx)
}

// Runs is the runs that ended in [from, to), latest first.
func (b *Business) Runs(ctx context.Context, from, to time.Time) ([]Run, error) {
	if !to.After(from) {
		return nil, Invalid{Field: "to", Problem: "the end of the range must come after its start"}
	}

	return b.store.Runs(ctx, from, to)
}

// Hourly is the water used in each hour of [from, to) on the garden's
// clock, zeros included, with each run's gallons spread evenly over the
// minutes it ran. That is the rule shrine-network's history import uses, so
// the hours Home Assistant has from the sheet and the hours it gets from
// here are the same kind of number.
//
// from is rounded down and to up, to whole hours. Every hour of the
// garden's time zone starts on a whole UTC hour -- Central's offsets are
// whole hours -- so stepping an hour at a time in UTC walks the local hours,
// including the one repeated in November and the one skipped in March.
func (b *Business) Hourly(ctx context.Context, from, to time.Time) ([]Hour, error) {
	from = from.UTC().Truncate(time.Hour)
	if t := to.UTC().Truncate(time.Hour); t.Before(to) {
		to = t.Add(time.Hour)
	} else {
		to = t
	}

	switch {
	case !to.After(from):
		return nil, Invalid{Field: "to", Problem: "the end of the range must come after its start"}
	case to.Sub(from) > MaxHourlyRange:
		return nil, Invalid{Field: "to", Problem: "ask for at most 31 days at a time"}
	}

	usage, err := b.store.Usage(ctx, from, to)
	if err != nil {
		return nil, err
	}

	return spread(usage, from, to), nil
}

// spread puts each interval's gallons on the hours of [from, to) it covers,
// in proportion to how much of it falls in each. An interval of no length
// puts everything on the hour it is in.
func spread(usage []Usage, from, to time.Time) []Hour {
	n := int(to.Sub(from) / time.Hour)
	hours := make([]Hour, n)

	for i := range hours {
		hours[i].Start = from.Add(time.Duration(i) * time.Hour).In(types.Garden)
	}

	for _, u := range usage {
		length := u.To.Sub(u.From)

		if length <= 0 {
			if i := int(u.From.Sub(from) / time.Hour); !u.From.Before(from) && i < n {
				hours[i].Gallons += u.Gallons
			}

			continue
		}

		first := max(0, int(u.From.Sub(from)/time.Hour))
		for i := first; i < n; i++ {
			start := from.Add(time.Duration(i) * time.Hour)
			if !start.Before(u.To) {
				break
			}

			begin, end := start, start.Add(time.Hour)
			if u.From.After(begin) {
				begin = u.From
			}

			if u.To.Before(end) {
				end = u.To
			}

			if overlap := end.Sub(begin); overlap > 0 {
				hours[i].Gallons += u.Gallons * float64(overlap) / float64(length)
			}
		}
	}

	return hours
}

// Open is the starts in [from, to) whose runs have not been recorded:
// zones watering now, and runs whose end was lost.
func (b *Business) Open(ctx context.Context, from, to time.Time) ([]Open, error) {
	starts, err := b.store.Unmatched(ctx, from, to, matchWindow)
	if err != nil {
		return nil, err
	}

	now := b.now()
	out := make([]Open, len(starts))

	for i, s := range starts {
		out[i] = Open{Start: s, Lost: now.After(s.PlannedEnd.Add(LostAfter))}
	}

	return out, nil
}

// Running is whether a zone is watering now, as far as the events say: a
// start not yet matched by its run and not yet given up for lost.
func (b *Business) Running(ctx context.Context) (bool, error) {
	now := b.now()

	open, err := b.Open(ctx, now.Add(-24*time.Hour), now.Add(time.Minute))
	if err != nil {
		return false, err
	}

	for _, o := range open {
		if !o.Lost {
			return true, nil
		}
	}

	return false, nil
}

// ControllerStatus is what is known of the controller now.
type ControllerStatus struct {
	// Known is false until the first status event. Then State is the
	// controller's state and Since when it began.
	Known bool
	State State
	Since time.Time
	RSSI  int

	// LastEvent is when anything last arrived from it. A controller that
	// is online and has sent nothing for days is one whose webhook has
	// stopped, which is worth knowing apart from one that is offline.
	LastEvent time.Time
}

// Status is the controller's state, and when it last sent anything.
//
// Rachio's OFFLINE events are not the state on their own: an ONLINE does
// not always follow when the controller comes back. A controller that
// reports a run has plainly reached the cloud, so after an OFFLINE, the
// first event that shows the controller was heard from -- a run, a
// schedule, an ONLINE -- counts as it coming back, and Since is that
// event's time. (When an event happened is sources/rachio's to read; an
// OFFLINE's own stamp is not the drop.) Replayed over the sheet's six
// months, this gives 278 offline spells, nine in ten under three minutes,
// and two over two hours: six hours, and the six days of the power cut at
// the end of November, when nothing ran.
func (b *Business) Status(ctx context.Context) (ControllerStatus, error) {
	s, ok, err := b.store.LatestStatus(ctx)
	if err != nil {
		return ControllerStatus{}, err
	}

	last, err := b.store.LastEvent(ctx)
	if err != nil {
		return ControllerStatus{}, err
	}

	cs := ControllerStatus{Known: ok, State: s.State, Since: s.At, RSSI: s.RSSI, LastEvent: last}

	if ok && !s.State.IsOnline() {
		back, heard, err := b.store.FirstHeardAfter(ctx, s.At)
		if err != nil {
			return ControllerStatus{}, err
		}

		if heard {
			cs.State, cs.Since = Online, back
		}
	}

	return cs, nil
}

// Prune removes the raw events older than EventsKept. Housekeeping: the runs
// and statuses read from them stay.
func (b *Business) Prune(ctx context.Context) error {
	_, err := b.store.PruneEvents(ctx, b.now().Add(-EventsKept))
	return err
}
