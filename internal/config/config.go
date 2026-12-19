// Package config parses whatsapp-mcp settings from command-line flags and
// environment variables. Each flag reads the env var of the same name,
// uppercased with dashes as underscores; a flag always wins over its env var.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/samber/whatsapp-mcp/internal/limits"
)

const (
	// envEncryptionKeys is env-only so key material never shows in process listings.
	envEncryptionKeys = "ENCRYPTION_KEYS"
	// envPort is the de-facto PaaS convention (Heroku, Cloud Run, Fly) for the port to bind.
	envPort = "PORT"

	// defaultListen binds loopback only, so a bare run is never exposed by accident.
	defaultListen = "127.0.0.1:8080"
	// portListenHost binds every interface when a PaaS hands us PORT: its router must reach us.
	portListenHost = "0.0.0.0"
	// defaultDBPath keeps the SQLite file under ./data, which .gitignore excludes.
	defaultDBPath = "./data/whatsapp-mcp.db"
	// defaultLogLevel logs one line per tool call without personal data.
	defaultLogLevel = "info"
	// defaultMetricsPath is the Prometheus convention.
	defaultMetricsPath = "/metrics"
	// defaultRateLimitReads is per user per minute; generous for interactive agent use.
	defaultRateLimitReads = 120
	// defaultRateLimitWrites is per user per minute; lower than reads because a
	// write acts on the user's WhatsApp account (sending messages), and WhatsApp
	// can restrict accounts that act in bursts.
	defaultRateLimitWrites = 30
	// defaultMaxInFlightRequests bounds the MCP requests running at once: each holds a goroutine and may hold WhatsApp calls, and one instance serves every user. 1000 stays far above normal traffic (tool calls last a few seconds).
	defaultMaxInFlightRequests = 1000
	// defaultMaxInFlightStreams bounds the long-lived subscriptions/listen streams: they count in the request cap and never end on their own, so unbounded they could fill it. 500, not lower: a subscription is a product feature here, and each one also keeps a WhatsApp session connected (capped by the session manager).
	defaultMaxInFlightStreams = 500
	// defaultMaxStreamLifetime ends a listen stream after an hour so an abandoned one frees its slot and its WhatsApp session; clients reconnect on their own.
	defaultMaxStreamLifetime = time.Hour
	// minStreamLifetime keeps a shorter lifetime from making every client reconnect in a loop.
	minStreamLifetime = time.Minute
	// defaultRateLimitGlobal is WhatsApp requests per minute across all users:
	// well under what one human-paced linked device per user sends.
	defaultRateLimitGlobal = 300
	// minMetricsPasswordLen resists online brute force on the basic-auth metrics endpoint.
	minMetricsPasswordLen = 16
	// minHealthPasswordLen resists online brute force on the basic-auth health endpoint.
	minHealthPasswordLen = 16

	// schemeHTTPS is required for the public base URL: it is also the OAuth issuer.
	schemeHTTPS = "https"
	// schemeHTTP is accepted only for loopback hosts, for local development.
	schemeHTTP = "http"
	// defaultMessageRetention is how long a chat's messages stay in memory by default
	// after the last message received, sent or fetched in that chat: the 6-hour window
	// the public texts state.
	defaultMessageRetention = 6 * time.Hour
	// maxMessageRetention is the longest accepted retention: the public texts state a
	// 6-hour window after a chat's last message, which a setting may shorten, never
	// lengthen. It equals msgbuf.MaxRetention,
	// which the buffer enforces too (a test keeps both equal).
	maxMessageRetention = 6 * time.Hour
	// minMessageRetention is the shortest accepted retention: the buffer purges one sweep
	// interval early and refuses less than two intervals, so a shorter value would purge
	// at every sweep; 5 minutes leaves room above that floor.
	minMessageRetention = 5 * time.Minute

	// maxAllowlistEntries bounds the read-only allowlist: it is a short operator-curated list.
	maxAllowlistEntries = 100
	// e164MinDigits and e164MaxDigits bound the digits after the plus: ITU-T E.164 allows
	// 15 digits at most, and no real number is shorter than 7.
	e164MinDigits = 7
	e164MaxDigits = 15
	// exampleRetention, exampleReadOnly and exampleAllowlist are well-formed values shown in errors.
	exampleRetention = "MESSAGE_RETENTION=2h"
	exampleReadOnly  = "READ_ONLY=true"
	exampleAllowlist = "READ_ONLY_ALLOWLIST=+33612345678,+4915112345678"
	// boolTrue and boolFalse are the only accepted spellings of a boolean READ_ONLY.
	boolTrue  = "true"
	boolFalse = "false"

	// maxProxyHeaderLen bounds --trusted-proxy-header: real client-address
	// headers (X-Forwarded-For, Fly-Client-IP, CF-Connecting-IP) are far shorter.
	maxProxyHeaderLen = 64
	// exampleProxyHeader is a well-formed value shown in errors.
	exampleProxyHeader = "TRUSTED_PROXY_HEADER=X-Forwarded-For"

	// redacted replaces each secret wherever a Config is printed or logged.
	redacted = "[redacted]"
)

