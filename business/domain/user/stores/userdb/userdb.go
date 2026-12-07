// Package userdb stores stewards' accounts, sign-in links and sessions in
// SQLite.
//
// Times are Unix milliseconds in INTEGER columns, NULL for the zero time. No
// CHECK constraints, as in placedb: a CHECK removed later stays on every
// database that already exists.
//
// # The claims
//
// CreateToken, UseToken, CreateGrant, UseGrant and ClaimBootstrap are each
// one statement that only matches while the claim is open, and each reports
// whether it was the one that matched. That is userbus.Storer's contract and the reason none of them
// reads the row first.
package userdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jroedel/stewards/business/domain/user/userbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/sqldb"
)

// Store is the SQLite implementation of userbus.Storer.
type Store struct {
	db *sql.DB
}

// NewStore constructs one.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

var _ userbus.Storer = (*Store)(nil)

// Expected is what CheckSchema verifies at startup and on every /healthz.
var Expected = sqldb.Expected{
	"users":         {"id", "email", "name", "enabled", "created_at", "updated_at", "signups", "notice_lang", "evening"},
	"signin_tokens": {"id", "user_id", "hash", "created_at", "expires_at", "used_at"},
	"sessions":      {"id", "user_id", "hash", "created_at", "expires_at"},
	"bootstrap":     {"id", "claimed_at"},
	"api_keys":      {"id", "user_id", "name", "hash", "created_at", "expires_at", "last_used_at", "client", "kind"},
	"oauth_grants":  {"id", "user_id", "hash", "client_id", "client_name", "redirect_uri", "challenge", "created_at", "expires_at", "used_at"},
}

// Init creates the tables. Idempotent, and run at every startup.
func Init(ctx context.Context, db *sql.DB) error {
	const schema = `
CREATE TABLE IF NOT EXISTS users (
    id          TEXT    PRIMARY KEY,

    -- Case-sensitive UNIQUE, which is right: types.Email folds case before
    -- an address reaches this layer, so any address has one spelling.
    email       TEXT    NOT NULL UNIQUE,
    name        TEXT    NOT NULL DEFAULT '',
    enabled     INTEGER NOT NULL,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS signin_tokens (
    id          TEXT    PRIMARY KEY,
    user_id     TEXT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    hash        BLOB    NOT NULL,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL,
    used_at     INTEGER
) STRICT;

CREATE INDEX IF NOT EXISTS signin_tokens_user ON signin_tokens (user_id, expires_at);

CREATE TABLE IF NOT EXISTS sessions (
    id          TEXT    PRIMARY KEY,
    user_id     TEXT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    hash        BLOB    NOT NULL,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS sessions_user ON sessions (user_id);
CREATE INDEX IF NOT EXISTS sessions_expires_at ON sessions (expires_at);

-- At most one row, ever, with id 1: claiming the bootstrap is an insert that
-- conflicts on the primary key the second time, which is one statement with
-- no race. mass-intentions pins the id with a CHECK; here the store is the
-- only writer and always writes 1, and there is no CHECK to be stuck with.
CREATE TABLE IF NOT EXISTS bootstrap (
    id          INTEGER PRIMARY KEY,
    claimed_at  INTEGER NOT NULL
) STRICT;

-- A program acting as a steward; see userbus/apikey.go. A table of its own
-- rather than a kind of session, because a key has a name and a last use,
-- and is listed and revoked by its owner, none of which a session is.
CREATE TABLE IF NOT EXISTS api_keys (
    id            TEXT    PRIMARY KEY,
    user_id       TEXT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name          TEXT    NOT NULL,
    hash          BLOB    NOT NULL,
    created_at    INTEGER NOT NULL,
    expires_at    INTEGER NOT NULL,
    last_used_at  INTEGER
) STRICT;

CREATE INDEX IF NOT EXISTS api_keys_user ON api_keys (user_id, expires_at);

-- The code a steward's agreeing hands to a program signing in through OAuth
-- (userbus/oauth.go), traded once for a key. It is a sign-in link in all but
-- who carries it, and is kept the same way: the hash, never the secret, and
-- used_at as the claim.
CREATE TABLE IF NOT EXISTS oauth_grants (
    id            TEXT    PRIMARY KEY,
    user_id       TEXT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    hash          BLOB    NOT NULL,
    client_id     TEXT    NOT NULL,
    client_name   TEXT    NOT NULL,
    redirect_uri  TEXT    NOT NULL,
    challenge     TEXT    NOT NULL,
    created_at    INTEGER NOT NULL,
    expires_at    INTEGER NOT NULL,
    used_at       INTEGER
) STRICT;

CREATE INDEX IF NOT EXISTS oauth_grants_user ON oauth_grants (user_id, expires_at);
`

	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("creating the account tables: %w", err)
	}

	// Which program a key was given to through OAuth, as its client_id; ''
	// for one a steward made on the keys screen. Here and not in the CREATE
	// above: api_keys predates it on the server.
	if err := sqldb.AddColumn(ctx, db, "api_keys", "client", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}

	// What a key may do (userbus.KeyKind): every key on the server before
	// this column was a steward's, which is what the default makes it. No
	// CHECK, because one cannot be added to a column of a table that
	// exists without rebuilding it; userbus refuses a kind it does not know.
	if err := sqldb.AddColumn(ctx, db, "api_keys", "kind", "TEXT NOT NULL DEFAULT 'steward'"); err != nil {
		return err
	}

	// What a steward is told about people signing up for a stewardship day
	// (userbus/daynotices.go): '' for nothing, which is where every account
	// on the server starts. notice_lang is the language those notes are
	// written in. Here for the same reason as client: users predates them.
	if err := sqldb.AddColumn(ctx, db, "users", "signups", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}

	if err := sqldb.AddColumn(ctx, db, "users", "notice_lang", "TEXT NOT NULL DEFAULT 'en'"); err != nil {
		return err
	}

	// Whether they want the list the evening before each day; 0, no, for
	// every account the column arrives on.
	if err := sqldb.AddColumn(ctx, db, "users", "evening", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}

	return nil
}

