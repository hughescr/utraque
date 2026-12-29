// Package config defines utraque's configuration surface: defaults, the
// UTRAQUE_-prefixed environment overrides, validation that rejects
// secret-shaped values, and redaction so a Config can be logged safely.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hughescr/utraque/internal/localaddr"
)

// Defaults. Every one is overridable by the matching Env* variable.
const (
	DefaultListen              = "127.0.0.1:8317"
	DefaultMaxBodyBytes        = 64 << 20 // 64 MiB
	DefaultUpstreamIdleTimeout = 120 * time.Second
	DefaultAnthropicBaseURL    = "https://api.anthropic.com"
	DefaultDeepSeekBaseURL     = "https://api.deepseek.com/anthropic"
	DefaultCCUsageRunner       = "bunx"
	DefaultCCUsageVersion      = "latest"
	DefaultCodexExecutable     = "codex"
	DefaultProviderCacheTTL    = 30 * time.Second
	DefaultProviderTimeout     = 90 * time.Second

	// DefaultIdleTimeout is 0 — self-exit off — on purpose. Idle self-exit
	// only makes sense once something can bring the daemon back: launchd
	// socket activation, which lands in a later phase. Until then a
	// non-zero default would silently kill a working proxy after a quiet
	// period and leave the next request with a connection refused. Set
	// UTRAQUE_IDLE_TIMEOUT explicitly to opt in.
	DefaultIdleTimeout = time.Duration(0)

	// DefaultLaunchdIdleTimeout is what the idle timeout becomes when launchd
	// handed us the listening socket and nothing set UTRAQUE_IDLE_TIMEOUT.
	// Under socket activation self-exit is free — launchd keeps the socket and
	// re-launches on the next connection — so an hour of quiet is a good
	// default there while remaining off for a manual start.
	DefaultLaunchdIdleTimeout = time.Hour

	// DefaultLaunchdSocketName is the key the plist's Sockets dictionary uses.
	// launchd addresses inherited sockets by that key, so the plist and the
	// binary have to agree on it.
	DefaultLaunchdSocketName = "Listener"

	DefaultLogLevel  = "info"
	DefaultLogFormat = "json"

	// Codex auth-leg defaults. The auth file is resolved from the environment
	// (see resolveCodexAuthFile) rather than being a fixed string, so it has no
	// Default* constant. ClientID is OpenAI's public Codex CLI OAuth client id,
	// not a secret.
	// DefaultCodexBaseURL is the undocumented Codex backend root the Codex CLI
	// itself uses, for both the model catalog and /responses. It is overridable
	// so tests (and only tests) can aim the leg at a fake upstream: the real
	// host is never contacted by the test suite. It restates
	// internal/codex/wire.DefaultBaseURL because config imports no internal
	// package; TestDefaultCodexBaseURLMatchesWire keeps the two in step.
	DefaultCodexBaseURL = "https://chatgpt.com/backend-api/codex"

	DefaultCodexTokenURL    = "https://auth.openai.com/oauth/token"
	DefaultCodexClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultCodexRefreshSkew = 120 * time.Second
	DefaultCodexLockTimeout = 10 * time.Second

	// Transport* are the accepted values of UTRAQUE_CODEX_TRANSPORT: which TLS
	// stack the Codex leg dials chatgpt.com with. They mirror the transport
	// package's Mode* constants, which config deliberately does not import —
	// this enum is validated here the same way log.level and log.format are.
	//
	// TransportModeStd is the standard library, the stack the whole proxy was built
	// and live-verified against. TransportModeUTLS presents a Chrome-shaped TLS
	// ClientHello instead, for the day Cloudflare fingerprint-gates a plain Go
	// client. Only the handshake differs — no forged browser headers — and a
	// hand-rolled TLS stack is a strictly larger attack surface, so it is never
	// the default.
	TransportModeStd  = "std"
	TransportModeUTLS = "utls"
	// TransportModeAuto starts on std and switches to uTLS, once and permanently,
	// the first time the upstream answers with a bot/TLS gate.
	TransportModeAuto = "auto"

	// DefaultCodexTransport is auto: no cost while no gate exists, no outage if
	// one appears. It is deliberately not utls — as of the live end-to-end
	// verification no gate has ever been observed on chatgpt.com.
	DefaultCodexTransport = TransportModeAuto

	// CodexDirName / CodexAuthFileName build the default {~/.codex}/auth.json
	// path. CODEX_HOME (the Codex CLI's own variable, unprefixed) overrides the
	// directory; UTRAQUE_CODEX_AUTH_FILE overrides the whole path.
	CodexDirName      = ".codex"
	CodexAuthFileName = "auth.json"

	// CodexCacheDirName / CodexCacheFileName build utraque's OWN catalog cache
	// path under the user cache directory. It is deliberately NOT the Codex
	// CLI's models_cache.json: utraque keeps its own file and never overwrites
	// the CLI's. UTRAQUE_CODEX_CACHE_FILE overrides the whole path.
	CodexCacheDirName  = "utraque"
	CodexCacheFileName = "models_cache.json"

	EnvPrefix = "UTRAQUE_"
)

