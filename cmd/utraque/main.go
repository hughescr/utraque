// Command utraque is a local HTTP proxy that lets one Claude Code session
// reach multiple backends: Anthropic models pass through on the caller's own
// OAuth credential, GPT models use the Codex subscription, and DeepSeek models
// use the operator's prepaid API key. All legs are live;
// this file only assembles them, so the wiring stays readable and every
// behaviour is testable in the package that owns it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hughescr/utraque/internal/anthropic"
	"github.com/hughescr/utraque/internal/apierr"
	"github.com/hughescr/utraque/internal/codex/auth"
	"github.com/hughescr/utraque/internal/codex/catalog"
	codexleg "github.com/hughescr/utraque/internal/codex/leg"
	"github.com/hughescr/utraque/internal/codex/responses"
	"github.com/hughescr/utraque/internal/codex/schema"
	"github.com/hughescr/utraque/internal/config"
	"github.com/hughescr/utraque/internal/deepseek"
	dsmodels "github.com/hughescr/utraque/internal/deepseek/models"
	"github.com/hughescr/utraque/internal/discovery"
	"github.com/hughescr/utraque/internal/idle"
	"github.com/hughescr/utraque/internal/launchd"
	"github.com/hughescr/utraque/internal/leg"
	"github.com/hughescr/utraque/internal/localaddr"
	"github.com/hughescr/utraque/internal/obs"
	"github.com/hughescr/utraque/internal/providerquota"
	"github.com/hughescr/utraque/internal/providerreport"
	"github.com/hughescr/utraque/internal/referenceprice"
	"github.com/hughescr/utraque/internal/router"
	"github.com/hughescr/utraque/internal/server"
	"github.com/hughescr/utraque/internal/tokens"
	"github.com/hughescr/utraque/internal/translate/stream"
	"github.com/hughescr/utraque/internal/transport"
	"github.com/hughescr/utraque/internal/usagehistory"
)

// releaseVersion is the version this source tree ships when no build-time
// override is supplied. Bump it as part of cutting a release (see
// CONTRIBUTING.md's "Releasing" section) and let buildVersion decorate it
// with the checkout's revision.
const releaseVersion = "1.3.1"

// version is empty by default. -ldflags "-X main.version=..." overrides
// buildVersion's self-stamped result outright, which is how a packaged build
// (a formula, a container image) pins an exact string instead of trusting
// whatever revision Go's -buildvcs embedded.
var version string

// buildVersion computes the string reported on /healthz, the startup
// "listening" log line, and `utraque --version`.
//
// stamped is the ldflags override (main.version) and always wins when set.
// Otherwise the version is releaseVersion decorated with the revision
// Go's default -buildvcs embedded in info.Settings: "+<7-char sha>", plus
// ".dirty" if the working tree had uncommitted changes at build time. That
// makes `go install ./cmd/utraque` from a git checkout self-identify with no
// build flags at all. Absent build info or a recorded revision (a build
// without VCS metadata, e.g. from a bare source archive), it falls back to
// releaseVersion alone.
func buildVersion(stamped string, info *debug.BuildInfo, ok bool) string {
	if stamped != "" {
		return stamped
	}
	if !ok || info == nil {
		return releaseVersion
	}

	var revision string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if revision == "" {
		return releaseVersion
	}
	if len(revision) > 7 {
		revision = revision[:7]
	}

	out := releaseVersion + "+" + revision
	if dirty {
		out += ".dirty"
	}
	return out
}

// versionRequested reports whether args (main's os.Args[1:]) asks to print
// the version and exit, recognising both -version and --version. It is a
// plain scan rather than a flag.FlagSet because main.go parses no other
// flags today; the point of keeping it this small is that main can check it
// before config load or the Codex client-version subprocess discovery, both
// of which run() performs and neither of which --version should trigger.
func versionRequested(args []string) bool {
	for _, a := range args {
		if a == "-version" || a == "--version" {
			return true
		}
	}
	return false
}

// betaHeader carries the OAuth capability flags. It may legitimately appear
// several times; the passthrough relays each value as its own header line and
// only the router's (currently unused) signal parsing wants them joined.
const betaHeader = "anthropic-beta"

func main() {
	// Checked before any other startup work — config load and the Codex
	// client-version discovery (which shells out to the codex executable) both
	// happen inside run(), and neither should run just to answer --version.
	if versionRequested(os.Args[1:]) {
		info, ok := debug.ReadBuildInfo()
		fmt.Println(buildVersion(version, info, ok))
		return
	}

	if err := run(context.Background(), os.Getenv, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "utraque: %v\n", err)
		os.Exit(1)
	}
}

// run is main's testable body: load config, build the logger, assemble the
// server, arm the idle timer, and serve until a signal or the idle timeout
// asks us to stop.
func run(ctx context.Context, getenv func(string) string, stderr io.Writer) error {
	return runWithListen(ctx, getenv, stderr, launchd.Listen)
}

func runWithListen(ctx context.Context, getenv func(string) string, stderr io.Writer, listen func(launchd.Options) ([]net.Listener, launchd.Source, error)) error {
	cfg, err := config.LoadFrom(getenv)
	if err != nil {
		return err
	}

	logging, err := setupLog(cfg, stderr)
	if err != nil {
		return err
	}
	defer logging.stop()
	log := logging.log
	slog.SetDefault(log)
	warnDeprecatedEnv(log, getenv)

	// Two cancellation sources feed one context: SIGINT/SIGTERM from the
	// operator or launchd, and the idle timer's self-exit. Either one starts
	// the same graceful drain.
	ctx, stopSignals := server.SignalContext(ctx)
	defer stopSignals()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Acquire the whole set (launchd descriptors or a fresh bind) before
	// constructing any request handlers or starting any catalog work.
	lns, src, err := listen(launchd.Options{
		SocketName: cfg.Launchd.SocketName,
		Addr:       cfg.Listen,
		Logger:     log,
	})
	if err != nil {
		return err
	}

	if err := validateListeners(lns, cfg.HasLocalToken(), log); err != nil {
		_ = launchd.CloseAll(lns)
		if src == launchd.SourceLaunchd {
			// launchd retains its descriptors and a queued connection can
			// reactivate us every second. Close our copies immediately, but
			// rate-limit failed activations without delaying a SIGTERM.
			log.Error("refusing socket activation; delaying exit for one minute", slog.Any("reason", err))
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
			}
		}
		return err
	}

	// The listeners are held and allowed, so this is the serving instance.
	logging.publishPID()

	// Only a daemon admitted to serve needs a version probe. The returned
	// probe (nil for an explicit override) keeps the catalog version current.
	versionProbe, err := resolveCodexClientVersion(ctx, &cfg, log)
	if err != nil {
		_ = launchd.CloseAll(lns)
		return err
	}
	cfg.Idle = idlePolicy(cfg.Idle, src)

	timer := idle.New(cfg.Idle.Timeout, func() {
		log.Info("idle timeout reached; exiting so launchd can re-activate on the next request",
			slog.Duration("idle_timeout", cfg.Idle.Timeout))
		cancel()
	})

	// Trace dumps are off unless cfg.Log.TraceDir names a directory, and
	// turning them on prints a loud warning: a trace holds the conversation, not
	// just its shape.
	tracer, err := obs.NewTracer(cfg.Log.TraceDir, log)
	if err != nil {
		_ = launchd.CloseAll(lns)
		return err
	}

	a, err := newApp(cfg, log, timer, tracer, versionProbe.versionFunc())
	if err != nil {
		_ = launchd.CloseAll(lns)
		return err
	}

	// Fill the Codex catalog in the background so /healthz reports a real model
	// count on a daemon nobody has sent a request to yet. Nothing waits on it.
	a.warmCatalog(ctx)

	timer.Start()
	defer timer.Stop()

	return a.srv.ServeAll(ctx, lns...)
}