// ------------------------------------------------------------------ users

const userColumns = `id, email, name, enabled, created_at, updated_at, signups, notice_lang, evening`

// CreateUser inserts an account. The UNIQUE on email is the check for a
// taken address; see userbus.Business.Create.
func (s *Store) CreateUser(ctx context.Context, u userbus.User) error {
	const q = `INSERT INTO users (` + userColumns + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := s.db.ExecContext(ctx, q,
		u.ID.String(), u.Email.String(), u.Name, boolOf(u.Enabled), ms(u.CreatedAt), ms(u.UpdatedAt),
		string(u.DayNotices.SignUps), string(u.DayNotices.Lang), boolOf(u.DayNotices.Evening))

	switch {
	case sqldb.IsUniqueViolation(err):
		return userbus.ErrEmailTaken
	case err != nil:
		return fmt.Errorf("inserting the steward: %w", err)
	}

	return nil
}

// UpdateUser saves the fields a steward can change about an account: its
// name and whether it may sign in. The address is fixed; it is the credential.
func (s *Store) UpdateUser(ctx context.Context, u userbus.User) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET name = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		u.Name, boolOf(u.Enabled), ms(u.UpdatedAt), u.ID.String())
	if err != nil {
		return fmt.Errorf("updating the steward: %w", err)
	}

	switch ok, err := affected(res); {
	case err != nil:
		return err
	case !ok:
		return userbus.ErrNotFound
	}

	return nil
}

// SetDayNotices sets what a steward is told about the days, and touches no
// other column but updated_at; see userbus.Business.SetDayNotices.
func (s *Store) SetDayNotices(ctx context.Context, id types.ID, n userbus.DayNotices, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET signups = ?, notice_lang = ?, evening = ?, updated_at = ? WHERE id = ?`,
		string(n.SignUps), string(n.Lang), boolOf(n.Evening), ms(at), id.String())
	if err != nil {
		return fmt.Errorf("updating what the steward is told: %w", err)
	}

	switch ok, err := affected(res); {
	case err != nil:
		return err
	case !ok:
		return userbus.ErrNotFound
	}

	return nil
}

// UserByID finds an account by identifier.
func (s *Store) UserByID(ctx context.Context, id types.ID) (userbus.User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id.String()))
}

// UserByEmail finds an account by address.
func (s *Store) UserByEmail(ctx context.Context, email types.Email) (userbus.User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE email = ?`, email.String()))
}