// Environment variable names.
const (
	EnvListen                 = EnvPrefix + "LISTEN"
	EnvLocalToken             = EnvPrefix + "LOCAL_TOKEN"
	EnvMaxBodyBytes           = EnvPrefix + "MAX_BODY_BYTES"
	EnvUpstreamIdleTimeout    = EnvPrefix + "UPSTREAM_IDLE_TIMEOUT"
	EnvAnthropicBaseURL       = EnvPrefix + "ANTHROPIC_BASE_URL"
	EnvDeepSeekBaseURL        = EnvPrefix + "DEEPSEEK_BASE_URL"
	EnvDeepSeekAPIKeyFile     = EnvPrefix + "DEEPSEEK_API_KEY_FILE"
	EnvCCUsageRunner          = EnvPrefix + "CCUSAGE_RUNNER"
	EnvCCUsageExecutable      = EnvPrefix + "CCUSAGE_EXECUTABLE"
	EnvCCUsageVersion         = EnvPrefix + "CCUSAGE_VERSION"
	EnvCodexExecutable        = EnvPrefix + "CODEX_EXECUTABLE"
	EnvProviderReportCacheTTL = EnvPrefix + "PROVIDER_REPORT_CACHE_TTL"
	EnvProviderReportTimeout  = EnvPrefix + "PROVIDER_REPORT_TIMEOUT"
	EnvClaudePlan             = EnvPrefix + "CLAUDE_PLAN"
	EnvClaudePlanMultiplier   = EnvPrefix + "CLAUDE_PLAN_MULTIPLIER"
	EnvIdleTimeout            = EnvPrefix + "IDLE_TIMEOUT"
	EnvLaunchdSocketName      = EnvPrefix + "LAUNCHD_SOCKET"
	EnvLogLevel               = EnvPrefix + "LOG_LEVEL"
	EnvLogFormat              = EnvPrefix + "LOG_FORMAT"
	EnvLogFile                = EnvPrefix + "LOG_FILE"
	EnvPIDFile                = EnvPrefix + "PID_FILE"
	// EnvTraceDir turns on per-request trace dumps and names the directory
	// they are written to. It is deliberately its OWN variable rather than a
	// log level: raising the log level should never start writing prompt text
	// to disk, and turning tracing on should be an act with a name.
	EnvTraceDir = EnvPrefix + "TRACE_DIR"

	EnvCodexBaseURL       = EnvPrefix + "CODEX_BASE_URL"
	EnvCodexAuthFile      = EnvPrefix + "CODEX_AUTH_FILE"
	EnvCodexCacheFile     = EnvPrefix + "CODEX_CACHE_FILE"
	EnvCodexTokenURL      = EnvPrefix + "CODEX_TOKEN_URL"
	EnvCodexRefreshSkew   = EnvPrefix + "CODEX_REFRESH_SKEW"
	EnvCodexLockTimeout   = EnvPrefix + "CODEX_LOCK_TIMEOUT"
	EnvCodexTransport     = EnvPrefix + "CODEX_TRANSPORT"
	EnvCodexClientVersion = EnvPrefix + "CODEX_CLIENT_VERSION"

	// EnvRoutingAliasOverrides pins how irregular Codex slugs decompose into
	// aliases. See Routing.AliasOverrides for the format.
	EnvRoutingAliasOverrides = EnvPrefix + "ROUTING_ALIAS_OVERRIDES"

	// EnvCodexHome is the Codex CLI's own variable and is deliberately not
	// UTRAQUE_-prefixed: pointing utraque at the same CODEX_HOME the CLI uses
	// keeps both reading the one auth.json.
	EnvCodexHome = "CODEX_HOME"

	// EnvDeepSeekAPIKey is DeepSeek's conventional SDK variable. It is read
	// unprefixed so one credential can be shared with the vendor's own tools.
	EnvDeepSeekAPIKey = "DEEPSEEK_API_KEY"
)

// Limits bounds what a single request may cost us.
type Limits struct {
	MaxBodyBytes        int64         // UTRAQUE_MAX_BODY_BYTES
	UpstreamIdleTimeout time.Duration // UTRAQUE_UPSTREAM_IDLE_TIMEOUT
}

// Anthropic configures the pass-through leg.
type Anthropic struct {
	BaseURL string // UTRAQUE_ANTHROPIC_BASE_URL
}

// DeepSeek configures the dedicated Anthropic-compatible API leg. APIKey is a
// secret and is never rendered by String or LogValue. APIKeyFile records only
// the source path when the explicit file setting was used.
type DeepSeek struct {
	BaseURL    string // UTRAQUE_DEEPSEEK_BASE_URL
	APIKey     string // DEEPSEEK_API_KEY or the contents of APIKeyFile
	APIKeyFile string // UTRAQUE_DEEPSEEK_API_KEY_FILE
}

// Configured reports whether the DeepSeek leg has a usable credential.
func (d DeepSeek) Configured() bool { return d.APIKey != "" }

// Idle configures launchd-friendly self-exit. A Timeout of 0 disables it.
type Idle struct {
	Timeout time.Duration // UTRAQUE_IDLE_TIMEOUT

	// Explicit records that UTRAQUE_IDLE_TIMEOUT was actually set. It is what
	// lets socket activation supply DefaultLaunchdIdleTimeout without
	// overriding an operator who deliberately asked for 0 (never exit).
	Explicit bool
}

// Launchd configures macOS socket activation.
type Launchd struct {
	// SocketName is the plist Sockets key whose descriptors we adopt.
	// UTRAQUE_LAUNCHD_SOCKET. Irrelevant when not started by launchd.
	SocketName string
}