// validateListeners gates the whole set before any application or warm work
// starts. A refusal names every distinct unsafe class and every unsafe
// listener's address, so one attempt shows everything there is to fix.
func validateListeners(lns []net.Listener, hasToken bool, log *slog.Logger) error {
	var classes, addrs []string
	for _, ln := range lns {
		addr := ln.Addr()
		class := localaddr.BoundClass(addr)
		if class == localaddr.Loopback {
			continue
		}
		if !slices.Contains(classes, class) {
			classes = append(classes, class)
		}
		where := "unknown address"
		if addr != nil {
			where = addr.Network() + " " + addr.String()
		}
		addrs = append(addrs, class+" "+where)
	}
	if len(classes) == 0 {
		return nil
	}
	if !hasToken {
		return fmt.Errorf("%s listener refused (%s): configure UTRAQUE_LOCAL_TOKEN or bind only to loopback",
			strings.Join(classes, ", "), strings.Join(addrs, "; "))
	}
	log.Warn("listener may be reachable beyond loopback; local token required",
		slog.String("class", strings.Join(classes, ",")), slog.String("listeners", strings.Join(addrs, "; ")))
	return nil
}

// warnDeprecatedEnv logs one WARN line for every deprecated environment
// variable the configuration was read from, naming it and its replacement.
// It runs once the logger exists, which is after config.LoadFrom, so config
// reports the substitutions instead of logging them itself.
//
// deprecated: remove in the next release, with config.DeprecatedEnv.
func warnDeprecatedEnv(log *slog.Logger, getenv func(string) string) {
	for _, a := range config.DeprecatedEnv(getenv) {
		log.Warn("deprecated environment variable in use; it will be removed in the next release",
			slog.String("deprecated", a.Old),
			slog.String("replacement", a.New))
	}
}

// idlePolicy decides the effective idle timeout from the configured one and how
// we got our socket.
//
// Self-exit is only safe when something can bring the daemon back, so it stays
// off by default on a manual start and turns on by default under launchd socket
// activation. An explicit UTRAQUE_IDLE_TIMEOUT always wins, in both directions:
// an operator can ask a hand-started proxy to exit when idle, and can ask a
// launchd-activated one never to.
func idlePolicy(in config.Idle, src launchd.Source) config.Idle {
	if in.Explicit || src != launchd.SourceLaunchd {
		return in
	}
	in.Timeout = config.DefaultLaunchdIdleTimeout
	return in
}

// app is the assembled process: the HTTP surface, plus the background work that
// belongs to a running daemon rather than to the handler wiring.
//
// The split exists so a test can build the exact production handler graph
// without also starting a goroutine that reaches for an upstream. warmCatalog
// is called by run and by nothing else, which is what keeps the test suite
// incapable of making a network request it did not ask for.
type app struct {
	srv  *server.Server
	warm func(context.Context)
	// auth is the Codex credential source the handler graph shares, or nil
	// when no credential file is configured. It is here so a test can put the
	// source into a state only an upstream rejection reaches (Invalidate) and
	// then read that state back through /healthz, without any upstream.
	auth *auth.Source
}

// warmCatalog kicks off the startup catalog fetch. It returns immediately.
func (a *app) warmCatalog(ctx context.Context) {
	if a == nil || a.warm == nil {
		return
	}
	a.warm(ctx)
}

// newServer assembles the whole HTTP surface. It is the handler-only entry
// point tests use; run builds the full app.
//
// activity may be nil, which disables idle accounting.
func newServer(cfg config.Config, log *slog.Logger, activity server.ActivityTracker) (*server.Server, error) {
	a, err := newApp(cfg, log, activity, nil, nil)
	if err != nil {
		return nil, err
	}
	return a.srv, nil
}

