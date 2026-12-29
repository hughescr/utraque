package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hughescr/utraque/internal/apierr"
	"github.com/hughescr/utraque/internal/codex/auth"
	"github.com/hughescr/utraque/internal/codex/catalog"
	"github.com/hughescr/utraque/internal/codex/schema"
	"github.com/hughescr/utraque/internal/codex/wire"
	"github.com/hughescr/utraque/internal/router"
)

// fakeCred is the credential every test signs with. It is never real: the
// tests only ever talk to an httptest server, never chatgpt.com, and never read
// ~/.codex.
func fakeCred() auth.Credential {
	return auth.Credential{
		AccessToken: "fake-access-token",
		AccountID:   "fake-account-id",
		Exp:         time.Now().Add(time.Hour),
	}
}

// clock is a mockable time source safe for concurrent use (the background
// revalidation goroutine reads it).
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeCatalog is a configurable fake of GET {base}/models. It records requests,
// asserts the required headers, and honours If-None-Match against its current
// etag.
type fakeCatalog struct {
	t *testing.T

	mu               sync.Mutex
	models           []cschema.CatalogModel
	etag             string
	status304        bool // when true and If-None-Match matches, answer 304
	calls            int
	lastINM          string
	gotAuth          string
	gotAccount       string
	gotBeta          string
	gotOrigin        string
	gotClientVersion string
	requestSignal    chan struct{}
}

func newFakeCatalog(t *testing.T, models []cschema.CatalogModel, etag string) *fakeCatalog {
	return &fakeCatalog{t: t, models: models, etag: etag, requestSignal: make(chan struct{}, 16)}
}

func (f *fakeCatalog) set(models []cschema.CatalogModel, etag string, status304 bool) {
	f.mu.Lock()
	f.models, f.etag, f.status304 = models, etag, status304
	f.mu.Unlock()
}

func (f *fakeCatalog) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeCatalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls++
	f.lastINM = r.Header.Get("If-None-Match")
	f.gotAuth = r.Header.Get("Authorization")
	f.gotAccount = r.Header.Get("chatgpt-account-id")
	f.gotBeta = r.Header.Get("OpenAI-Beta")
	f.gotOrigin = r.Header.Get("originator")
	f.gotClientVersion = r.URL.Query().Get("client_version")
	models, etag, want304 := f.models, f.etag, f.status304
	inm := f.lastINM
	f.mu.Unlock()

	defer func() {
		select {
		case f.requestSignal <- struct{}{}:
		default:
		}
	}()

	if r.Method != http.MethodGet || r.URL.Path != "/models" {
		f.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "bad path", http.StatusNotFound)
		return
	}

	if want304 && inm != "" && inm == etag {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cschema.ModelsResponse{Models: models})
}

// eventually polls cond until it holds or the deadline elapses.
func eventually(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func solModel() cschema.CatalogModel {
	return cschema.CatalogModel{Slug: "gpt-5.6-sol", Visibility: "list", ContextWindow: 400000,
		DefaultReasoningLevel: "low", Priority: 1}
}

func terraModel() cschema.CatalogModel {
	return cschema.CatalogModel{Slug: "gpt-5.6-terra", Visibility: "list", Priority: 2}
}

// --- fetch + header tests -------------------------------------------------

func TestFetchSendsRequiredHeadersAndParses(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), Now: newClock().now})

	models, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 1 || models[0].Slug != "gpt-5.6-sol" {
		t.Fatalf("models = %+v", models)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.gotAuth != "Bearer fake-access-token" {
		t.Errorf("Authorization = %q", fake.gotAuth)
	}
	if fake.gotAccount != "fake-account-id" {
		t.Errorf("chatgpt-account-id = %q", fake.gotAccount)
	}
	if fake.gotBeta != "responses=experimental" {
		t.Errorf("OpenAI-Beta = %q", fake.gotBeta)
	}
	if fake.gotOrigin != "codex_cli_rs" {
		t.Errorf("originator = %q", fake.gotOrigin)
	}
}

