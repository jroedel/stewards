package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jroedel/stewards/business/types"
)

// config is the whole runtime configuration, read from a TOML file.
//
// A file rather than environment variables, because the deploy target is a
// shared hosting account with no systemd and therefore no EnvironmentFile: the
// process is started by a shell script from cron, and a file it reads is the
// only place a secret can live that is not the command line. The secrets are
// the mail relay's password and the one-time bootstrap secret, and they reach
// the server from a person's machine over ssh (make deploy-send-secrets),
// never through GitHub.
//
// Every field is tagged explicitly. The decoder matches a key to a field name
// case-insensitively, so `shutdown_grace` does not find `ShutdownGrace` -- and
// because an unrecognised key is a startup error here, an untagged field turns
// a correct config file into a refusal to start.
type config struct {
	Server struct {
		Addr string `toml:"addr"`

		// BaseURL is the public https address: the origin every write must
		// come from, and the start of the link in a sign-in email. From
		// here and never from the request, because behind konsoleH's proxy
		// the Host header is the loopback. Empty means sign-in is off.
		BaseURL       string   `toml:"base_url"`
		ShutdownGrace duration `toml:"shutdown_grace"`
	} `toml:"server"`
	DB struct {
		Path string `toml:"path"`
	} `toml:"db"`

	// Photos is where photo files are kept. Empty means a directory called
	// photo-files beside the database: in the application's directory, which
	// deploy.sh already refuses to let Apache serve, and the reason the
	// config.toml on the server needs nothing new for photos to work.
	Photos struct {
		Dir string `toml:"dir"`
	} `toml:"photos"`
	Log struct {
		Level string `toml:"level"`
		File  string `toml:"file"`
	} `toml:"log"`

	Auth struct {
		// BootstrapSecret lets the first steward in without email, once.
		// Empty means its page is not served.
		BootstrapSecret string `toml:"bootstrap_secret"`
	} `toml:"auth"`

	// Mail is the relay sign-in links go out through. Without it the app
	// runs, and nobody can sign in except by the bootstrap: -check says so
	// in capitals.
	Mail struct {
		Host     string `toml:"host"`
		Port     int    `toml:"port"`
		User     string `toml:"user"`
		Password string `toml:"password"`
		From     string `toml:"from"`
		FromName string `toml:"from_name"`
	} `toml:"mail"`

	// SMS is the Twilio account volunteers' texts go out through, with an
	// API key minted for this app alone (see foundation/sms for why a key
	// and not the account's token). Without it the app runs and the phone
	// fields are not offered: nobody is asked for a number that nothing
	// can text.
	SMS struct {
		AccountSID   string `toml:"account_sid"`
		APIKeySID    string `toml:"api_key_sid"`
		APIKeySecret string `toml:"api_key_secret"`
		From         string `toml:"from"`
	} `toml:"sms"`

	// Rachio is the Fathers' irrigation controller's webhook: the address
	// its cloud posts every run and status change to. Without it the app
	// runs, the address does not exist, and nothing new is recorded.
	//
	// DeviceID is the controller (events from the grounds' controller are
	// refused), Tag the externalId the webhook is registered with, and
	// HookToken the secret last part of its address. Rachio does not sign
	// webhooks, so the token is what keeps a stranger who guessed the
	// rest from adding water to the record.
	Rachio struct {
		DeviceID  string `toml:"device_id"`
		Tag       string `toml:"tag"`
		HookToken string `toml:"hook_token"`
	} `toml:"rachio"`

	// Watering is how the soil's water deficit is reckoned: which zone,
	// how many of its minutes make an inch of water, and the first day of
	// the running sum. Left out, it is the Google Sheet's: the drip on
	// zone 15, 37.38 minutes to the inch, from 12 June 2026, the first day
	// the sheet had.
	Watering struct {
		DeficitZone    int     `toml:"deficit_zone"`
		MinutesPerInch float64 `toml:"minutes_per_inch"`
		DeficitFrom    string  `toml:"deficit_from"`

		deficitFrom time.Time
	} `toml:"watering"`
}

// minBootstrap is the shortest bootstrap secret the binary accepts. It mints
// a session with no email, so it is a password to the whole app for as long as
// it is unspent; make bootstrap-secret prints one of 48.
const minBootstrap = 32

// minHookToken is the shortest webhook token the binary accepts: as long
// as the bootstrap secret, since an address anybody could guess is a way to
// write to the record.
const minHookToken = 32

// defaultAddr is a loopback port no sibling project on the same account uses:
// dropin-forms has 8410 and 8411, mass-intentions 8431.
const defaultAddr = "127.0.0.1:8451"

// duration is a time.Duration that TOML can read as "15s".
type duration struct{ time.Duration }