// newApp assembles the HTTP surface and the background work behind it. It is
// separate from run so tests can drive the exact wiring production uses against
// a fake upstream.
//
// tracer may be nil, which disables per-request trace dumps. clientVersion may
// be nil, which pins the catalog to cfg.Codex.ClientVersion (an explicit
// override, or a test); otherwise it is consulted before every catalog fetch.
func newApp(cfg config.Config, log *slog.Logger, activity server.ActivityTracker, tracer *obs.Tracer, clientVersion catalog.ClientVersionFunc) (*app, error) {
	trOpts := transport.Options{
		// Bound only the pre-first-byte wait. There is deliberately no overall
		// client timeout: an SSE stream may legitimately run for many minutes.
		ResponseHeaderTimeout: cfg.Limits.UpstreamIdleTimeout,
		DisableCompression:    true,
	}

	// The Anthropic leg always uses the standard library. It is the sanctioned
	// half — a transparent pass-through of the client's own credential to
	// api.anthropic.com — and nothing there fingerprint-gates anyone. Dressing
	// it up as Chrome would be dishonest for no benefit.
	tr := transport.NewStd(trOpts)

	// The Codex leg gets its own transport, because chatgpt.com is the only
	// endpoint that might ever fingerprint-gate us. Default auto: std now, uTLS
	// from the first gate onward. Separate transports also mean separate
	// connection pools, so a switch on the Codex leg cannot disturb an
	// in-flight Anthropic stream.
	codexTr, err := transport.New(cfg.Codex.Transport, trOpts, log)
	if err != nil {
		return nil, err
	}
	if codexTr.Kind() != transport.KindStd {
		log.Warn("the codex leg is starting on a non-standard TLS transport",
			slog.String("codex.transport_mode", cfg.Codex.Transport),
			slog.String("kind", codexTr.Kind()))
	}

	passthrough, err := anthropic.New(cfg.Anthropic.BaseURL, tr,
		anthropic.WithLogger(log),
		anthropic.WithMaxBodyBytes(cfg.Limits.MaxBodyBytes),
		// ResponseHeaderTimeout above only bounds the wait for the first byte.
		// This bounds silence *within* a stream too, so a stalled SSE response
		// cannot pin a request, a connection and an idle-timer hold forever.
		anthropic.WithUpstreamIdleTimeout(cfg.Limits.UpstreamIdleTimeout),
	)
	if err != nil {
		return nil, err
	}

	var deepSeekLeg router.Leg
	if cfg.DeepSeek.Configured() {
		deepSeekLeg, err = deepseek.New(cfg.DeepSeek.BaseURL, cfg.DeepSeek.APIKey, tr,
			deepseek.WithLogger(log),
			deepseek.WithUpstreamIdleTimeout(cfg.Limits.UpstreamIdleTimeout),
		)
		if err != nil {
			return nil, err
		}
	}

	// Codex auth + catalog. The auth source is only built when a credential
	// file path is configured. LoadFrom always resolves one; a bare
	// config.Default() (used by tests) leaves it empty, in which case the codex
	// leg has no credential and /healthz reports auth "missing" — rather than
	// New failing at construction on auth.ErrNoPath.
	var credSource *auth.Source
	if cfg.Codex.AuthFile != "" {
		credSource, err = auth.New(auth.Options{
			Path:        cfg.Codex.AuthFile,
			TokenURL:    cfg.Codex.TokenURL,
			ClientID:    cfg.Codex.ClientID,
			RefreshSkew: cfg.Codex.RefreshSkew,
			LockTimeout: cfg.Codex.LockTimeout,
			Logger:      log,
		})
		if err != nil {
			return nil, err
		}
	}

	// The catalog client is always built; an empty CacheFile just makes it
	// memory-only. It performs no network or disk I/O until first used, and
	// /healthz only ever reads its held snapshot (never triggering a fetch).
	//
	// It dials on the CODEX transport, not the default one: {base}/models and
	// {base}/responses are the same host, chatgpt.com, and that host is the whole
	// reason uTLS exists. On its own client the catalog would keep dialling std
	// after a gate had already flipped inference onto uTLS, so the picker would
	// serve no GPT rows and per-request effort clamping would stay stuck on the
	// compiled-in seed. The constructor copies the client and re-imposes both its
	// no-redirect policy and its own fetch timeout.
	//
	// cfg.Codex.ClientVersion is the startup version; clientVersion, when set,
	// re-resolves it before each fetch so a Codex CLI upgrade is picked up
	// without a restart.
	//
	// Every list the catalog commits (a fetch, a 304, or the disk record on a
	// cold start) republishes the router's aliases. Without this the registry
	// stays on the compiled-in static seed forever: a retired slug keeps
	// resolving to a model the backend no longer serves, and a new codename
	// never resolves at all — while /healthz and the leg's own effort clamping,
	// which do read the live catalog, show the new one.
	//
	// The catalog itself is tagged with the account that fetched it, but the
	// aliases it publishes stay in place across a `codex login` switch: a name
	// that only the previous account's list supplied keeps routing until the
	// new account's list loads (on its first Codex request, picker open or
	// startup warm), and a request naming it in that window is sent under the
	// request's own current login, where the upstream rejects a model that
	// account lacks. That is the accepted tradeoff for a route table with no
	// per-account state.
	catState := newCatalogState()
	reg := router.DefaultRegistry
	cat := catalog.New(catalog.Options{
		OnFetch:           catState.fetched,
		OnModels:          newAliasLoader(reg, log),
		BaseURL:           cfg.Codex.BaseURL,
		CacheFile:         cfg.Codex.CacheFile,
		ClientVersion:     cfg.Codex.ClientVersion,
		ClientVersionFunc: clientVersion,
		HTTPClient:        codexTr.Client(),
		Logger:            log,
	})

	// routing.alias_overrides, applied before anything loads a catalog, since
	// LoadCatalog consults whatever overrides the registry already holds. This
	// is the escape hatch for a slug the alias grammar cannot parse, so a
	// newly-shipped irregular model is routable without a new build.
	for _, ov := range cfg.Routing.AliasOverrides {
		reg.SetOverride(ov.Slug, ov.Codename, ov.Version, ov.Modifier)
		log.Info("registered a routing alias override",
			slog.String("slug", ov.Slug), slog.String("codename", ov.Codename),
			slog.String("version", ov.Version), slog.String("modifier", ov.Modifier))
	}

	obsv := newCodexObserver()

	// The Codex inference leg. It is built even without a credential source:
	// "no `codex login` here" is a state it reports per request, with an
	// actionable message, rather than a construction failure that would take
	// the working Anthropic leg down with it.
	//
	// Only assign the interface field from a non-nil concrete source: a nil
	// *auth.Source stored in an interface is a non-nil interface value, which
	// would defeat the leg's own nil check.
	legOpts := codexleg.Options{
		Client: responses.New(responses.Options{
			BaseURL:   cfg.Codex.BaseURL,
			Transport: codexTr,
			Logger:    log,
			// The quota windows the backend reports on every answer, success or
			// failure. Without this hook they were only ever seen on a failure.
			OnRateLimits: obsv.observeRateLimits,
		}),
		Catalog:             cat,
		OnUnknownEvents:     obsv.observeUnknownEvents,
		Estimator:           tokens.Codex(),
		UpstreamIdleTimeout: cfg.Limits.UpstreamIdleTimeout,
		Logger:              log,
	}
	if credSource != nil {
		legOpts.Credentials = credSource
	}
	codexLeg, err := codexleg.New(legOpts)
	if err != nil {
		return nil, err
	}

	models, err := newDiscovery(cfg, tr, cat, credSource, catState, log)
	if err != nil {
		return nil, err
	}

	d := &dispatcher{anthropic: passthrough, codex: codexLeg, deepseek: deepSeekLeg}

	hr := &healthReporter{
		cat: cat, catState: catState, obs: obsv,
		anthTransport: tr, codexTransport: codexTr, tracer: tracer,
		deepseekConfigured: deepSeekLeg != nil,
	}
	reportHandler, err := newProviderReport(cfg, credSource, nil)
	if err != nil {
		return nil, err
	}
	if credSource != nil {
		hr.auth = credSource
	}

	buildInfo, buildInfoOK := debug.ReadBuildInfo()
	srv, err := server.New(server.Options{
		Config:        cfg,
		Logger:        log,
		Version:       buildVersion(version, buildInfo, buildInfoOK),
		Activity:      activity,
		HealthExtra:   hr.extra,
		TransportKind: tr.Kind,
		Tracer:        tracer,
		Routes: server.Routes{
			Messages:         http.HandlerFunc(d.messages),
			CountTokens:      http.HandlerFunc(d.countTokens),
			Models:           models,
			ProviderReport:   reportHandler,
			ProviderReportV2: reportHandler.V2(),
			// Everything else — /v1/organizations/..., whatever Claude Code
			// reaches for next — relays upstream unchanged. None of it may 404
			// locally.
			Passthrough: passthrough,
		},
	})
	if err != nil {
		return nil, err
	}

	return &app{
		srv:  srv,
		warm: newCatalogWarmer(cat, credSource, catState, log),
		auth: credSource,
	}, nil
}