// TestFetchSendsClientVersionQueryParam proves client_version travels as a
// QUERY PARAMETER, not a header: the real endpoint was observed live to 400
// the request outright ("field required" at query.client_version) when it is
// absent, so a regression here would silently reproduce that outage.
func TestFetchSendsClientVersionQueryParam(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	c := catalog.New(catalog.Options{
		BaseURL: srv.URL, HTTPClient: srv.Client(), Now: newClock().now,
		ClientVersion: "test-client-version",
	})

	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("Models: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.gotClientVersion == "" {
		t.Error("client_version query parameter was empty or absent")
	}
	if fake.gotClientVersion != "test-client-version" {
		t.Errorf("client_version = %q, want %q", fake.gotClientVersion, "test-client-version")
	}
}

// TestBadRequestNamesClientVersionInError proves a 400 of the exact shape
// observed live against the real endpoint (a missing/empty client_version)
// surfaces an error that names client_version explicitly, so a future
// recurrence is diagnosable from the error text alone rather than requiring a
// fresh live re-diagnosis against the real endpoint.
func TestBadRequestNamesClientVersionInError(t *testing.T) {
	const body = `{"error":{"message":"[{'type': 'missing', 'loc': ('query', 'client_version'), 'msg': 'Field required', ...}]","type":"invalid_request_error"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	// Deliberately do NOT set ClientVersion, mirroring the misconfiguration
	// that would reproduce this failure against the real endpoint.
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), Now: newClock().now})

	_, err := c.Models(context.Background(), fakeCred())
	if err == nil {
		t.Fatal("want error on HTTP 400")
	}
	got := apierr.From(err).Message
	if !contains(got, "client_version") {
		t.Errorf("error = %q, want it to name client_version so the cause is diagnosable from the error text alone", got)
	}
	if err.Error() != "bad_request (HTTP 400)" {
		t.Errorf("log error = %q, want class and status only", err.Error())
	}
}

func TestTTLFreshServesWithoutSecondCall(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	clk := newClock()
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 300 * time.Second, Now: clk.now})

	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("first Models: %v", err)
	}
	// Well within TTL: no network call.
	clk.advance(10 * time.Second)
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("second Models: %v", err)
	}
	if got := fake.callCount(); got != 1 {
		t.Errorf("call count = %d, want 1 (second Models should be served from the fresh cache)", got)
	}
}

func TestStaleWhileRevalidateServesStaleThenRefreshes(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	clk := newClock()
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now})

	first, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("first Models: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first models len = %d, want 1", len(first))
	}

	// Go stale, and change what the server will return on revalidation.
	clk.advance(120 * time.Second)
	fake.set([]cschema.CatalogModel{solModel(), terraModel()}, `W/"v2"`, false)

	// The stale read returns the OLD snapshot immediately.
	stale, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("stale Models: %v", err)
	}
	if len(stale) != 1 {
		t.Errorf("stale read len = %d, want 1 (old snapshot served immediately)", len(stale))
	}

	// The background revalidation eventually installs the new snapshot.
	eventually(t, 2*time.Second, func() bool {
		m, err := c.Models(context.Background(), fakeCred())
		return err == nil && len(m) == 2
	})
	if got := fake.callCount(); got < 2 {
		t.Errorf("call count = %d, want >= 2 (initial + background revalidation)", got)
	}
}

func TestETag304ReusesModels(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	clk := newClock()
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now})

	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("first Models: %v", err)
	}

	// Go stale; server now answers 304 to a matching If-None-Match.
	clk.advance(120 * time.Second)
	fake.set([]cschema.CatalogModel{solModel()}, `W/"v1"`, true)

	// Trigger background revalidation.
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("stale Models: %v", err)
	}

	// After revalidation the snapshot is fresh again (Age below the TTL) and
	// the models were reused.
	eventually(t, 2*time.Second, func() bool { return c.Age() < 60*time.Second })

	fake.mu.Lock()
	inm := fake.lastINM
	fake.mu.Unlock()
	if inm != `W/"v1"` {
		t.Errorf("If-None-Match on revalidation = %q, want the held etag", inm)
	}
	m, err := c.Models(context.Background(), fakeCred())
	if err != nil || len(m) != 1 || m[0].Slug != "gpt-5.6-sol" {
		t.Errorf("after 304, models = %+v err=%v, want the reused snapshot", m, err)
	}
}

// A 304 keeps the validator: a second consecutive revalidation must offer the
// original ETag again, not go out unconditional (which would refetch the whole
// list, or, answered 304, be rejected as a protocol surprise).
func TestSecondConsecutive304RevalidationSendsTheOriginalETag(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	clk := newClock()
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now})
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("first Models: %v", err)
	}
	fake.set([]cschema.CatalogModel{solModel()}, `W/"v1"`, true)

	for round := 2; round <= 3; round++ {
		clk.advance(120 * time.Second)
		if _, err := c.Models(context.Background(), fakeCred()); err != nil {
			t.Fatalf("stale Models (round %d): %v", round, err)
		}
		eventually(t, 2*time.Second, func() bool { return fake.callCount() >= round })
		eventually(t, 2*time.Second, func() bool { return c.Age() < 60*time.Second })
		fake.mu.Lock()
		inm := fake.lastINM
		fake.mu.Unlock()
		if inm != `W/"v1"` {
			t.Fatalf("revalidation %d sent If-None-Match %q, want the original ETag", round-1, inm)
		}
	}
	if got := fake.callCount(); got != 3 {
		t.Errorf("call count = %d, want 3 (one fetch, two revalidations)", got)
	}
}

func TestUnauthorizedIsAuthenticationError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), Now: newClock().now})
	_, err := c.Models(context.Background(), fakeCred())
	if err == nil {
		t.Fatal("want error on 401")
	}
	if got := err.Error(); !contains(got, "401") {
		t.Errorf("error = %q, want it to mention the 401 status", got)
	}
	// The credential must never appear in the surfaced error.
	if contains(err.Error(), "fake-access-token") || contains(err.Error(), "fake-account-id") {
		t.Errorf("error leaked credential material: %q", err.Error())
	}
}

// --- disk cache tests ------------------------------------------------------

func TestFetchWritesInteroperableDiskCache(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	cachePath := filepath.Join(dir, "utraque-models_cache.json")
	clk := newClock()
	c := catalog.New(catalog.Options{
		BaseURL: srv.URL, HTTPClient: srv.Client(), Now: clk.now,
		CacheFile: cachePath, ClientVersion: "utraque-test",
	})

	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("Models: %v", err)
	}

	b, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	var cache cschema.Cache
	if err := json.Unmarshal(b, &cache); err != nil {
		t.Fatalf("unmarshal cache: %v", err)
	}
	if cache.Revision != cschema.CacheRevision {
		t.Errorf("Revision = %d, want %d", cache.Revision, cschema.CacheRevision)
	}
	// Interop shape: the four Codex CLI keys are all present.
	if cache.ClientVersion != "utraque-test" {
		t.Errorf("ClientVersion = %q", cache.ClientVersion)
	}
	if cache.ETag != `W/"v1"` {
		t.Errorf("ETag = %q", cache.ETag)
	}
	if cache.FetchedAt.IsZero() {
		t.Error("FetchedAt is zero")
	}
	if len(cache.Models) != 1 || cache.Models[0].Slug != "gpt-5.6-sol" {
		t.Errorf("Models = %+v", cache.Models)
	}

	// Safety: we wrote our OWN file under a temp dir, not the Codex CLI's.
	if filepath.Base(cachePath) == "models_cache.json" {
		t.Error("test must not target the Codex CLI's cache filename")
	}
}

func TestFreshDiskCacheServedWithoutNetwork(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "utraque-models_cache.json")
	clk := newClock()

	// Pre-write a cache dated exactly "now" so it is within TTL.
	cache := cschema.Cache{
		Revision:      cschema.CacheRevision,
		AccountScope:  fakeCred().Scope(),
		Endpoint:      "http://catalog.invalid",
		ClientVersion: "x",
		ETag:          `W/"disk"`,
		FetchedAt:     clk.now(),
		Models:        []cschema.CatalogModel{solModel()},
	}
	b, _ := json.Marshal(cache)
	if err := os.WriteFile(cachePath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	// An HTTP client that fails if used at all, proving the fresh disk cache
	// is served without any network call.
	c := catalog.New(catalog.Options{
		BaseURL:   "http://catalog.invalid",
		CacheFile: cachePath,
		TTL:       300 * time.Second,
		Now:       clk.now,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("network must not be used for a fresh disk cache")
		})},
	})

	models, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 1 || models[0].Slug != "gpt-5.6-sol" {
		t.Fatalf("models = %+v", models)
	}
	if c.Age() != 0 {
		t.Errorf("Age = %s, want 0 (fetched_at == now)", c.Age())
	}
}

func TestOldRevisionDiskCacheServesStaleAndRefreshesUnconditionally(t *testing.T) {
	const baseURL = "http://catalog.invalid"
	const version = "utraque-test"
	const liveBody = `{"models":[{"slug":"gpt-5.6-terra","multi_agent_reasoning_effort":"xhigh"}]}`
	for _, tc := range []struct {
		name string
		down bool
	}{
		{"backend down", true},
		{"backend healthy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newClock()
			cred := fakeCred()
			cachePath := filepath.Join(t.TempDir(), "utraque-models_cache.json")
			old := cschema.Cache{
				Revision:     cschema.CacheRevision - 1,
				AccountScope: cred.Scope(), Endpoint: baseURL, ClientVersion: version,
				ETag: `W/"old"`, FetchedAt: clk.now(), Models: []cschema.CatalogModel{solModel()},
			}
			data, err := json.Marshal(old)
			if err != nil {
				t.Fatalf("marshal old cache: %v", err)
			}
			if err := os.WriteFile(cachePath, data, 0o600); err != nil {
				t.Fatalf("write old cache: %v", err)
			}

			requests := make(chan http.Header, 1)
			fetched := make(chan *catalog.Failure, 1)
			c := catalog.New(catalog.Options{
				BaseURL: baseURL, CacheFile: cachePath, ClientVersion: version, Now: clk.now,
				HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests <- r.Header.Clone()
					if tc.down {
						return nil, errors.New("backend unavailable")
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(liveBody))}, nil
				})},
				OnFetch: func(_ string, _ int, failure *catalog.Failure) { fetched <- failure },
			})

			models, err := c.Models(t.Context(), cred)
			if err != nil || len(models) != 1 || models[0].Slug != solModel().Slug {
				t.Fatalf("Models from old cache = %+v, %v; want the stale Sol model", models, err)
			}
			select {
			case failure := <-fetched:
				if tc.down && (failure == nil || failure.Code() != "transport") {
					t.Fatalf("refresh failure = %v, want transport failure", failure)
				}
				if !tc.down && failure != nil {
					t.Fatalf("healthy backend refresh failed: %v", failure)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("old revision did not trigger a refresh despite its fresh timestamp")
			}
			select {
			case header := <-requests:
				if values := header.Values("If-None-Match"); len(values) != 0 {
					t.Errorf("refresh sent If-None-Match: %q; want unconditional fetch", values)
				}
			default:
				t.Fatal("fetch completion was reported without an HTTP request")
			}

			if !tc.down {
				if n, age, loaded := c.Snapshot(cred.Scope()); n != 1 || age != 0 || !loaded {
					t.Fatalf("snapshot = %d models, age %s, loaded %v; want one freshly fetched model", n, age, loaded)
				}
				models, err := c.Models(t.Context(), cred)
				if err != nil || len(models) != 1 || models[0].Slug != terraModel().Slug || models[0].MultiAgentReasoningEffort != "xhigh" {
					t.Errorf("successful refresh did not publish the new catalog: %+v, %v", models, err)
				}
			}
		})
	}
}

// --- registry population tests --------------------------------------------

func TestPopulateRegistryTiersAndVisibility(t *testing.T) {
	reg := router.NewRegistry()
	models := []cschema.CatalogModel{
		{Slug: "gpt-5.6-sol", Visibility: "list", Priority: 1},
		{Slug: "gpt-5.7-sol", Visibility: "list", Priority: 2}, // newer version wins bare despite ranking behind 5.6
		{Slug: "gpt-5.5", Visibility: "list", Priority: 3},
		{Slug: "gpt-5.4-mini", Visibility: "list", Priority: 4},
		{Slug: "gpt-5.9-ghost", Visibility: "hide", Priority: 5}, // hidden -> not advertised at all
	}
	catalog.PopulateRegistry(reg, models)

	check := func(alias, want string) {
		t.Helper()
		if u, ok := reg.Resolve(alias); !ok || u != want {
			t.Errorf("Resolve(%q) = (%q, %v), want (%q, true)", alias, u, ok, want)
		}
	}
	// Version dominates the collision rule: the newer 5.7 wins the bare name.
	check("sol", "gpt-5.7-sol")
	check("sol-5.6", "gpt-5.6-sol")
	check("sol-5.7", "gpt-5.7-sol")
	check("gpt-5.6-sol", "gpt-5.6-sol") // raw always resolves
	check("5.5", "gpt-5.5")             // version-only bare alias
	check("5.4-mini", "gpt-5.4-mini")   // modifier, not codename

	// Hidden models are excluded from every advertised tier — including raw:
	// ListedEntries drops them before the registry ever sees them.
	if u, ok := reg.Resolve("ghost"); ok {
		t.Errorf(`Resolve("ghost") = %q, want not-found (model is hidden)`, u)
	}
	if u, ok := reg.Resolve("gpt-5.9-ghost"); ok {
		t.Errorf(`Resolve("gpt-5.9-ghost") = %q, want not-found (model is hidden)`, u)
	}

	fams := reg.BareAliases()
	if !containsStr(fams, "sol") || !containsStr(fams, "5.5") || containsStr(fams, "ghost") {
		t.Errorf("Families = %v, want sol and 5.5 present, ghost absent", fams)
	}
}

func TestPopulateRegistryPriorityBreaksSameVersionTie(t *testing.T) {
	const a, b = "gpt-5.6-zed-a", "gpt-5.6-zed-b"
	for _, tc := range []struct {
		name         string
		prioA, prioB int
		want         string
	}{
		{"foremost priority wins", 2, 1, b},
		{"unnumbered model ranks last", 0, 2, b},
		{"unnumbered model cannot displace a numbered model", 2, 0, a},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := router.NewRegistry()
			// The overrides give both slugs the same codename and version.
			reg.SetOverride(a, "zed", "5.6", "")
			reg.SetOverride(b, "zed", "5.6", "")
			catalog.PopulateRegistry(reg, []cschema.CatalogModel{
				{Slug: a, Visibility: "list", Priority: tc.prioA},
				{Slug: b, Visibility: "list", Priority: tc.prioB},
			})
			if u, ok := reg.Resolve("zed"); !ok || u != tc.want {
				t.Errorf(`Resolve("zed") = (%q, %v), want (%q, true)`, u, ok, tc.want)
			}
		})
	}
}

// TestMissingETagOn200ClearsValidator proves a 200 without an ETag clears the
// held validator instead of retaining the previous one — otherwise a later 304
// for the old validator could wrongly mark the new body fresh.
func TestMissingETagOn200ClearsValidator(t *testing.T) {
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"e1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	clk := newClock()
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now})

	// Cold fetch: client now holds etag e1.
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("cold Models: %v", err)
	}

	// Go stale; server now returns a new body with NO ETag.
	clk.advance(120 * time.Second)
	fake.set([]cschema.CatalogModel{solModel(), terraModel()}, "", false)
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("stale Models: %v", err)
	}
	eventually(t, 2*time.Second, func() bool {
		m, err := c.Models(context.Background(), fakeCred())
		return err == nil && len(m) == 2
	})

	// A subsequent revalidation must carry NO If-None-Match: the no-ETag 200
	// cleared the validator (a fallback to e1 would be the bug).
	base := fake.callCount()
	clk.advance(120 * time.Second)
	_, _ = c.Models(context.Background(), fakeCred())
	eventually(t, 2*time.Second, func() bool { return fake.callCount() > base })
	fake.mu.Lock()
	inm := fake.lastINM
	fake.mu.Unlock()
	if inm != "" {
		t.Errorf("If-None-Match = %q after a no-ETag 200, want empty (validator must be cleared)", inm)
	}
}

// TestDiskCacheIgnoredOnClientVersionMismatch proves a disk cache written by a
// different client version is ignored and re-fetched, rather than served as if
// still valid after an upgrade.
func TestDiskCacheIgnoredOnClientVersionMismatch(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "utraque-models_cache.json")
	clk := newClock()

	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel(), terraModel()}, `W/"v2"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	// A fresh same-account disk cache tagged with an OLD client version.
	cache := cschema.Cache{Revision: cschema.CacheRevision, Endpoint: srv.URL, AccountScope: fakeCred().Scope(), ClientVersion: "old", ETag: `W/"d"`, FetchedAt: clk.now(), Models: []cschema.CatalogModel{solModel()}}
	b, _ := json.Marshal(cache)
	if err := os.WriteFile(cachePath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	c := catalog.New(catalog.Options{
		BaseURL: srv.URL, HTTPClient: srv.Client(), Now: clk.now,
		CacheFile: cachePath, ClientVersion: "new", TTL: 300 * time.Second,
	})

	models, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 2 {
		t.Errorf("version-mismatched disk cache should be ignored and re-fetched; models = %d, want 2", len(models))
	}
	if got := fake.callCount(); got != 1 {
		t.Errorf("expected exactly one network fetch, got %d", got)
	}
}

// TestClientVersionChangeForcesUnconditionalFetch pins the cache keying: an
// ETag validates the list the backend served to ONE client version. The fake
// here keeps answering 304 to the old validator after its list has grown,
// which is what makes offering that validator under a new version the bug —
// the old version's list would be kept and stamped fresh.
func TestClientVersionChangeForcesUnconditionalFetch(t *testing.T) {
	cases := []struct {
		name        string
		next        string // what ClientVersionFunc reports for the revalidation
		wantQuery   string
		wantINM     string
		wantModels  int
		wantVersion string
	}{
		{name: "version changed", next: "0.155.0", wantQuery: "0.155.0", wantINM: "", wantModels: 2, wantVersion: "0.155.0"},
		{name: "version unchanged", next: "0.155.0-alpha.9", wantQuery: "0.155.0-alpha.9", wantINM: `W/"v1"`, wantModels: 1, wantVersion: "0.155.0-alpha.9"},
		{name: "func reports nothing", next: "", wantQuery: "0.155.0-alpha.9", wantINM: `W/"v1"`, wantModels: 1, wantVersion: "0.155.0-alpha.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
			srv := httptest.NewServer(fake)
			t.Cleanup(srv.Close)

			var version atomic.Value
			version.Store("0.155.0-alpha.9")
			clk := newClock()
			cachePath := filepath.Join(t.TempDir(), "utraque-models_cache.json")
			c := catalog.New(catalog.Options{
				BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now,
				CacheFile: cachePath, ClientVersion: "0.155.0-alpha.9",
				ClientVersionFunc: func(context.Context) string { return version.Load().(string) },
			})
			if _, err := c.Models(context.Background(), fakeCred()); err != nil {
				t.Fatalf("cold Models: %v", err)
			}

			fake.set([]cschema.CatalogModel{solModel(), terraModel()}, `W/"v1"`, true)
			version.Store(tc.next)
			clk.advance(120 * time.Second)
			if _, err := c.Models(context.Background(), fakeCred()); err != nil {
				t.Fatalf("stale Models: %v", err)
			}
			eventually(t, 2*time.Second, func() bool { return fake.callCount() >= 2 && c.Age() < 60*time.Second })

			fake.mu.Lock()
			inm, query := fake.lastINM, fake.gotClientVersion
			fake.mu.Unlock()
			if query != tc.wantQuery {
				t.Errorf("client_version = %q, want %q", query, tc.wantQuery)
			}
			if inm != tc.wantINM {
				t.Errorf("If-None-Match = %q, want %q", inm, tc.wantINM)
			}
			if m, err := c.Models(context.Background(), fakeCred()); err != nil || len(m) != tc.wantModels {
				t.Errorf("models = %d (err %v), want %d", len(m), err, tc.wantModels)
			}
			if got := c.ClientVersion(); got != tc.wantVersion {
				t.Errorf("ClientVersion() = %q, want %q", got, tc.wantVersion)
			}
			// The disk write follows the in-memory commit; wait for the one this
			// revalidation made (its fetched_at), not the cold fetch's.
			eventually(t, 2*time.Second, func() bool {
				b, err := os.ReadFile(cachePath)
				var cache cschema.Cache
				return err == nil && json.Unmarshal(b, &cache) == nil &&
					cache.FetchedAt.Equal(clk.now()) && cache.ClientVersion == tc.wantVersion
			})
		})
	}
}

