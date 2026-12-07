package userdb_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/user/stores/userdb"
	"github.com/jroedel/stewards/business/domain/user/userbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/sqldb"
)

var now = time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC)

func open(t *testing.T) (*sql.DB, *userdb.Store) {
	t.Helper()

	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := sqldb.Init(t.Context(), db); err != nil {
		t.Fatalf("sqldb.Init: %v", err)
	}

	// Twice, because Init runs at every startup.
	for range 2 {
		if err := userdb.Init(t.Context(), db); err != nil {
			t.Fatalf("Init: %v", err)
		}
	}

	return db, userdb.NewStore(db)
}

func steward(t *testing.T, s *userdb.Store, addr string) userbus.User {
	t.Helper()

	email, err := types.ParseEmail(addr)
	if err != nil {
		t.Fatal(err)
	}

	u := userbus.User{
		ID: types.NewID(), Email: email, Name: "A Steward", Enabled: true,
		DayNotices: userbus.DayNotices{Lang: types.English}, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateUser(t.Context(), u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	return u
}

func token(u userbus.User, at time.Time) userbus.Token {
	return userbus.Token{ID: types.NewID(), UserID: u.ID, Hash: []byte("hash"), CreatedAt: at, ExpiresAt: at.Add(userbus.LinkLife)}
}

func TestSchemaMatchesWhatTheStoreReads(t *testing.T) {
	db, _ := open(t)

	if err := sqldb.CheckSchema(t.Context(), db, userdb.Expected); err != nil {
		t.Errorf("CheckSchema: %v", err)
	}
}

func TestAnAccountRoundTripsAndAnAddressIsTakenOnce(t *testing.T) {
	_, s := open(t)
	u := steward(t, s, "steward@example.org")

	got, err := s.UserByEmail(t.Context(), u.Email)
	if err != nil {
		t.Fatalf("UserByEmail: %v", err)
	}

	if got != u {
		t.Errorf("read back %+v, want %+v", got, u)
	}

	again := u
	again.ID = types.NewID()
	if err := s.CreateUser(t.Context(), again); !errors.Is(err, userbus.ErrEmailTaken) {
		t.Errorf("a second account on one address: %v, want ErrEmailTaken", err)
	}

	if _, err := s.UserByID(t.Context(), types.NewID()); !errors.Is(err, userbus.ErrNotFound) {
		t.Errorf("an unknown account: %v, want ErrNotFound", err)
	}
}

// The cap counts links that could still be used, and nothing else: a spent
// link and an expired one are not held against the steward.
func TestTheCapCountsOnlyLiveLinks(t *testing.T) {
	_, s := open(t)
	u := steward(t, s, "steward@example.org")

	made := func(at time.Time) (userbus.Token, bool) {
		t.Helper()

		tok := token(u, at)
		ok, err := s.CreateToken(t.Context(), tok, 2)
		if err != nil {
			t.Fatalf("CreateToken: %v", err)
		}

		return tok, ok
	}

	first, ok1 := made(now)
	_, ok2 := made(now)
	_, ok3 := made(now)

	if !ok1 || !ok2 || ok3 {
		t.Fatalf("made = %v, %v, %v; want the third refused", ok1, ok2, ok3)
	}

	if _, err := s.UseToken(t.Context(), first.ID, now); err != nil {
		t.Fatal(err)
	}

	if _, ok := made(now); !ok {
		t.Error("a spent link still counted against the cap")
	}

	if _, ok := made(now.Add(userbus.LinkLife)); !ok {
		t.Error("links that had expired still counted against the cap")
	}
}

// Two requests holding one link, at once. Exactly one may spend it.
func TestALinkIsSpentExactlyOnce(t *testing.T) {
	_, s := open(t)
	tok := token(steward(t, s, "steward@example.org"), now)

	if _, err := s.CreateToken(t.Context(), tok, 3); err != nil {
		t.Fatal(err)
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)

	for range 8 {
		wg.Go(func() {
			ok, err := s.UseToken(t.Context(), tok.ID, now)
			if err != nil {
				t.Error(err)
			}

			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if wins != 1 {
		t.Errorf("%d requests spent one link", wins)
	}

	got, err := s.TokenByID(t.Context(), tok.ID)
	if err != nil {
		t.Fatal(err)
	}

	if !got.UsedAt.Equal(now) {
		t.Errorf("used at %v, want %v", got.UsedAt, now)
	}
}

func TestTheBootstrapIsClaimedOnce(t *testing.T) {
	_, s := open(t)

	if spent, _ := s.BootstrapSpent(t.Context()); spent {
		t.Fatal("a fresh database says the bootstrap is spent")
	}

	first, err := s.ClaimBootstrap(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}

	second, err := s.ClaimBootstrap(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}

	if !first || second {
		t.Errorf("claims = %v, %v; want true then false", first, second)
	}

	if spent, _ := s.BootstrapSpent(t.Context()); !spent {
		t.Error("after a claim the bootstrap is not spent")
	}
}

func TestPruningKeepsWhatCanStillBeUsed(t *testing.T) {
	_, s := open(t)
	u := steward(t, s, "steward@example.org")

	old, live := token(u, now.Add(-time.Hour)), token(u, now)
	for _, tok := range []userbus.Token{old, live} {
		if _, err := s.CreateToken(t.Context(), tok, 3); err != nil {
			t.Fatal(err)
		}
	}

	session := userbus.Session{ID: types.NewID(), UserID: u.ID, Hash: []byte("h"), CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := s.CreateSession(t.Context(), session); err != nil {
		t.Fatal(err)
	}

	if err := s.PruneExpired(t.Context(), now); err != nil {
		t.Fatal(err)
	}

	if _, err := s.TokenByID(t.Context(), old.ID); !errors.Is(err, userbus.ErrNotFound) {
		t.Errorf("an expired link survived: %v", err)
	}

	if _, err := s.TokenByID(t.Context(), live.ID); err != nil {
		t.Errorf("a live link was pruned: %v", err)
	}

	if _, err := s.SessionByID(t.Context(), session.ID); err != nil {
		t.Errorf("a live session was pruned: %v", err)
	}

	if err := s.DeleteSession(t.Context(), session.ID); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteSession(t.Context(), session.ID); !errors.Is(err, userbus.ErrNotFound) {
		t.Errorf("deleting a session twice: %v, want ErrNotFound", err)
	}
}

func TestAnUpdateKeepsTheAddressAndEndingSessionsIsPerAccount(t *testing.T) {
	db, s := open(t)
	u := steward(t, s, "steward@example.org")
	other := steward(t, s, "other@example.org")

	for _, owner := range []userbus.User{u, u, other} {
		if err := s.CreateSession(t.Context(), userbus.Session{
			ID: types.NewID(), UserID: owner.ID, Hash: []byte("h"), CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}

	changed := u
	changed.Name, changed.Enabled, changed.UpdatedAt = "Renamed", false, now.Add(time.Minute)
	if err := s.UpdateUser(t.Context(), changed); err != nil {
		t.Fatal(err)
	}

	got, _ := s.UserByID(t.Context(), u.ID)
	if got.Name != "Renamed" || got.Enabled || got.Email != u.Email || !got.UpdatedAt.Equal(changed.UpdatedAt) {
		t.Errorf("after update: %+v", got)
	}

	if err := s.DeleteUserSessions(t.Context(), u.ID); err != nil {
		t.Fatal(err)
	}

	sessions := func(id types.ID) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE user_id = ?`, id.String()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if n := sessions(u.ID); n != 0 {
		t.Errorf("%d sessions left for the steward whose sessions were ended", n)
	}

	if n := sessions(other.ID); n != 1 {
		t.Errorf("another steward has %d sessions, want their 1 untouched", n)
	}

	if err := s.UpdateUser(t.Context(), userbus.User{ID: types.NewID()}); !errors.Is(err, userbus.ErrNotFound) {
		t.Errorf("updating nobody: %v, want ErrNotFound", err)
	}
}

// The account tables as they stood before api_keys had a client: what the
// server has now. Written out rather than derived from Init, so that changing
// Init cannot change what this test starts from.
const beforeClient = `
CREATE TABLE users (
    id          TEXT    PRIMARY KEY,
    email       TEXT    NOT NULL UNIQUE,
    name        TEXT    NOT NULL DEFAULT '',
    enabled     INTEGER NOT NULL,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE api_keys (
    id            TEXT    PRIMARY KEY,
    user_id       TEXT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name          TEXT    NOT NULL,
    hash          BLOB    NOT NULL,
    created_at    INTEGER NOT NULL,
    expires_at    INTEGER NOT NULL,
    last_used_at  INTEGER
) STRICT;

CREATE INDEX api_keys_user ON api_keys (user_id, expires_at);

INSERT INTO users (id, email, enabled, created_at, updated_at)
VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'steward@example.org', 1, 1, 1);

INSERT INTO api_keys (id, user_id, name, hash, created_at, expires_at)
VALUES ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'laptop', x'00', 1, 99999999999999);
`

func TestInitBringsTheKeysTableForward(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.ExecContext(t.Context(), beforeClient); err != nil {
		t.Fatal(err)
	}

	for range 2 { // and at the next startup
		if err := userdb.Init(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}

	if err := sqldb.CheckSchema(t.Context(), db, userdb.Expected); err != nil {
		t.Fatal(err)
	}

	id, _ := types.ParseID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	k, err := userdb.NewStore(db).APIKeyByID(t.Context(), id)
	if err != nil || k.Name != "laptop" || k.Client != "" || k.Kind != userbus.StewardKey {
		t.Errorf("the key from before is %+v, %v", k, err)
	}
}

// Two programs trading their codes at once: one claim each, and a code
// spent by one is spent for the other.
func TestAGrantIsSpentOnce(t *testing.T) {
	_, s := open(t)
	u := steward(t, s, "steward@example.org")

	g := userbus.Grant{
		ID: types.NewID(), UserID: u.ID, Hash: []byte("hash"),
		ClientID: "https://claude.ai/c", ClientName: "Claude", RedirectURI: "https://claude.ai/cb", Challenge: "x",
		CreatedAt: now, ExpiresAt: now.Add(userbus.GrantLife),
	}

	if made, err := s.CreateGrant(t.Context(), g, 5); err != nil || !made {
		t.Fatalf("CreateGrant: %v %v", made, err)
	}

	got, err := s.GrantByID(t.Context(), g.ID)
	if err != nil || got.ClientID != g.ClientID || got.RedirectURI != g.RedirectURI || !got.ExpiresAt.Equal(g.ExpiresAt) || !got.UsedAt.IsZero() {
		t.Fatalf("GrantByID: %+v %v", got, err)
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)

	for range 4 {
		wg.Go(func() {
			ok, err := s.UseGrant(t.Context(), g.ID, now)
			if err != nil {
				t.Error(err)
			}

			mu.Lock()
			defer mu.Unlock()

			if ok {
				wins++
			}
		})
	}
	wg.Wait()

	if wins != 1 {
		t.Errorf("%d claims of one code", wins)
	}

	if _, err := s.GrantByID(t.Context(), types.NewID()); !errors.Is(err, userbus.ErrNotFound) {
		t.Errorf("a missing grant: %v", err)
	}
}

// The users table as it stood before a steward could choose what they are
// told about the days: what the server has now. Written out, as beforeClient
// is, so that changing Init cannot change what this test starts from.
const beforeDayNotices = `
CREATE TABLE users (
    id          TEXT    PRIMARY KEY,
    email       TEXT    NOT NULL UNIQUE,
    name        TEXT    NOT NULL DEFAULT '',
    enabled     INTEGER NOT NULL,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;

INSERT INTO users (id, email, enabled, created_at, updated_at)
VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'steward@example.org', 1, 1, 1);
`

// An account from before is told nothing until its steward asks, and can
// then ask.
func TestInitBringsTheUsersTableForward(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.ExecContext(t.Context(), beforeDayNotices); err != nil {
		t.Fatal(err)
	}

	for range 2 { // and at the next startup
		if err := userdb.Init(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}

	if err := sqldb.CheckSchema(t.Context(), db, userdb.Expected); err != nil {
		t.Fatal(err)
	}

	s := userdb.NewStore(db)
	id, _ := types.ParseID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	u, err := s.UserByID(t.Context(), id)
	if err != nil || !u.Enabled || u.DayNotices != (userbus.DayNotices{SignUps: userbus.SignUpsOff, Lang: types.English}) {
		t.Fatalf("the steward from before is %+v, %v", u, err)
	}

	if err := s.SetDayNotices(t.Context(), id, userbus.DayNotices{SignUps: userbus.SignUpsEach, Lang: types.Spanish}, now); err != nil {
		t.Fatal(err)
	}

	if u, _ := s.UserByID(t.Context(), id); u.DayNotices.SignUps != userbus.SignUpsEach || u.DayNotices.Lang != types.Spanish {
		t.Errorf("after choosing: %+v", u.DayNotices)
	}
}

// Setting the choice touches nothing else: a steward turned off at the same
// moment stays off.
func TestChoosingTheNotesChangesNothingElse(t *testing.T) {
	_, s := open(t)
	u := steward(t, s, "steward@example.org")

	u.Enabled = false
	if err := s.UpdateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}

	if err := s.SetDayNotices(t.Context(), u.ID, userbus.DayNotices{SignUps: userbus.SignUpsEach, Lang: types.English}, now); err != nil {
		t.Fatal(err)
	}

	got, err := s.UserByID(t.Context(), u.ID)
	if err != nil || got.Enabled || got.Name != "A Steward" || got.DayNotices.SignUps != userbus.SignUpsEach {
		t.Errorf("after choosing: %+v, %v", got, err)
	}

	if err := s.SetDayNotices(t.Context(), types.NewID(), userbus.DayNotices{}, now); !errors.Is(err, userbus.ErrNotFound) {
		t.Errorf("choosing for nobody: %v, want ErrNotFound", err)
	}
}

// The users table as #101 left it on the server: the sign-up choice, and no
// evening list yet.
const beforeEvening = `
CREATE TABLE users (
    id          TEXT    PRIMARY KEY,
    email       TEXT    NOT NULL UNIQUE,
    name        TEXT    NOT NULL DEFAULT '',
    enabled     INTEGER NOT NULL,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    signups     TEXT    NOT NULL DEFAULT '',
    notice_lang TEXT    NOT NULL DEFAULT 'en'
) STRICT;

INSERT INTO users (id, email, enabled, created_at, updated_at, signups, notice_lang)
VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'steward@example.org', 1, 1, 1, 'daily', 'es');
`

// A steward who chose before the evening list existed keeps their choice,
// has no evening list, and can ask for one.
func TestInitBringsTheEveningListForward(t *testing.T) {
	db, err := sqldb.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.ExecContext(t.Context(), beforeEvening); err != nil {
		t.Fatal(err)
	}

	for range 2 { // and at the next startup
		if err := userdb.Init(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}

	if err := sqldb.CheckSchema(t.Context(), db, userdb.Expected); err != nil {
		t.Fatal(err)
	}

	s := userdb.NewStore(db)
	id, _ := types.ParseID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	u, err := s.UserByID(t.Context(), id)
	if err != nil || u.DayNotices != (userbus.DayNotices{SignUps: userbus.SignUpsDaily, Lang: types.Spanish}) {
		t.Fatalf("the steward from before is %+v, %v", u, err)
	}

	if err := s.SetDayNotices(t.Context(), id, userbus.DayNotices{SignUps: userbus.SignUpsDaily, Evening: true, Lang: types.Spanish}, now); err != nil {
		t.Fatal(err)
	}

	if u, _ := s.UserByID(t.Context(), id); !u.DayNotices.Evening || u.DayNotices.SignUps != userbus.SignUpsDaily {
		t.Errorf("after asking: %+v", u.DayNotices)
	}
}