// Flag names, also used to derive env var names and error messages.
const (
	flagBaseURL             = "base-url"
	flagListen              = "listen"
	flagDBPath              = "db-path"
	flagEnableDCR           = "enable-dcr"
	flagLogLevel            = "log-level"
	flagMetrics             = "metrics"
	flagMetricsPath         = "metrics-path"
	flagMetricsListen       = "metrics-listen"
	flagMetricsUser         = "metrics-user"
	flagMetricsPassword     = "metrics-password"
	flagMetricsPasswordFile = "metrics-password-file"
	flagHealthUser          = "health-user"
	flagHealthPassword      = "health-password"
	flagRateLimitReads      = "rate-limit-reads"
	flagRateLimitWrites     = "rate-limit-writes"
	flagRateLimitGlobal     = "rate-limit-global"
	flagMaxInFlightRequests = "max-in-flight-requests"
	flagMaxInFlightStreams  = "max-in-flight-streams"
	flagMaxStreamLifetime   = "max-stream-lifetime"
	flagGlobalSendPerHour   = "global-send-per-hour"
	flagGlobalSendPerDay    = "global-send-per-day"
	flagSiteURL             = "site-url"
	flagOpenAIAppsChallenge = "openai-apps-challenge"
	flagMessageRetention    = "message-retention"
	flagReadOnly            = "read-only"
	flagReadOnlyAllowlist   = "read-only-allowlist"
	flagTrustedProxyHeader  = "trusted-proxy-header"
)

