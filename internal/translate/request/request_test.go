package request_test

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/codex/schema"
	"github.com/hughescr/utraque/internal/effort"
	"github.com/hughescr/utraque/internal/router"
	"github.com/hughescr/utraque/internal/translate/fixtures"
	"github.com/hughescr/utraque/internal/translate/request"
)

// -update regenerates the request golden files from the current
// translator output. Commit with goldens fixed:
//
//	go test ./internal/translate/request -run TestGolden -update
var update = flag.Bool("update", false, "regenerate golden files")

const requestsDir = "../../../testdata/requests"

// --- catalog model fixtures (shapes copied from the real Codex catalog) ---

func solModel() cschema.CatalogModel {
	return cschema.CatalogModel{
		Slug:                    "gpt-5.6-sol",
		DefaultReasoningLevel:   string(effort.Low),
		DefaultReasoningSummary: "none",
		SupportedReasoningLevels: levels(
			effort.Low, effort.Medium, effort.High,
			effort.XHigh, effort.Max, effort.Ultra),
	}
}

func lunaModel() cschema.CatalogModel {
	return cschema.CatalogModel{
		Slug:                    "gpt-5.6-luna",
		DefaultReasoningLevel:   string(effort.Medium),
		DefaultReasoningSummary: "none",
		SupportedReasoningLevels: levels(
			effort.Low, effort.Medium, effort.High,
			effort.XHigh, effort.Max),
	}
}

// gpt55Model tops out at xhigh: no max, no ultra. It is the model the
// effort_clamp_down fixture asks for "ultra" on.
func gpt55Model() cschema.CatalogModel {
	return cschema.CatalogModel{
		Slug:                    "gpt-5.5",
		DefaultReasoningLevel:   string(effort.Medium),
		DefaultReasoningSummary: "none",
		SupportedReasoningLevels: levels(
			effort.Low, effort.Medium, effort.High, effort.XHigh),
	}
}

// levels builds the catalog's supported_reasoning_levels from recognised
// levels. The catalog carries raw tokens, so the conversion happens here, at
// the fixture boundary, exactly as it does for a real catalog document.
func levels(efforts ...effort.Level) []cschema.ReasoningLevel {
	out := make([]cschema.ReasoningLevel, len(efforts))
	for i, e := range efforts {
		out[i] = cschema.ReasoningLevel{Effort: string(e)}
	}
	return out
}

// caseCfg pairs a fixture with the routing Decision, catalog model, and options
// the translator should run under. Fixtures absent from the table use
// defaultCase.
type caseCfg struct {
	dec   router.Decision
	model cschema.CatalogModel
	opts  request.Options
}

func defaultCase() caseCfg {
	return caseCfg{
		dec:   router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-sol"},
		model: solModel(),
	}
}

// caseConfigs overrides the default per-fixture. The keys are fixture basenames
// (without the .anthropic.input.json suffix).
var caseConfigs = map[string]caseCfg{
	"effort_suffix": {
		dec:   router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.6-sol", Effort: effort.High, EffortSource: router.EffortSourceSuffix},
		model: solModel(),
	},
	"effort_clamp_down": {
		dec:   router.Decision{Backend: router.BackendCodex, UpstreamModel: "gpt-5.5", Effort: effort.Ultra, EffortSource: router.EffortSourceSuffix},
		model: gpt55Model(),
	},
}

func configFor(name string) caseCfg {
	if c, ok := caseConfigs[name]; ok {
		return c
	}
	return defaultCase()
}

func TestGolden(t *testing.T) {
	inputs, err := filepath.Glob(filepath.Join(requestsDir, "*"+fixtures.RequestInputSuffix))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(inputs) == 0 {
		t.Fatalf("no fixtures under %s", requestsDir)
	}

	for _, in := range inputs {
		name := strings.TrimSuffix(filepath.Base(in), fixtures.RequestInputSuffix)
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(in)
			if err != nil {
				t.Fatalf("read %s: %v", in, err)
			}
			var req aschema.MessagesRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatalf("unmarshal %s: %v", in, err)
			}

			cfg := configFor(name)
			out, _, err := request.Translate(&req, cfg.dec, cfg.model, cfg.opts)
			if err != nil {
				t.Fatalf("translate %s: %v", name, err)
			}

			got, err := json.MarshalIndent(out, "", "  ")
			if err != nil {
				t.Fatalf("marshal output: %v", err)
			}
			got = append(got, '\n')

			goldenPath := filepath.Join(requestsDir, name+fixtures.RequestGoldenSuffix)
			if *update {
				if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
					t.Fatalf("write golden: %v", err)
				}
				return
			}

			want, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden (run with -update to create): %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("golden mismatch for %s\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
			}
		})
	}
}