// Users is every account, oldest first.
func (s *Store) Users(ctx context.Context) ([]userbus.User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+` FROM users ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("reading the stewards: %w", err)
	}
	defer rows.Close()

	var out []userbus.User

	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, u)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the stewards: %w", err)
	}

	return out, nil
}

type scanner interface{ Scan(dest ...any) error }

func scanUser(row scanner) (userbus.User, error) {
	var (
		u                 userbus.User
		id, email         string
		enabled           int64
		created, modified int64
		signups, lang     string
		evening           int64
	)

	err := row.Scan(&id, &email, &u.Name, &enabled, &created, &modified, &signups, &lang, &evening)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return userbus.User{}, userbus.ErrNotFound
	case err != nil:
		return userbus.User{}, fmt.Errorf("reading a steward: %w", err)
	}

	if u.ID, err = types.ParseID(id); err != nil {
		return userbus.User{}, fmt.Errorf("a stored steward has a bad identifier: %w", err)
	}

	if u.Email, err = types.ParseEmail(email); err != nil {
		return userbus.User{}, fmt.Errorf("a stored steward has a bad address: %w", err)
	}

	// A value this build does not know -- one a newer release wrote, before
	// a rollback -- reads as off rather than as an error: an account that
	// cannot be read cannot sign in, and a note not sent is the lesser harm.
	u.DayNotices.SignUps, _ = userbus.ParseSignUps(signups)

	if u.DayNotices.Lang, err = types.ParseLang(lang); err != nil {
		u.DayNotices.Lang = types.English
	}

	u.DayNotices.Evening = evening != 0
	u.Enabled = enabled != 0
	u.CreatedAt = timeOf(created)
	u.UpdatedAt = timeOf(modified)

	return u, nil
}

// ------------------------------------------------------------------ links

// CreateToken records a link unless the account already has limit live ones.
//
// The count and the insert are one statement, INSERT … SELECT … WHERE, so two
// requests at once cannot both see two live links and both make a third.
// "Live" is unused and unexpired as of the new link's creation time.
func (s *Store) CreateToken(ctx context.Context, t userbus.Token, limit int) (bool, error) {
	const q = `
INSERT INTO signin_tokens (id, user_id, hash, created_at, expires_at)
SELECT ?, ?, ?, ?, ?
WHERE (SELECT count(*) FROM signin_tokens
       WHERE user_id = ? AND used_at IS NULL AND expires_at > ?) < ?`

	res, err := s.db.ExecContext(ctx, q,
		t.ID.String(), t.UserID.String(), t.Hash, ms(t.CreatedAt), ms(t.ExpiresAt),
		t.UserID.String(), ms(t.CreatedAt), limit)
	if err != nil {
		return false, fmt.Errorf("inserting the sign-in link: %w", err)
	}

	return affected(res)
}

// TokenByID finds a link by identifier.
func (s *Store) TokenByID(ctx context.Context, id types.ID) (userbus.Token, error) {
	const q = `SELECT id, user_id, hash, created_at, expires_at, used_at FROM signin_tokens WHERE id = ?`

	var (
		t                userbus.Token
		rawID, rawUser   string
		created, expires int64
		used             sql.NullInt64
	)

	err := s.db.QueryRowContext(ctx, q, id.String()).Scan(&rawID, &rawUser, &t.Hash, &created, &expires, &used)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return userbus.Token{}, userbus.ErrNotFound
	case err != nil:
		return userbus.Token{}, fmt.Errorf("reading the sign-in link: %w", err)
	}

	if t.ID, err = types.ParseID(rawID); err != nil {
		return userbus.Token{}, fmt.Errorf("a stored sign-in link has a bad identifier: %w", err)
	}

	if t.UserID, err = types.ParseID(rawUser); err != nil {
		return userbus.Token{}, fmt.Errorf("a stored sign-in link names a bad account: %w", err)
	}

	t.CreatedAt = timeOf(created)
	t.ExpiresAt = timeOf(expires)
	t.UsedAt = timeOfNull(used)

	return t, nil
}

// UseToken spends a link, reporting whether this call was the one that spent
// it. `used_at IS NULL` is what makes it a claim rather than a write.
func (s *Store) UseToken(ctx context.Context, id types.ID, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE signin_tokens SET used_at = ? WHERE id = ? AND used_at IS NULL`, ms(at), id.String())
	if err != nil {
		return false, fmt.Errorf("spending the sign-in link: %w", err)
	}

	return affected(res)
}

