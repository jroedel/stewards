// Package wateringapp is the watering layer's HTTP: for now, the address
// the Rachio controller's cloud posts its webhooks to. The screens for
// zones and the places they water will be here too, when there are any.
package wateringapp

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/jroedel/stewards/business/domain/watering/sources/rachio"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/foundation/web"
)

// HookPattern is where Rachio posts. The muxer mounts it on a branch of
// its own: not under /api/, which wants a key Rachio cannot send, and not
// through the pages' middleware, which reads a session and a language it
// has no use for. Not JSON-only either: what Content-Type Rachio sends is
// not on record, and a body that reads as an event is the test that
// matters.
const HookPattern = "POST /hooks/rachio/{token}"

// Receiver is what the hook needs from the watering rules.
type Receiver interface {
	Receive(ctx context.Context, e wateringbus.Event) (bool, error)
}

// Config is what the hook is given.
type Config struct {
	Log      *slog.Logger
	Watering Receiver

	// Token is the secret part of the address the webhook was registered
	// with, and Tag the label it was registered under (Rachio's
	// externalId). Rachio does not sign its webhooks, so these two, with
	// the controller's id that wateringbus checks, are all that says an
	// event is from the controller and not from anybody who found the
	// address.
	Token string
	Tag   string
}

// Hook is the handler for HookPattern.
//
// It answers 204 to everything it read, kept or not. Rachio's cloud does
// not need to know an event was dropped, and an error answer is an
// invitation to retry or, after enough of them, to switch the webhook off
// -- which would lose the water of every run until a person noticed. Why an
// event was dropped goes to the log instead. The two exceptions are a body
// too big to be an event, which is refused as one, and a failure to store,
// which answers 503: that one should be tried again, and a repeat is stored
// once.
func Hook(cfg Config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log := cfg.Log.With("request_id", web.RequestIDFrom(r.Context()))

		// Compared in constant time, so the answer's timing says nothing
		// about how much of a guess was right. The token is never logged.
		if cfg.Token == "" || subtle.ConstantTimeCompare([]byte(r.PathValue("token")), []byte(cfg.Token)) != 1 {
			log.Warn("a webhook was posted to the Rachio address with the wrong token")
			w.WriteHeader(http.StatusNoContent)

			return
		}

		raw, err := io.ReadAll(r.Body)
		if err != nil {
			if tooBig, ok := errors.AsType[*http.MaxBytesError](err); ok {
				log.Warn("a Rachio webhook was too big to be an event", "limit", tooBig.Limit)
				w.WriteHeader(http.StatusRequestEntityTooLarge)

				return
			}

			log.Warn("a Rachio webhook could not be read", "error", err)
			w.WriteHeader(http.StatusNoContent)

			return
		}

		e, err := rachio.Parse(raw)
		if err != nil {
			log.Warn("a Rachio webhook was dropped", "reason", "not an event", "error", err)
			w.WriteHeader(http.StatusNoContent)

			return
		}

		if e.Tag != cfg.Tag {
			log.Warn("a Rachio webhook was dropped", "reason", "registered under another tag", "tag", e.Tag)
			w.WriteHeader(http.StatusNoContent)

			return
		}

		fresh, err := cfg.Watering.Receive(r.Context(), e)

		switch {
		case errors.Is(err, wateringbus.ErrOtherDevice):
			log.Warn("a Rachio webhook was dropped", "reason", "another controller", "device", e.Device)
		case err != nil:
			if invalid, ok := errors.AsType[wateringbus.Invalid](err); ok {
				log.Warn("a Rachio webhook was dropped", "reason", invalid.Error(), "event", e.ID)
				break
			}

			log.Error("a Rachio webhook could not be stored", "event", e.ID, "error", err)
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		case fresh:
			log.Info("a Rachio event", "type", e.Type, "sub_type", e.SubType, "event", e.ID, "run", e.Run != nil)
		default:
			log.Debug("a Rachio event arrived again", "event", e.ID)
		}

		w.WriteHeader(http.StatusNoContent)
	})
}