// Codex configures the Codex (OpenAI) auth leg: where the credential file
// lives, where refresh tokens are exchanged, and the timing knobs that govern
// pre-emptive refresh and cross-process locking. None of these fields is a
// secret — the tokens themselves live only in AuthFile on disk and are never
// held in Config.
type Codex struct {
	// BaseURL is the Codex backend root used for both the model catalog and the
	// /responses inference endpoint.
	BaseURL string
	// AuthFile is the absolute path to the Codex CLI credential file. It is
	// resolved from UTRAQUE_CODEX_AUTH_FILE, else CODEX_HOME/auth.json, else
	// ~/.codex/auth.json. Empty on a bare Default(); LoadFrom always fills it.
	AuthFile string
	// CacheFile is utraque's OWN catalog cache file (never the Codex CLI's
	// models_cache.json). Resolved from UTRAQUE_CODEX_CACHE_FILE, else a file
	// under the user cache directory. Empty disables the on-disk cache (the
	// catalog runs memory-only). Empty on a bare Default(); LoadFrom fills it
	// when a user cache directory is available.
	CacheFile string
	// TokenURL is the OAuth token endpoint used to exchange a refresh token.
	TokenURL string
	// ClientID is the public OAuth client id presented on refresh.
	ClientID string
	// RefreshSkew triggers a pre-emptive refresh once the access token is
	// within this long of expiry.
	RefreshSkew time.Duration
	// LockTimeout bounds how long a refresh waits for the cross-process
	// advisory file lock before giving up.
	LockTimeout time.Duration
	// Transport selects the TLS stack the leg dials the Codex backend with:
	// TransportModeAuto (default), TransportModeStd, or TransportModeUTLS.
	// UTRAQUE_CODEX_TRANSPORT.
	Transport string
	// ClientVersion is sent as the client_version query parameter on every
	// GET {base}/models request (see catalog.Options.ClientVersion) and is
	// also recorded in utraque's own on-disk catalog cache. Not a secret — it
	// is a Codex CLI version string. An empty value means production startup
	// must discover it by running Executable --version; an explicit
	// UTRAQUE_CODEX_CLIENT_VERSION bypasses discovery, then and later.
	//
	// Startup writes a discovered version back here, so after that point this
	// field alone no longer says whether the value was explicit. cmd/utraque
	// records that before discovering (a nil version probe means explicit) and
	// only a discovered version is re-resolved while the process runs.
	ClientVersion string
	// Executable is the Codex CLI binary. UTRAQUE_CODEX_EXECUTABLE. Startup
	// runs it (Executable --version) to discover ClientVersion when that is
	// not set explicitly, so a missing or misconfigured value blocks startup
	// in that case. Afterwards it is stat'ed before each catalog fetch and
	// re-run only when it changed on disk, so a Codex CLI upgrade reaches the
	// catalog without a restart. The provider report runs the same binary for
	// its isolated, short-lived app-server query. Under launchd this should
	// be an absolute path, because that PATH is intentionally narrow.
	Executable string
}

// AliasOverride pins how one Codex slug decomposes into router aliases, for a
// slug the alias grammar parses wrongly or not at all. No slug in the current
// catalog needs one, so none ship; "gpt-5.3-codex-spark", which did until it was
// retired upstream, is the worked example: two trailing tokens, with the codename
// "spark" rather than the last token "codex".
//
// Nothing here is a secret; it is a routing table, and it is logged in full.
type AliasOverride struct {
	// Slug is the upstream model slug the override applies to.
	Slug string
	// Codename is the rolling alias the slug should answer to ("spark").
	Codename string
	// Version is the version used to build the pinned alias ("5.3" gives
	// "spark-5.3") and to rank the slug for the rolling name.
	Version string
	// Modifier is a size/variant token ("mini") for a codename-less slug. It
	// never wins a bare codename alias.
	Modifier string
}

// String renders the override in the same syntax the environment accepts.
func (a AliasOverride) String() string {
	out := a.Slug + "=" + a.Codename + ":" + a.Version
	if a.Modifier != "" {
		out += ":" + a.Modifier
	}
	return out
}

// Routing configures how model names map onto upstream slugs.
type Routing struct {
	// AliasOverrides is the routing.alias_overrides escape hatch, read from
	// UTRAQUE_ROUTING_ALIAS_OVERRIDES as a comma-separated list of
	//
	//	<slug>=<codename>:<version>[:<modifier>]
	//
	// e.g. "gpt-5.3-codex-spark=spark:5.3". An override is consulted before the
	// grammar, so it is the way to make a newly-shipped irregular slug routable
	// without a new build.
	AliasOverrides []AliasOverride
}

// Log configures the slog handler and the per-request trace dumps.
type Log struct {
	Level  string // UTRAQUE_LOG_LEVEL:  debug|info|warn|error
	Format string // UTRAQUE_LOG_FORMAT: json|text
	// File is the path log records are appended to; empty (the default) means
	// stderr. UTRAQUE_LOG_FILE, with "~/" expansion. It is not opened here: an
	// unusable path falls back to stderr instead of stopping the start. The
	// file is reopened on SIGINFO (macOS) or SIGHUP (elsewhere).
	File string
	// PIDFile is where the pid is recorded so that a log rotator knows whom to
	// send that signal; empty (the default) means nowhere. UTRAQUE_PID_FILE,
	// with "~/" expansion. It has no effect without File.
	PIDFile string
	// TraceDir names the directory per-request trace dumps are written to;
	// empty (the default) means tracing is off. UTRAQUE_TRACE_DIR. A trace
	// holds the conversation in the clear, which is why this is its own
	// switch and not a log level (see internal/obs.NewTracer).
	TraceDir string
}

// The names that UTRAQUE_PROVIDER_REPORT_CACHE_TTL and
// UTRAQUE_PROVIDER_REPORT_TIMEOUT replaced. LoadFrom still reads them, but only
// when the replacement is unset, and reports the substitution through
// DeprecatedEnv so the caller can warn.
//
// deprecated: remove in the next release.
const (
	EnvProviderCacheTTL = EnvPrefix + "PROVIDER_CACHE_TTL"
	EnvProviderTimeout  = EnvPrefix + "PROVIDER_TIMEOUT"
)

// EnvAlias pairs a deprecated environment variable with the name that replaced
// it.
//
// deprecated: remove in the next release, with the aliases it describes.
type EnvAlias struct {
	Old, New string
}

// deprecatedEnvAliases is the whole list of renamed environment variables, in
// the order DeprecatedEnv reports them.
//
// deprecated: remove in the next release.
var deprecatedEnvAliases = []EnvAlias{
	{Old: EnvProviderCacheTTL, New: EnvProviderReportCacheTTL},
	{Old: EnvProviderTimeout, New: EnvProviderReportTimeout},
}

