// Package weatherdb stores the weather station's days and the record of
// attempts to read it.
package weatherdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/sqldb"
)

// Store is the SQLite implementation of weatherbus.Storer.
type Store struct {
	db *sql.DB
}

// NewStore constructs one.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

var _ weatherbus.Storer = (*Store)(nil)

// values is the day's readings, in column order: the one list the CREATE,
// the upsert and the read are all written from, so a reading added later is
// added in one place.
var values = []string{
	"eto_in", "max_temp_f", "min_temp_f", "min_rh_pct", "solar_mj_m2", "rain_in",
	"wind_4am_mph", "wind_4pm_mph", "battery_v",
	"avg_temp_f", "dew_point_f", "max_dew_f", "min_dew_f", "wind_run_mi", "soil_temp_f",
}

func readings(d *weatherbus.Day) []**float64 {
	return []**float64{
		&d.EToIn, &d.MaxTempF, &d.MinTempF, &d.MinRHPct, &d.SolarMJM2, &d.RainIn,
		&d.Wind4amMPH, &d.Wind4pmMPH, &d.BatteryV,
		&d.AvgTempF, &d.DewPointF, &d.MaxDewF, &d.MinDewF, &d.WindRunMi, &d.SoilTempF,
	}
}

// Expected is what CheckSchema verifies at startup and on every /healthz.
var Expected = sqldb.Expected{
	"et_days":    append([]string{"station", "day", "source", "first_at", "changed_at"}, values...),
	"et_fetches": {"at", "seen", "changed", "error"},
}

// Init creates the tables. Idempotent, run at every startup.
//
// A day is TEXT, YYYY-MM-DD on the garden's clock, rather than a timestamp:
// a weather day is a calendar day where the station is, and as a midnight in
// milliseconds it would move an hour twice a year. Its readings are nullable
// REALs, because the station leaves cells empty and empty is not zero.
// source says where the day came from -- the station, or the Google Sheet
// that kept the record before this app -- so that an import never writes
// over a day the station gave.
func Init(ctx context.Context, db *sql.DB) error {
	cols := make([]string, len(values))
	for i, v := range values {
		cols[i] = fmt.Sprintf("    %-12s REAL,", v)
	}

	schema := `
CREATE TABLE IF NOT EXISTS et_days (
    station     INTEGER NOT NULL,
    day         TEXT    NOT NULL CHECK (day GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    source      TEXT    NOT NULL CHECK (source IN ('texaset', 'sheet')),
` + strings.Join(cols, "\n") + `
    first_at    INTEGER NOT NULL,
    changed_at  INTEGER NOT NULL,

    PRIMARY KEY (station, day)
) STRICT;

CREATE TABLE IF NOT EXISTS et_fetches (
    at          INTEGER NOT NULL,
    seen        INTEGER NOT NULL,
    changed     INTEGER NOT NULL,
    error       TEXT    NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX IF NOT EXISTS et_fetches_at ON et_fetches (at);
`

	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("creating the weather tables: %w", err)
	}

	return nil
}

// upsert is the statement for one day: insert it, or replace a stored day
// whose readings differ. The WHERE on the update is what makes RowsAffected
// count a change: a day fetched again unchanged is not written, and its
// changed_at stays when it last changed.
var upsert = upsertFrom("texaset")

// imported is the statement for a day from the sheet: as upsert, but a day
// the station gave is left alone. In the one statement, so whether it is
// the station's is never read first and written after.
var imported = upsertFrom("sheet")

func upsertFrom(source string) string {
	set := make([]string, len(values))
	differ := make([]string, len(values))

	for i, v := range values {
		set[i] = v + " = excluded." + v
		differ[i] = "et_days." + v + " IS NOT excluded." + v
	}

	where := "et_days.source IS NOT 'texaset' OR " + strings.Join(differ, " OR ")
	if source == "sheet" {
		where = "et_days.source = 'sheet' AND (" + strings.Join(differ, " OR ") + ")"
	}

	return `
INSERT INTO et_days (station, day, source, ` + strings.Join(values, ", ") + `, first_at, changed_at)
VALUES (?, ?, '` + source + `', ` + strings.Repeat("?, ", len(values)) + `?, ?)
ON CONFLICT (station, day) DO UPDATE SET
    source = '` + source + `', ` + strings.Join(set, ", ") + `, changed_at = excluded.changed_at
WHERE ` + where
}