func (d *duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("%q is not a duration; write it like 15s or 2m", text)
	}

	d.Duration = parsed

	return nil
}

// loadConfig reads and validates the file, or explains what is wrong with it.
//
// An unrecognised key is an error rather than a warning. A mistyped key in a
// file that is silently accepted is a setting that looks configured and is not,
// and the way that surfaces is a production incident rather than a startup
// message.
func loadConfig(path string) (config, error) {
	var cfg config

	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, fmt.Errorf("there is no config file at %s; copy config.example.toml to %s and edit it", path, path)
		}

		return cfg, fmt.Errorf("reading %s: %w", path, err)
	}

	if keys := md.Undecoded(); len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.String()
		}

		return cfg, fmt.Errorf("%s has settings this binary does not know: %s. Check them for a typo", path, strings.Join(names, ", "))
	}

	if cfg.Server.Addr == "" {
		cfg.Server.Addr = defaultAddr
	}

	if cfg.Server.ShutdownGrace.Duration == 0 {
		cfg.Server.ShutdownGrace.Duration = 15 * time.Second
	}

	if cfg.DB.Path == "" {
		return cfg, fmt.Errorf("%s needs [db] path, the file the garden's records are kept in", path)
	}

	if cfg.Photos.Dir == "" {
		cfg.Photos.Dir = filepath.Join(filepath.Dir(cfg.DB.Path), "photo-files")
	}

	// Optional, and sign-in is off without it. Not required, because the
	// config.toml already on the server predates it: a binary that refused
	// to start without base_url would fail the deploy's pre-flight, and a
	// config.toml sent first would be refused by the binary still running,
	// which rejects keys it does not know. So the binary goes first, and
	// the config after it -- see the PR that added this.
	if cfg.Server.BaseURL != "" {
		base, err := url.Parse(cfg.Server.BaseURL)

		switch {
		case err != nil || base.Host == "" || (base.Path != "" && base.Path != "/") || base.RawQuery != "":
			return cfg, fmt.Errorf("%s has [server] base_url %q; write only the scheme and host, such as https://stewards.schoenstatt-fathers.us", path, cfg.Server.BaseURL)
		case base.Scheme != "https" && !(base.Scheme == "http" && isLoopback(base.Hostname())):
			// http only for a developer's own machine. Anywhere else the
			// session cookie, which is Secure, would never come back.
			return cfg, fmt.Errorf("%s has [server] base_url %q; it must start https:// unless it is this machine", path, cfg.Server.BaseURL)
		}

		cfg.Server.BaseURL = base.Scheme + "://" + base.Host
	}

	// Checked as a set. A host with no password is a relay somebody stopped
	// filling in halfway, and it would fail at the first sign-in rather than
	// here, which is the worse moment by far.
	if cfg.Mail.Host != "" {
		for field, value := range map[string]string{
			"user": cfg.Mail.User, "password": cfg.Mail.Password, "from": cfg.Mail.From,
		} {
			if value == "" {
				return cfg, fmt.Errorf("%s sets [mail] host but not %s; sign-in links would fail at the first attempt", path, field)
			}
		}

		if cfg.Mail.Port == 0 {
			cfg.Mail.Port = 587
		}

		if cfg.Mail.FromName == "" {
			cfg.Mail.FromName = "Garden stewards"
		}
	}

	// Checked as a set, for the reason [mail] is: a half-filled section
	// would fail at a volunteer's first sign-up, which is the worst moment.
	if cfg.SMS.AccountSID != "" {
		for field, value := range map[string]string{
			"api_key_sid": cfg.SMS.APIKeySID, "api_key_secret": cfg.SMS.APIKeySecret, "from": cfg.SMS.From,
		} {
			if value == "" {
				return cfg, fmt.Errorf("%s sets [sms] account_sid but not %s; the first text would fail", path, field)
			}
		}

		from, err := types.ParsePhone(cfg.SMS.From)
		if err != nil || !strings.HasPrefix(strings.TrimSpace(cfg.SMS.From), "+") {
			return cfg, fmt.Errorf("%s has [sms] from %q; write the number texts come from with its country code, such as +15125550100", path, cfg.SMS.From)
		}

		cfg.SMS.From = from.String()
	}

	// Checked as a set, for the reason [mail] is: a hook with no token
	// would never be mounted, and one with no device would drop every
	// event, both of them silently.
	if r := cfg.Rachio; r.DeviceID != "" || r.Tag != "" || r.HookToken != "" {
		for field, value := range map[string]string{
			"device_id": r.DeviceID, "tag": r.Tag, "hook_token": r.HookToken,
		} {
			if value == "" {
				return cfg, fmt.Errorf("%s sets part of [rachio] but not %s; the controller's events would be dropped", path, field)
			}
		}

		if n := len(r.HookToken); n < minHookToken {
			return cfg, fmt.Errorf("%s has a [rachio] hook_token of %d characters; it is the only secret in the webhook's address, so it needs at least %d. Run make bootstrap-secret for one", path, n, minHookToken)
		}

		// It is the last part of a URL path, so letters and digits only: a
		// slash or a question mark would end the address early, and the
		// hook would never be reached with the token as registered.
		if strings.ContainsFunc(r.HookToken, func(c rune) bool {
			return !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9')
		}) {
			return cfg, fmt.Errorf("%s has a [rachio] hook_token with characters other than letters and digits; it is part of the webhook's address. Run make bootstrap-secret for one", path)
		}
	}

	if cfg.Watering.DeficitZone == 0 {
		cfg.Watering.DeficitZone = 15
	}

	if cfg.Watering.MinutesPerInch == 0 {
		cfg.Watering.MinutesPerInch = 37.38
	}

	if cfg.Watering.DeficitFrom == "" {
		cfg.Watering.DeficitFrom = "2026-06-12"
	}

	if cfg.Watering.MinutesPerInch < 0 {
		return cfg, fmt.Errorf("%s has [watering] minutes_per_inch %v; it is how many minutes of the zone make an inch of water, so it must be more than nothing", path, cfg.Watering.MinutesPerInch)
	}

	from, err := time.ParseInLocation(time.DateOnly, cfg.Watering.DeficitFrom, types.Garden)
	if err != nil {
		return cfg, fmt.Errorf("%s has [watering] deficit_from %q; write the first day like 2026-06-12", path, cfg.Watering.DeficitFrom)
	}

	cfg.Watering.deficitFrom = from

	if n := len(cfg.Auth.BootstrapSecret); n > 0 && n < minBootstrap {
		return cfg, fmt.Errorf("%s has an [auth] bootstrap_secret of %d characters; it signs somebody in with no email, so it needs at least %d. Run make bootstrap-secret for one", path, n, minBootstrap)
	}

	return cfg, nil
}