// e164Pattern matches an E.164 number with its plus: a first digit 1-9, then
// e164MinDigits-1 to e164MaxDigits-1 more digits.
var e164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{` + strconv.Itoa(e164MinDigits-1) + `,` + strconv.Itoa(e164MaxDigits-1) + `}$`)

// headerNamePattern is an HTTP field name (RFC 9110 token).
var headerNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// loopbackHosts may use plain http in --base-url, for local development only.
var loopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true}

// logLevels lists the only accepted --log-level values; slog.Level.UnmarshalText
// would also accept offsets such as "info+2", which the spec does not allow.
var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// Config is the validated server configuration. Printing or logging it never
// shows a secret or a positional argument.
type Config struct {
	BaseURL        *url.URL
	Listen         string
	DBPath         string
	EncryptionKeys string
	EnableDCR      bool
	LogLevel       slog.Level
	Metrics        bool
	MetricsPath    string
	// MetricsListen is empty when metrics share the main listener.
	MetricsListen   string
	MetricsUser     string
	MetricsPassword string
	// HealthUser and HealthPassword protect GET /health with Basic auth; both
	// empty leave the route off (404).
	HealthUser      string
	HealthPassword  string
	RateLimitReads  int
	RateLimitWrites int
	// RateLimitGlobal caps requests per minute across all users.
	RateLimitGlobal int
	// MaxInFlightRequests caps the MCP requests running at once.
	MaxInFlightRequests int
	// MaxInFlightStreams caps the subscriptions/listen streams open at once;
	// it stays below MaxInFlightRequests, which counts them too.
	MaxInFlightStreams int
	// MaxStreamLifetime ends a listen stream this long after it opened.
	MaxStreamLifetime time.Duration
	// GlobalSendPerHour and GlobalSendPerDay cap the messages sent across all
	// users per sliding hour and day; GlobalSendPerHour <= GlobalSendPerDay.
	GlobalSendPerHour int
	GlobalSendPerDay  int
	// SiteURL is where GET / redirects; required by serve, nil for the offline commands.
	SiteURL *url.URL
	// OpenAIAppsChallenge is the domain-verification token served at
	// /.well-known/openai-apps-challenge; empty (nullable) serves nothing.
	OpenAIAppsChallenge string
	// MessageRetention is how long message content stays in memory, between
	// minMessageRetention and maxMessageRetention.
	MessageRetention time.Duration
	// ReadOnly disables sending messages.
	ReadOnly bool
	// ReadOnlyAllowlist holds the E.164 numbers that keep sending while ReadOnly is
	// set. Always empty when ReadOnly is false. Phone numbers are personal data:
	// printing shows the count only.
	ReadOnlyAllowlist []string
	// TrustedProxyHeader names the request header in which the reverse proxy
	// in front of the server writes the client address, in canonical form;
	// empty (the default) trusts no header and uses the connection's address.
	TrustedProxyHeader string
	// IgnoredAllowlist counts the allowlist entries dropped because ReadOnly is
	// false, so startup can warn once with the count.
	IgnoredAllowlist int
	// Args holds the positional arguments left after the flags.
	Args []string
}

// String implements fmt.Stringer without the secrets, so %v and %+v of a
// Config are safe to log. It prints the LogValue fields.
func (c Config) String() string {
	var b strings.Builder

	b.WriteString("config.Config{")

	for i, a := range c.logAttrs() {
		if i > 0 {
			b.WriteByte(' ')
		}

		b.WriteString(a.String())
	}

	b.WriteByte('}')

	return b.String()
}

// GoString implements fmt.GoStringer without the secrets, for %#v.
func (c Config) GoString() string {
	return c.String()
}

// LogValue implements slog.LogValuer without the secrets.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(c.logAttrs()...)
}

// logAttrs lists the fields String and LogValue show. A field missing here
// is never printed, so a new secret stays hidden until listed as redacted.
func (c Config) logAttrs() []slog.Attr {
	return []slog.Attr{
		slog.String("base_url", printedURL(c.BaseURL)),
		slog.String("listen", c.Listen),
		slog.String("db_path", c.DBPath),
		slog.String("encryption_keys", redacted),
		slog.Bool("enable_dcr", c.EnableDCR),
		slog.String("log_level", c.LogLevel.String()),
		slog.Bool("metrics", c.Metrics),
		slog.String("metrics_path", c.MetricsPath),
		slog.String("metrics_listen", c.MetricsListen),
		slog.String("metrics_user", c.MetricsUser),
		slog.String("metrics_password", redacted),
		slog.String("health_user", c.HealthUser),
		slog.String("health_password", redacted),
		slog.Int("rate_limit_reads", c.RateLimitReads),
		slog.Int("rate_limit_writes", c.RateLimitWrites),
		slog.Int("rate_limit_global", c.RateLimitGlobal),
		slog.Int("max_in_flight_requests", c.MaxInFlightRequests),
		slog.Int("max_in_flight_streams", c.MaxInFlightStreams),
		slog.String("max_stream_lifetime", c.MaxStreamLifetime.String()),
		slog.Int("global_send_per_hour", c.GlobalSendPerHour),
		slog.Int("global_send_per_day", c.GlobalSendPerDay),
		slog.String("site_url", printedURL(c.SiteURL)),
		slog.String("openai_apps_challenge", c.OpenAIAppsChallenge),
		slog.String("message_retention", c.MessageRetention.String()),
		slog.Bool("read_only", c.ReadOnly),
		// A count only: the entries are phone numbers.
		slog.Int("read_only_allowlist", len(c.ReadOnlyAllowlist)),
		slog.Int("ignored_allowlist", c.IgnoredAllowlist),
		slog.String("trusted_proxy_header", c.TrustedProxyHeader),
		// A count only: an argument names a user (disconnect).
		slog.Int("args", len(c.Args)),
	}
}

// printedURL renders u for String and LogValue: empty when nil, any
// userinfo password masked.
func printedURL(u *url.URL) string {
	if u == nil {
		return ""
	}

	return u.Redacted()
}

// ReadOnlyAllows reports whether number (E.164, with its plus) keeps sending in read-only mode.
func (c Config) ReadOnlyAllows(number string) bool {
	return number != "" && slices.Contains(c.ReadOnlyAllowlist, number)
}

// EnvName returns the env var read for a flag: the flag name in upper snake case, no prefix.
func EnvName(flagName string) string {
	return strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// raw holds flag values before validation.
type raw struct {
	baseURL, listen, dbPath, logLevel                                     string
	metricsPath, metricsListen, metricsUser                               string
	metricsPassword, metricsPasswordFile                                  string
	healthUser, healthPassword                                            string
	siteURL, openAIAppsChallenge                                          string
	messageRetention, readOnlyAllowlist                                   string
	trustedProxyHeader                                                    string
	readOnly                                                              bool
	enableDCR, metrics                                                    bool
	rateLimitReads, rateLimitWrites, rateLimitGlobal, maxInFlightRequests int
	globalSendPerHour, globalSendPerDay                                   int
	maxInFlightStreams                                                    int
	maxStreamLifetime                                                     time.Duration
}

// newFlagSet registers every flag with its default taken from the env var when
// set, so flag.Parse lets an explicit flag override the env value.
func newFlagSet(getenv func(string) string, r *raw) (*flag.FlagSet, error) {
	fs := flag.NewFlagSet("whatsapp-mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	str := func(p *string, name, def, usage string) {
		if v := getenv(EnvName(name)); v != "" {
			def = v
		}

		fs.StringVar(p, name, def, usage)
	}

	var errs []error

	boolean := func(p *bool, name string, def bool, usage string) {
		if v := getenv(EnvName(name)); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: invalid boolean %q", EnvName(name), v))
			} else {
				def = b
			}
		}

		fs.BoolVar(p, name, def, usage)
	}
	// A read-only flag takes only the exact words true and false, from the
	// env var as from the command line; the bare --read-only means true.
	strict := func(p *bool, name, example, usage string) {
		if v := getenv(EnvName(name)); v != "" {
			b, err := parseStrictBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: invalid value %q (want true or false, e.g. %s)", EnvName(name), v, example))
			} else {
				*p = b
			}
		}

		fs.Var(&strictBool{p: p, example: example}, name, usage)
	}
	integer := func(p *int, name string, def int, usage string) {
		if v := getenv(EnvName(name)); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: invalid integer %q", EnvName(name), v))
			} else {
				def = n
			}
		}

		fs.IntVar(p, name, def, usage)
	}

	duration := func(p *time.Duration, name string, def time.Duration, usage string) {
		if v := getenv(EnvName(name)); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: invalid duration %q", EnvName(name), v))
			} else {
				def = d
			}
		}

		fs.DurationVar(p, name, def, usage)
	}

	listenDefault := defaultListen
	if port := getenv(envPort); port != "" {
		listenDefault = net.JoinHostPort(portListenHost, port)
	}

	str(&r.baseURL, flagBaseURL, "", "public HTTPS URL without a path, also the OAuth issuer (required)")
	str(&r.listen, flagListen, listenDefault, "listen address")
	str(&r.dbPath, flagDBPath, defaultDBPath, "SQLite file")
	boolean(&r.enableDCR, flagEnableDCR, true, "enable OAuth Dynamic Client Registration")
	str(&r.logLevel, flagLogLevel, defaultLogLevel, "debug, info, warn or error")
	boolean(&r.metrics, flagMetrics, false, "enable the Prometheus endpoint")
	str(&r.metricsPath, flagMetricsPath, defaultMetricsPath, "metrics endpoint path")
	str(&r.metricsListen, flagMetricsListen, "", "separate metrics listen address (default: main listener)")
	str(&r.metricsUser, flagMetricsUser, "", "metrics basic-auth user (required with --metrics)")
	str(&r.metricsPassword, flagMetricsPassword, "", "metrics basic-auth password, 16+ characters")
	str(&r.metricsPasswordFile, flagMetricsPasswordFile, "", "file holding the metrics basic-auth password")
	str(&r.healthUser, flagHealthUser, "", "health endpoint basic-auth user (empty: GET /health is off)")
	str(&r.healthPassword, flagHealthPassword, "", "health endpoint basic-auth password, 16+ characters")
	integer(&r.rateLimitReads, flagRateLimitReads, defaultRateLimitReads, "per-user reads per minute")
	integer(&r.rateLimitWrites, flagRateLimitWrites, defaultRateLimitWrites, "per-user writes per minute")
	integer(&r.rateLimitGlobal, flagRateLimitGlobal, defaultRateLimitGlobal, "requests per minute across all users")
	integer(&r.maxInFlightRequests, flagMaxInFlightRequests, defaultMaxInFlightRequests, "MCP requests running at once across all users")
	integer(&r.maxInFlightStreams, flagMaxInFlightStreams, defaultMaxInFlightStreams, "subscriptions/listen streams open at once across all users; below --max-in-flight-requests")
	duration(&r.maxStreamLifetime, flagMaxStreamLifetime, defaultMaxStreamLifetime, "time after which a subscriptions/listen stream is ended, 1m or more (1h, 30m)")
	integer(&r.globalSendPerHour, flagGlobalSendPerHour, limits.DefaultGlobalSendsPerHour, "messages sent per hour across all users")
	integer(&r.globalSendPerDay, flagGlobalSendPerDay, limits.DefaultGlobalSendsPerDay, "messages sent per day across all users")
	str(&r.siteURL, flagSiteURL, "", "website URL that GET / redirects to")
	str(&r.openAIAppsChallenge, flagOpenAIAppsChallenge, "", "OpenAI domain-verification token served at /.well-known/openai-apps-challenge (empty: 404)")

	str(&r.messageRetention, flagMessageRetention, defaultMessageRetention.String(), "how long message content stays in memory, 5m to 6h")
	strict(&r.readOnly, flagReadOnly, exampleReadOnly, "disable sending messages (true or false)")
	str(&r.readOnlyAllowlist, flagReadOnlyAllowlist, "", "comma-separated E.164 numbers that keep sending in read-only mode")
	str(&r.trustedProxyHeader, flagTrustedProxyHeader, "",
		"header where the reverse proxy writes the client address, e.g. X-Forwarded-For (empty: trust no header; set it only behind a proxy that writes it)")

	return fs, errors.Join(errs...)
}

// parseStrictBool accepts only "true" and "false", unlike strconv.ParseBool,
// which also takes 1, t, T, TRUE and more.
func parseStrictBool(s string) (bool, error) {
	switch s {
	case boolTrue:
		return true, nil
	case boolFalse:
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", s)
	}
}

// strictBool is a flag.Value that accepts only true or false; as a boolean
// flag it also allows the bare form (--read-only).
type strictBool struct {
	p       *bool
	example string
}

func (b *strictBool) String() string {
	if b == nil || b.p == nil {
		return boolFalse
	}

	return strconv.FormatBool(*b.p)
}

func (b *strictBool) Set(s string) error {
	v, err := parseStrictBool(s)
	if err != nil {
		return fmt.Errorf("want true or false, e.g. %s", b.example)
	}

	*b.p = v

	return nil
}

// IsBoolFlag lets the flag package accept --read-only without a value.
func (b *strictBool) IsBoolFlag() bool { return true }

// parseMessageRetention parses and bounds --message-retention.
func parseMessageRetention(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q (e.g. %s)", EnvName(flagMessageRetention), raw, exampleRetention)
	}

	if d > maxMessageRetention {
		return 0, fmt.Errorf("%s must be at most %s, got %s", EnvName(flagMessageRetention), maxMessageRetention, d)
	}

	if d < minMessageRetention {
		return 0, fmt.Errorf("%s must be at least %s, got %s", EnvName(flagMessageRetention), minMessageRetention, d)
	}

	return d, nil
}

// applyProxyHeader sets cfg.TrustedProxyHeader from raw.
func applyProxyHeader(cfg *Config, raw string) []error {
	header, err := parseProxyHeader(raw)
	if err != nil {
		return []error{err}
	}

	cfg.TrustedProxyHeader = header

	return nil
}

// parseProxyHeader checks --trusted-proxy-header is an HTTP header name and
// returns it in canonical form; empty stays empty (off).
func parseProxyHeader(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", nil
	}

	if len(name) > maxProxyHeaderLen || !headerNamePattern.MatchString(name) {
		return "", fmt.Errorf("%s: invalid header name (letters, digits and -, at most %d bytes), e.g. %s",
			EnvName(flagTrustedProxyHeader), maxProxyHeaderLen, exampleProxyHeader)
	}

	return http.CanonicalHeaderKey(name), nil
}

// parseAllowlist parses --read-only-allowlist: comma-separated E.164 numbers,
// empty entries skipped, duplicates dropped. An error names the position of the
// bad entry, never its value, since numbers are personal data.
func parseAllowlist(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	var (
		list []string
		seen = map[string]bool{}
		n    int
	)

	for i, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		n++
		if n > maxAllowlistEntries {
			return nil, fmt.Errorf("%s: at most %d numbers", EnvName(flagReadOnlyAllowlist), maxAllowlistEntries)
		}

		if !e164Pattern.MatchString(entry) {
			return nil, fmt.Errorf("%s: entry %d (counting from 1 in the comma-separated list) is not an E.164 number "+
				"(plus sign, then %d to %d digits, no spaces), e.g. %s",
				EnvName(flagReadOnlyAllowlist), i+1, e164MinDigits, e164MaxDigits, exampleAllowlist)
		}

		if !seen[entry] {
			seen[entry] = true

			list = append(list, entry)
		}
	}

	return list, nil
}

// Usage writes the subcommands, the flag list and the env-only secrets to w.
func Usage(w io.Writer) {
	fs, err := newFlagSet(func(string) string { return "" }, &raw{})
	if err != nil {
		_, _ = fmt.Fprintln(w, err)
		return
	}

	_, _ = fmt.Fprintf(w, "Commands: %s\n\n", commandsUsage)

	fs.SetOutput(w)
	fs.PrintDefaults()

	_, _ = fmt.Fprint(w, "\nEvery flag also reads an env var named after it in upper snake case (--db-path: DB_PATH); the flag wins.\n")
	_, _ = fmt.Fprintf(w, "Env only (required): %s\n", envEncryptionKeys)
}

// commandsUsage lists every subcommand with its arguments, for Usage.
const commandsUsage = "serve (default), genkey, rekey, disconnect <user-id-or-e164-number>, version"

// Subcommands that read configuration. genkey and version need none.
const (
	CmdServe      = "serve"
	CmdDisconnect = "disconnect"
	// CmdRekey re-encrypts the stored session secrets under the active key,
	// offline: it refuses to run while serve holds the database.
	CmdRekey = "rekey"
)

// Keys of the values a command may require; flags carry a "--" prefix in errors.
const (
	reqBaseURL        = "--" + flagBaseURL
	reqSiteURL        = "--" + flagSiteURL
	reqDBPath         = "--" + flagDBPath
	reqEncryptionKeys = envEncryptionKeys
)

// commandSpec lists what each command needs, so offline maintenance commands
// do not demand server-only settings such as --base-url.
type commandSpec struct {
	required []string
	// nargs is the exact number of positional arguments accepted.
	nargs int
	// argsUsage names the positional arguments in error messages.
	argsUsage string
}

var commandSpecs = map[string]commandSpec{
	CmdServe: {required: []string{
		reqBaseURL, reqSiteURL, reqDBPath,
		reqEncryptionKeys,
	}},
	CmdRekey: {required: []string{reqDBPath, reqEncryptionKeys}},
	CmdDisconnect: {
		required:  []string{reqDBPath, reqEncryptionKeys},
		nargs:     1,
		argsUsage: "<user-id-or-e164-number>",
	},
}

// validateOpenAIAppsChallenge rejects a token with inner whitespace. OpenAI
// compares the served body to the token byte for byte, so such a token could
// never match and is a configuration mistake.
func validateOpenAIAppsChallenge(cfg Config) []error {
	if strings.ContainsAny(cfg.OpenAIAppsChallenge, " \t\r\n") {
		return []error{fmt.Errorf("--%s must not contain whitespace", flagOpenAIAppsChallenge)}
	}

	return nil
}

// Load parses args (without the subcommand) and env into a validated Config
// for cmd. Flags must come before positional arguments, which land in
// Config.Args. It returns flag.ErrHelp when -h or --help is given.
func Load(cmd string, args []string, getenv func(string) string) (Config, error) {
	spec, ok := commandSpecs[cmd]
	if !ok {
		return Config{}, fmt.Errorf("unknown command %q", cmd)
	}

	var r raw

	fs, err := newFlagSet(getenv, &r)
	if err != nil {
		return Config{}, err
	}

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	cfg := Config{
		Listen:              r.listen,
		DBPath:              r.dbPath,
		EncryptionKeys:      strings.TrimSpace(getenv(envEncryptionKeys)),
		EnableDCR:           r.enableDCR,
		Metrics:             r.metrics,
		MetricsPath:         r.metricsPath,
		MetricsListen:       r.metricsListen,
		MetricsUser:         r.metricsUser,
		HealthUser:          r.healthUser,
		HealthPassword:      r.healthPassword,
		RateLimitReads:      r.rateLimitReads,
		RateLimitWrites:     r.rateLimitWrites,
		RateLimitGlobal:     r.rateLimitGlobal,
		MaxInFlightRequests: r.maxInFlightRequests,
		MaxInFlightStreams:  r.maxInFlightStreams,
		MaxStreamLifetime:   r.maxStreamLifetime,
		// Both quotas are checked in validateRates.
		GlobalSendPerHour: r.globalSendPerHour,
		GlobalSendPerDay:  r.globalSendPerDay,
		// Surrounding whitespace, such as a newline from a secret file, is cut.
		OpenAIAppsChallenge: strings.TrimSpace(r.openAIAppsChallenge),
		ReadOnly:            r.readOnly,
		Args:                fs.Args(),
	}

	errs := validateArgs(cmd, spec, cfg.Args)
	errs = append(errs, validateRequired(spec, &r, cfg)...)

	if r.baseURL != "" {
		u, err := parseBaseURL(r.baseURL)
		if err != nil {
			errs = append(errs, err)
		}

		cfg.BaseURL = u
	}

	if siteURL := strings.TrimSpace(r.siteURL); siteURL != "" {
		u, err := parseHTTPSURL(flagSiteURL, siteURL)
		if err != nil {
			errs = append(errs, err)
		}

		cfg.SiteURL = u
	}

	errs = append(errs, validateOpenAIAppsChallenge(cfg)...)

	errs = append(errs, applyProxyHeader(&cfg, r.trustedProxyHeader)...)

	errs = append(errs, applyPrivacySettings(&cfg, r.messageRetention, r.readOnlyAllowlist)...)

	level, ok := logLevels[strings.ToLower(r.logLevel)]
	if !ok {
		errs = append(errs, fmt.Errorf("--%s: invalid value %q (want debug, info, warn or error)", flagLogLevel, r.logLevel))
	}

	cfg.LogLevel = level

	errs = append(errs, validateRates(cfg)...)

	if !strings.HasPrefix(cfg.MetricsPath, "/") {
		errs = append(errs, fmt.Errorf("--%s must start with /, got %q", flagMetricsPath, cfg.MetricsPath))
	}

	password, err := metricsPassword(r.metricsPassword, r.metricsPasswordFile)
	if err != nil {
		errs = append(errs, err)
	}

	cfg.MetricsPassword = password
	if cfg.Metrics {
		errs = append(errs, validateMetricsAuth(cfg.MetricsUser, cfg.MetricsPassword)...)
	}

	errs = append(errs, validateHealthAuth(cfg.HealthUser, cfg.HealthPassword)...)

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// applyPrivacySettings sets the retention and the read-only allowlist on cfg
// (cfg.ReadOnly already set). A malformed allowlist is refused even when
// read-only mode is off, so a typo cannot hide until the mode is switched on.
func applyPrivacySettings(cfg *Config, retentionRaw, allowlistRaw string) []error {
	var errs []error

	retention, err := parseMessageRetention(retentionRaw)
	if err != nil {
		errs = append(errs, err)
	}

	cfg.MessageRetention = retention

	allowlist, err := parseAllowlist(allowlistRaw)
	if err != nil {
		errs = append(errs, err)
	}

	if cfg.ReadOnly {
		cfg.ReadOnlyAllowlist = allowlist
	} else {
		cfg.IgnoredAllowlist = len(allowlist)
	}

	return errs
}

// validateArgs checks the positional argument count against the command spec.
func validateArgs(cmd string, spec commandSpec, args []string) []error {
	switch {
	case len(args) == spec.nargs:
		return nil
	case spec.nargs == 0:
		return []error{fmt.Errorf("%s: unexpected argument %q (flags must come first)", cmd, args[0])}
	default:
		return []error{fmt.Errorf("%s: want exactly %d argument %s, got %d", cmd, spec.nargs, spec.argsUsage, len(args))}
	}
}

// validateRequired reports every value the command requires but finds empty.
func validateRequired(spec commandSpec, r *raw, cfg Config) []error {
	values := map[string]string{
		reqBaseURL:        r.baseURL,
		reqSiteURL:        strings.TrimSpace(r.siteURL),
		reqDBPath:         cfg.DBPath,
		reqEncryptionKeys: cfg.EncryptionKeys,
	}

	var errs []error

	for _, name := range spec.required {
		if values[name] == "" {
			errs = append(errs, fmt.Errorf("%s is required", name))
		}
	}

	return errs
}

// validateRates requires every rate limit to be positive.
func validateRates(cfg Config) []error {
	var errs []error

	if cfg.RateLimitReads <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagRateLimitReads, cfg.RateLimitReads))
	}

	if cfg.RateLimitWrites <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagRateLimitWrites, cfg.RateLimitWrites))
	}

	if cfg.RateLimitGlobal <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagRateLimitGlobal, cfg.RateLimitGlobal))
	}

	if cfg.MaxInFlightRequests <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagMaxInFlightRequests, cfg.MaxInFlightRequests))
	}

	if cfg.MaxInFlightStreams <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagMaxInFlightStreams, cfg.MaxInFlightStreams))
	} else if cfg.MaxInFlightRequests > 0 && cfg.MaxInFlightStreams >= cfg.MaxInFlightRequests {
		// Streams count in the request cap: equal values let streams take every slot.
		errs = append(errs, fmt.Errorf("--%s (%d) must be lower than --%s (%d)", flagMaxInFlightStreams, cfg.MaxInFlightStreams, flagMaxInFlightRequests, cfg.MaxInFlightRequests))
	}

	if cfg.MaxStreamLifetime < minStreamLifetime {
		errs = append(errs, fmt.Errorf("--%s must be at least %s, got %s", flagMaxStreamLifetime, minStreamLifetime, cfg.MaxStreamLifetime))
	}

	return append(errs, validateSendQuota(cfg)...)
}

// validateSendQuota requires positive global send quotas, the hourly one at
// most the daily one.
func validateSendQuota(cfg Config) []error {
	var errs []error

	if cfg.GlobalSendPerHour <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagGlobalSendPerHour, cfg.GlobalSendPerHour))
	}

	if cfg.GlobalSendPerDay <= 0 {
		errs = append(errs, fmt.Errorf("--%s must be positive, got %d", flagGlobalSendPerDay, cfg.GlobalSendPerDay))
	}

	if cfg.GlobalSendPerHour > cfg.GlobalSendPerDay {
		errs = append(errs, fmt.Errorf("--%s (%d) must be at most --%s (%d)",
			flagGlobalSendPerHour, cfg.GlobalSendPerHour, flagGlobalSendPerDay, cfg.GlobalSendPerDay))
	}

	return errs
}

// parseBaseURL accepts what parseHTTPSURL accepts, as an origin alone with at
// most a trailing slash: the base URL is the OAuth issuer, to which every
// endpoint path is appended, and the authorization server refuses an issuer
// with a path, query or fragment.
func parseBaseURL(raw string) (*url.URL, error) {
	u, err := parseHTTPSURL(flagBaseURL, raw)
	if err != nil {
		return nil, err
	}

	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil ||
		strings.ContainsAny(raw, "?#") {
		return nil, fmt.Errorf("--%s: %q must be an origin, without a path, query, fragment or user", flagBaseURL, raw)
	}

	return u, nil
}

// parseHTTPSURL requires an absolute https URL, or http on a loopback host.
// flagName names the offending flag in errors.
func parseHTTPSURL(flagName, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", flagName, err)
	}

	if u.Host == "" {
		return nil, fmt.Errorf("--%s: %q has no host", flagName, raw)
	}

	switch u.Scheme {
	case schemeHTTPS:
	case schemeHTTP:
		if !loopbackHosts[u.Hostname()] {
			return nil, fmt.Errorf("--%s: %q must use https (http allowed only for localhost and 127.0.0.1)", flagName, raw)
		}
	default:
		return nil, fmt.Errorf("--%s: %q must use https", flagName, raw)
	}

	return u, nil
}

// metricsPassword resolves the password from the flag or the file, never both.
func metricsPassword(value, path string) (string, error) {
	if value != "" && path != "" {
		return "", fmt.Errorf("--%s and --%s are mutually exclusive", flagMetricsPassword, flagMetricsPasswordFile)
	}

	if path == "" {
		return value, nil
	}
	// The path comes from the operator's own configuration, not from a request.
	b, err := os.ReadFile(path) //nolint:gosec // G304: operator-supplied path
	if err != nil {
		return "", fmt.Errorf("--%s: %w", flagMetricsPasswordFile, err)
	}

	return strings.TrimSpace(string(b)), nil
}

func validateMetricsAuth(user, password string) []error {
	var errs []error
	if user == "" {
		errs = append(errs, fmt.Errorf("--%s is required with --%s", flagMetricsUser, flagMetrics))
	}

	switch {
	case password == "":
		errs = append(errs, fmt.Errorf("--%s or --%s is required with --%s", flagMetricsPassword, flagMetricsPasswordFile, flagMetrics))
	case utf8.RuneCountInString(password) < minMetricsPasswordLen:
		errs = append(errs, fmt.Errorf("--%s must be at least %d characters", flagMetricsPassword, minMetricsPasswordLen))
	}

	return errs
}

// validateHealthAuth checks the pair guarding GET /health: both empty (route
// off) or both set, with a password long enough to resist online guessing.
func validateHealthAuth(user, password string) []error {
	if user == "" && password == "" {
		return nil
	}

	var errs []error
	if user == "" {
		errs = append(errs, fmt.Errorf("--%s is required with --%s", flagHealthUser, flagHealthPassword))
	}

	switch {
	case password == "":
		errs = append(errs, fmt.Errorf("--%s is required with --%s", flagHealthPassword, flagHealthUser))
	case utf8.RuneCountInString(password) < minHealthPasswordLen:
		errs = append(errs, fmt.Errorf("--%s must be at least %d characters", flagHealthPassword, minHealthPasswordLen))
	}

	return errs
}
