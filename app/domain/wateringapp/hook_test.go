package wateringapp_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jroedel/stewards/app/domain/wateringapp"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
	"github.com/jroedel/stewards/foundation/web"
)

// receiver records what reached the rules, and refuses what they would.
type receiver struct {
	got []wateringbus.Event
	err error
}

func (r *receiver) Receive(_ context.Context, e wateringbus.Event) (bool, error) {
	if r.err != nil {
		return false, r.err
	}

	r.got = append(r.got, e)

	return true, nil
}

const token = "a-token-nobody-could-guess-0123456789"

func hook(r *receiver) http.Handler {
	mux := http.NewServeMux()
	h := wateringapp.Hook(wateringapp.Config{
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Watering: r,
		Token:    token,
		Tag:      "stewards",
	})
	mux.Handle(wateringapp.HookPattern, web.Wrap(h, web.MaxBody(64<<10)))

	return mux
}

const completed = `{"id":"e1","deviceId":"d","externalId":"stewards","type":"ZONE_STATUS","subType":"ZONE_COMPLETED",
 "timestamp":"2026-07-10T10:59:23Z","zoneNumber":3,"duration":60,"flowVolume":5.5}`

func post(t *testing.T, h http.Handler, path, contentType, body string) int {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec.Code
}

func TestAnEventReachesTheRulesWhateverItsContentType(t *testing.T) {
	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "text/plain", ""} {
		r := &receiver{}

		if code := post(t, hook(r), "/hooks/rachio/"+token, ct, completed); code != http.StatusNoContent {
			t.Errorf("Content-Type %q: %d, want 204", ct, code)
		}

		if len(r.got) != 1 || r.got[0].Run == nil || r.got[0].Run.Gallons != 5.5 {
			t.Errorf("Content-Type %q: the rules got %+v", ct, r.got)
		}
	}
}

// Dropped, and answered 204 all the same: an error answer would invite
// Rachio to retry, or in the end to switch the webhook off.
func TestWhatIsDroppedIsStillAnswered204(t *testing.T) {
	for name, tc := range map[string]struct {
		path, body string
		err        error
	}{
		"the wrong token":     {"/hooks/rachio/not-the-token", completed, nil},
		"another tag":         {"/hooks/rachio/" + token, strings.Replace(completed, `"stewards"`, `"google_sheets_webhook"`, 1), nil},
		"not an event":        {"/hooks/rachio/" + token, `{"hello":"world"}`, nil},
		"another controller":  {"/hooks/rachio/" + token, completed, wateringbus.ErrOtherDevice},
		"a run that is wrong": {"/hooks/rachio/" + token, completed, wateringbus.Invalid{Field: "run", Problem: "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := &receiver{err: tc.err}

			if code := post(t, hook(r), tc.path, "application/json", tc.body); code != http.StatusNoContent {
				t.Errorf("%d, want 204", code)
			}

			if len(r.got) != 0 {
				t.Errorf("the rules got %+v", r.got)
			}
		})
	}
}

func TestABodyTooBigToBeAnEventIsRefused(t *testing.T) {
	r := &receiver{}
	body := `{"id":"e1","pad":"` + strings.Repeat("x", 70<<10) + `"}`

	if code := post(t, hook(r), "/hooks/rachio/"+token, "application/json", body); code != http.StatusRequestEntityTooLarge {
		t.Errorf("%d, want 413", code)
	}
}

// A failure to store is the one an error answer is for: a retry is stored
// once.
func TestAFailureToStoreAsksForARetry(t *testing.T) {
	r := &receiver{err: io.ErrUnexpectedEOF}

	if code := post(t, hook(r), "/hooks/rachio/"+token, "application/json", completed); code != http.StatusServiceUnavailable {
		t.Errorf("%d, want 503", code)
	}
}