// DeprecatedEnv lists the deprecated environment variables LoadFrom would read
// from getenv in place of their replacements: each old name that is set while
// its new name is not. The caller logs one warning per entry once it has a
// logger; config itself never logs. An old name set alongside its replacement
// is not listed, because the replacement wins and the old value is ignored.
//
// deprecated: remove in the next release.
func DeprecatedEnv(getenv func(string) string) []EnvAlias {
	if getenv == nil {
		return nil
	}
	var used []EnvAlias
	for _, a := range deprecatedEnvAliases {
		if envKey(getenv, a.New) == a.Old {
			used = append(used, a)
		}
	}
	return used
}

// envKey returns the variable LoadFrom should read for key: key itself when it
// is set or has no deprecated alias, else the alias when that is set, else key.
//
// deprecated: remove in the next release, together with deprecatedEnvAliases,
// after which callers read key directly.
func envKey(getenv func(string) string, key string) string {
	if _, ok := lookup(getenv, key); ok {
		return key
	}
	for _, a := range deprecatedEnvAliases {
		if a.New != key {
			continue
		}
		if _, ok := lookup(getenv, a.Old); ok {
			return a.Old
		}
	}
	return key
}

// ProviderReport configures the loopback-only provider report. Every helper
// named here (the ccusage runner or binary, the Claude-plan label) is checked
// only when the endpoint is requested, so a missing or misconfigured one can
// never prevent inference from starting. The Codex executable the report also
// runs is not here: it belongs to Codex.Executable, because startup runs it to
// discover the catalog client version, and cmd/utraque hands it to the report
// as a dependency.
type ProviderReport struct {
	CCUsageRunner        string
	CCUsageExecutable    string
	CCUsageVersion       string
	CacheTTL             time.Duration
	Timeout              time.Duration
	ClaudePlan           string
	ClaudePlanMultiplier *float64
}

// Config is the whole configuration surface. LocalToken is a secret and is
// never rendered in full by String or LogValue.
type Config struct {
	Listen         string // UTRAQUE_LISTEN
	LocalToken     string // UTRAQUE_LOCAL_TOKEN (secret)
	Limits         Limits
	Anthropic      Anthropic
	DeepSeek       DeepSeek
	Codex          Codex
	Routing        Routing
	Idle           Idle
	Launchd        Launchd
	Log            Log
	ProviderReport ProviderReport
}

var (
	_ slog.LogValuer = Config{}
	_ fmt.Stringer   = Config{}
)

// Default returns the configuration used when no environment overrides are set.
func Default() Config {
	return Config{
		Listen: DefaultListen,
		Limits: Limits{
			MaxBodyBytes:        DefaultMaxBodyBytes,
			UpstreamIdleTimeout: DefaultUpstreamIdleTimeout,
		},
		Anthropic: Anthropic{BaseURL: DefaultAnthropicBaseURL},
		DeepSeek:  DeepSeek{BaseURL: DefaultDeepSeekBaseURL},
		Codex: Codex{
			// AuthFile is intentionally empty here: a bare Default() performs no
			// environment or filesystem lookups. LoadFrom resolves it.
			BaseURL:     DefaultCodexBaseURL,
			TokenURL:    DefaultCodexTokenURL,
			ClientID:    DefaultCodexClientID,
			RefreshSkew: DefaultCodexRefreshSkew,
			LockTimeout: DefaultCodexLockTimeout,
			Transport:   DefaultCodexTransport,
			Executable:  DefaultCodexExecutable,
		},
		Idle:    Idle{Timeout: DefaultIdleTimeout},
		Launchd: Launchd{SocketName: DefaultLaunchdSocketName},
		Log:     Log{Level: DefaultLogLevel, Format: DefaultLogFormat},
		ProviderReport: ProviderReport{
			CCUsageRunner: DefaultCCUsageRunner, CCUsageVersion: DefaultCCUsageVersion,
			CacheTTL: DefaultProviderCacheTTL, Timeout: DefaultProviderTimeout,
		},
	}
}

// Load reads the process environment.
func Load() (Config, error) { return LoadFrom(os.Getenv) }