// reportDependencies makes the production composition hermetic in tests. A
// nil dependency is constructed from Config without starting a subprocess or
// contacting a provider; all such work remains request-driven.
type reportDependencies struct {
	history   providerreport.HistoryCollector
	anthropic providerreport.AnthropicReader
	deepseek  providerreport.DeepSeekReader
	codex     providerreport.CodexReader
	prices    providerreport.ReferencePriceReader
}

func newProviderReport(cfg config.Config, source auth.CredentialSource, deps *reportDependencies) (*providerreport.Handler, error) {
	if deps == nil {
		deps = &reportDependencies{}
	}
	if deps.history == nil {
		collector, err := usagehistory.New(usagehistory.Options{
			Executable: cfg.ProviderReport.CCUsageRunner, NativeExecutable: cfg.ProviderReport.CCUsageExecutable,
			Package: usagehistory.DefaultPackage, Version: cfg.ProviderReport.CCUsageVersion,
			Timeout: min(cfg.ProviderReport.Timeout, usagehistory.DefaultTimeout),
		})
		if err != nil {
			return nil, err
		}
		deps.history = collector
	}
	if deps.anthropic == nil {
		client, err := providerquota.NewAnthropicClient(providerquota.AnthropicOptions{Timeout: min(cfg.ProviderReport.Timeout, 15*time.Second)})
		if err != nil {
			return nil, err
		}
		deps.anthropic = client
	}
	if deps.deepseek == nil && cfg.DeepSeek.Configured() {
		client, err := providerquota.NewDeepSeekClient(providerquota.DeepSeekOptions{
			BaseURL: deepSeekAccountBase(cfg.DeepSeek.BaseURL), APIKey: cfg.DeepSeek.APIKey,
			Timeout: min(cfg.ProviderReport.Timeout, 15*time.Second),
		})
		if err != nil {
			return nil, err
		}
		deps.deepseek = client
	}
	if deps.codex == nil {
		client, err := providerquota.NewCodexClient(providerquota.CodexOptions{
			Command: []string{cfg.Codex.Executable, "app-server", "--listen", "stdio://"},
			Timeout: min(cfg.ProviderReport.Timeout, 15*time.Second),
		})
		if err != nil {
			return nil, err
		}
		deps.codex = client
	}
	if deps.prices == nil {
		client, err := referenceprice.NewModelsDevClient(referenceprice.Options{})
		if err != nil {
			return nil, err
		}
		deps.prices = client
	}
	return providerreport.New(providerreport.Options{
		History:   deps.history,
		Anthropic: deps.anthropic, DeepSeek: deps.deepseek, DeepSeekAPIKey: cfg.DeepSeek.APIKey,
		Codex: deps.codex, CodexSource: source, ReferencePrices: deps.prices,
		EligiblePriceModels: func(id leg.ID) []string {
			return eligibleReferencePriceModels(cfg, id)
		},
		NormalizePriceModel: normalizeReferencePriceModel,
		CacheTTL:            cfg.ProviderReport.CacheTTL,
		Timeout:             cfg.ProviderReport.Timeout, ClaudePlan: cfg.ProviderReport.ClaudePlan,
		ClaudePlanMultiplier: cfg.ProviderReport.ClaudePlanMultiplier,
	}), nil
}

// eligibleReferencePriceModels lists the model ids that are current routing
// candidates on one leg, so the provider report can mark those reference
// prices eligible even when history has not seen them yet.
func eligibleReferencePriceModels(cfg config.Config, id leg.ID) []string {
	models := []string{}
	switch id {
	case leg.Anthropic:
		for _, candidate := range discovery.StaticAnthropicModels() {
			models = append(models, strings.ToLower(candidate.ID))
		}
	case leg.Codex:
		seen := map[string]bool{}
		for _, alias := range router.DefaultRegistry.AliasList() {
			model := strings.ToLower(alias.Slug)
			if !seen[model] {
				models = append(models, model)
				seen[model] = true
			}
		}
	case leg.DeepSeek:
		if cfg.DeepSeek.Configured() {
			for _, m := range dsmodels.Models() {
				models = append(models, m.ID)
			}
		}
	}
	return models
}

// normalizeReferencePriceModel maps a history model name to the upstream slug
// its reference price is filed under: on the Codex and DeepSeek legs a short
// alias resolves to a slug, and only when the router agrees the alias belongs
// to that leg. Other legs and unresolvable names pass through lower-cased.
func normalizeReferencePriceModel(id leg.ID, model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if id != leg.Codex && id != leg.DeepSeek {
		return model
	}
	decision, err := router.ResolveWith(router.DefaultRegistry, model, "")
	if err != nil || decision.UpstreamModel == "" || decision.Backend != id {
		return model
	}
	return strings.ToLower(decision.UpstreamModel)
}