// ------------------------------------------------------------------ sessions

// CreateSession records a signed-in browser.
func (s *Store) CreateSession(ctx context.Context, se userbus.Session) error {
	const q = `INSERT INTO sessions (id, user_id, hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`

	if _, err := s.db.ExecContext(ctx, q,
		se.ID.String(), se.UserID.String(), se.Hash, ms(se.CreatedAt), ms(se.ExpiresAt)); err != nil {
		return fmt.Errorf("inserting the session: %w", err)
	}

	return nil
}

// SessionByID finds a session by identifier.
func (s *Store) SessionByID(ctx context.Context, id types.ID) (userbus.Session, error) {
	const q = `SELECT id, user_id, hash, created_at, expires_at FROM sessions WHERE id = ?`

	var (
		se               userbus.Session
		rawID, rawUser   string
		created, expires int64
	)

	err := s.db.QueryRowContext(ctx, q, id.String()).Scan(&rawID, &rawUser, &se.Hash, &created, &expires)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return userbus.Session{}, userbus.ErrNotFound
	case err != nil:
		return userbus.Session{}, fmt.Errorf("reading the session: %w", err)
	}

	if se.ID, err = types.ParseID(rawID); err != nil {
		return userbus.Session{}, fmt.Errorf("a stored session has a bad identifier: %w", err)
	}

	if se.UserID, err = types.ParseID(rawUser); err != nil {
		return userbus.Session{}, fmt.Errorf("a stored session names a bad account: %w", err)
	}

	se.CreatedAt = timeOf(created)
	se.ExpiresAt = timeOf(expires)

	return se, nil
}

// DeleteSession ends a session.
func (s *Store) DeleteSession(ctx context.Context, id types.ID) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id.String())
	if err != nil {
		return fmt.Errorf("deleting the session: %w", err)
	}

	switch ok, err := affected(res); {
	case err != nil:
		return err
	case !ok:
		return userbus.ErrNotFound
	}

	return nil
}

// DeleteUserSessions ends every session an account has.
func (s *Store) DeleteUserSessions(ctx context.Context, userID types.ID) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID.String()); err != nil {
		return fmt.Errorf("deleting the steward's sessions: %w", err)
	}

	return nil
}

// ------------------------------------------------------------------ API keys

// CreateAPIKey records a key unless the steward already has limit live ones:
// the count and the insert in one statement, as for links.
func (s *Store) CreateAPIKey(ctx context.Context, k userbus.APIKey, limit int) (bool, error) {
	const q = `
INSERT INTO api_keys (id, user_id, name, hash, created_at, expires_at, kind)
SELECT ?, ?, ?, ?, ?, ?, ?
WHERE (SELECT count(*) FROM api_keys WHERE user_id = ? AND expires_at > ?) < ?`

	res, err := s.db.ExecContext(ctx, q,
		k.ID.String(), k.UserID.String(), k.Name, k.Hash, ms(k.CreatedAt), ms(k.ExpiresAt), kindOf(k),
		k.UserID.String(), ms(k.CreatedAt), limit)
	if err != nil {
		return false, fmt.Errorf("inserting the API key: %w", err)
	}

	return affected(res)
}

// ReplaceAPIKey records a key given to a program through OAuth, removing any
// key the steward gave the same program before, and keeps the limit as
// CreateAPIKey does. In one transaction, so that a refusal at the limit
// leaves the old key where it was: a steward who cannot connect again must
// not also lose the connection they had.
func (s *Store) ReplaceAPIKey(ctx context.Context, k userbus.APIKey, limit int) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("starting to replace the API key: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE user_id = ? AND client = ?`, k.UserID.String(), k.Client); err != nil {
		return false, fmt.Errorf("removing the earlier API key: %w", err)
	}

	const q = `
INSERT INTO api_keys (id, user_id, name, hash, created_at, expires_at, client, kind)
SELECT ?, ?, ?, ?, ?, ?, ?, ?
WHERE (SELECT count(*) FROM api_keys WHERE user_id = ? AND expires_at > ?) < ?`

	res, err := tx.ExecContext(ctx, q,
		k.ID.String(), k.UserID.String(), k.Name, k.Hash, ms(k.CreatedAt), ms(k.ExpiresAt), k.Client, kindOf(k),
		k.UserID.String(), ms(k.CreatedAt), limit)
	if err != nil {
		return false, fmt.Errorf("inserting the API key: %w", err)
	}

	made, err := affected(res)
	if err != nil || !made {
		return false, err
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("replacing the API key: %w", err)
	}

	return true, nil
}

