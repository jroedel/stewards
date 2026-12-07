// Package wateringdb stores the controller's events, the runs read from
// them, and its status changes.
//
// Three tables and no foreign key between them, on purpose. The raw events
// are a replay window, pruned after wateringbus.EventsKept; the runs are the
// record, and are never removed. With foreign keys on (sqldb.Open), a key
// from a run to its event would either refuse the prune or, with a cascade,
// take the run with it -- and a run gone is water gone from a total that
// Home Assistant reads as only ever rising. So a run keeps its event's id as
// a plain unique column, and the store is what keeps the two in step: an
// event and what was read from it are written in one transaction.
package wateringdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/sqldb"
)

// Store is the SQLite implementation of wateringbus.Storer.
type Store struct {
	db *sql.DB
}

// NewStore constructs one.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

var _ wateringbus.Storer = (*Store)(nil)

// Expected is what CheckSchema verifies at startup and on every /healthz.
var Expected = sqldb.Expected{
	"rachio_events":     {"event_id", "origin", "device_id", "type", "sub_type", "occurred_at", "received_at", "heard", "body"},
	"watering_runs":     {"event_id", "device_id", "zone_number", "zone_id", "zone_name", "started_at", "ended_at", "gallons", "ended", "execution", "flow_status"},
	"controller_status": {"event_id", "device_id", "state", "at", "rssi"},
	"zone_starts":       {"event_id", "device_id", "zone_number", "zone_id", "zone_name", "started_at", "planned_end"},
	"watering_days":     {"day", "starts_at", "ends_at", "hours", "gallons", "reported_gallons", "saved_hours", "saved_gallons"},
}

// Init creates the tables. Idempotent, run at every startup.
func Init(ctx context.Context, db *sql.DB) error {
	const schema = `
CREATE TABLE IF NOT EXISTS rachio_events (
    event_id    TEXT    PRIMARY KEY,
    origin      TEXT    NOT NULL CHECK (origin IN ('hook', 'import')),
    device_id   TEXT    NOT NULL,
    type        TEXT    NOT NULL DEFAULT '',
    sub_type    TEXT    NOT NULL DEFAULT '',
    occurred_at INTEGER NOT NULL,
    received_at INTEGER NOT NULL,
    heard       INTEGER NOT NULL DEFAULT 0 CHECK (heard IN (0, 1)),
    body        BLOB    NOT NULL
) STRICT;

-- The prune removes by arrival; the status asks for the latest arrival.
CREATE INDEX IF NOT EXISTS rachio_events_received ON rachio_events (received_at);

-- The status asks for the first event after an OFFLINE that shows the
-- controller was heard from.
CREATE INDEX IF NOT EXISTS rachio_events_heard ON rachio_events (occurred_at) WHERE heard = 1;

CREATE TABLE IF NOT EXISTS watering_runs (
    event_id    TEXT    NOT NULL UNIQUE,
    device_id   TEXT    NOT NULL,
    zone_number INTEGER NOT NULL,
    zone_id     TEXT    NOT NULL DEFAULT '',
    zone_name   TEXT    NOT NULL DEFAULT '',
    started_at  INTEGER NOT NULL,
    ended_at    INTEGER NOT NULL,
    -- NULL when the event gave no volume at all: unknown, not none.
    gallons     REAL,
    ended       TEXT    NOT NULL CHECK (ended IN ('completed', 'stopped')),
    execution   TEXT    NOT NULL DEFAULT '',
    flow_status TEXT    NOT NULL DEFAULT '',

    CHECK (ended_at >= started_at),
    CHECK (gallons >= 0)
) STRICT;

-- The hourly series asks for the runs overlapping a range, the list for the
-- runs that ended in one: both start from the end.
CREATE INDEX IF NOT EXISTS watering_runs_ended ON watering_runs (ended_at);

CREATE TABLE IF NOT EXISTS controller_status (
    event_id    TEXT    NOT NULL UNIQUE,
    device_id   TEXT    NOT NULL,
    state       TEXT    NOT NULL CHECK (state IN ('online', 'offline', 'rebooted')),
    at          INTEGER NOT NULL,
    rssi        INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX IF NOT EXISTS controller_status_at ON controller_status (at);

-- A zone starting, kept for good like a run: the trace of a run whose end
-- was never heard (wateringbus.Open).
CREATE TABLE IF NOT EXISTS zone_starts (
    event_id    TEXT    NOT NULL UNIQUE,
    device_id   TEXT    NOT NULL,
    zone_number INTEGER NOT NULL,
    zone_id     TEXT    NOT NULL DEFAULT '',
    zone_name   TEXT    NOT NULL DEFAULT '',
    started_at  INTEGER NOT NULL,
    planned_end INTEGER NOT NULL,

    CHECK (planned_end >= started_at)
) STRICT;

CREATE INDEX IF NOT EXISTS zone_starts_at ON zone_starts (started_at);

-- Rachio's own daily totals, imported from before the webhook. gallons is
-- what the day adds to the record, reported_gallons Rachio's figure (see
-- wateringbus.Import). starts_at and ends_at are the day's span on the
-- garden's clock, kept beside the date so the hourly series can read a day
-- like a run -- a day in March or November is not 24 hours long.
CREATE TABLE IF NOT EXISTS watering_days (
    day              TEXT    PRIMARY KEY CHECK (day GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    starts_at        INTEGER NOT NULL,
    ends_at          INTEGER NOT NULL,
    hours            REAL    NOT NULL,
    gallons          REAL    NOT NULL CHECK (gallons >= 0),
    reported_gallons REAL    NOT NULL,
    saved_hours      REAL    NOT NULL DEFAULT 0,
    saved_gallons    REAL    NOT NULL DEFAULT 0,

    CHECK (ends_at > starts_at)
) STRICT;

-- Unmatched looks for a run of the zone starting near a start.
CREATE INDEX IF NOT EXISTS watering_runs_zone_start ON watering_runs (zone_number, started_at);
`

	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("creating the watering tables: %w", err)
	}

	return nil
}