func deepSeekAccountBase(inferenceURL string) string {
	u, err := url.Parse(inferenceURL)
	if err != nil {
		return inferenceURL
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/anthropic")
	u.RawPath = ""
	return strings.TrimRight(u.String(), "/")
}

// catalogWarmTimeout bounds the startup catalog fetch. It is generous, because
// nothing waits on it, and finite, because a hung fetch must not leave
// /healthz reporting "warming" forever.
const catalogWarmTimeout = 30 * time.Second

// newCatalogWarmer returns the startup catalog warm.
//
// This closes a real gap: the catalog is fetched lazily, so on a freshly
// started daemon /healthz reported "codex_catalog: models 0" — indistinguishable
// from a broken credential — until the first inference request or picker open
// happened to populate it. Warming on startup makes the model count a fact
// about the backend rather than a fact about whether anyone has used the proxy
// yet.
//
// Three properties are load-bearing:
//
//   - NON-BLOCKING. It returns immediately and the daemon serves regardless.
//     The Anthropic leg must never wait on the Codex catalog.
//   - FAILURE-TOLERANT. A failure is recorded and reported on /healthz; it is
//     never fatal, and the ordinary lazy paths still work afterwards.
//   - CREDENTIAL-SAFE. Like a picker open, it goes through the Peek gate: a
//     startup fetch is not a good enough reason to rotate the refresh token
//     that the user's own Codex CLI shares.
//
// It also detaches from the caller's context for cancellation while keeping its
// values, so a warm in flight does not hold up shutdown and does not die the
// instant run's context is replaced.
func newCatalogWarmer(cat *catalog.Client, credSource *auth.Source, st *catalogState, log *slog.Logger) func(context.Context) {
	return func(ctx context.Context) {
		if credSource == nil {
			st.mark("", catalogUnavailable, catalog.NoCredential())
			return
		}
		status := credSource.Peek()
		if status.State != auth.StateOK {
			st.mark(status.Scope, catalogUnavailable, catalog.NoCredential())
			return
		}
		st.begin(status.Scope)
		go func() {
			wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), catalogWarmTimeout)
			defer cancel()

			cred, err := credSource.Get(wctx)
			if err != nil {
				failure := catalog.CredentialAcquisitionFailed()
				st.mark(cred.Scope(), catalogFailed, failure)
				log.Warn("codex catalog warm skipped: no usable credential", slog.String("err", failure.Error()))
				return
			}
			models, err := cat.Models(wctx, cred)
			if err != nil {
				log.Warn("codex catalog warm failed; the catalog will be fetched on first use",
					slog.String("err", err.Error()))
				return
			}
			log.Info("codex catalog warmed at startup", slog.Int("models", len(models)))
		}()
	}
}

// newDiscovery builds the merged GET /v1/models handler that populates Claude
// Code's model picker.
//
// The Codex half is deliberately read through a Peek gate. discovery's contract
// is that opening a picker must never be a reason to rotate a credential, and
// auth.Source.Get can trigger a refresh and an auth.json write-back shared with
// the Codex CLI. A live token serves real rows; anything else serves none,
// which the handler already degrades to gracefully.
func newDiscovery(cfg config.Config, tr transport.Transport, cat *catalog.Client, credSource *auth.Source, catState *catalogState, log *slog.Logger) (http.Handler, error) {
	anthCat, err := anthropic.NewCatalog(cfg.Anthropic.BaseURL, tr, anthropic.WithCatalogLogger(log))
	if err != nil {
		return nil, err
	}

	// The rows come from cat.Models, whose commit already republished the
	// router's aliases, and discovery derives the names it advertises FROM the
	// registry — so a picker never offers yesterday's codenames.
	codexCat := discovery.CodexCatalogFunc(func(ctx context.Context) ([]cschema.CatalogModel, error) {
		if credSource == nil {
			failure := catalog.NoCredential()
			catState.mark("", catalogUnavailable, failure)
			return nil, failure
		}
		status := credSource.Peek()
		if status.State != auth.StateOK {
			failure := catalog.NoCredential()
			catState.mark(status.Scope, catalogUnavailable, failure)
			return nil, failure
		}
		cred, err := credSource.Get(ctx)
		if err != nil {
			failure := catalog.CredentialAcquisitionFailed()
			catState.mark(cred.Scope(), catalogFailed, failure)
			return nil, failure
		}
		return cat.Models(ctx, cred)
	})

	return discovery.New(discovery.Options{
		Anthropic: anthCat,
		Codex:     codexCat,
		DeepSeek:  cfg.DeepSeek.Configured(),
		Registry:  router.DefaultRegistry,
		Logger:    log,
	})
}

// newAliasLoader returns the hook that republishes the router's alias tiers from
// a live Codex model list.
//
// It is deliberately driven by the catalog's own commits, which only reads that
// already happen cause — the leg's per-request effort-clamping lookup, a picker
// open, the startup warm — rather than by a timer: no extra upstream request,
// no extra goroutine, and no work at all until something actually needs the
// catalog. An unchanged list is a no-op, so a 304 costs one fingerprint
// comparison rather than rebuilding three maps under the registry's write lock
// while every Resolve waits.
func newAliasLoader(reg *router.Registry, log *slog.Logger) func([]cschema.CatalogModel) {
	var (
		mu   sync.Mutex
		last string
	)
	return func(models []cschema.CatalogModel) {
		if len(models) == 0 {
			// Never clear the registry on an empty read: an empty catalog would
			// un-route every model, and "we could not see the catalog" is far
			// more likely than "Codex serves nothing".
			return
		}
		fp := catalogFingerprint(models)
		mu.Lock()
		defer mu.Unlock()
		if fp == last {
			return
		}
		catalog.PopulateRegistry(reg, models)
		last = fp
		log.Info("router aliases republished from the live codex catalog",
			slog.Int("models", len(models)),
			slog.Any("bare_aliases", reg.BareAliases()))
	}
}

// catalogFingerprint identifies a model list by exactly the data the alias
// tiers are derived from — the listed slugs and their priorities — so a catalog
// that only changed a display name does not churn the registry.
func catalogFingerprint(models []cschema.CatalogModel) string {
	entries := catalog.ListedEntries(models)
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, e.Slug+"#"+strconv.Itoa(e.Priority))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// codexObserver holds parsed quota numbers and bounded drift counters from
// paths that already run. Event names are a protocol-identifier exception:
// the grammar and label budget limit what is retained, not its secrecy.
type codexObserver struct {
	mu       sync.Mutex
	rl       responses.RateLimits
	scope    string // account scope of the credential whose answer carried rl
	seenRL   bool
	unknown  map[string]int
	streams  int64
	nowFn    func() time.Time
	observed time.Time
}

func newCodexObserver() *codexObserver {
	return &codexObserver{unknown: map[string]int{}, nowFn: time.Now}
}