const apiKeyColumns = `id, user_id, name, hash, created_at, expires_at, last_used_at, client, kind`

// kindOf is the kind to store: a key made without one, as OAuth makes them,
// is a steward's.
func kindOf(k userbus.APIKey) string {
	if k.Kind == "" {
		return string(userbus.StewardKey)
	}

	return string(k.Kind)
}

// APIKeyByID finds a key by identifier.
func (s *Store) APIKeyByID(ctx context.Context, id types.ID) (userbus.APIKey, error) {
	k, err := scanAPIKey(s.db.QueryRowContext(ctx, `SELECT `+apiKeyColumns+` FROM api_keys WHERE id = ?`, id.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return userbus.APIKey{}, userbus.ErrNotFound
	}

	return k, err
}

// APIKeys is a steward's unexpired keys, newest first.
func (s *Store) APIKeys(ctx context.Context, userID types.ID, now time.Time) ([]userbus.APIKey, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+apiKeyColumns+` FROM api_keys WHERE user_id = ? AND expires_at > ? ORDER BY created_at DESC, id`,
		userID.String(), ms(now))
	if err != nil {
		return nil, fmt.Errorf("listing API keys: %w", err)
	}
	defer rows.Close()

	var keys []userbus.APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing API keys: %w", err)
	}

	return keys, nil
}

// DeleteAPIKey removes a key, only if it is the steward's own.
func (s *Store) DeleteAPIKey(ctx context.Context, userID, id types.ID) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ? AND user_id = ?`, id.String(), userID.String())
	if err != nil {
		return fmt.Errorf("deleting the API key: %w", err)
	}

	ok, err := affected(res)

	switch {
	case err != nil:
		return err
	case !ok:
		return userbus.ErrNotFound
	}

	return nil
}

// DeleteUserAPIKeys removes every key an account has.
func (s *Store) DeleteUserAPIKeys(ctx context.Context, userID types.ID) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE user_id = ?`, userID.String()); err != nil {
		return fmt.Errorf("deleting the steward's API keys: %w", err)
	}

	return nil
}

// TouchAPIKey records a use where the last one is older than notAfter.
func (s *Store) TouchAPIKey(ctx context.Context, id types.ID, at, notAfter time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE api_keys SET last_used_at = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at < ?)`,
		ms(at), id.String(), ms(notAfter))
	if err != nil {
		return fmt.Errorf("recording the API key's use: %w", err)
	}

	return nil
}

func scanAPIKey(row interface{ Scan(...any) error }) (userbus.APIKey, error) {
	var (
		k                userbus.APIKey
		rawID, rawUser   string
		created, expires int64
		used             sql.NullInt64
		kind             string
	)

	if err := row.Scan(&rawID, &rawUser, &k.Name, &k.Hash, &created, &expires, &used, &k.Client, &kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return userbus.APIKey{}, err
		}

		return userbus.APIKey{}, fmt.Errorf("reading an API key: %w", err)
	}

	var err error
	if k.ID, err = types.ParseID(rawID); err != nil {
		return userbus.APIKey{}, fmt.Errorf("a stored API key has a bad identifier: %w", err)
	}

	if k.UserID, err = types.ParseID(rawUser); err != nil {
		return userbus.APIKey{}, fmt.Errorf("a stored API key names a bad account: %w", err)
	}

	k.CreatedAt, k.ExpiresAt, k.LastUsedAt = timeOf(created), timeOf(expires), timeOfNull(used)
	k.Kind = userbus.KeyKind(kind)

	return k, nil
}

// ------------------------------------------------------------------ OAuth grants

// CreateGrant records a code unless the steward already has limit live
// ones: the count and the insert in one statement, as for links.
func (s *Store) CreateGrant(ctx context.Context, g userbus.Grant, limit int) (bool, error) {
	const q = `
