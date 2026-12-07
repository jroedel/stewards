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