// observeRateLimits records the quota headers of an upstream answer, tagged
// with the account scope of the credential that signed the request. It is
// called from the responses client on every response, success or failure. The
// latest sample wins, whichever account it is for.
func (o *codexObserver) observeRateLimits(scope string, rl responses.RateLimits) {
	if !rl.Primary.Reported() && !rl.Secondary.Reported() && !rl.HasRetryAfter {
		return // no valid sample; keep the last observation and its age
	}
	// Health holds only the parsed numbers, not the verbatim forwarding fields.
	rl.Headers, rl.RetryAfterRaw = nil, ""
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rl, o.scope, o.seenRL, o.observed = rl, scope, true, o.nowFn()
}

// observeUnknownEvents accumulates the per-type counts of unrecognised Codex
// stream events. A non-zero count here is the early warning that the upstream
// protocol has drifted and the translator is silently dropping something.
func (o *codexObserver) observeUnknownEvents(counts map[string]int) {
	if len(counts) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.streams++
	stream.MergeUnknownEvents(o.unknown, counts)
}

// quota renders the last-seen usage windows, or nil when the backend has not
// reported any yet or the last sample was for an account other than current
// (see accountShown).
func (o *codexObserver) quota(current string) map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.seenRL || !accountShown(o.scope, current) {
		return nil
	}
	out := map[string]any{"age_s": roundSeconds(o.nowFn().Sub(o.observed).Seconds())}
	if w := windowFields(o.rl.Primary); w != nil {
		out["primary"] = w
	}
	if w := windowFields(o.rl.Secondary); w != nil {
		out["secondary"] = w
	}
	if o.rl.HasRetryAfter {
		out["retry_after_s"] = roundSeconds(o.rl.RetryAfter.Seconds())
	}
	return out
}

// quotaHealth is quota with a "reported" flag, so codex_quota is ALWAYS present
// on /healthz. An absent block is easy to read as "quota is fine"; an explicit
// reported:false says the backend has not told us anything yet, which is a
// different and much less reassuring statement.
func (o *codexObserver) quotaHealth(current string) map[string]any {
	q := o.quota(current)
	if q == nil {
		return map[string]any{"reported": false}
	}
	q["reported"] = true
	return q
}

// accountShown reports whether /healthz shows state recorded under the account
// scope recorded, given current, the scope of the account auth.json names now.
// Another account's state is not this account's, so it reads as not reported.
// When the current account is unknown (no credential file, or one that cannot
// be read mid-rewrite), nothing contradicts the record, so it is shown.
func accountShown(recorded, current string) bool {
	return current == "" || recorded == current
}

func windowFields(w responses.Window) map[string]any {
	if !w.Reported() {
		return nil
	}
	out := map[string]any{}
	if w.HasUsedPercent {
		out["used_percent"] = w.UsedPercent
	}
	if w.HasWindowMinutes {
		out["window_minutes"] = w.WindowMinutes
	}
	if w.HasResetAfter {
		out["reset_after_s"] = roundSeconds(w.ResetAfter.Seconds())
	}
	return out
}

// unknownEvents renders the drift counters. Always present, so "zero" is a
// reported fact rather than an absence a reader has to interpret.
func (o *codexObserver) unknownEvents() map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	byType := make(map[string]int, len(o.unknown))
	total := 0
	for typ, n := range o.unknown {
		byType[typ] = n
		total += n
	}
	return map[string]any{
		"unknown_events":        total,
		"unknown_event_types":   byType,
		"streams_with_unknowns": o.streams,
	}
}

// catalogStateValue is a value of /healthz's codex_catalog.state.
type catalogStateValue string

// Values of /healthz's codex_catalog.state. They exist because "models: 0" on
// its own is several different situations wearing one face, and only some of
// them are worth acting on.
const (
	// catalogCold: nothing has tried to read the catalog yet.
	catalogCold catalogStateValue = "cold"
	// catalogWarming: the startup fetch is in flight.
	catalogWarming catalogStateValue = "warming"
	// catalogLoaded: a catalog is held and it names models.
	catalogLoaded catalogStateValue = "loaded"
	// catalogEmpty: a fetch SUCCEEDED and the backend listed nothing. This is
	// the one that must never be confused with a failure.
	catalogEmpty catalogStateValue = "empty"
	// catalogFailed: the last attempt errored; last_error says how.
	catalogFailed catalogStateValue = "failed"
	// catalogUnavailable: no attempt is possible — no `codex login` on this
	// machine, or a credential not in a state worth spending a refresh on.
	catalogUnavailable catalogStateValue = "unavailable"
)

// catalogState records WHY the catalog looks the way it does. The catalog
// client itself only knows what it HOLDS; this knows what happened when
// something last tried to fill it.
//
// Each record carries the account scope it was made under ("" when no account
// was known), and the latest record wins whichever account it is for.
type catalogState struct {
	mu      sync.Mutex
	scope   string
	state   catalogStateValue
	failure *catalog.Failure
	at      time.Time
	nowFn   func() time.Time
}

func newCatalogState() *catalogState {
	return &catalogState{state: catalogCold, nowFn: time.Now}
}

func (s *catalogState) mark(scope string, state catalogStateValue, failure *catalog.Failure) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scope, s.state, s.failure, s.at = scope, state, failure, s.nowFn()
}

func (s *catalogState) begin(scope string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == catalogCold {
		s.scope, s.state = scope, catalogWarming
	}
}

// fetched records an actual attempt, never a caller's stale-while-revalidate
// cache hit. A stale result must not erase the background attempt's failure.
func (s *catalogState) fetched(scope string, models int, failure *catalog.Failure) {
	switch {
	case failure != nil:
		s.mark(scope, catalogFailed, failure)
	case models == 0:
		s.mark(scope, catalogEmpty, nil)
	default:
		s.mark(scope, catalogLoaded, nil)
	}
}

