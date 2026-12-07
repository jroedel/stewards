package stewardapp

import (
	"errors"
	"net/http"

	"github.com/jroedel/stewards/app/sdk/mid"
	"github.com/jroedel/stewards/app/sdk/page"
	"github.com/jroedel/stewards/business/domain/user/userbus"
	"github.com/jroedel/stewards/business/types"
	"github.com/jroedel/stewards/foundation/web"
)

// This file is the screen where a steward makes and revokes their own API
// keys, for a program -- their Claude, a script -- to add plants and photos
// through /api/v1. Each steward sees only their own keys: a key acts as
// whoever made it, so nobody else has a reason to hold or end one.
//
// A new key is shown once, on the page the form returns, and never again;
// that page is not a redirect, because the key must not be in a URL, and it
// is marked no-store so the back button does not bring it back from a cache.
//
// A key is one of two kinds. Most are a steward's, acting as them. A water
// key reads only the water feed and lasts five years: it is for the house's
// Home Assistant, which reads the irrigation's gallons for the kitchen
// tablet and should hold nothing that can change the garden's record.

const keysPath = "/steward/keys"

func mountKeys(mux *http.ServeMux, a app, guard web.Middleware) {
	mux.Handle("GET "+keysPath, guard(http.HandlerFunc(a.keys)))
	mux.Handle("POST "+keysPath, guard(http.HandlerFunc(a.makeKey)))
	mux.Handle("POST "+keysPath+"/{id}/revoke", guard(http.HandlerFunc(a.revokeKey)))
}

type keyRow struct {
	ID, Name                   string
	Created, Expires, LastUsed any
	Water                      bool
}

type keysView struct {
	Keys    []keyRow
	NewKey  string // shown once
	Index   string // the API's index, to say where to start
	Name    string
	Water   bool // the kind chosen, kept when the form comes back with a problem
	Problem any
	Revoked bool
	Max     int
}

var keyWords = struct{ Never types.Text }{Never: types.Text{EN: "never"}}

func (a app) keys(w http.ResponseWriter, r *http.Request) {
	v := keysView{}
	v.Revoked = r.URL.Query().Get("done") == "revoked"

	a.showKeys(w, r, http.StatusOK, v)
}

func (a app) makeKey(w http.ResponseWriter, r *http.Request) {
	me, _ := mid.StewardFrom(r.Context())

	if err := r.ParseForm(); err != nil {
		http.Error(w, "We could not read that. Open the page again and try once more.", http.StatusBadRequest)

		return
	}

	kind := userbus.StewardKey
	if r.PostFormValue("kind") == string(userbus.WaterKey) {
		kind = userbus.WaterKey
	}

	_, key, err := a.cfg.Users.CreateKey(r.Context(), me.ID, r.PostFormValue("name"), kind)

	invalid, isInvalid := errors.AsType[userbus.Invalid](err)

	switch {
	case isInvalid:
		a.showKeys(w, r, http.StatusUnprocessableEntity, keysView{Name: r.PostFormValue("name"), Water: kind == userbus.WaterKey, Problem: types.Text{EN: page.Sentence(invalid.Problem)}})

		return
	case err != nil:
		a.fail(w, r, "making an API key", err)

		return
	}

	w.Header().Set("Cache-Control", "no-store")
	a.showKeys(w, r, http.StatusOK, keysView{NewKey: key})
}

func (a app) revokeKey(w http.ResponseWriter, r *http.Request) {
	me, _ := mid.StewardFrom(r.Context())

	id, err := types.ParseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)

		return
	}

	switch err := a.cfg.Users.RevokeAPIKey(r.Context(), me.ID, id); {
	case err == nil, errors.Is(err, userbus.ErrNotFound):
		// Already gone, or never this steward's: either way there is no
		// key of theirs by that id now, which is what was asked.
		http.Redirect(w, r, keysPath+"?done=revoked", http.StatusSeeOther)
	default:
		a.fail(w, r, "revoking an API key", err)
	}
}

func (a app) showKeys(w http.ResponseWriter, r *http.Request, status int, v keysView) {
	me, _ := mid.StewardFrom(r.Context())

	keys, err := a.cfg.Users.APIKeys(r.Context(), me.ID)
	if err != nil {
		a.fail(w, r, "listing API keys", err)

		return
	}

	for _, k := range keys {
		row := keyRow{ID: k.ID.String(), Name: k.Name, Created: page.DayMonthYear(k.CreatedAt), Expires: page.DayMonthYear(k.ExpiresAt), LastUsed: keyWords.Never, Water: k.Kind == userbus.WaterKey}
		if !k.LastUsedAt.IsZero() {
			row.LastUsed = page.DayMonthYear(k.LastUsedAt)
		}

		v.Keys = append(v.Keys, row)
	}

	v.Index = a.cfg.BaseURL + "/api/v1"
	v.Max = userbus.MaxAPIKeys

	a.cfg.Render.Render(w, r, status, "steward-keys", v)
}
