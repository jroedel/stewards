package muxer_test

import (
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jroedel/stewards/app/sdk/muxer"
	"github.com/jroedel/stewards/business/domain/listing/listingbus"
	"github.com/jroedel/stewards/business/domain/listing/stores/listingdb"
	"github.com/jroedel/stewards/business/domain/photo/photobus"
	"github.com/jroedel/stewards/business/domain/photo/stores/photodb"
	"github.com/jroedel/stewards/business/domain/photo/stores/photofs"
	"github.com/jroedel/stewards/business/domain/place/placebus"
	"github.com/jroedel/stewards/business/domain/place/stores/placedb"
	"github.com/jroedel/stewards/business/domain/species/speciesbus"
	"github.com/jroedel/stewards/business/domain/species/stores/speciesdb"
	"github.com/jroedel/stewards/business/domain/user/stores/userdb"
	"github.com/jroedel/stewards/business/domain/user/userbus"
	"github.com/jroedel/stewards/business/domain/watering/stores/wateringdb"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/business/domain/workday/stores/workdaydb"
	"github.com/jroedel/stewards/business/domain/workday/workdaybus"
	"github.com/jroedel/stewards/foundation/sqldb"
)

// /healthz is what the deploy rolls a release back on, so both of its answers
// matter: 200 on a database that matches, and 503 on one that does not.
func TestHealthzChecksTheSchema(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "stewards.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := sqldb.Init(t.Context(), db); err != nil {
		t.Fatalf("Init: %v", err)
	}

	for name, tc := range map[string]struct {
		want sqldb.Expected
		code int
	}{
		"a matching schema": {sqldb.Infrastructure, http.StatusOK},

		// A binary that expects a table this database does not have: the
		// shape of a rollback onto a newer schema, seen from the other side.
		"a schema missing a table": {sqldb.Expected{"places": {"id"}}, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := muxer.New(muxer.Config{
				Log:      slog.New(slog.DiscardHandler),
				DB:       db,
				Expected: tc.want,
				Places:   placebus.NewBusiness(placedb.NewStore(db), nil, nil),
				Species:  speciesbus.NewBusiness(speciesdb.NewStore(db), nil, nil), Listings: listingbus.NewBusiness(listingdb.NewStore(db), nil, nil), Photos: photos(t, db),
				Users:    userbus.NewBusiness(slog.New(slog.DiscardHandler), userdb.NewStore(db), nil),
				Workdays: workdaybus.NewBusiness(workdaydb.NewStore(db), nil, nil),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

			if rec.Code != tc.code {
				t.Errorf("status %d, want %d", rec.Code, tc.code)
			}

			// The policy reaches every response, the health check included.
			if rec.Header().Get("Content-Security-Policy") == "" {
				t.Error("no Content-Security-Policy on /healthz")
			}
		})
	}
}

// photos is the photo rules over this test's database and a directory of its
// own.
func photos(t *testing.T, db *sql.DB) *photobus.Business {
	t.Helper()

	files, err := photofs.NewStore(filepath.Join(t.TempDir(), "photo-files"))
	if err != nil {
		t.Fatal(err)
	}

	return photobus.NewBusiness(photodb.NewStore(db), files, nil)
}

// The controller's webhook is posted by Rachio's cloud, with no Origin and
// no session, as JSON: it must reach the record through the site's whole
// stack of middleware, and must not exist at all until [rachio] is set.
func TestTheRachioHookIsMountedOnlyWhenConfigured(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "stewards.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	for _, init := range []func() error{
		func() error { return sqldb.Init(t.Context(), db) },
		func() error { return wateringdb.Init(t.Context(), db) },
	} {
		if err := init(); err != nil {
			t.Fatal(err)
		}
	}

	watering := wateringbus.NewBusiness(wateringdb.NewStore(db), nil, wateringbus.Config{Device: "d"}, nil)
	token := strings.Repeat("t", 40)
	event := `{"id":"e1","deviceId":"d","externalId":"stewards","type":"ZONE_STATUS","subType":"ZONE_COMPLETED",` +
		`"timestamp":"2026-07-10T10:59:23Z","zoneNumber":3,"duration":60,"flowVolume":5.5}`

	// In this order, on one database: what the first did not record, the
	// second does.
	for _, tc := range []struct {
		name    string
		hook    muxer.RachioHook
		mounted bool
		gallons float64
	}{
		{"not configured", muxer.RachioHook{}, false, 0},
		{"configured", muxer.RachioHook{Token: token, Tag: "stewards"}, true, 5.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := muxer.New(muxer.Config{
				Log:      slog.New(slog.DiscardHandler),
				DB:       db,
				Expected: sqldb.Infrastructure,
				Places:   placebus.NewBusiness(placedb.NewStore(db), nil, nil),
				Species:  speciesbus.NewBusiness(speciesdb.NewStore(db), nil, nil), Listings: listingbus.NewBusiness(listingdb.NewStore(db), nil, nil), Photos: photos(t, db),
				Users:    userbus.NewBusiness(slog.New(slog.DiscardHandler), userdb.NewStore(db), nil),
				Workdays: workdaybus.NewBusiness(workdaydb.NewStore(db), nil, nil),
				BaseURL:  "https://stewards.example.org",
				Watering: watering,
				Rachio:   tc.hook,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/hooks/rachio/"+token, strings.NewReader(event))
			req.Header.Set("Content-Type", "application/json")

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			// Not configured, the address falls to the pages' branch,
			// which refuses a JSON body before it looks for a route; only
			// the hook answers 204.
			if hooked := rec.Code == http.StatusNoContent; hooked != tc.mounted {
				t.Fatalf("status %d; the hook mounted = %v, want %v", rec.Code, hooked, tc.mounted)
			}

			if total, _, _ := watering.Total(t.Context()); total != tc.gallons {
				t.Errorf("Total = %v, want %v", total, tc.gallons)
			}
		})
	}
}