// Upsert stores fetched days in one transaction.
func (s *Store) Upsert(ctx context.Context, days []weatherbus.Day, at time.Time) (int, error) {
	return s.write(ctx, upsert, days, at)
}

// Import stores the sheet's days in one transaction, never over the
// station's.
func (s *Store) Import(ctx context.Context, days []weatherbus.Day, at time.Time) (int, error) {
	return s.write(ctx, imported, days, at)
}

func (s *Store) write(ctx context.Context, statement string, days []weatherbus.Day, at time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting to store the weather: %w", err)
	}
	defer tx.Rollback()

	changed := 0

	for _, d := range days {
		args := []any{d.Station, d.Date.In(types.Garden).Format(time.DateOnly)}
		for _, r := range readings(&d) {
			args = append(args, nullable(*r))
		}

		args = append(args, at.UnixMilli(), at.UnixMilli())

		res, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return 0, fmt.Errorf("storing the weather for %s: %w", d.Date.Format(time.DateOnly), err)
		}

		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("storing the weather: %w", err)
		}

		changed += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("storing the weather: %w", err)
	}

	return changed, nil
}

func nullable(v *float64) any {
	if v == nil {
		return nil
	}

	return *v
}

// Days is a station's days in [from, to), oldest first.
func (s *Store) Days(ctx context.Context, station int, from, to time.Time) ([]weatherbus.Day, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT day, `+strings.Join(values, ", ")+` FROM et_days
WHERE station = ? AND day >= ? AND day < ? ORDER BY day`,
		station, from.In(types.Garden).Format(time.DateOnly), to.In(types.Garden).Format(time.DateOnly))
	if err != nil {
		return nil, fmt.Errorf("reading the weather: %w", err)
	}
	defer rows.Close()

	var out []weatherbus.Day

	for rows.Next() {
		var (
			day  string
			nums = make([]sql.NullFloat64, len(values))
			dest = []any{&day}
		)

		for i := range nums {
			dest = append(dest, &nums[i])
		}

		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("reading a day's weather: %w", err)
		}

		date, err := time.ParseInLocation(time.DateOnly, day, types.Garden)
		if err != nil {
			return nil, fmt.Errorf("reading a day's weather: %w", err)
		}

		d := weatherbus.Day{Station: station, Date: date}
		for i, r := range readings(&d) {
			if nums[i].Valid {
				v := nums[i].Float64
				*r = &v
			}
		}

		out = append(out, d)
	}

	return out, rows.Err()
}

// Newest is the latest day stored for a station.
func (s *Store) Newest(ctx context.Context, station int) (time.Time, bool, error) {
	var day sql.NullString

	if err := s.db.QueryRowContext(ctx, `SELECT MAX(day) FROM et_days WHERE station = ?`, station).Scan(&day); err != nil {
		return time.Time{}, false, fmt.Errorf("reading the newest weather: %w", err)
	}

	if !day.Valid {
		return time.Time{}, false, nil
	}

	t, err := time.ParseInLocation(time.DateOnly, day.String, types.Garden)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("reading the newest weather: %w", err)
	}

	return t, true, nil
}

// RecordFetch keeps an attempt.
func (s *Store) RecordFetch(ctx context.Context, f weatherbus.Fetch) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO et_fetches (at, seen, changed, error) VALUES (?, ?, ?, ?)`,
		f.At.UnixMilli(), f.Seen, f.Changed, f.Error)
	if err != nil {
		return fmt.Errorf("recording the weather fetch: %w", err)
	}

	return nil
}

// LastFetch is the latest attempt.
func (s *Store) LastFetch(ctx context.Context) (weatherbus.Fetch, bool, error) {
	var (
		f  weatherbus.Fetch
		at int64
	)

	err := s.db.QueryRowContext(ctx, `SELECT at, seen, changed, error FROM et_fetches ORDER BY at DESC LIMIT 1`).
		Scan(&at, &f.Seen, &f.Changed, &f.Error)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return weatherbus.Fetch{}, false, nil
	case err != nil:
		return weatherbus.Fetch{}, false, fmt.Errorf("reading the last weather fetch: %w", err)
	}

	f.At = time.UnixMilli(at).UTC()

	return f, true, nil
}

// PruneFetches removes the attempts made before t.
func (s *Store) PruneFetches(ctx context.Context, before time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM et_fetches WHERE at < ?`, before.UnixMilli()); err != nil {
		return fmt.Errorf("removing old weather fetches: %w", err)
	}

	return nil
}