// Record stores the event and what was read from it, in one transaction.
//
// The event goes first, with ON CONFLICT DO NOTHING: whether it was already
// here is decided by that one statement, never by a read before it, so two
// deliveries of one event arriving together still store it once.
func (s *Store) Record(ctx context.Context, origin wateringbus.Origin, e wateringbus.Event, receivedAt time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("starting to record the event: %w", err)
	}
	defer tx.Rollback()

	// An event made in Go rather than read from a webhook has no body; it
	// is stored as an empty one, which Rederive reads as nothing.
	body := e.Raw
	if body == nil {
		body = []byte{}
	}

	res, err := tx.ExecContext(ctx, `
INSERT INTO rachio_events (event_id, origin, device_id, type, sub_type, occurred_at, received_at, heard, body)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (event_id) DO NOTHING`,
		e.ID, string(origin), e.Device, e.Type, e.SubType, e.OccurredAt.UnixMilli(), receivedAt.UnixMilli(), e.Heard, body)
	if err != nil {
		return false, fmt.Errorf("storing the event: %w", err)
	}

	if n, err := res.RowsAffected(); err != nil {
		return false, fmt.Errorf("storing the event: %w", err)
	} else if n == 0 {
		return false, nil
	}

	if err := write(ctx, tx, e); err != nil {
		return false, err
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("recording the event: %w", err)
	}

	return true, nil
}

// Rerecord writes what was read from a stored event, over what was read
// from it before.
func (s *Store) Rerecord(ctx context.Context, e wateringbus.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting to read the event again: %w", err)
	}
	defer tx.Rollback()

	if err := write(ctx, tx, e); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reading the event again: %w", err)
	}

	return nil
}

// write upserts the run or the status an event carries, keyed by the event,
// and what the event says of the controller being heard from: the one
// thing read from an event that lives on the event's own row.
func write(ctx context.Context, tx *sql.Tx, e wateringbus.Event) error {
	if _, err := tx.ExecContext(ctx, `UPDATE rachio_events SET heard = ? WHERE event_id = ?`, e.Heard, e.ID); err != nil {
		return fmt.Errorf("storing whether the controller was heard from: %w", err)
	}

	if r := e.Run; r != nil {
		_, err := tx.ExecContext(ctx, `
INSERT INTO watering_runs (event_id, device_id, zone_number, zone_id, zone_name, started_at, ended_at, gallons, ended, execution, flow_status)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (event_id) DO UPDATE SET
    device_id = excluded.device_id, zone_number = excluded.zone_number, zone_id = excluded.zone_id,
    zone_name = excluded.zone_name, started_at = excluded.started_at, ended_at = excluded.ended_at,
    gallons = excluded.gallons, ended = excluded.ended, execution = excluded.execution,
    flow_status = excluded.flow_status`,
			e.ID, e.Device, r.Zone, r.ZoneID, r.ZoneName, r.Start.UnixMilli(), r.End.UnixMilli(),
			gallons(r), string(r.Ended), r.Execution, r.FlowStatus)
		if err != nil {
			return fmt.Errorf("storing the run: %w", err)
		}
	}

	if z := e.Start; z != nil {
		_, err := tx.ExecContext(ctx, `
INSERT INTO zone_starts (event_id, device_id, zone_number, zone_id, zone_name, started_at, planned_end)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (event_id) DO UPDATE SET
    device_id = excluded.device_id, zone_number = excluded.zone_number, zone_id = excluded.zone_id,
    zone_name = excluded.zone_name, started_at = excluded.started_at, planned_end = excluded.planned_end`,
			e.ID, e.Device, z.Zone, z.ZoneID, z.ZoneName, z.At.UnixMilli(), z.PlannedEnd.UnixMilli())
		if err != nil {
			return fmt.Errorf("storing the zone's start: %w", err)
		}
	}

	if st := e.Status; st != nil {
		_, err := tx.ExecContext(ctx, `
INSERT INTO controller_status (event_id, device_id, state, at, rssi)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (event_id) DO UPDATE SET
    device_id = excluded.device_id, state = excluded.state, at = excluded.at, rssi = excluded.rssi`,
			e.ID, e.Device, string(st.State), st.At.UnixMilli(), st.RSSI)
		if err != nil {
			return fmt.Errorf("storing the controller's status: %w", err)
		}
	}

	return nil
}