// LoadFrom applies UTRAQUE_-prefixed overrides from getenv on top of Default
// and validates the result. An empty value counts as "not set", so a default
// cannot be overridden to the empty string.
func LoadFrom(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	c := Default()

	setString := func(key string, dst *string) {
		if v, ok := lookup(getenv, key); ok {
			*dst = v
		}
	}
	setString(EnvListen, &c.Listen)
	setString(EnvLocalToken, &c.LocalToken)
	setString(EnvAnthropicBaseURL, &c.Anthropic.BaseURL)
	setString(EnvDeepSeekBaseURL, &c.DeepSeek.BaseURL)
	setString(EnvCodexBaseURL, &c.Codex.BaseURL)
	setString(EnvCodexTokenURL, &c.Codex.TokenURL)
	setString(EnvCodexTransport, &c.Codex.Transport)
	setString(EnvCodexClientVersion, &c.Codex.ClientVersion)
	setString(EnvCodexExecutable, &c.Codex.Executable)
	setString(EnvLaunchdSocketName, &c.Launchd.SocketName)
	setString(EnvLogLevel, &c.Log.Level)
	setString(EnvLogFormat, &c.Log.Format)
	setString(EnvTraceDir, &c.Log.TraceDir)
	setString(EnvCCUsageRunner, &c.ProviderReport.CCUsageRunner)
	setString(EnvCCUsageExecutable, &c.ProviderReport.CCUsageExecutable)
	setString(EnvCCUsageVersion, &c.ProviderReport.CCUsageVersion)
	setString(EnvClaudePlan, &c.ProviderReport.ClaudePlan)

	c.Codex.AuthFile = resolveCodexAuthFile(getenv)
	c.Codex.CacheFile = resolveCodexCacheFile(getenv)
	if v, ok := lookup(getenv, EnvLogFile); ok {
		c.Log.File = expandHome(strings.TrimSpace(v), getenv)
	}
	if v, ok := lookup(getenv, EnvPIDFile); ok {
		c.Log.PIDFile = expandHome(strings.TrimSpace(v), getenv)
	}
	if v, ok := lookup(getenv, EnvDeepSeekAPIKeyFile); ok {
		c.DeepSeek.APIKeyFile = expandHome(strings.TrimSpace(v), getenv)
		key, err := os.ReadFile(c.DeepSeek.APIKeyFile)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", EnvDeepSeekAPIKeyFile, err)
		}
		c.DeepSeek.APIKey = strings.TrimSpace(string(key))
		if c.DeepSeek.APIKey == "" {
			return Config{}, fmt.Errorf("config: %s names an empty key file", EnvDeepSeekAPIKeyFile)
		}
	} else if v, ok := lookup(getenv, EnvDeepSeekAPIKey); ok {
		c.DeepSeek.APIKey = strings.TrimSpace(v)
	}

	if v, ok := lookup(getenv, EnvRoutingAliasOverrides); ok {
		overrides, err := parseAliasOverrides(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", EnvRoutingAliasOverrides, err)
		}
		c.Routing.AliasOverrides = overrides
	}

	if v, ok := lookup(getenv, EnvMaxBodyBytes); ok {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("config: %s: %w", EnvMaxBodyBytes, err)
		}
		c.Limits.MaxBodyBytes = n
	}

	setDuration := func(key string, dst *time.Duration) error {
		v, ok := lookup(getenv, key)
		if !ok {
			return nil
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("config: %s: %w", key, err)
		}
		*dst = d
		return nil
	}
	if err := setDuration(EnvUpstreamIdleTimeout, &c.Limits.UpstreamIdleTimeout); err != nil {
		return Config{}, err
	}
	// The idle timeout tracks whether it was set as well as what it is: an
	// explicit 0 means "never self-exit" and must survive socket activation
	// substituting DefaultLaunchdIdleTimeout for an unset value.
	if err := setDuration(EnvIdleTimeout, &c.Idle.Timeout); err != nil {
		return Config{}, err
	}
	if _, ok := lookup(getenv, EnvIdleTimeout); ok {
		c.Idle.Explicit = true
	}
	if err := setDuration(EnvCodexRefreshSkew, &c.Codex.RefreshSkew); err != nil {
		return Config{}, err
	}
	if err := setDuration(EnvCodexLockTimeout, &c.Codex.LockTimeout); err != nil {
		return Config{}, err
	}
	// envKey lets the deprecated UTRAQUE_PROVIDER_* names stand in for these
	// two while nothing sets the replacement; a parse error names whichever
	// variable was actually read.
	if err := setDuration(envKey(getenv, EnvProviderReportCacheTTL), &c.ProviderReport.CacheTTL); err != nil {
		return Config{}, err
	}
	if err := setDuration(envKey(getenv, EnvProviderReportTimeout), &c.ProviderReport.Timeout); err != nil {
		return Config{}, err
	}
	if v, ok := lookup(getenv, EnvClaudePlanMultiplier); ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return Config{}, fmt.Errorf("config: %s must be a finite number", EnvClaudePlanMultiplier)
		}
		c.ProviderReport.ClaudePlanMultiplier = &f
	}

	c.Codex.BaseURL = strings.TrimRight(strings.TrimSpace(c.Codex.BaseURL), "/")
	c.Codex.TokenURL = strings.TrimRight(strings.TrimSpace(c.Codex.TokenURL), "/")
	c.Codex.Transport = strings.ToLower(strings.TrimSpace(c.Codex.Transport))
	c.Codex.ClientVersion = strings.TrimSpace(c.Codex.ClientVersion)
	c.Codex.Executable = strings.TrimSpace(c.Codex.Executable)
	c.Listen = strings.TrimSpace(c.Listen)
	c.Launchd.SocketName = strings.TrimSpace(c.Launchd.SocketName)
	c.Log.Level = strings.ToLower(strings.TrimSpace(c.Log.Level))
	c.Log.Format = strings.ToLower(strings.TrimSpace(c.Log.Format))
	c.Log.TraceDir = strings.TrimSpace(c.Log.TraceDir)
	c.Anthropic.BaseURL = strings.TrimRight(strings.TrimSpace(c.Anthropic.BaseURL), "/")
	c.DeepSeek.BaseURL = strings.TrimRight(strings.TrimSpace(c.DeepSeek.BaseURL), "/")
	c.ProviderReport.CCUsageRunner = strings.TrimSpace(c.ProviderReport.CCUsageRunner)
	c.ProviderReport.CCUsageExecutable = strings.TrimSpace(c.ProviderReport.CCUsageExecutable)
	c.ProviderReport.CCUsageVersion = strings.TrimSpace(c.ProviderReport.CCUsageVersion)
	c.ProviderReport.ClaudePlan = strings.TrimSpace(c.ProviderReport.ClaudePlan)

	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func lookup(getenv func(string) string, key string) (string, bool) {
	v := getenv(key)
	if v == "" {
		return "", false
	}
	return v, true
}