INSERT INTO oauth_grants (id, user_id, hash, client_id, client_name, redirect_uri, challenge, created_at, expires_at)
SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?
WHERE (SELECT count(*) FROM oauth_grants WHERE user_id = ? AND expires_at > ? AND used_at IS NULL) < ?`

	res, err := s.db.ExecContext(ctx, q,
		g.ID.String(), g.UserID.String(), g.Hash, g.ClientID, g.ClientName, g.RedirectURI, g.Challenge, ms(g.CreatedAt), ms(g.ExpiresAt),
		g.UserID.String(), ms(g.CreatedAt), limit)
	if err != nil {
		return false, fmt.Errorf("inserting the OAuth grant: %w", err)
	}

	return affected(res)
}

// GrantByID finds a code by identifier.
func (s *Store) GrantByID(ctx context.Context, id types.ID) (userbus.Grant, error) {
	var (
		g                userbus.Grant
		rawID, rawUser   string
		created, expires int64
		used             sql.NullInt64
	)

	err := s.db.QueryRowContext(ctx,
		`SELECT id, user_id, hash, client_id, client_name, redirect_uri, challenge, created_at, expires_at, used_at FROM oauth_grants WHERE id = ?`,
		id.String()).Scan(&rawID, &rawUser, &g.Hash, &g.ClientID, &g.ClientName, &g.RedirectURI, &g.Challenge, &created, &expires, &used)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return userbus.Grant{}, userbus.ErrNotFound
	case err != nil:
		return userbus.Grant{}, fmt.Errorf("reading the OAuth grant: %w", err)
	}

	if g.ID, err = types.ParseID(rawID); err != nil {
		return userbus.Grant{}, fmt.Errorf("a stored OAuth grant has a bad identifier: %w", err)
	}

	if g.UserID, err = types.ParseID(rawUser); err != nil {
		return userbus.Grant{}, fmt.Errorf("a stored OAuth grant names a bad account: %w", err)
	}

	g.CreatedAt, g.ExpiresAt, g.UsedAt = timeOf(created), timeOf(expires), timeOfNull(used)

	return g, nil
}

// UseGrant spends a code, reporting false if it was already spent.
func (s *Store) UseGrant(ctx context.Context, id types.ID, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE oauth_grants SET used_at = ? WHERE id = ? AND used_at IS NULL`, ms(at), id.String())
	if err != nil {
		return false, fmt.Errorf("spending the OAuth grant: %w", err)
	}

	return affected(res)
}

// ------------------------------------------------------------------ bootstrap

// ClaimBootstrap records that the secret is spent, reporting false if it
// already was.
func (s *Store) ClaimBootstrap(ctx context.Context, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO bootstrap (id, claimed_at) VALUES (1, ?) ON CONFLICT DO NOTHING`, ms(at))
	if err != nil {
		return false, fmt.Errorf("recording the bootstrap: %w", err)
	}

	return affected(res)
}

// BootstrapSpent reports whether ClaimBootstrap has ever succeeded.
func (s *Store) BootstrapSpent(ctx context.Context) (bool, error) {
	var n int

	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM bootstrap`).Scan(&n); err != nil {
		return false, fmt.Errorf("reading the bootstrap: %w", err)
	}

	return n > 0, nil
}

// ------------------------------------------------------------------ housekeeping

// PruneExpired deletes links and sessions that can no longer be used. A spent
// link is kept until it would have expired anyway, so "presented twice" is
// still something the log can say about it.
func (s *Store) PruneExpired(ctx context.Context, before time.Time) error {
	for _, q := range []string{
		`DELETE FROM signin_tokens WHERE expires_at <= ?`,
		`DELETE FROM sessions WHERE expires_at <= ?`,
		`DELETE FROM api_keys WHERE expires_at <= ?`,
		`DELETE FROM oauth_grants WHERE expires_at <= ?`,
	} {
		if _, err := s.db.ExecContext(ctx, q, ms(before)); err != nil {
			return fmt.Errorf("removing expired sign-ins: %w", err)
		}
	}

	return nil
}

// ------------------------------------------------------------------ helpers

func ms(t time.Time) int64 { return t.UnixMilli() }

func timeOf(v int64) time.Time { return time.UnixMilli(v).UTC() }

func timeOfNull(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}

	return timeOf(v.Int64)
}

func boolOf(b bool) int64 {
	if b {
		return 1
	}

	return 0
}

func affected(res sql.Result) (bool, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting the rows changed: %w", err)
	}

	return n > 0, nil
}