// gallons is a run's volume for its column: NULL when it was not measured.
func gallons(r *wateringbus.Run) any {
	if !r.Measured {
		return nil
	}

	return r.Gallons
}

// UpsertDay keeps an imported day, replacing one kept before.
func (s *Store) UpsertDay(ctx context.Context, d wateringbus.StoredDay) error {
	start := d.Date.In(types.Garden)

	_, err := s.db.ExecContext(ctx, `
INSERT INTO watering_days (day, starts_at, ends_at, hours, gallons, reported_gallons, saved_hours, saved_gallons)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (day) DO UPDATE SET
    starts_at = excluded.starts_at, ends_at = excluded.ends_at, hours = excluded.hours,
    gallons = excluded.gallons, reported_gallons = excluded.reported_gallons,
    saved_hours = excluded.saved_hours, saved_gallons = excluded.saved_gallons`,
		start.Format(time.DateOnly), start.UnixMilli(), start.AddDate(0, 0, 1).UnixMilli(),
		d.Hours, d.Gallons, d.Reported, d.SavedHours, d.SavedGallons)
	if err != nil {
		return fmt.Errorf("storing the day's total: %w", err)
	}

	return nil
}

// Events is a page of stored events after the given id, in id order.
func (s *Store) Events(ctx context.Context, after string, limit int) ([]wateringbus.Stored, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT event_id, received_at, body FROM rachio_events
WHERE event_id > ? ORDER BY event_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("reading the stored events: %w", err)
	}
	defer rows.Close()

	var out []wateringbus.Stored

	for rows.Next() {
		var (
			st       wateringbus.Stored
			received int64
		)

		if err := rows.Scan(&st.ID, &received, &st.Body); err != nil {
			return nil, fmt.Errorf("reading a stored event: %w", err)
		}

		st.ReceivedAt = time.UnixMilli(received).UTC()
		out = append(out, st)
	}

	return out, rows.Err()
}

// Usage is every run that overlaps [from, to).
func (s *Store) Usage(ctx context.Context, from, to time.Time) ([]wateringbus.Usage, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT started_at, ended_at, gallons FROM watering_runs
WHERE ended_at >= ? AND started_at < ? AND gallons IS NOT NULL
UNION ALL
SELECT starts_at, ends_at, gallons FROM watering_days
WHERE ends_at > ? AND starts_at < ?`, from.UnixMilli(), to.UnixMilli(), from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("reading the water used: %w", err)
	}
	defer rows.Close()

	var out []wateringbus.Usage

	for rows.Next() {
		var start, end int64
		var u wateringbus.Usage

		if err := rows.Scan(&start, &end, &u.Gallons); err != nil {
			return nil, fmt.Errorf("reading the water used: %w", err)
		}

		u.From, u.To = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC()
		out = append(out, u)
	}

	return out, rows.Err()
}

// Runs is every run that ended in [from, to), latest first.
func (s *Store) Runs(ctx context.Context, from, to time.Time) ([]wateringbus.Run, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT event_id, device_id, zone_number, zone_id, zone_name, started_at, ended_at, gallons, ended, execution, flow_status
FROM watering_runs WHERE ended_at >= ? AND ended_at < ?
ORDER BY ended_at DESC, event_id`, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("reading the runs: %w", err)
	}
	defer rows.Close()

	var out []wateringbus.Run

	for rows.Next() {
		var (
			r          wateringbus.Run
			start, end int64
			ended      string
			volume     sql.NullFloat64
		)

		if err := rows.Scan(&r.EventID, &r.Device, &r.Zone, &r.ZoneID, &r.ZoneName, &start, &end,
			&volume, &ended, &r.Execution, &r.FlowStatus); err != nil {
			return nil, fmt.Errorf("reading a run: %w", err)
		}

		r.Start, r.End, r.Ended = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC(), wateringbus.Ending(ended)
		r.Gallons, r.Measured = volume.Float64, volume.Valid
		out = append(out, r)
	}

	return out, rows.Err()
}