// resolveCodexAuthFile picks the Codex credential path, most specific first:
// UTRAQUE_CODEX_AUTH_FILE, else CODEX_HOME/auth.json, else ~/.codex/auth.json.
// A leading "~/" is expanded against the resolved home directory. The result
// is a path only; the file is neither opened nor required to exist here.
func resolveCodexAuthFile(getenv func(string) string) string {
	if v, ok := lookup(getenv, EnvCodexAuthFile); ok {
		return expandHome(strings.TrimSpace(v), getenv)
	}
	if v, ok := lookup(getenv, EnvCodexHome); ok {
		return filepath.Join(expandHome(strings.TrimSpace(v), getenv), CodexAuthFileName)
	}
	return filepath.Join(homeDir(getenv), CodexDirName, CodexAuthFileName)
}

// resolveCodexCacheFile picks utraque's own catalog cache path:
// UTRAQUE_CODEX_CACHE_FILE if set (with "~/" expansion), else a file under the
// OS user cache directory. When no cache directory can be determined the result
// is empty, which the catalog treats as "memory only". This is never the Codex
// CLI's models_cache.json.
func resolveCodexCacheFile(getenv func(string) string) string {
	if v, ok := lookup(getenv, EnvCodexCacheFile); ok {
		return expandHome(strings.TrimSpace(v), getenv)
	}
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, CodexCacheDirName, CodexCacheFileName)
}

// parseAliasOverrides reads the comma-separated
// "<slug>=<codename>:<version>[:<modifier>]" list. It rejects anything it
// cannot place rather than silently dropping it: a typo here means a model that
// does not route, and a startup failure names the problem while a silent skip
// hides it until someone picks the model.
func parseAliasOverrides(raw string) ([]AliasOverride, error) {
	var out []AliasOverride
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		slug, spec, ok := strings.Cut(entry, "=")
		slug = strings.ToLower(strings.TrimSpace(slug))
		if !ok || slug == "" {
			return nil, fmt.Errorf("override %q: want <slug>=<codename>:<version>[:<modifier>]", entry)
		}
		parts := strings.Split(spec, ":")
		if len(parts) > 3 {
			return nil, fmt.Errorf("override %q: too many \":\"-separated fields", entry)
		}
		ov := AliasOverride{Slug: slug, Codename: strings.ToLower(strings.TrimSpace(parts[0]))}
		if len(parts) > 1 {
			ov.Version = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			ov.Modifier = strings.ToLower(strings.TrimSpace(parts[2]))
		}
		if ov.Codename == "" && ov.Version == "" {
			return nil, fmt.Errorf("override %q: needs at least a codename or a version", entry)
		}
		out = append(out, ov)
	}
	return out, nil
}

// homeDir resolves the user's home directory, preferring an explicit HOME so
// the result tracks the getenv passed to LoadFrom (and so tests can steer it),
// and falling back to os.UserHomeDir.
func homeDir(getenv func(string) string) string {
	if h := strings.TrimSpace(getenv("HOME")); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

// expandHome rewrites a leading "~" or "~/" to the home directory. A bare path
// is returned unchanged.
func expandHome(p string, getenv func(string) string) string {
	switch {
	case p == "~":
		return homeDir(getenv)
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(homeDir(getenv), p[2:])
	default:
		return p
	}
}

// Validate reports the first configuration problem, if any. It rejects a
// secret-shaped Anthropic base URL (userinfo, query or fragment) so a
// credential can never ride in a configured URL.
func (c Config) Validate() error {
	if c.Listen == "" {
		return fmt.Errorf("config: %s must not be empty", EnvListen)
	}
	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("config: %s %q: %w", EnvListen, c.Listen, err)
	}
	if port == "" {
		return fmt.Errorf("config: %s %q: port must not be empty", EnvListen, c.Listen)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("config: %s %q: port must be a number in 0..65535", EnvListen, c.Listen)
	}

	if c.Limits.MaxBodyBytes <= 0 {
		return fmt.Errorf("config: %s must be positive, got %d", EnvMaxBodyBytes, c.Limits.MaxBodyBytes)
	}
	if c.Limits.UpstreamIdleTimeout < 0 {
		return fmt.Errorf("config: %s must not be negative, got %s", EnvUpstreamIdleTimeout, c.Limits.UpstreamIdleTimeout)
	}
	if c.Idle.Timeout < 0 {
		return fmt.Errorf("config: %s must not be negative, got %s", EnvIdleTimeout, c.Idle.Timeout)
	}
	if strings.TrimSpace(c.ProviderReport.CCUsageExecutable) != c.ProviderReport.CCUsageExecutable || strings.ContainsRune(c.ProviderReport.CCUsageExecutable, 0) {
		return fmt.Errorf("config: %s must not have surrounding whitespace or NUL", EnvCCUsageExecutable)
	}
	if c.ProviderReport.CCUsageExecutable == "" {
		if c.ProviderReport.CCUsageRunner == "" || strings.TrimSpace(c.ProviderReport.CCUsageRunner) != c.ProviderReport.CCUsageRunner || strings.ContainsRune(c.ProviderReport.CCUsageRunner, 0) {
			return fmt.Errorf("config: %s must name an executable", EnvCCUsageRunner)
		}
		if c.ProviderReport.CCUsageVersion == "" || strings.ContainsAny(c.ProviderReport.CCUsageVersion, " \t\r\n\x00") {
			return fmt.Errorf("config: %s must be a single version token", EnvCCUsageVersion)
		}
	}
	if c.Codex.Executable == "" || strings.TrimSpace(c.Codex.Executable) != c.Codex.Executable || strings.ContainsRune(c.Codex.Executable, 0) {
		return fmt.Errorf("config: %s must name an executable", EnvCodexExecutable)
	}
	if c.ProviderReport.CacheTTL <= 0 {
		return fmt.Errorf("config: %s must be positive", EnvProviderReportCacheTTL)
	}
	if c.ProviderReport.Timeout <= 0 {
		return fmt.Errorf("config: %s must be positive", EnvProviderReportTimeout)
	}
	if c.ProviderReport.ClaudePlanMultiplier != nil && *c.ProviderReport.ClaudePlanMultiplier <= 0 {
		return fmt.Errorf("config: %s must be positive", EnvClaudePlanMultiplier)
	}
	if len(c.ProviderReport.ClaudePlan) > 256 || strings.IndexFunc(c.ProviderReport.ClaudePlan, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("config: %s must be a short printable label", EnvClaudePlan)
	}
	if c.Launchd.SocketName == "" {
		return fmt.Errorf("config: %s must not be empty", EnvLaunchdSocketName)
	}

	if err := validateEndpoint(EnvAnthropicBaseURL, c.Anthropic.BaseURL); err != nil {
		return err
	}
	if err := validateEndpoint(EnvDeepSeekBaseURL, c.DeepSeek.BaseURL); err != nil {
		return err
	}

	if c.Codex.RefreshSkew < 0 {
		return fmt.Errorf("config: %s must not be negative, got %s", EnvCodexRefreshSkew, c.Codex.RefreshSkew)
	}
	if c.Codex.LockTimeout <= 0 {
		return fmt.Errorf("config: %s must be positive, got %s", EnvCodexLockTimeout, c.Codex.LockTimeout)
	}
	if c.Codex.ClientID == "" {
		return fmt.Errorf("config: codex client id must not be empty")
	}
	// ClientVersion may be empty here. It is the sentinel that tells production
	// startup to discover the installed Codex CLI version before constructing
	// the catalog client (and to keep re-resolving it afterwards). Keeping
	// discovery out of config makes Default and LoadFrom deterministic and
	// free of subprocess side effects.
	// Both Codex endpoints carry a token (the access token to the backend, the
	// refresh token to the OAuth endpoint), so they follow the same rule as the
	// Anthropic and DeepSeek URLs: https, or http only on loopback, with no
	// embedded credentials.
	if err := validateEndpoint(EnvCodexBaseURL, c.Codex.BaseURL); err != nil {
		return err
	}
	if err := validateEndpoint(EnvCodexTokenURL, c.Codex.TokenURL); err != nil {
		return err
	}
	// A typo here must not silently fall back to a transport the operator did
	// not ask for: "utsl" quietly meaning "std" would look identical to a
	// working uTLS switch right up until the gate it was set for.
	switch c.Codex.Transport {
	case TransportModeAuto, TransportModeStd, TransportModeUTLS:
	default:
		return fmt.Errorf("config: %s %q: want %s|%s|%s",
			EnvCodexTransport, c.Codex.Transport, TransportModeAuto, TransportModeStd, TransportModeUTLS)
	}

	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: %s %q: want debug|info|warn|error", EnvLogLevel, c.Log.Level)
	}
	switch c.Log.Format {
	case "json", "text":
	default:
		return fmt.Errorf("config: %s %q: want json|text", EnvLogFormat, c.Log.Format)
	}
	// Writing the pid would wipe the log.
	if c.Log.File != "" && c.Log.PIDFile != "" && samePath(c.Log.File, c.Log.PIDFile) {
		return fmt.Errorf("config: %s and %s must name different files", EnvLogFile, EnvPIDFile)
	}
	return nil
}