// TestEffortMatrix exercises the full precedence order (suffix > anthropic-beta
// > config > catalog default) and the clamp behaviour, including an effort above
// a model's max clamping down and a request below a model's floor clamping up.
func TestEffortMatrix(t *testing.T) {
	suffix := func(e effort.Level) router.Decision {
		return router.Decision{UpstreamModel: "m", Effort: e, EffortSource: router.EffortSourceSuffix}
	}
	none := router.Decision{UpstreamModel: "m"}

	cases := []struct {
		name        string
		dec         router.Decision
		model       cschema.CatalogModel
		opts        request.Options
		wantApplied effort.Level
		wantSource  effort.Source
		wantClamped bool
	}{
		// Precedence: suffix beats everything below it.
		{"suffix_wins", suffix(effort.High), solModel(),
			request.Options{BetaEffort: effort.Low, ConfigEffort: effort.Medium},
			effort.High, router.EffortSourceSuffix, false},
		// Precedence: beta beats config and catalog.
		{"beta_wins", none, solModel(),
			request.Options{BetaEffort: effort.Medium, ConfigEffort: effort.Low},
			effort.Medium, router.EffortSourceBeta, false},
		// Precedence: config beats catalog default.
		{"config_wins", none, solModel(),
			request.Options{ConfigEffort: effort.High},
			effort.High, router.EffortSourceConfig, false},
		// Precedence: catalog default when nothing else is set.
		{"catalog_default", none, solModel(), request.Options{},
			effort.Low, router.EffortSourceCatalog, false},
		// Clamp DOWN: ultra requested on a model topping out at xhigh.
		{"clamp_down_to_xhigh", suffix(effort.Ultra), gpt55Model(), request.Options{},
			effort.XHigh, router.EffortSourceSuffix, true},
		// Without a usable catalog mapping, ultra becomes max when supported.
		{"ultra_defaults_to_max", suffix(effort.Ultra), lunaModel(), request.Options{},
			effort.Max, router.EffortSourceSuffix, true},
		{"ultra_uses_supported_multi_agent_effort", suffix(effort.Ultra),
			cschema.CatalogModel{MultiAgentReasoningEffort: "xhigh", SupportedReasoningLevels: levels(effort.XHigh, effort.Max)},
			request.Options{}, effort.XHigh, router.EffortSourceSuffix, true},
		{"ultra_ignores_unsupported_multi_agent_effort", suffix(effort.Ultra),
			cschema.CatalogModel{MultiAgentReasoningEffort: "xhigh", SupportedReasoningLevels: levels(effort.High, effort.Max)},
			request.Options{}, effort.Max, router.EffortSourceSuffix, true},
		{"ultra_ignores_self_mapping", suffix(effort.Ultra),
			cschema.CatalogModel{MultiAgentReasoningEffort: "ultra", SupportedReasoningLevels: levels(effort.Ultra, effort.High, effort.XHigh)},
			request.Options{}, effort.XHigh, router.EffortSourceSuffix, true},
		{"ultra_ignores_persistent_mapping", suffix(effort.Ultra),
			cschema.CatalogModel{MultiAgentReasoningEffort: "persistent", SupportedReasoningLevels: levels(effort.XHigh, effort.Max, "persistent")},
			request.Options{}, effort.Max, router.EffortSourceSuffix, true},
		{"persistent_from_config", none,
			cschema.CatalogModel{SupportedReasoningLevels: levels(effort.Low, effort.High, "persistent")},
			request.Options{ConfigEffort: "persistent"}, effort.Low, router.EffortSourceConfig, true},
		{"persistent_without_catalog", none, cschema.CatalogModel{},
			request.Options{ConfigEffort: "persistent"}, "", router.EffortSourceConfig, true},
		{"persistent_default_without_known_level", none,
			cschema.CatalogModel{DefaultReasoningLevel: "persistent", SupportedReasoningLevels: levels("minimal", "persistent")},
			request.Options{}, "", router.EffortSourceCatalog, true},
		{"never_clamped_up_to_ultra", suffix(effort.Low),
			cschema.CatalogModel{SupportedReasoningLevels: levels(effort.Ultra)},
			request.Options{}, effort.Low, router.EffortSourceSuffix, false},
		{"persistent_from_beta", none,
			cschema.CatalogModel{SupportedReasoningLevels: levels(effort.Low, effort.High, "persistent")},
			request.Options{BetaEffort: "persistent"}, effort.Low, router.EffortSourceBeta, true},
		// No clamp: max is supported by sol.
		{"no_clamp_supported", suffix(effort.Max), solModel(), request.Options{},
			effort.Max, router.EffortSourceSuffix, false},
		// Clamp UP: a model whose floor is medium, request low.
		{"clamp_up_to_floor", suffix(effort.Low),
			cschema.CatalogModel{DefaultReasoningLevel: string(effort.Medium),
				SupportedReasoningLevels: levels(effort.Medium, effort.High)},
			request.Options{},
			effort.Medium, router.EffortSourceSuffix, true},
		// No catalog levels: ordinary efforts pass through; ultra becomes max.
		{"no_catalog_levels", suffix(effort.High),
			cschema.CatalogModel{}, request.Options{},
			effort.High, router.EffortSourceSuffix, false},
		{"ultra_without_catalog_levels", suffix(effort.Ultra),
			cschema.CatalogModel{}, request.Options{},
			effort.Max, router.EffortSourceSuffix, true},
	}

	req := &aschema.MessagesRequest{
		Model:    "m",
		Messages: []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, meta, err := request.Translate(req, tc.dec, tc.model, tc.opts)
			if err != nil {
				t.Fatalf("translate: %v", err)
			}
			if meta.Effort.Applied != tc.wantApplied {
				t.Errorf("applied effort = %q, want %q", meta.Effort.Applied, tc.wantApplied)
			}
			if meta.Effort.Source != tc.wantSource {
				t.Errorf("effort source = %q, want %q", meta.Effort.Source, tc.wantSource)
			}
			if meta.Effort.Clamped != tc.wantClamped {
				t.Errorf("clamped = %v, want %v", meta.Effort.Clamped, tc.wantClamped)
			}
			// The applied effort must also reach the wire reasoning block, which is
			// left out when there is nothing to put in it.
			if tc.wantApplied == "" {
				if out.Reasoning != nil {
					t.Errorf("reasoning = %+v, want none", out.Reasoning)
				}
				return
			}
			if out.Reasoning == nil {
				t.Fatalf("reasoning block is nil")
			}
			if out.Reasoning.Effort != string(tc.wantApplied) {
				t.Errorf("wire reasoning.effort = %q, want %q", out.Reasoning.Effort, tc.wantApplied)
			}
		})
	}
}