// read reports the last attempt's age, or a negative duration before any
// attempt. A record made under an account other than current reads as no
// attempt at all (see accountShown).
func (s *catalogState) read(current string) (state catalogStateValue, failure *catalog.Failure, age time.Duration) {
	if s == nil {
		return catalogCold, nil, -1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !accountShown(s.scope, current) {
		return catalogCold, nil, -1
	}
	if s.at.IsZero() {
		return s.state, nil, -1
	}
	return s.state, s.failure, s.nowFn().Sub(s.at)
}

// healthReporter contributes the codex auth, catalog, quota, drift, transport
// and tracing fields to /healthz, plus whether the DeepSeek leg exists. It
// reads only local state, never contacts the network, and projects credential
// state rather than credential values. A health poll changes no operational
// state (credentials, invalidation, catalog, quota, routes); it may update the
// auth file's mode diagnostic and log its one-time warning. Catalog failures
// carry a class and numeric status, not upstream messages or request URLs.
type healthReporter struct {
	auth     *auth.Source    // nil when no credential file is configured
	cat      *catalog.Client // always set
	catState *catalogState   // always set
	obs      *codexObserver  // always set
	// The Anthropic and Codex legs hold SEPARATE transports and only the Codex
	// one can ever change stack, so both are reported. Reporting one number
	// for "the" transport was wrong in the only case that matters: after an
	// auto flip, the Anthropic leg is still std and the Codex leg is not. The
	// DeepSeek leg rides the Anthropic transport, so it has no entry of its
	// own there.
	anthTransport  transport.Transport // always set
	codexTransport transport.Transport // always set
	tracer         *obs.Tracer         // nil unless tracing is on
	// deepseekConfigured is whether newApp built the DeepSeek leg, which it
	// does exactly when a DeepSeek API key is configured. Without it the leg
	// answers 503 "deepseek leg is not configured" — the one state a health
	// poll could not previously see.
	deepseekConfigured bool
}

func (h *healthReporter) extra(context.Context) map[string]any {
	// codex_auth.state (was "status" before the healthz revision that aligned
	// it with codex_catalog.state and auth.Status.State) is what a Get would
	// do next; "reason" says WHY a stale credential is stale and is omitted
	// when there is nothing to say.
	codex := map[string]any{"state": string(auth.StateMissing)}
	// current is the account auth.json names now ("" when unknown). Catalog
	// and quota state recorded under another account is not shown as this
	// one's (see accountShown).
	var current string
	if h.auth != nil {
		st := h.auth.Peek()
		current = st.Scope
		codex["state"] = string(st.State)
		if st.Reason != "" {
			codex["reason"] = st.Reason
		}
		if st.HasExpiry {
			// Whole seconds; may be negative for an already-expired token. The
			// token value itself is never included.
			codex["expires_in_s"] = int64(st.ExpiresIn / time.Second)
		}
		if st.FileMode != 0 {
			codex["file_mode"] = fmt.Sprintf("%04o", st.FileMode.Perm())
		}
		if warning := st.ModeWarning(); warning != "" {
			codex["mode_warning"] = warning
		}
	}

	out := map[string]any{
		"codex_auth":    codex,
		"codex_catalog": h.catalogHealth(current),
	}
	if h.obs != nil {
		out["codex_stream"] = h.obs.unknownEvents()
		// Always present, carrying reported:false until the backend has said
		// anything. An ABSENT quota block reads as "no quota problem", and the
		// whole point of reporting burn-down is to see it before it is one.
		out["codex_quota"] = h.obs.quotaHealth(current)
	}
	// Which TLS stack is in force, per leg. Under the auto transport the Codex
	// one can change mid-process, so both are read live rather than captured at
	// startup. "kind" names the CODEX stack: it is the only one that can flip,
	// and a single-valued field that could never change would be worthless.
	tr := map[string]any{}
	if h.anthTransport != nil {
		tr["anthropic"] = h.anthTransport.Kind()
	}
	if h.codexTransport != nil {
		tr["codex"] = h.codexTransport.Kind()
		tr["kind"] = h.codexTransport.Kind()
	}
	if len(tr) > 0 {
		out["transport"] = tr
	}
	// Tracing state is reported because a directory of prompts accumulating on
	// disk should never be a surprise. The path is not a secret; the contents
	// are, which is what the startup warning is about.
	trace := map[string]any{"enabled": h.tracer.Enabled()}
	if dir := h.tracer.Dir(); dir != "" {
		trace["dir"] = dir
	}
	out["trace"] = trace
	// The bare (rolling) aliases the router currently routes. It is the
	// quickest way to see whether the live catalog has been loaded or the
	// static seed is still in force.
	out["codex_routing"] = map[string]any{"bare_aliases": router.DefaultRegistry.BareAliases()}
	// Whether the DeepSeek leg was built at all. Unlike Codex, whose missing
	// credential shows up as codex_auth.state "missing", an unconfigured
	// DeepSeek leg has no other health field to show through.
	out["deepseek"] = map[string]any{"configured": h.deepseekConfigured}
	return out
}

// catalogHealth renders codex_catalog: how many models are held, how old the
// snapshot is, and — the part that was missing — WHY it looks like that.
//
// The snapshot wins when it holds something, because a held catalog is a fact
// and a recorded attempt is only a memory of one. When it holds nothing, the
// recorded state is the whole answer: "empty" (the backend really listed
// nothing), "failed" (with last_error), "unavailable" (no credential to try
// with), "warming" (the startup fetch is in flight), or "cold" (nothing has
// tried yet). A snapshot or record from an account other than current, the
// account auth.json names now, counts as neither (see accountShown).
func (h *healthReporter) catalogHealth(current string) map[string]any {
	info := map[string]any{"models": 0, "loaded": false}

	var (
		n      int
		age    time.Duration
		loaded bool
	)
	if h.cat != nil {
		n, age, loaded = h.cat.Snapshot(current)
		info["models"] = n
		info["loaded"] = loaded
		if loaded {
			info["age_s"] = roundSeconds(age.Seconds())
		}
	}

	state, lastErr, sinceAttempt := h.catState.read(current)
	switch {
	case loaded && n > 0:
		state = catalogLoaded
	case loaded && n == 0:
		state = catalogEmpty
	}
	info["state"] = string(state)
	// The client_version the catalog sends, which decides which models the
	// backend lists. Read from the catalog, never re-resolved, so a health
	// poll still starts no subprocess. Omitted when none is known.
	if h.cat != nil {
		if v := h.cat.ClientVersion(); v != "" {
			info["client_version"] = v
		}
	}
	if lastErr != nil {
		info["last_error"] = lastErr.Message()
		info["last_error_code"] = lastErr.Code()
		if status := lastErr.Status(); status != 0 {
			info["last_error_status"] = status
		}
	}
	if sinceAttempt >= 0 {
		info["last_attempt_age_s"] = roundSeconds(sinceAttempt.Seconds())
	}
	return info
}

// roundSeconds keeps a duration-in-seconds to millisecond precision so the
// health JSON stays short.
func roundSeconds(s float64) float64 { return math.Round(s*1000) / 1000 }

// dispatcher reads the request body once, peeks the two fields that decide
// routing, and hands the whole thing to the leg the router picked. Both legs
// own their own responses; the dispatcher only chooses between them and renders
// what neither of them could.
type dispatcher struct {
	anthropic router.Leg
	codex     router.Leg
	deepseek  router.Leg
}

// peeked is the minimal shape the dispatcher needs out of a Messages or
// CountTokens body. Every other field is left in Raw and forwarded untouched.
type peeked struct {
	Model  string `json:"model"`
	Stream bool   `json:"stream"`
	// OutputConfig is kept raw so a malformed one (the client sent a string, or
	// an effort that is not a string) can never fail the whole peek: the effort
	// is optional, and a request that merely carries a strange one still routes.
	OutputConfig json.RawMessage `json:"output_config"`
}

// bodyEffort returns the request body's output_config.effort token, or "" when
// output_config is absent, is not an object, or carries no string effort.
func (p peeked) bodyEffort() string {
	var oc struct {
		Effort string `json:"effort"`
	}
	if len(p.OutputConfig) == 0 || json.Unmarshal(p.OutputConfig, &oc) != nil {
		return ""
	}
	return oc.Effort
}

// legCall selects which router.Leg method a dispatched request invokes, so the
// two routes share one dispatch body.
type legCall func(router.Leg, http.ResponseWriter, *http.Request, *router.Request) error

func callMessages(l router.Leg, w http.ResponseWriter, r *http.Request, rq *router.Request) error {
	return l.Messages(w, r, rq)
}

func callCountTokens(l router.Leg, w http.ResponseWriter, r *http.Request, rq *router.Request) error {
	return l.CountTokens(w, r, rq)
}

func (d *dispatcher) messages(w http.ResponseWriter, r *http.Request) {
	d.dispatch(w, r, callMessages)
}

func (d *dispatcher) countTokens(w http.ResponseWriter, r *http.Request) {
	d.dispatch(w, r, callCountTokens)
}

func (d *dispatcher) dispatch(w http.ResponseWriter, r *http.Request, call legCall) {
	ctx := r.Context()
	log := obs.LoggerFrom(ctx)

	raw, err := server.ReadBody(r)
	if err != nil {
		_ = apierr.Write(w, err)
		return
	}

	var p peeked
	if err := json.Unmarshal(raw, &p); err != nil {
		_ = apierr.Write(w, apierr.Wrap(err, apierr.TypeInvalidRequest,
			"request body must be a JSON object carrying a \"model\" field"))
		return
	}

	dec, err := router.Resolve(p.Model, strings.Join(r.Header.Values(betaHeader), ","))
	if err != nil {
		log.LogAttrs(ctx, slog.LevelInfo, "unroutable model", slog.String("model", p.Model))
		_ = apierr.Write(w, err)
		return
	}
	// Claude Code carries the effort it chose in the body (output_config.effort),
	// so an agent file can name a bare model and still get its effort. An explicit
	// model-name suffix keeps precedence; the Anthropic leg is left alone.
	dec = dec.WithBodyEffort(p.bodyEffort())

	// The routing decision is the half of the request line only the dispatcher
	// knows. It goes onto the shared summary rather than a log line of its own,
	// so one request stays one record; the DEBUG line below carries the extra
	// detail (where the effort came from) that only matters when something has
	// already surprised you.
	sum := obs.SummaryFrom(ctx)
	sum.SetRoute(dec.Backend.String())
	sum.SetModels(dec.ClientModel, dec.UpstreamModel)
	sum.SetEffortRequested(dec.Effort.String())
	sum.SetEffortSource(dec.EffortSource.LogName())
	sum.SetStream(p.Stream)
	// The dispatcher read the body, so it knows its real size — better than the
	// declared Content-Length the middleware had to settle for.
	sum.SetReqBytes(int64(len(raw)))

	log.LogAttrs(ctx, slog.LevelDebug, "routed",
		slog.String("route", dec.Backend.String()),
		slog.String("client_model", dec.ClientModel),
		slog.String("upstream_model", dec.UpstreamModel),
		slog.String("effort_requested", dec.Effort.String()),
		slog.String("effort_source", dec.EffortSource.String()),
		slog.Bool("stream", p.Stream),
	)

	rq := &router.Request{Raw: raw, Stream: p.Stream, Dec: dec, Log: log}

	switch dec.Backend {
	case router.BackendAnthropic:
		if err := call(d.anthropic, w, r, rq); err != nil {
			d.fail(w, r, err)
		}
	case router.BackendCodex:
		if d.codex == nil {
			// Defensive: newServer always builds the leg. A nil interface here
			// would panic, and a panic is a much worse answer than a 503.
			_ = apierr.Write(w, apierr.WithStatus(http.StatusServiceUnavailable, apierr.TypeAPI,
				"codex leg is not configured"))
			return
		}
		if err := call(d.codex, w, r, rq); err != nil {
			d.fail(w, r, err)
		}
	case router.BackendDeepSeek:
		if d.deepseek == nil {
			_ = apierr.Write(w, apierr.WithStatus(http.StatusServiceUnavailable, apierr.TypeAPI,
				"deepseek leg is not configured; set DEEPSEEK_API_KEY or UTRAQUE_DEEPSEEK_API_KEY_FILE"))
			return
		}
		if err := call(d.deepseek, w, r, rq); err != nil {
			d.fail(w, r, err)
		}
	default:
		_ = apierr.Write(w, apierr.API("router returned an unknown backend %q", dec.Backend))
	}
}

// fail renders a leg's error, unless the leg already committed a status line.
// Appending an error envelope to a half-sent body would corrupt it; ending that
// body cleanly would misreport it (see the ErrResponseStarted branch).
func (d *dispatcher) fail(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	log := obs.LoggerFrom(ctx)
	sum := obs.SummaryFrom(ctx)
	if errors.Is(err, router.ErrClientGone) {
		// The caller hung up. Not a failure of ours, and it must not be counted
		// as one on the request line.
		sum.SetInterrupted(true)
	} else {
		sum.SetErr(err)
	}
	if errors.Is(err, router.ErrResponseStarted) {
		log.LogAttrs(context.WithoutCancel(ctx), slog.LevelWarn,
			"leg failed after the response started; aborting the connection",
			slog.String("err", err.Error()))
		router.AbortResponse()
	}
	if errors.Is(err, router.ErrClientGone) {
		// Nothing was committed and there is no longer anyone to tell, so there
		// is no body to truncate and no envelope worth writing.
		log.LogAttrs(context.WithoutCancel(ctx), slog.LevelWarn,
			"leg failed after the client went away", slog.String("err", err.Error()))
		return
	}
	log.LogAttrs(ctx, slog.LevelWarn, "leg failed", slog.String("err", err.Error()))
	_ = apierr.Write(w, err)
}