// samePath compares two paths by spelling: relative parts are resolved, links
// are not.
func samePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return absA == absB
}

// validateEndpoint checks one configured upstream URL. Every endpoint it is
// called for carries a credential (the caller's Anthropic bearer, the DeepSeek
// API key, the Codex access or refresh token), so the URL must be an absolute
// https URL with a host and without userinfo, query or fragment; plain http is
// allowed only for a loopback host (see localaddr.LoopbackHost), where the bytes never
// leave the machine.
//
// Every message is static text naming the variable: none quotes the value or
// any part of it, nor url.Parse's own error (which quotes its input, a port
// for instance). A misconfigured value can carry a credential in places no
// redaction recognises — "https:<secret>", a secret typed where the port goes —
// and these errors are printed to stderr and launchd's log.
func validateEndpoint(name, raw string) error {
	if raw == "" {
		return fmt.Errorf("config: %s must not be empty", name)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("config: %s is not a valid URL; set it to an absolute https:// URL such as https://api.example.com/v1", name)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if u.Host != "" && !localaddr.LoopbackHost(u.Hostname()) {
			return fmt.Errorf("config: %s must use https://; plain http:// is allowed only for a loopback host (127.0.0.1, [::1] or localhost) because this endpoint receives a credential", name)
		}
	default:
		return fmt.Errorf("config: %s must be an https:// URL (http:// only for a loopback host)", name)
	}
	if u.Host == "" {
		return fmt.Errorf("config: %s has no host; set it to an absolute https:// URL such as https://api.example.com/v1", name)
	}
	if u.User != nil {
		return fmt.Errorf("config: %s must not contain userinfo credentials", name)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("config: %s must not contain a query string", name)
	}
	if u.Fragment != "" {
		return fmt.Errorf("config: %s must not contain a fragment", name)
	}
	return nil
}

// HasLocalToken reports whether the loopback shared secret is configured.
func (c Config) HasLocalToken() bool { return c.LocalToken != "" }

