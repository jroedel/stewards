package weatherdb_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/weather/stores/weatherdb"
	"github.com/jroedel/stewards/business/domain/weather/weatherbus"
	"github.com/jroedel/stewards/foundation/sqldb"
)

func TestSchemaAndAnUpsertThatCountsOnlyChanges(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := sqldb.Init(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := weatherdb.Init(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}

	if err := sqldb.CheckSchema(t.Context(), db, weatherdb.Expected); err != nil {
		t.Errorf("CheckSchema: %v", err)
	}

	store := weatherdb.NewStore(db)
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	eto, rain := 0.09, 0.0
	day := weatherbus.Day{Station: 73, Date: weatherbus.Date(2026, 12, 6), EToIn: &eto, RainIn: &rain}

	for i, tc := range []struct {
		change func()
		want   int
	}{
		{func() {}, 1},                   // new
		{func() {}, 0},                   // the same again
		{func() { rain = 0.01 }, 1},      // corrected
		{func() { day.RainIn = nil }, 1}, // emptied: nil, not zero
	} {
		tc.change()

		n, err := store.Upsert(t.Context(), []weatherbus.Day{day}, now)
		if err != nil || n != tc.want {
			t.Errorf("upsert %d: %d changed, %v; want %d", i+1, n, err, tc.want)
		}
	}

	days, err := store.Days(t.Context(), 73, weatherbus.Date(2026, 12, 1), weatherbus.Date(2026, 12, 8))
	if err != nil || len(days) != 1 {
		t.Fatalf("Days = %+v, %v", days, err)
	}

	if d := days[0]; d.EToIn == nil || *d.EToIn != 0.09 || d.RainIn != nil || !d.Date.Equal(day.Date) {
		t.Errorf("read back %+v", d)
	}
}

// The sheet's days come in under the station's: a day the station gave is
// never written over by an import, and an imported day the station gives
// later becomes the station's.
func TestAnImportNeverReplacesTheStationsDay(t *testing.T) {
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

	store := weatherdb.NewStore(db)
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	station, sheet, later := 0.09, 0.11, 0.10

	if _, err := store.Upsert(t.Context(), []weatherbus.Day{{Station: 73, Date: weatherbus.Date(2026, 12, 6), EToIn: &station}}, now); err != nil {
		t.Fatal(err)
	}

	n, err := store.Import(t.Context(), []weatherbus.Day{
		{Station: 73, Date: weatherbus.Date(2026, 12, 6), EToIn: &sheet},
		{Station: 73, Date: weatherbus.Date(2026, 6, 12), EToIn: &sheet},
	}, now)
	if err != nil || n != 1 {
		t.Fatalf("Import = %d, %v; want only the day the station has not given", n, err)
	}

	if _, err := store.Upsert(t.Context(), []weatherbus.Day{{Station: 73, Date: weatherbus.Date(2026, 6, 12), EToIn: &later}}, now); err != nil {
		t.Fatal(err)
	}

	days, _ := store.Days(t.Context(), 73, weatherbus.Date(2026, 6, 1), weatherbus.Date(2026, 12, 31))
	if len(days) != 2 || *days[0].EToIn != later || *days[1].EToIn != station {
		t.Errorf("days = %+v, want the station's figures on both", days)
	}

	if n, _ := store.Import(t.Context(), []weatherbus.Day{{Station: 73, Date: weatherbus.Date(2026, 6, 12), EToIn: &sheet}}, now); n != 0 {
		t.Error("an import replaced a day the station has since given")
	}
}
