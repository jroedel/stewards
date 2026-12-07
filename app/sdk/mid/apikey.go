package mid

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jroedel/stewards/business/domain/user/userbus"
	"github.com/jroedel/stewards/foundation/web"
)

// KeyAuthenticator is the slice of userbus the API needs.
type KeyAuthenticator interface {
	AuthenticateKey(ctx context.Context, presented string) (userbus.Bearer, error)
}

// APIKey settles which steward an API request is from, by its
// "Authorization: Bearer stw_…" header and nothing else.
//
// Nothing else meaning the session cookie is never looked at here. A browser
// sends a cookie with every request to this host, including one a page on
// another site makes it send; an API that honoured the cookie would be a
// set of writes any web page could make in a signed-in steward's name. A key
// is never sent by a browser on its own, so a request carrying one was
// written by whoever holds it.
//
// Like Authenticate, it refuses nobody: the index is public, and RequireKey
// on each other route does the refusing.
//
// A steward key puts its steward where StewardFrom finds them. A water key
// does not: it goes where only RequireWaterKey looks, so every route that
// acts as a steward -- every one written before water keys, and every one
// written after by somebody who did not think of them -- refuses it without
// being told to.
func APIKey(log *slog.Logger, auth KeyAuthenticator) web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, key, found := strings.Cut(r.Header.Get("Authorization"), " ")
			if !found || !strings.EqualFold(scheme, "Bearer") {
				next.ServeHTTP(w, r)

				return
			}

			bearer, err := auth.AuthenticateKey(r.Context(), strings.TrimSpace(key))

			switch {
			case errors.Is(err, userbus.ErrDenied):
				// A key that was sent and refused is answered as one, not
				// as no key: a program sending a revoked key should hear
				// so, not be told it forgot to send one.
				refuseKey(w, "That API key is not one this site knows, or it has expired or been revoked. Make a new one on the stewards' API keys screen.")

				return
			case err != nil:
				log.Error("an API key could not be checked", "request_id", web.RequestIDFrom(r.Context()), "error", err)
				web.WriteJSON(w, http.StatusInternalServerError, web.Problem("", "Something went wrong at our end. Try again in a few minutes."))

				return
			}

			ctx := r.Context()
			if bearer.Kind == userbus.StewardKey {
				ctx = context.WithValue(ctx, stewardKey, bearer.User)
			} else {
				ctx = context.WithValue(ctx, waterKey, bearer)
			}

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireKey refuses an API request with no steward behind it. A water key
// is refused with 403 rather than 401: it was read and is good, and is not
// one that may do this.
func RequireKey() web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := StewardFrom(r.Context()); !ok {
				if _, water := r.Context().Value(waterKey).(userbus.Bearer); water {
					web.WriteJSON(w, http.StatusForbidden, web.Problem("", "That key reads only the water feed, under /api/v1/water. Anything else needs a steward's key."))

					return
				}

				refuseKey(w, "This needs an API key: send it as Authorization: Bearer stw_…. A steward makes one on the API keys screen.")

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// RequireWaterKey refuses an API request with neither a water key nor a
// steward's key behind it: the water feed is read by both.
func RequireWaterKey() web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, steward := StewardFrom(r.Context())
			_, water := r.Context().Value(waterKey).(userbus.Bearer)

			if !steward && !water {
				refuseKey(w, "This needs an API key: send it as Authorization: Bearer stw_…. A steward makes one on the API keys screen; one that reads only the water feed will do.")

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func refuseKey(w http.ResponseWriter, problem string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="stewards"`)
	web.WriteJSON(w, http.StatusUnauthorized, web.Problem("", problem))
}
