package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing the config: %v", err)
	}

	return path
}

// The example file is the documentation, so it has to be a file this binary
// accepts. A setting added to the code and not to the example, or the other
// way round, fails here rather than on somebody's first run.
func TestTheExampleConfigLoads(t *testing.T) {
	cfg, err := loadConfig(filepath.Join("..", "..", "config.example.toml"))
	if err != nil {
		t.Fatalf("config.example.toml: %v", err)
	}

	if cfg.Server.Addr != defaultAddr {
		t.Errorf("the example listens on %s, want the default %s", cfg.Server.Addr, defaultAddr)
	}
}

func TestDefaultsFillWhatIsLeftOut(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, "[db]\npath = \"stewards.db\"\n"))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Server.Addr != defaultAddr {
		t.Errorf("addr = %q, want %q", cfg.Server.Addr, defaultAddr)
	}

	if cfg.Server.ShutdownGrace.Duration != 15*time.Second {
		t.Errorf("shutdown_grace = %s, want 15s", cfg.Server.ShutdownGrace.Duration)
	}
}

// Each of these is a config somebody could plausibly write, and each must stop
// the binary with a sentence naming the problem.
func TestABadConfigIsRefusedWithAReason(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"a mistyped key":      {"[db]\npath = \"s.db\"\npaht = \"s.db\"\n", "db.paht"},
		"no database path":    {"[server]\naddr = \"127.0.0.1:1\"\n", "[db] path"},
		"a duration in words": {"[db]\npath = \"s.db\"\n[server]\nshutdown_grace = \"soon\"\n", "15s"},

		// The public address is the origin of every form and the start of
		// every sign-in link, so a wrong one is refused rather than tidied.
		"a base_url with a path":   {db + "[server]\nbase_url = \"https://stewards.example.org/app\"\n", "only the scheme and host"},
		"a base_url on plain http": {db + "[server]\nbase_url = \"http://stewards.example.org\"\n", "https://"},
		"a base_url with no host":  {db + "[server]\nbase_url = \"stewards.example.org\"\n", "only the scheme and host"},

		// A relay somebody stopped filling in halfway fails here, not at the
		// first sign-in.
		"a relay with no password": {db + "[mail]\nhost = \"smtp.example.org\"\nuser = \"u\"\nfrom = \"f@example.org\"\n", "not password"},
		"a relay with no from":     {db + "[mail]\nhost = \"smtp.example.org\"\nuser = \"u\"\npassword = \"p\"\n", "not from"},

		"a short bootstrap secret": {db + "[auth]\nbootstrap_secret = \"too-short\"\n", "make bootstrap-secret"},

		// Twilio, the same: all four or none, and a from number that says
		// its country rather than one guessed at.
		"texts with no key secret": {db + "[sms]\naccount_sid = \"AC1\"\napi_key_sid = \"SK1\"\nfrom = \"+15125550100\"\n", "not api_key_secret"},
		"texts with no from":       {db + "[sms]\naccount_sid = \"AC1\"\napi_key_sid = \"SK1\"\napi_key_secret = \"s\"\n", "not from"},
		"texts from no country":    {db + "[sms]\naccount_sid = \"AC1\"\napi_key_sid = \"SK1\"\napi_key_secret = \"s\"\nfrom = \"512 555 0100\"\n", "country code"},

		// The controller's webhook, the same: all three or none, and a
		// token nobody could guess.
		"a hook with no token":        {db + "[rachio]\ndevice_id = \"d\"\ntag = \"stewards\"\n", "not hook_token"},
		"a hook with no device":       {db + "[rachio]\ntag = \"stewards\"\nhook_token = \"" + strings.Repeat("x", 32) + "\"\n", "not device_id"},
		"a hook token with a slash":   {db + "[rachio]\ndevice_id = \"d\"\ntag = \"stewards\"\nhook_token = \"" + strings.Repeat("x", 32) + "/y\"\n", "letters and digits"},
		"a deficit from no day":       {db + "[watering]\ndeficit_from = \"June\"\n", "2026-06-12"},
		"negative minutes to an inch": {db + "[watering]\nminutes_per_inch = -1.0\n", "more than nothing"},
		"a short hook token":          {db + "[rachio]\ndevice_id = \"d\"\ntag = \"stewards\"\nhook_token = \"short\"\n", "at least 32"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(writeConfig(t, tc.body))
			if err == nil {
				t.Fatal("accepted")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not mention %q: %v", tc.want, err)
			}
		})
	}
}

const db = "[db]\npath = \"s.db\"\n"

// The config already on the server has no base_url, so the binary must start
// without one -- with sign-in off, and -check saying so.
func TestWithNoBaseURLSignInIsOffAndSaysSo(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, db))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if !strings.Contains(cfg.summary(), "NOT SET - sign-in is off") {
		t.Errorf("the summary does not say sign-in is off:\n%s", cfg.summary())
	}
}