// TestDroppedParams asserts the record of dropped sampling/limit params.
func TestDroppedParams(t *testing.T) {
	raw := readFixture(t, "dropped_params")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	_, meta, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	want := []string{
		request.DroppedTemperature, request.DroppedTopP, request.DroppedTopK,
		request.DroppedMaxTokens, request.DroppedStopSequences,
	}
	if !reflect.DeepEqual(meta.DroppedParams, want) {
		t.Errorf("dropped params = %v, want %v", meta.DroppedParams, want)
	}
}

// TestDroppedMaxTokensAlways confirms max_tokens is always recorded as dropped
// even when no sampling params are present (it is required by the Anthropic
// schema, so always present).
func TestDroppedMaxTokensAlways(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model:     "m",
		MaxTokens: 100,
		Messages:  []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	_, meta, err := request.Translate(req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if !reflect.DeepEqual(meta.DroppedParams, []string{request.DroppedMaxTokens}) {
		t.Errorf("dropped params = %v, want [max_tokens]", meta.DroppedParams)
	}
}

// TestOrphanedToolResult confirms an unmatched tool_result is emitted as a
// function_call_output AND recorded in the metadata.
func TestOrphanedToolResult(t *testing.T) {
	raw := readFixture(t, "orphaned_tool_result")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, meta, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if want := []string{"toolu_missing"}; !reflect.DeepEqual(meta.OrphanedToolResults, want) {
		t.Errorf("orphaned = %v, want %v", meta.OrphanedToolResults, want)
	}
	if len(out.Input) != 1 || out.Input[0].Type != cschema.ItemFunctionCallOutput {
		t.Fatalf("expected one function_call_output, got %+v", out.Input)
	}
	if out.Input[0].CallID != "toolu_missing" {
		t.Errorf("call_id = %q, want toolu_missing", out.Input[0].CallID)
	}
}

// TestPairedToolResultNotOrphaned confirms a matched tool_result is NOT flagged.
func TestPairedToolResultNotOrphaned(t *testing.T) {
	raw := readFixture(t, "tool_use_result")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	_, meta, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(meta.OrphanedToolResults) != 0 {
		t.Errorf("orphaned = %v, want none", meta.OrphanedToolResults)
	}
}

// TestParallelDisable covers the mutating-tool parallel-disable, its metadata,
// and that a non-mutating tool set leaves parallel_tool_calls unset.
func TestParallelDisable(t *testing.T) {
	raw := readFixture(t, "mutating_parallel_disable")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, meta, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out.ParallelToolCalls == nil || *out.ParallelToolCalls != false {
		t.Fatalf("ParallelToolCalls = %v, want *false", out.ParallelToolCalls)
	}
	if meta.ParallelDisableReason != request.ParallelDisableToolTrigger {
		t.Errorf("ParallelDisableReason = %q, want %q", meta.ParallelDisableReason, request.ParallelDisableToolTrigger)
	}
	if !reflect.DeepEqual(meta.ParallelDisableTriggers, []string{"Bash"}) {
		t.Errorf("ParallelDisableTriggers = %v, want [Bash]", meta.ParallelDisableTriggers)
	}

	// A non-mutating tool set: field stays unset.
	raw = readFixture(t, "tool_choice_auto")
	var req2 aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out2, meta2, err := request.Translate(&req2, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out2.ParallelToolCalls != nil {
		t.Errorf("ParallelToolCalls = %v, want nil for non-mutating tools", *out2.ParallelToolCalls)
	}
	if meta2.ParallelDisableReason != request.ParallelDisableNone {
		t.Errorf("non-mutating tools should not disable parallel calls, got reason %q", meta2.ParallelDisableReason)
	}
}

// TestParallelDisableBoth confirms that a mutating tool beside the client's
// disable_parallel_tool_use flag is recorded as ParallelDisableBoth, with the
// trigger names kept, and that recording both reasons doesn't change the wire
// document that a single reason would produce.
func TestParallelDisableBoth(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model: "m", MaxTokens: 10,
		Tools:      []aschema.Tool{{Name: "Read"}, {Name: "Bash"}},
		ToolChoice: &aschema.ToolChoice{Type: aschema.ToolChoiceAuto, DisableParallelToolUse: true},
		Messages:   []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	out, meta, err := request.Translate(req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if meta.ParallelDisableReason != request.ParallelDisableBoth {
		t.Errorf("ParallelDisableReason = %q, want %q", meta.ParallelDisableReason, request.ParallelDisableBoth)
	}
	if !reflect.DeepEqual(meta.ParallelDisableTriggers, []string{"Bash"}) {
		t.Errorf("ParallelDisableTriggers = %v, want [Bash]", meta.ParallelDisableTriggers)
	}
	got, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"model":"gpt-5.6-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[{"type":"function","name":"Read","strict":false},{"type":"function","name":"Bash","strict":false}],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"low"},"include":["reasoning.encrypted_content"],"prompt_cache_key":"utq-87c080609097eb148c637e538deef49c","store":false,"stream":true}`
	if string(got) != want {
		t.Errorf("wire document changed:\n got %s\nwant %s", got, want)
	}
}

// TestCustomMutatingSet confirms Options.MutatingTools replaces the default set.
func TestCustomMutatingSet(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model: "m", MaxTokens: 10,
		Tools:    []aschema.Tool{{Name: "Bash"}, {Name: "DangerTool"}},
		Messages: []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	// Only DangerTool is mutating now; Bash is not.
	out, meta, err := request.Translate(req, defaultCase().dec, defaultCase().model,
		request.Options{MutatingTools: map[string]bool{"DangerTool": true}})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out.ParallelToolCalls == nil {
		t.Fatal("expected parallel disabled by DangerTool")
	}
	if !reflect.DeepEqual(meta.ParallelDisableTriggers, []string{"DangerTool"}) {
		t.Errorf("ParallelDisableTriggers = %v, want [DangerTool]", meta.ParallelDisableTriggers)
	}

	// An empty (non-nil) set disables the default behaviour entirely.
	out2, _, err := request.Translate(req, defaultCase().dec, defaultCase().model,
		request.Options{MutatingTools: map[string]bool{}})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out2.ParallelToolCalls != nil {
		t.Error("empty mutating set should leave parallel_tool_calls unset")
	}
}

// TestSummaryOverride confirms the reasoning summary comes from the catalog
// default and is overridable, with "none" meaning omit.
func TestSummaryOverride(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model: "m", MaxTokens: 10,
		Messages: []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	// Catalog default is "none" -> summary omitted.
	out, meta, err := request.Translate(req, defaultCase().dec, solModel(), request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out.Reasoning.Summary != "" || meta.Summary != "" {
		t.Errorf("summary = %q/%q, want empty (none omits)", out.Reasoning.Summary, meta.Summary)
	}

	// Override to "auto".
	out2, meta2, err := request.Translate(req, defaultCase().dec, solModel(), request.Options{Summary: "auto"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out2.Reasoning.Summary != "auto" || meta2.Summary != "auto" {
		t.Errorf("summary = %q/%q, want auto", out2.Reasoning.Summary, meta2.Summary)
	}

	// Model default is a real mode; no override keeps it.
	m := solModel()
	m.DefaultReasoningSummary = "concise"
	out3, _, err := request.Translate(req, defaultCase().dec, m, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out3.Reasoning.Summary != "concise" {
		t.Errorf("summary = %q, want concise", out3.Reasoning.Summary)
	}
}

// TestAlwaysStoreFalseStreamTrue asserts the two invariants on every request.
func TestAlwaysStoreFalseStreamTrue(t *testing.T) {
	for _, streamIn := range []bool{true, false} {
		req := &aschema.MessagesRequest{
			Model: "m", MaxTokens: 10, Stream: streamIn,
			Messages: []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
		}
		out, _, err := request.Translate(req, defaultCase().dec, solModel(), request.Options{})
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if out.Store {
			t.Error("store must always be false")
		}
		if !out.Stream {
			t.Error("stream must always be true")
		}
	}
}

// TestToolChoiceObjectShape checks the pinned-function tool_choice marshals to
// the object form.
func TestToolChoiceObjectShape(t *testing.T) {
	b, err := json.Marshal(cschema.FunctionChoice("get_weather"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := string(b); got != `{"type":"function","name":"get_weather"}` {
		t.Errorf("function tool_choice = %s", got)
	}
	b, _ = json.Marshal(cschema.AutoChoice())
	if got := string(b); got != `"auto"` {
		t.Errorf("auto tool_choice = %s", got)
	}
}

// TestDisableParallelToolUseFlag confirms the client's explicit
// tool_choice.disable_parallel_tool_use forces parallel_tool_calls:false even
// when no mutating tool is present.
func TestDisableParallelToolUseFlag(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model: "m", MaxTokens: 10,
		Tools:      []aschema.Tool{{Name: "Read"}, {Name: "Grep"}},
		ToolChoice: &aschema.ToolChoice{Type: aschema.ToolChoiceAuto, DisableParallelToolUse: true},
		Messages:   []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	out, meta, err := request.Translate(req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out.ParallelToolCalls == nil || *out.ParallelToolCalls != false {
		t.Fatalf("ParallelToolCalls = %v, want *false from client flag", out.ParallelToolCalls)
	}
	if meta.ParallelDisableReason != request.ParallelDisableClientFlag {
		t.Errorf("ParallelDisableReason = %q, want %q", meta.ParallelDisableReason, request.ParallelDisableClientFlag)
	}
	if len(meta.ParallelDisableTriggers) != 0 {
		t.Errorf("ParallelDisableTriggers = %v, want empty (no mutating tool triggered it)", meta.ParallelDisableTriggers)
	}

	// Without the flag and with non-mutating tools, the field stays unset.
	req.ToolChoice.DisableParallelToolUse = false
	out2, _, err := request.Translate(req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out2.ParallelToolCalls != nil {
		t.Error("ParallelToolCalls should stay unset without the flag or a mutating tool")
	}
}

// TestToolResultIsError confirms a tool_result with is_error:true is marked so
// the failure signal survives into the function_call_output, since Responses has
// no is_error field.
func TestToolResultIsError(t *testing.T) {
	raw := readFixture(t, "tool_result_is_error")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, _, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var outputItem *cschema.InputItem
	for i := range out.Input {
		if out.Input[i].Type == cschema.ItemFunctionCallOutput {
			outputItem = &out.Input[i]
		}
	}
	if outputItem == nil {
		t.Fatalf("no function_call_output emitted: %+v", out.Input)
	}
	if outputItem.Output == nil {
		t.Fatal("function_call_output.Output is nil, want marked error text")
	}
	if !strings.HasPrefix(*outputItem.Output, request.ToolErrorMarker) {
		t.Errorf("output = %q, want prefix %q", *outputItem.Output, request.ToolErrorMarker)
	}
	if !strings.Contains(*outputItem.Output, "exit 1: build failed") {
		t.Errorf("output = %q, want original text preserved", *outputItem.Output)
	}
}

// TestEmptyToolResultHasOutput confirms a successful no-output tool still emits
// the required output field as an empty string (not omitted).
func TestEmptyToolResultHasOutput(t *testing.T) {
	raw := readFixture(t, "empty_tool_result")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, _, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var outputItem *cschema.InputItem
	for i := range out.Input {
		if out.Input[i].Type == cschema.ItemFunctionCallOutput {
			outputItem = &out.Input[i]
		}
	}
	if outputItem == nil {
		t.Fatalf("no function_call_output emitted: %+v", out.Input)
	}
	if outputItem.Output == nil || *outputItem.Output != "" {
		t.Fatalf("Output = %v, want non-nil empty string", outputItem.Output)
	}
	// The field must actually serialise, not be dropped by omitempty.
	b, err := json.Marshal(*outputItem)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"output":""`) {
		t.Errorf("serialised item = %s, want an explicit \"output\":\"\"", b)
	}
}

// TestUnknownEffortClampsToFloor confirms an unrecognised effort token clamps
// DOWN to the lowest supported level rather than escalating to the model's max.
func TestUnknownEffortClampsToFloor(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model:    "m",
		Messages: []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	dec := router.Decision{UpstreamModel: "m", Effort: "hgh", EffortSource: router.EffortSourceSuffix}
	_, meta, err := request.Translate(req, dec, gpt55Model(), request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if meta.Effort.Applied != effort.Low {
		t.Errorf("applied = %q, want %q (floor, not max)", meta.Effort.Applied, effort.Low)
	}
	if !meta.Effort.Clamped {
		t.Error("expected clamped=true for an unknown effort token")
	}
}

// TestThinkingRecordedDropped confirms a client thinking config is recorded as a
// dropped param, honouring the package's every-drop-is-recorded contract.
func TestThinkingRecordedDropped(t *testing.T) {
	req := &aschema.MessagesRequest{
		Model: "m", MaxTokens: 100,
		Thinking: &aschema.ThinkingConfig{Type: "enabled", BudgetTokens: 8000},
		Messages: []aschema.Message{{Role: "user", Content: aschema.StringContent("hi")}},
	}
	_, meta, err := request.Translate(req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	found := false
	for _, d := range meta.DroppedParams {
		if d == request.DroppedThinking {
			found = true
		}
	}
	if !found {
		t.Errorf("dropped params = %v, want it to include %q", meta.DroppedParams, request.DroppedThinking)
	}
}

// TestDroppedImageEmptyMediaType confirms a base64 image block with an empty
// media_type is dropped rather than emitted as a malformed
// "data:;base64,..." URL, and that the drop is recorded in Metadata so it
// stays visible to logging.
func TestDroppedImageEmptyMediaType(t *testing.T) {
	raw := readFixture(t, "image_base64_no_media_type")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, meta, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if want := []string{request.DroppedImageEmptyMediaType}; !reflect.DeepEqual(meta.DroppedImages, want) {
		t.Errorf("DroppedImages = %v, want %v", meta.DroppedImages, want)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	if strings.Contains(string(b), "data:;base64,") {
		t.Errorf("output contains a malformed data URL: %s", b)
	}
	if strings.Contains(string(b), "input_image") {
		t.Errorf("output still emits the dropped image: %s", b)
	}
}

// TestSystemNonTextBlockDropped confirms a non-text system block is dropped
// from the joined system prompt but recorded in Metadata.DroppedSystemBlocks so
// the loss is observable to a later logging layer.
func TestSystemNonTextBlockDropped(t *testing.T) {
	raw := readFixture(t, "system_non_text_block")
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, meta, err := request.Translate(&req, defaultCase().dec, defaultCase().model, request.Options{})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	wantSystem := cschema.MessageItem(cschema.RoleDeveloper, cschema.InputText("Be helpful."))
	if len(out.Input) == 0 || !reflect.DeepEqual(out.Input[0], wantSystem) {
		t.Errorf("input = %+v, want opening developer message %+v", out.Input, wantSystem)
	}
	found := false
	for _, d := range meta.DroppedSystemBlocks {
		if d == "system:image" {
			found = true
		}
	}
	if !found {
		t.Errorf("DroppedSystemBlocks = %v, want it to include %q", meta.DroppedSystemBlocks, "system:image")
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(requestsDir, name+fixtures.RequestInputSuffix))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

// TestMidConversationSystemRemapped covers the mid-conversation-system beta:
// Claude Code places role "system" messages inside messages[], and the ChatGPT
// Codex backend rejects that role on an input item outright ("System messages
// are not allowed"). They must be emitted as developer items, keeping their
// position after the opening developer message from the top-level system field.
func TestMidConversationSystemRemapped(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(requestsDir, "mid_conversation_system"+fixtures.RequestInputSuffix))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var req aschema.MessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	cfg := configFor("mid_conversation_system")
	out, meta, err := request.Translate(&req, cfg.dec, cfg.model, cfg.opts)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	for i, item := range out.Input {
		if item.Role == aschema.RoleSystem {
			t.Errorf("input[%d] kept role %q; the backend rejects it", i, item.Role)
		}
	}

	var gotRoles []string
	for _, item := range out.Input {
		gotRoles = append(gotRoles, item.Role)
	}
	wantRoles := []string{"developer", "user", "developer", "assistant", "developer", "user"}
	if len(gotRoles) != len(wantRoles) {
		t.Fatalf("roles = %v, want %v", gotRoles, wantRoles)
	}
	for i := range wantRoles {
		if gotRoles[i] != wantRoles[i] {
			t.Errorf("input[%d] role = %q, want %q", i, gotRoles[i], wantRoles[i])
		}
	}

	if meta.SystemMessagesRemapped != 2 {
		t.Errorf("SystemMessagesRemapped = %d, want 2", meta.SystemMessagesRemapped)
	}

	// The top-level system field must not be disturbed by the remapping above.
	opening := out.Input[0]
	if opening.Type != cschema.ItemMessage || len(opening.Content) != 1 || opening.Content[0].Type != cschema.PartInputText {
		t.Fatalf("opening item = %+v, want a message with one input_text part", opening)
	}
	if text := opening.Content[0].Text; !strings.Contains(text, "official CLI for Claude") ||
		!strings.Contains(text, "Platform: darwin") {
		t.Errorf("opening item lost top-level system content: %q", text)
	}
}

func TestNoOpeningDeveloperMessageWithoutSystemPrompt(t *testing.T) {
	req := &aschema.MessagesRequest{
		Messages: []aschema.Message{{Role: aschema.RoleUser, Content: aschema.StringContent("Hello.")}},
	}
	out, _ := translateFor(t, req)
	want := []cschema.InputItem{cschema.MessageItem(aschema.RoleUser, cschema.InputText("Hello."))}
	if !reflect.DeepEqual(out.Input, want) {
		t.Errorf("input = %+v, want only the user message %+v", out.Input, want)
	}
}
