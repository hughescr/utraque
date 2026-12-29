package router_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/hughescr/utraque/internal/apierr"
	"github.com/hughescr/utraque/internal/effort"
	"github.com/hughescr/utraque/internal/router"
)

func TestResolve(t *testing.T) {
	cases := []struct {
		name    string
		model   string
		beta    string
		want    router.Decision
		wantErr bool
	}{
		{name: "claude full slug passthrough", model: "claude-opus-4-20250514",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "claude-opus-4-20250514", EffortSource: router.EffortSourceNone}},
		{name: "claude sonnet slug passthrough", model: "claude-sonnet-4-5-20250929",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "claude-sonnet-4-5-20250929", EffortSource: router.EffortSourceNone}},
		{name: "claude case-insensitive", model: "CLAUDE-HAIKU-3-5",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "CLAUDE-HAIKU-3-5", EffortSource: router.EffortSourceNone}},
		{name: "anthropic bedrock-style id passthrough", model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "anthropic.claude-3-5-sonnet-20241022-v2:0", EffortSource: router.EffortSourceNone}},
		{name: "bare claude", model: "claude",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "claude", EffortSource: router.EffortSourceNone}},
		{name: "static anthropic shorthand opus", model: "opus",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "opus", EffortSource: router.EffortSourceNone}},
		{name: "static anthropic shorthand sonnet", model: "sonnet",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "sonnet", EffortSource: router.EffortSourceNone}},
		{name: "static anthropic shorthand haiku", model: "haiku",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "haiku", EffortSource: router.EffortSourceNone}},
		{name: "static anthropic shorthand fable", model: "fable",
			want: router.Decision{Backend: router.BackendAnthropic, ClientModel: "fable", EffortSource: router.EffortSourceNone}},
		{name: "deepseek flash", model: "deepseek-flash",
			want: router.Decision{Backend: router.BackendDeepSeek, UpstreamModel: "deepseek-flash", ClientModel: "deepseek-flash", EffortSource: router.EffortSourceNone}},
		{name: "deepseek legacy flash canonicalized", model: "deepseek-v4-flash",
			want: router.Decision{Backend: router.BackendDeepSeek, UpstreamModel: "deepseek-flash", ClientModel: "deepseek-v4-flash", EffortSource: router.EffortSourceNone}},
		{name: "deepseek legacy vision flash canonicalized", model: "deepseek-v4-flash-vision-exp",
			want: router.Decision{Backend: router.BackendDeepSeek, UpstreamModel: "deepseek-flash", ClientModel: "deepseek-v4-flash-vision-exp", EffortSource: router.EffortSourceNone}},
		{name: "deepseek pro", model: "deepseek-v4-pro",
			want: router.Decision{Backend: router.BackendDeepSeek, UpstreamModel: "deepseek-v4-pro", ClientModel: "deepseek-v4-pro", EffortSource: router.EffortSourceNone}},
		{name: "deepseek picker flash survives restart", model: "anthropic-compat.deepseek-flash",
			want: router.Decision{Backend: router.BackendDeepSeek, UpstreamModel: "deepseek-flash", ClientModel: "anthropic-compat.deepseek-flash", EffortSource: router.EffortSourceNone}},
		{name: "deepseek picker pro survives restart", model: "anthropic-compat.deepseek-v4-pro",
			want: router.Decision{Backend: router.BackendDeepSeek, UpstreamModel: "deepseek-v4-pro", ClientModel: "anthropic-compat.deepseek-v4-pro", EffortSource: router.EffortSourceNone}},
		{name: "bare codename sol", model: "sol",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "sol", EffortSource: router.EffortSourceNone}},
		{name: "bare codename astra", model: "astra",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.3-astra", ClientModel: "astra", EffortSource: router.EffortSourceNone}},
		{name: "astra pinned to the previous version", model: "astra-6.2",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-astra", ClientModel: "astra-6.2", EffortSource: router.EffortSourceNone}},
		{name: "bare codename terra", model: "terra",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.1-terra", ClientModel: "terra", EffortSource: router.EffortSourceNone}},
		{name: "bare codename luna", model: "luna",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6-luna", ClientModel: "luna", EffortSource: router.EffortSourceNone}},
		{name: "codename case-insensitive", model: "SOL",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "SOL", EffortSource: router.EffortSourceNone}},
		{name: "codename-version pinned", model: "sol-5.6",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-sol", ClientModel: "sol-5.6", EffortSource: router.EffortSourceNone}},
		{name: "codename-version pinned to the newest sol", model: "sol-6.2",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "sol-6.2", EffortSource: router.EffortSourceNone}},
		{name: "codename-version pinned to an older sol", model: "sol-6.1",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.1-sol", ClientModel: "sol-6.1", EffortSource: router.EffortSourceNone}},
		{name: "codename-version pinned to a whole-number version", model: "sol-6",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6-sol", ClientModel: "sol-6", EffortSource: router.EffortSourceNone}},
		{name: "effort suffix on bare codename", model: "sol-high",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "sol-high", Effort: "high", EffortSource: router.EffortSourceSuffix}},
		{name: "effort suffix on pinned codename-version", model: "sol-5.6-high",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-sol", ClientModel: "sol-5.6-high", Effort: "high", EffortSource: router.EffortSourceSuffix}},
		{name: "raw slug sol", model: "gpt-5.6-sol",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-sol", ClientModel: "gpt-5.6-sol", EffortSource: router.EffortSourceNone}},
		{name: "raw slug terra", model: "gpt-5.6-terra",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-terra", ClientModel: "gpt-5.6-terra", EffortSource: router.EffortSourceNone}},
		{name: "raw slug luna", model: "gpt-5.6-luna",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-luna", ClientModel: "gpt-5.6-luna", EffortSource: router.EffortSourceNone}},
		{name: "version-only slug 5.5", model: "gpt-5.5",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.5", ClientModel: "gpt-5.5", EffortSource: router.EffortSourceNone}},
		{name: "version-only slug 5.4", model: "gpt-5.4",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.4", ClientModel: "gpt-5.4", EffortSource: router.EffortSourceNone}},
		{name: "version+modifier slug 5.4-mini not misparsed as effort", model: "gpt-5.4-mini",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.4-mini", ClientModel: "gpt-5.4-mini", EffortSource: router.EffortSourceNone}},
		{name: "retired bare version+modifier alias is not recognised", model: "5.4-mini", wantErr: true},
		{name: "bare version alias is not recognised once no version-only slug is listed", model: "5.5", wantErr: true},
		{name: "irregular raw slug codex-spark", model: "gpt-5.3-codex-spark",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.3-codex-spark", ClientModel: "gpt-5.3-codex-spark", EffortSource: router.EffortSourceNone}},
		{name: "picker variant bare", model: "anthropic-compat.sol",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "anthropic-compat.sol", EffortSource: router.EffortSourceNone}},
		{name: "picker variant pinned", model: "anthropic-compat.sol-5.6",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-sol", ClientModel: "anthropic-compat.sol-5.6", EffortSource: router.EffortSourceNone}},
		{name: "picker variant with effort suffix", model: "anthropic-compat.sol-high",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "anthropic-compat.sol-high", Effort: "high", EffortSource: router.EffortSourceSuffix}},
		{name: "picker variant mixed case", model: "Anthropic-Compat.SOL-High",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "Anthropic-Compat.SOL-High", Effort: "high", EffortSource: router.EffortSourceSuffix}},
		{name: "unknown gpt-* slug falls through to raw Codex fallback", model: "gpt-6.0-nova",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.0-nova", ClientModel: "gpt-6.0-nova", EffortSource: router.EffortSourceNone}},
		{name: "unknown gpt-* slug with effort suffix and mixed case", model: "GPT-6.0-Nova-high",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.0-nova", ClientModel: "GPT-6.0-Nova-high", Effort: "high", EffortSource: router.EffortSourceSuffix}},
		{name: "whitespace trimmed", model: "  sol  ",
			want: router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-6.2-sol", ClientModel: "sol", EffortSource: router.EffortSourceNone}},
		{name: "unknown model", model: "banana", wantErr: true},
		{name: "unknown deepseek name is rejected instead of silently mapped upstream", model: "deepseek-v5-ultra", wantErr: true},
		{name: "empty model", model: "", wantErr: true},
		{name: "whitespace-only model", model: "   ", wantErr: true},
		{name: "gpt without trailing hyphen is not gpt-* family", model: "gpt", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := router.Resolve(tc.model, tc.beta)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Resolve(%q): expected error, got Decision %+v", tc.model, got)
				}
				var apiErr *apierr.Error
				if !errors.As(err, &apiErr) {
					t.Fatalf("Resolve(%q): error %v is not *apierr.Error", tc.model, err)
				}
				if apiErr.HTTPStatus() != http.StatusNotFound {
					t.Fatalf("Resolve(%q): HTTPStatus = %d, want %d", tc.model, apiErr.HTTPStatus(), http.StatusNotFound)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve(%q): unexpected error: %v", tc.model, err)
			}
			if got != tc.want {
				t.Fatalf("Resolve(%q) = %+v, want %+v", tc.model, got, tc.want)
			}
		})
	}
}

func TestUnknownModelMessage(t *testing.T) {
	_, err := router.ResolveWith(router.NewRegistry(), "banana", "")
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("ResolveWith unknown model error = %v, want *apierr.Error", err)
	}

	const want = `model "banana" not recognised; accepted model names: claude-*, anthropic-*, deepseek-flash, deepseek-v4-pro, gpt-*`
	if apiErr.Message != want {
		t.Errorf("404 message = %q, want %q", apiErr.Message, want)
	}
}

// TestBareVersionModifierAlias keeps the "<version>-<modifier>" bare alias
// covered now that the compiled-in catalog lists no modifier slug: a catalog
// that does carry one must still expose it under its short name.
func TestBareVersionModifierAlias(t *testing.T) {
	r := router.NewRegistry()
	r.LoadCatalog([]router.CatalogEntry{{Slug: "gpt-5.4"}, {Slug: "gpt-5.4-mini"}})

	if u, ok := r.Resolve("5.4-mini"); !ok || u != "gpt-5.4-mini" {
		t.Fatalf(`Resolve("5.4-mini") = (%q, %v), want ("gpt-5.4-mini", true)`, u, ok)
	}
	if u, ok := r.Resolve("5.4"); !ok || u != "gpt-5.4" {
		t.Fatalf(`Resolve("5.4") = (%q, %v), want ("gpt-5.4", true)`, u, ok)
	}
}

// TestRegistryLoadCatalogCollision exercises the Phase 3 hook now: when two
// versions carry the same codename, the newer version wins the bare
// (rolling) alias while both keep their own pinned alias.
func TestRegistryLoadCatalogCollision(t *testing.T) {
	r := router.NewRegistry()
	r.LoadCatalog([]router.CatalogEntry{
		{Slug: "gpt-5.6-sol"},
		{Slug: "gpt-5.7-sol"},
	})

	if u, ok := r.Resolve("sol"); !ok || u != "gpt-5.7-sol" {
		t.Fatalf(`Resolve("sol") = (%q, %v), want ("gpt-5.7-sol", true)`, u, ok)
	}
	if u, ok := r.Resolve("sol-5.6"); !ok || u != "gpt-5.6-sol" {
		t.Fatalf(`Resolve("sol-5.6") = (%q, %v), want ("gpt-5.6-sol", true)`, u, ok)
	}
	if u, ok := r.Resolve("sol-5.7"); !ok || u != "gpt-5.7-sol" {
		t.Fatalf(`Resolve("sol-5.7") = (%q, %v), want ("gpt-5.7-sol", true)`, u, ok)
	}
	if u, ok := r.Resolve("gpt-5.6-sol"); !ok || u != "gpt-5.6-sol" {
		t.Fatalf(`Resolve("gpt-5.6-sol") = (%q, %v), want ("gpt-5.6-sol", true)`, u, ok)
	}
}

// TestResolveClaudeCodeModelAliases pins the Anthropic leg against a hard
// local 404. These are all values Claude Code accepts for ANTHROPIC_MODEL and
// can put in the model field; 404ing a Claude model on the officially
// supported leg is worse than forwarding a name Anthropic will reject itself.
func TestResolveClaudeCodeModelAliases(t *testing.T) {
	for _, model := range []string{
		"opusplan", "opus[1m]", "sonnet[1m]", "opus-high", "sonnet-4-5", "haiku4", "Fable[1m]",
	} {
		t.Run(model, func(t *testing.T) {
			got, err := router.Resolve(model, "")
			if err != nil {
				t.Fatalf("Resolve(%q): %v", model, err)
			}
			if got.Backend != router.BackendAnthropic {
				t.Errorf("Resolve(%q).Backend = %v, want Anthropic", model, got.Backend)
			}
			if got.ClientModel != model {
				t.Errorf("Resolve(%q).ClientModel = %q, want the caller's exact bytes", model, got.ClientModel)
			}
		})
	}
}

// TestResolveCatalogSlugEndingInAnEffortWord: a slug the catalog actually
// serves must resolve to itself. Splitting the effort suffix first would send
// a different — and nonexistent — model upstream, silently.
func TestResolveCatalogSlugEndingInAnEffortWord(t *testing.T) {
	saved := router.DefaultRegistry
	t.Cleanup(func() { router.DefaultRegistry = saved })

	r := router.NewRegistry()
	r.LoadCatalog([]router.CatalogEntry{{Slug: "gpt-5.7-max"}, {Slug: "gpt-5.6-sol"}})
	router.DefaultRegistry = r

	got, err := router.Resolve("gpt-5.7-max", "")
	if err != nil {
		t.Fatalf(`Resolve("gpt-5.7-max"): %v`, err)
	}
	if got.UpstreamModel != "gpt-5.7-max" {
		t.Errorf("UpstreamModel = %q, want gpt-5.7-max (the exact slug the catalog serves)", got.UpstreamModel)
	}
	if got.Effort != "" {
		t.Errorf("Effort = %q, want none: the trailing token is part of the slug", got.Effort)
	}

	// The bare alias derived from that slug behaves the same way.
	bare, err := router.Resolve("max", "")
	if err != nil {
		t.Fatalf(`Resolve("max"): %v`, err)
	}
	if bare.UpstreamModel != "gpt-5.7-max" || bare.Effort != "" {
		t.Errorf(`Resolve("max") = %+v, want gpt-5.7-max with no effort`, bare)
	}

	// And a genuine effort suffix on a real alias still parses.
	suffixed, err := router.Resolve("sol-high", "")
	if err != nil {
		t.Fatalf(`Resolve("sol-high"): %v`, err)
	}
	if suffixed.UpstreamModel != "gpt-5.6-sol" || suffixed.Effort != "high" {
		t.Errorf(`Resolve("sol-high") = %+v, want gpt-5.6-sol with effort high`, suffixed)
	}
}

// TestCompatPrefixFallsThroughToTheRawSlug: discovery emits
// "anthropic-compat.<raw-slug>" for any catalog model the registry has no
// derived alias for (a hidden model, or one that arrived between refreshes).
// That id is routable through the picker tier — which is in memory only. Once
// the tier is gone the compat branch must still place the remainder, or the user
// hard-404s on a row utraque itself served.
func TestCompatPrefixFallsThroughToTheRawSlug(t *testing.T) {
	cases := []struct {
		name, model, wantUpstream string
		wantEffort                effort.Level
	}{
		{"unaliased raw slug", "anthropic-compat.gpt-5.9-nova", "gpt-5.9-nova", ""},
		{"unaliased raw slug with effort", "anthropic-compat.gpt-5.9-nova-high", "gpt-5.9-nova", "high"},
		{"two-token tail the grammar cannot parse", "anthropic-compat.gpt-5.3-codex-spark", "gpt-5.3-codex-spark", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// An empty registry: no aliases, no picker routes. This is exactly the
			// state a freshly restarted daemon is in before its first catalog read.
			dec, err := router.ResolveWith(router.NewRegistry(), tc.model, "")
			if err != nil {
				t.Fatalf("ResolveWith(%q): %v", tc.model, err)
			}
			if dec.Backend != router.BackendCodex {
				t.Errorf("backend = %q, want codex", dec.Backend)
			}
			if dec.UpstreamModel != tc.wantUpstream {
				t.Errorf("upstream = %q, want %q", dec.UpstreamModel, tc.wantUpstream)
			}
			if dec.Effort != tc.wantEffort {
				t.Errorf("effort = %q, want %q", dec.Effort, tc.wantEffort)
			}
		})
	}
}

// TestCompatPrefixStillRejectsNonCodexNames: the fallthrough must not turn the
// compat namespace into a catch-all. Only gpt-shaped remainders are placed.
func TestCompatPrefixStillRejectsNonCodexNames(t *testing.T) {
	for _, model := range []string{"anthropic-compat.banana", "anthropic-compat.claude-sonnet-5", "anthropic-compat."} {
		if dec, err := router.ResolveWith(router.NewRegistry(), model, ""); err == nil {
			t.Errorf("ResolveWith(%q) = %+v, want an unknown-model error", model, dec)
		}
	}
}

// TestResolveWithUsesTheGivenRegistry: resolution reads the registry it is
// handed, so a caller that registers routes in its own registry can resolve
// them. A nil registry falls back to DefaultRegistry, which is what Resolve
// itself does.
func TestResolveWithUsesTheGivenRegistry(t *testing.T) {
	reg := router.NewRegistry()
	reg.LoadCatalog([]router.CatalogEntry{{Slug: "gpt-9.9-nova"}})

	dec, err := router.ResolveWith(reg, "nova", "")
	if err != nil {
		t.Fatalf(`ResolveWith(reg, "nova"): %v`, err)
	}
	if dec.UpstreamModel != "gpt-9.9-nova" {
		t.Errorf("upstream = %q, want gpt-9.9-nova", dec.UpstreamModel)
	}
	// The same name against the process registry, which never saw that slug.
	if _, err := router.Resolve("nova", ""); err == nil {
		t.Error(`Resolve("nova") resolved against DefaultRegistry; the registries are not isolated`)
	}
	if _, err := router.ResolveWith(nil, "sol", ""); err != nil {
		t.Errorf("a nil registry should fall back to DefaultRegistry: %v", err)
	}
}

// TestOverrideMakesAnIrregularSlugReachable pins the escape hatch that keeps a
// two-token-tail slug routable without a new build. The alias grammar reads
// "gpt-<version>[-<one tail token>]", so a slug like "gpt-5.7-codex-nova" parses
// as nothing and would be reachable only by its full raw name. An override says
// which token is the codename, and the bare and pinned tiers follow from it.
//
// No shipped slug needs this today, which is exactly why it is tested: the seam
// is dormant until an irregular slug appears, and a dormant seam that quietly
// stopped working is one nobody would notice until a model was unreachable.
func TestOverrideMakesAnIrregularSlugReachable(t *testing.T) {
	reg := router.NewRegistry()
	reg.SetOverride("gpt-5.7-codex-nova", "nova", "5.7", "")
	reg.LoadCatalog([]router.CatalogEntry{{Slug: "gpt-5.7-codex-nova"}})

	cases := []struct {
		name, model, wantUpstream string
		wantEffort                effort.Level
	}{
		{"bare codename", "nova", "gpt-5.7-codex-nova", ""},
		{"pinned codename-version", "nova-5.7", "gpt-5.7-codex-nova", ""},
		{"effort suffix on the pinned form", "nova-5.7-ultra", "gpt-5.7-codex-nova", "ultra"},
		{"raw slug still routes as itself", "gpt-5.7-codex-nova", "gpt-5.7-codex-nova", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := router.ResolveWith(reg, tc.model, "")
			if err != nil {
				t.Fatalf("ResolveWith(%q): %v", tc.model, err)
			}
			if dec.Backend != router.BackendCodex {
				t.Errorf("backend = %q, want codex", dec.Backend)
			}
			if dec.UpstreamModel != tc.wantUpstream {
				t.Errorf("upstream = %q, want %q", dec.UpstreamModel, tc.wantUpstream)
			}
			if dec.Effort != tc.wantEffort {
				t.Errorf("effort = %q, want %q", dec.Effort, tc.wantEffort)
			}
		})
	}
}