func TestAGoodSignInConfigIsTidiedAndSummarisedWithoutSecrets(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, db+`
[server]
base_url = "https://stewards.example.org/"

[auth]
bootstrap_secret = "abcdefghijklmnopqrstuvwxyz0123456789"

[mail]
host = "smtp.example.org"
user = "stewards@example.org"
password = "a-relay-password"
from = "stewards@example.org"
`))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	switch {
	case cfg.Server.BaseURL != "https://stewards.example.org":
		t.Errorf("base_url = %q, want the trailing slash gone", cfg.Server.BaseURL)
	case cfg.Mail.Port != 587:
		t.Errorf("port = %d, want the default 587", cfg.Mail.Port)
	case cfg.Mail.FromName != "Garden stewards":
		t.Errorf("from_name = %q, want the default", cfg.Mail.FromName)
	}

	summary := cfg.summary()
	for _, secret := range []string{"a-relay-password", "abcdefghijklmnopqrstuvwxyz"} {
		if strings.Contains(summary, secret) {
			t.Errorf("the summary prints a secret:\n%s", summary)
		}
	}

	if !strings.Contains(summary, "smtp.example.org:587") || !strings.Contains(summary, "secret set") {
		t.Errorf("the summary does not describe mail and the bootstrap:\n%s", summary)
	}
}

// http is fine for a developer's own machine, where the Secure cookie is still
// accepted, and nowhere else.
func TestHTTPIsAllowedOnlyOnThisMachine(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:8451", "http://localhost:8451", "http://[::1]:8451"} {
		if _, err := loadConfig(writeConfig(t, db+"[server]\nbase_url = \""+u+"\"\n")); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestAMissingFileSaysWhatToCopy(t *testing.T) {
	_, err := loadConfig(filepath.Join(t.TempDir(), "config.toml"))
	if err == nil || !strings.Contains(err.Error(), "config.example.toml") {
		t.Errorf("got %v, want advice to copy config.example.toml", err)
	}
}

// Photos go beside the database unless the file says otherwise, which is
// why the config.toml already on the server needs no new key for them.
func TestPhotosGoBesideTheDatabase(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, "[db]\npath = \"/srv/stewards/stewards.db\"\n"))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Photos.Dir != "/srv/stewards/photo-files" {
		t.Errorf("photos in %q", cfg.Photos.Dir)
	}

	if !strings.Contains(cfg.summary(), "photos         /srv/stewards/photo-files\n") {
		t.Error("-check does not say where photos go")
	}

	cfg, err = loadConfig(writeConfig(t, "[db]\npath = \"stewards.db\"\n[photos]\ndir = \"/elsewhere/photos\"\n"))
	if err != nil || cfg.Photos.Dir != "/elsewhere/photos" {
		t.Errorf("a chosen directory: %q, %v", cfg.Photos.Dir, err)
	}
}

func TestTextsAreTidiedAndSummarisedWithoutSecrets(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, db+`
[sms]
account_sid = "AC-an-account"
api_key_sid = "SK-a-key"
api_key_secret = "a-key-secret"
from = "+1 (512) 555-0100"
`))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.SMS.From != "+15125550100" {
		t.Errorf("from = %q, want it in E.164", cfg.SMS.From)
	}

	summary := cfg.summary()
	for _, secret := range []string{"a-key-secret", "SK-a-key", "5125550100"} {
		if strings.Contains(summary, secret) {
			t.Errorf("the summary prints %q:\n%s", secret, summary)
		}
	}

	if !strings.Contains(summary, "Twilio, from +•••••••0100") {
		t.Errorf("the summary does not describe texts:\n%s", summary)
	}

	none, err := loadConfig(writeConfig(t, db))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(none.summary(), "not asked for a phone number") {
		t.Errorf("the summary does not say texts are off:\n%s", none.summary())
	}
}

func TestTheRachioHookIsSummarisedWithoutItsToken(t *testing.T) {
	token := strings.Repeat("t", 40)

	cfg, err := loadConfig(writeConfig(t, db+`
[rachio]
device_id = "a-controller"
tag = "stewards"
hook_token = "`+token+`"
`))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	summary := cfg.summary()
	if strings.Contains(summary, token) {
		t.Errorf("the summary prints the hook's token:\n%s", summary)
	}

	if !strings.Contains(summary, "controller a-controller, tag stewards") {
		t.Errorf("the summary does not describe the hook:\n%s", summary)
	}

	none, err := loadConfig(writeConfig(t, db))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(none.summary(), "no address for the controller's webhook") {
		t.Errorf("the summary does not say the hook is off:\n%s", none.summary())
	}
}

// Left out, the deficit is reckoned as the Google Sheet reckoned it.
func TestTheDeficitDefaultsToTheSheets(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, db))
	if err != nil {
		t.Fatal(err)
	}

	w := cfg.Watering
	if w.DeficitZone != 15 || w.MinutesPerInch != 37.38 || w.deficitFrom.Format(time.DateOnly) != "2026-06-12" {
		t.Errorf("[watering] = %+v", w)
	}

	if !strings.Contains(cfg.summary(), "zone 15, 37.38 minutes to the inch, from 2026-06-12") {
		t.Errorf("the summary does not describe the deficit:\n%s", cfg.summary())
	}
}