// TestClientVersionFuncRunsOnlyForAFetch: the version source may stat a file
// or start a subprocess, so it is consulted once per fetch and never by a
// fresh read, a disk-cache load, or the read-only accessors /healthz uses.
func TestClientVersionFuncRunsOnlyForAFetch(t *testing.T) {
	clk := newClock()
	cachePath := filepath.Join(t.TempDir(), "utraque-models_cache.json")
	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel()}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cache := cschema.Cache{Revision: cschema.CacheRevision, Endpoint: srv.URL, AccountScope: fakeCred().Scope(), ClientVersion: "0.155.0", ETag: `W/"d"`, FetchedAt: clk.now(), Models: []cschema.CatalogModel{solModel()}}
	b, _ := json.Marshal(cache)
	if err := os.WriteFile(cachePath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int64
	c := catalog.New(catalog.Options{
		BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now,
		CacheFile: cachePath, ClientVersion: "0.155.0",
		ClientVersionFunc: func(context.Context) string { calls.Add(1); return "0.155.0" },
	})

	c.Snapshot("")
	c.Age()
	if got := c.ClientVersion(); got != "0.155.0" {
		t.Errorf("ClientVersion() = %q, want the seed", got)
	}
	for range 3 {
		if _, err := c.Models(context.Background(), fakeCred()); err != nil {
			t.Fatalf("fresh Models: %v", err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("ClientVersionFunc called %d times with no fetch, want 0", got)
	}

	clk.advance(120 * time.Second)
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("stale Models: %v", err)
	}
	eventually(t, 2*time.Second, func() bool {
		b, err := os.ReadFile(cachePath)
		var cache cschema.Cache
		return fake.callCount() == 1 && err == nil && json.Unmarshal(b, &cache) == nil && cache.FetchedAt.Equal(clk.now())
	})
	if got := calls.Load(); got != 1 {
		t.Errorf("ClientVersionFunc called %d times for one fetch, want 1", got)
	}
}

// Test304ToUnconditionalRequestIsRejected: a 304 is only reusable when the
// request offered a validator. After a no-ETag 200 (or a client version
// change) the request is unconditional, and a 304 to it must not quietly keep
// the held list.
func Test304ToUnconditionalRequestIsRejected(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cschema.ModelsResponse{Models: []cschema.CatalogModel{solModel()}})
			return
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(srv.Close)

	logs := &syncBuffer{}
	clk := newClock()
	c := catalog.New(catalog.Options{
		BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 60 * time.Second, Now: clk.now,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("cold Models: %v", err)
	}
	clk.advance(120 * time.Second)
	if _, err := c.Models(context.Background(), fakeCred()); err != nil {
		t.Fatalf("stale Models: %v", err)
	}
	// The revalidation has finished handling the 304 once it has either
	// committed it (Age is fresh again: the bug) or given up on it (the
	// background-failure warning: the fix). Waiting for either, rather than
	// sleeping, makes both outcomes deterministic.
	const failed = "codex catalog background revalidation failed"
	eventually(t, 2*time.Second, func() bool {
		return c.Age() < 60*time.Second || strings.Contains(logs.String(), failed)
	})
	if age := c.Age(); age < 60*time.Second {
		t.Errorf("Age = %s after a 304 to an unconditional request; the held list was wrongly re-stamped fresh", age)
	}
	if !strings.Contains(logs.String(), failed) {
		t.Errorf("the 304 was not reported as a failed revalidation; logs:\n%s", logs.String())
	}
}

// syncBuffer is a log sink the test can read while the background
// revalidation goroutine is still writing to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDiskCacheIgnoredWhenFetchedAtInFuture proves a future-dated fetched_at
// (a clock artefact) is distrusted and re-fetched rather than treated as
// perpetually fresh.
func TestDiskCacheIgnoredWhenFetchedAtInFuture(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "utraque-models_cache.json")
	clk := newClock()

	fake := newFakeCatalog(t, []cschema.CatalogModel{solModel(), terraModel()}, `W/"v2"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	cache := cschema.Cache{Revision: cschema.CacheRevision, Endpoint: srv.URL, AccountScope: fakeCred().Scope(), ETag: `W/"d"`, FetchedAt: clk.now().Add(time.Hour), Models: []cschema.CatalogModel{solModel()}}
	b, _ := json.Marshal(cache)
	if err := os.WriteFile(cachePath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	c := catalog.New(catalog.Options{
		BaseURL: srv.URL, HTTPClient: srv.Client(), Now: clk.now,
		CacheFile: cachePath, TTL: 300 * time.Second,
	})

	models, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 2 || fake.callCount() != 1 {
		t.Errorf("future-dated disk cache should be ignored and re-fetched; models=%d calls=%d", len(models), fake.callCount())
	}
}

// TestModelsReturnsDeepCopiedReasoningLevels proves a caller mutating a returned
// model's SupportedReasoningLevels cannot corrupt the cached snapshot other
// goroutines read.
func TestModelsReturnsDeepCopiedReasoningLevels(t *testing.T) {
	m := solModel()
	m.SupportedReasoningLevels = []cschema.ReasoningLevel{{Effort: "low"}, {Effort: "high"}}
	fake := newFakeCatalog(t, []cschema.CatalogModel{m}, `W/"v1"`)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	clk := newClock()
	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), TTL: 300 * time.Second, Now: clk.now})

	first, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("first Models: %v", err)
	}
	first[0].SupportedReasoningLevels[0].Effort = "MUTATED"

	second, err := c.Models(context.Background(), fakeCred())
	if err != nil {
		t.Fatalf("second Models: %v", err)
	}
	if got := second[0].SupportedReasoningLevels[0].Effort; got != "low" {
		t.Errorf("caller mutation leaked into the cached snapshot: effort = %q, want low", got)
	}
}

// --- safety ---------------------------------------------------------------

// TestDefaultBaseURLIsCodexAndNoNetworkOnConstruction documents that the real
// endpoint is the default, and that constructing a client touches no network.
func TestDefaultBaseURLIsCodexAndNoNetworkOnConstruction(t *testing.T) {
	if wire.DefaultBaseURL != "https://chatgpt.com/backend-api/codex" {
		t.Errorf("wire.DefaultBaseURL = %q", wire.DefaultBaseURL)
	}
	// No BaseURL override, but we never call Models, so no request is made.
	c := catalog.New(catalog.Options{Now: newClock().now})
	if c.Age() != 0 {
		t.Errorf("Age on a never-fetched client = %s, want 0", c.Age())
	}
}

// --- helpers --------------------------------------------------------------

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestCatalogNeverFollowsRedirects: this request carries the Codex bearer
// token, the account id, and the CLI's originator headers. Following a redirect
// would replay all of them at whatever host the response named. The inference
// client and the OAuth refresh client already refuse; the catalog must too.
func TestCatalogNeverFollowsRedirects(t *testing.T) {
	var elsewhere atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the redirect target received an Authorization header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[]}`)
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/models", http.StatusFound)
	}))
	defer srv.Close()

	c := catalog.New(catalog.Options{BaseURL: srv.URL, HTTPClient: srv.Client(), Now: newClock().now})
	if _, err := c.Models(context.Background(), fakeCred()); err == nil {
		t.Fatal("a redirected catalog fetch reported success")
	} else if !strings.Contains(err.Error(), "redirect") {
		t.Errorf("error = %v, want it to name the redirect", err)
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("the redirect target was contacted %d times; the credential must never be replayed", n)
	}
}