// summary is what -check prints. It names every setting that decides
// behaviour, and will never name one that is a secret.
func (c config) summary() string {
	var b strings.Builder

	fmt.Fprintf(&b, "listening on   %s\n", c.Server.Addr)
	fmt.Fprintf(&b, "public address %s\n", orElse(c.Server.BaseURL, "NOT SET - sign-in is off"))
	fmt.Fprintf(&b, "database       %s\n", c.DB.Path)
	fmt.Fprintf(&b, "photos         %s\n", c.Photos.Dir)
	fmt.Fprintf(&b, "log level      %s\n", orElse(c.Log.Level, "info"))
	fmt.Fprintf(&b, "log file       %s\n", orElse(c.Log.File, "(stderr)"))
	fmt.Fprintf(&b, "shutdown grace %s\n", c.Server.ShutdownGrace.Duration)

	mail := "NOT CONFIGURED - no steward can be sent a sign-in link"
	if c.Mail.Host != "" {
		mail = fmt.Sprintf("%s:%d, from %s", c.Mail.Host, c.Mail.Port, c.Mail.From)
	}

	bootstrap := "no secret"
	if c.Auth.BootstrapSecret != "" {
		bootstrap = "secret set"
	}

	texts := "not configured - volunteers are not asked for a phone number"
	if c.SMS.AccountSID != "" {
		from, _ := types.ParsePhone(c.SMS.From)
		texts = "Twilio, from " + from.Redacted()
	}

	fmt.Fprintf(&b, "outgoing mail  %s\n", mail)
	fmt.Fprintf(&b, "texts          %s\n", texts)
	rachio := "not configured - no address for the controller's webhook"
	if c.Rachio.DeviceID != "" {
		rachio = fmt.Sprintf("controller %s, tag %s", c.Rachio.DeviceID, c.Rachio.Tag)
	}

	fmt.Fprintf(&b, "bootstrap      %s\n", bootstrap)
	fmt.Fprintf(&b, "rachio hook    %s\n", rachio)
	fmt.Fprintf(&b, "water deficit  zone %d, %v minutes to the inch, from %s\n",
		c.Watering.DeficitZone, c.Watering.MinutesPerInch, c.Watering.DeficitFrom)

	return b.String()
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

func orElse(s, fallback string) string {
	if s == "" {
		return fallback
	}

	return s
}

// openLog returns the destination for log lines, and whether the caller owns
// it. Empty means stderr, which is what the supervisor on the server redirects
// into a file -- so the process never has to know it is being supervised.
func openLog(path string) (*os.File, bool, error) {
	if path == "" {
		return os.Stderr, false, nil
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("opening the log file %s: %w", path, err)
	}

	return f, true, nil
}