// SlogLevel maps Log.Level onto a slog.Level, defaulting to info.
func (c Config) SlogLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(c.Log.Level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// String renders the configuration on one line with every secret redacted.
func (c Config) String() string {
	var b strings.Builder
	b.WriteString("config{")
	fmt.Fprintf(&b, "listen=%s", c.Listen)
	fmt.Fprintf(&b, " local_token=%s", tokenField(c.LocalToken))
	fmt.Fprintf(&b, " max_body_bytes=%d", c.Limits.MaxBodyBytes)
	fmt.Fprintf(&b, " upstream_idle_timeout=%s", c.Limits.UpstreamIdleTimeout)
	fmt.Fprintf(&b, " anthropic.base_url=%s", RedactURL(c.Anthropic.BaseURL))
	fmt.Fprintf(&b, " deepseek.base_url=%s", RedactURL(c.DeepSeek.BaseURL))
	fmt.Fprintf(&b, " deepseek.configured=%t", c.DeepSeek.Configured())
	fmt.Fprintf(&b, " deepseek.api_key_file=%s", c.DeepSeek.APIKeyFile)
	fmt.Fprintf(&b, " codex.base_url=%s", RedactURL(c.Codex.BaseURL))
	fmt.Fprintf(&b, " codex.auth_file=%s", c.Codex.AuthFile)
	fmt.Fprintf(&b, " codex.cache_file=%s", c.Codex.CacheFile)
	fmt.Fprintf(&b, " codex.token_url=%s", RedactURL(c.Codex.TokenURL))
	fmt.Fprintf(&b, " codex.client_id=%s", c.Codex.ClientID)
	fmt.Fprintf(&b, " codex.refresh_skew=%s", c.Codex.RefreshSkew)
	fmt.Fprintf(&b, " codex.lock_timeout=%s", c.Codex.LockTimeout)
	fmt.Fprintf(&b, " codex.transport_mode=%s", c.Codex.Transport)
	fmt.Fprintf(&b, " codex.client_version=%s", c.Codex.ClientVersion)
	fmt.Fprintf(&b, " routing.alias_overrides=[%s]", joinOverrides(c.Routing.AliasOverrides))
	fmt.Fprintf(&b, " idle_timeout=%s", c.Idle.Timeout)
	fmt.Fprintf(&b, " launchd.socket=%s", c.Launchd.SocketName)
	fmt.Fprintf(&b, " log.level=%s", c.Log.Level)
	fmt.Fprintf(&b, " log.format=%s", c.Log.Format)
	fmt.Fprintf(&b, " log.file=%s", c.Log.File)
	fmt.Fprintf(&b, " log.pid_file=%s", c.Log.PIDFile)
	fmt.Fprintf(&b, " reporting.ccusage_version=%s", c.ProviderReport.CCUsageVersion)
	fmt.Fprintf(&b, " provider_report.cache_ttl=%s", c.ProviderReport.CacheTTL)
	fmt.Fprintf(&b, " provider_report.timeout=%s", c.ProviderReport.Timeout)
	fmt.Fprintf(&b, " reporting.claude_plan=%s", c.ProviderReport.ClaudePlan)
	fmt.Fprintf(&b, " reporting.claude_plan_multiplier=%s", optionalFloat(c.ProviderReport.ClaudePlanMultiplier))
	b.WriteString("}")
	return b.String()
}

// LogValue implements slog.LogValuer with the same redaction as String.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("listen", c.Listen),
		slog.String("local_token", tokenField(c.LocalToken)),
		slog.Int64("max_body_bytes", c.Limits.MaxBodyBytes),
		slog.Duration("upstream_idle_timeout", c.Limits.UpstreamIdleTimeout),
		slog.String("anthropic.base_url", RedactURL(c.Anthropic.BaseURL)),
		slog.String("deepseek.base_url", RedactURL(c.DeepSeek.BaseURL)),
		slog.Bool("deepseek.configured", c.DeepSeek.Configured()),
		slog.String("deepseek.api_key_file", c.DeepSeek.APIKeyFile),
		slog.String("codex.base_url", RedactURL(c.Codex.BaseURL)),
		slog.String("codex.auth_file", c.Codex.AuthFile),
		slog.String("codex.cache_file", c.Codex.CacheFile),
		slog.String("codex.token_url", RedactURL(c.Codex.TokenURL)),
		slog.String("codex.client_id", c.Codex.ClientID),
		slog.Duration("codex.refresh_skew", c.Codex.RefreshSkew),
		slog.Duration("codex.lock_timeout", c.Codex.LockTimeout),
		slog.String("codex.transport_mode", c.Codex.Transport),
		slog.String("codex.client_version", c.Codex.ClientVersion),
		slog.String("routing.alias_overrides", joinOverrides(c.Routing.AliasOverrides)),
		slog.Duration("idle_timeout", c.Idle.Timeout),
		slog.String("launchd.socket", c.Launchd.SocketName),
		slog.String("log.level", c.Log.Level),
		slog.String("log.format", c.Log.Format),
		slog.String("log.file", c.Log.File),
		slog.String("log.pid_file", c.Log.PIDFile),
		slog.String("reporting.ccusage_version", c.ProviderReport.CCUsageVersion),
		slog.Duration("provider_report.cache_ttl", c.ProviderReport.CacheTTL),
		slog.Duration("provider_report.timeout", c.ProviderReport.Timeout),
		slog.String("reporting.claude_plan", c.ProviderReport.ClaudePlan),
		slog.String("reporting.claude_plan_multiplier", optionalFloat(c.ProviderReport.ClaudePlanMultiplier)),
	)
}

func optionalFloat(v *float64) string {
	if v == nil {
		return "none"
	}
	return strconv.FormatFloat(*v, 'g', -1, 64)
}

// joinOverrides renders the override table for a log line. It carries no
// secret — it is a slug-to-alias mapping.
func joinOverrides(in []AliasOverride) string {
	if len(in) == 0 {
		return ""
	}
	parts := make([]string, len(in))
	for i, o := range in {
		parts[i] = o.String()
	}
	return strings.Join(parts, " ")
}

func tokenField(tok string) string {
	if tok == "" {
		return "none"
	}
	return Fingerprint(tok)
}

// Fingerprint turns a secret into a stable, non-reversible fingerprint. The empty
// string maps to the empty string.
func Fingerprint(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:4])
}

// RedactURL strips userinfo, query and fragment from a URL so it is safe to
// log. An unparseable input renders as "invalid-url".
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "invalid-url"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}
