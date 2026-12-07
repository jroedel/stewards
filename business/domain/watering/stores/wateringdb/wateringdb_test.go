package wateringdb_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/stores/wateringdb"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/foundation/sqldb"
)

func TestSchemaMatchesWhatTheStoreReads(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := sqldb.Init(t.Context(), db); err != nil {
		t.Fatal(err)
	}

	// Twice, as every startup does.
	for range 2 {
		if err := wateringdb.Init(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}

	if err := sqldb.CheckSchema(t.Context(), db, wateringdb.Expected); err != nil {
		t.Errorf("CheckSchema: %v", err)
	}

	// The CHECKs hold even for a caller that skips the rules.
	now := time.Date(2026, 7, 10, 5, 0, 0, 0, time.UTC)
	backwards := wateringbus.Event{
		ID: "e1", Device: "d", OccurredAt: now, Raw: []byte("{}"),
		Run: &wateringbus.Run{Start: now, End: now.Add(-time.Minute), Gallons: 1, Ended: wateringbus.Completed},
	}

	if _, err := wateringdb.NewStore(db).Record(t.Context(), wateringbus.FromHook, backwards, now); err == nil {
		t.Error("a run ending before it starts was stored")
	}

	// And the transaction took the event with it: no event is stored
	// without what was read from it.
	if events, err := wateringdb.NewStore(db).Events(t.Context(), "", 10); err != nil || len(events) != 0 {
		t.Errorf("Events = %d, %v after a refused run; want none", len(events), err)
	}
}