// Total is the gallons of every run, and when the latest one ended.
func (s *Store) Total(ctx context.Context) (float64, time.Time, error) {
	var (
		gallons float64
		last    sql.NullInt64
	)

	err := s.db.QueryRowContext(ctx, `
SELECT (SELECT COALESCE(SUM(gallons), 0) FROM watering_runs) + (SELECT COALESCE(SUM(gallons), 0) FROM watering_days),
       (SELECT MAX(ended_at) FROM watering_runs)`).Scan(&gallons, &last)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("adding up the water: %w", err)
	}

	if !last.Valid {
		return gallons, time.Time{}, nil
	}

	return gallons, time.UnixMilli(last.Int64).UTC(), nil
}

// LatestStatus is the latest status change.
func (s *Store) LatestStatus(ctx context.Context) (wateringbus.Status, bool, error) {
	var (
		st    wateringbus.Status
		state string
		at    int64
	)

	err := s.db.QueryRowContext(ctx, `
SELECT event_id, device_id, state, at, rssi FROM controller_status
ORDER BY at DESC, event_id DESC LIMIT 1`).Scan(&st.EventID, &st.Device, &state, &at, &st.RSSI)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return wateringbus.Status{}, false, nil
	case err != nil:
		return wateringbus.Status{}, false, fmt.Errorf("reading the controller's status: %w", err)
	}

	st.State, st.At = wateringbus.State(state), time.UnixMilli(at).UTC()

	return st, true, nil
}

// LastEvent is when the latest event arrived, or zero when none has.
func (s *Store) LastEvent(ctx context.Context) (time.Time, error) {
	var last sql.NullInt64

	if err := s.db.QueryRowContext(ctx, `SELECT MAX(received_at) FROM rachio_events`).Scan(&last); err != nil {
		return time.Time{}, fmt.Errorf("reading when the controller last sent anything: %w", err)
	}

	if !last.Valid {
		return time.Time{}, nil
	}

	return time.UnixMilli(last.Int64).UTC(), nil
}

// Unmatched is the zone starts in [from, to) with no run of the same zone
// whose own start is within window of theirs.
func (s *Store) Unmatched(ctx context.Context, from, to time.Time, window time.Duration) ([]wateringbus.Start, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT z.event_id, z.zone_number, z.zone_id, z.zone_name, z.started_at, z.planned_end FROM zone_starts z
WHERE z.started_at >= ? AND z.started_at < ?
  AND NOT EXISTS (
    SELECT 1 FROM watering_runs r
    WHERE r.zone_number = z.zone_number AND r.started_at BETWEEN z.started_at - ? AND z.started_at + ?)
ORDER BY z.started_at`, from.UnixMilli(), to.UnixMilli(), window.Milliseconds(), window.Milliseconds())
	if err != nil {
		return nil, fmt.Errorf("reading the zones' starts: %w", err)
	}
	defer rows.Close()

	var out []wateringbus.Start

	for rows.Next() {
		var (
			st         wateringbus.Start
			start, end int64
		)

		if err := rows.Scan(&st.EventID, &st.Zone, &st.ZoneID, &st.ZoneName, &start, &end); err != nil {
			return nil, fmt.Errorf("reading a zone's start: %w", err)
		}

		st.At, st.PlannedEnd = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC()
		out = append(out, st)
	}

	return out, rows.Err()
}

// FirstHeardAfter is the earliest time after t at which an event shows the
// controller was heard from.
func (s *Store) FirstHeardAfter(ctx context.Context, t time.Time) (time.Time, bool, error) {
	var first sql.NullInt64

	err := s.db.QueryRowContext(ctx, `SELECT MIN(occurred_at) FROM rachio_events WHERE heard = 1 AND occurred_at > ?`,
		t.UnixMilli()).Scan(&first)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("reading when the controller was next heard from: %w", err)
	}

	if !first.Valid {
		return time.Time{}, false, nil
	}

	return time.UnixMilli(first.Int64).UTC(), true, nil
}

// PruneEvents removes the raw events that arrived before t.
func (s *Store) PruneEvents(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM rachio_events WHERE received_at < ?`, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("removing old controller events: %w", err)
	}

	return res.RowsAffected()
}
