package deepseek

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

const (
	toolSearch   = `{"name":"ToolSearch","input_schema":{"type":"object"}}`
	webSearch    = `{"name":"WebSearch","defer_loading":true,"input_schema":{"type":"object"}}`
	webFetch     = `{"name":"WebFetch","defer_loading":true,"input_schema":{"type":"object"}}`
	callSearch   = `{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ToolSearch","input":{}}]}`
	userHi       = `{"role":"user","content":"hi"}`
	refWebSearch = `{"type":"tool_reference","tool_name":"WebSearch"}`
	addWebSearch = `{"type":"tool_addition","tool":{"type":"tool_reference","name":"WebSearch"}}`
)

func searchResult(blocks string) string {
	return `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[` + blocks + `]}]}`
}

func systemMessage(blocks string) string {
	return `{"role":"system","content":[` + blocks + `]}`
}

// deferralOutcome is how a rewritten request treats its deferred tools.
type deferralOutcome struct {
	Tools    []string // names in the tools array
	Deferred []string // the ones still marked defer_loading:true
	Native   []string // names in native tool_reference blocks and tool_addition targets
	Text     []string // names in text markers
}

func rewriteForDeferral(t *testing.T, model string, tools, messages []string) (deferralOutcome, string) {
	t.Helper()
	body := `{"model":"` + model + `","max_tokens":8,"tools":[` + strings.Join(tools, ",") + `],"messages":[` + strings.Join(messages, ",") + `]}`
	raw, _, err := rewriteRequest([]byte(body), model, "")
	if err != nil {
		t.Fatalf("rewriteRequest: %v", err)
	}
	var sent rewritten
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	got := deferralOutcome{Tools: sent.toolNames()}
	for _, tool := range sent.Tools {
		if tool.DeferLoading != nil && *tool.DeferLoading {
			got.Deferred = append(got.Deferred, tool.Name)
		}
	}
	var walk func(json.RawMessage)
	walk = func(content json.RawMessage) {
		var blocks []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			ToolName string          `json:"tool_name"`
			Content  json.RawMessage `json:"content"`
			Tool     struct {
				Name string `json:"name"`
			} `json:"tool"`
		}
		if json.Unmarshal(content, &blocks) != nil {
			return // a string
		}
		for _, b := range blocks {
			switch b.Type {
			case "tool_reference":
				got.Native = append(got.Native, b.ToolName)
			case "tool_addition":
				got.Native = append(got.Native, b.Tool.Name)
			case "text":
				if name, ok := strings.CutPrefix(b.Text, `[tool available: "`); ok {
					got.Text = append(got.Text, strings.TrimSuffix(name, `"]`))
				}
			case "tool_result":
				walk(b.Content)
			}
		}
	}
	for _, m := range sent.Messages {
		walk(m.Content)
	}
	return got, string(raw)
}

func TestDeferredToolReferences(t *testing.T) {
	const flash, pro = "deepseek-flash", "deepseek-v4-pro"
	observed, err := os.ReadFile("testdata/tool_search_result_content.json")
	if err != nil {
		t.Fatal(err)
	}
	discovery := []string{userHi, callSearch, searchResult(refWebSearch)}
	all := []string{toolSearch, webSearch, webFetch}

	cases := []struct {
		name, model     string
		tools, messages []string
		want            deferralOutcome
	}{
		{"flash loads the references recorded from Claude Code", flash, all,
			[]string{userHi, strings.Replace(callSearch, `"t1"`, `"call_00_q0GdFBXOSD1d3nfaTZ4V8104"`, 1),
				`{"role":"user","content":` + string(observed) + `}`, systemMessage(addWebSearch)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebSearch", "WebFetch"}, Native: []string{"WebSearch", "WebFetch", "WebSearch"}}},
		{"pro reads text and has no deferral", pro, all, discovery,
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}, Text: []string{"WebSearch"}}},
		{"a tool that is not deferred stays text", flash,
			[]string{toolSearch, webFetch, `{"name":"WebSearch","input_schema":{"type":"object"}}`}, discovery,
			deferralOutcome{Tools: []string{"ToolSearch", "WebFetch", "WebSearch"}, Deferred: []string{"WebFetch"}, Text: []string{"WebSearch"}}},
		{"no tool is left immediate", flash, []string{webSearch, webFetch}, discovery,
			deferralOutcome{Tools: []string{"WebSearch", "WebFetch"}, Text: []string{"WebSearch"}}},
		{"no tool is left immediate and nothing is referenced", flash, []string{webSearch, webFetch}, []string{userHi},
			deferralOutcome{Tools: []string{"WebSearch", "WebFetch"}}},
		{"a web server tool is declared", flash,
			[]string{toolSearch, webSearch, webFetch, `{"type":"deepseek_read_url","name":"deepseek_read_url"}`}, discovery,
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch", "deepseek_read_url"}, Text: []string{"WebSearch"}}},
		{"a web server tool is declared and nothing is referenced", flash,
			[]string{toolSearch, webSearch, `{"type":"deepseek_web_search","name":"deepseek_web_search"}`}, []string{userHi},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "deepseek_web_search"}}},
		{"valid deferral with nothing referenced is left alone", flash, all, []string{userHi},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebSearch", "WebFetch"}}},
		{"a name declared both ways", flash,
			[]string{toolSearch, webSearch, `{"name":"WebSearch","input_schema":{"type":"object"}}`}, discovery,
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebSearch"}, Text: []string{"WebSearch"}}},
		// One result that cannot carry the reference natively decides for every
		// reference to that tool, but not for another tool.
		{"a mixed result makes every reference to its tool text", flash, all,
			[]string{userHi, callSearch, searchResult(refWebSearch), callSearch,
				searchResult(`{"type":"text","text":"found"},` + refWebSearch), callSearch,
				searchResult(`{"type":"tool_reference","tool_name":"WebFetch"}`)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}, Native: []string{"WebFetch"}, Text: []string{"WebSearch", "WebSearch"}}},
		{"a failed result gains a marker, so it is mixed", flash, all,
			[]string{userHi, callSearch, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[` + refWebSearch + `]}]}`},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}, Text: []string{"WebSearch"}}},

		{"an addition by reference is applied by flash", flash, all,
			[]string{userHi, systemMessage(addWebSearch)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebSearch", "WebFetch"}, Native: []string{"WebSearch"}}},
		{"an addition after the tool_result is in a valid position", flash, all,
			append(append([]string{}, discovery...), systemMessage(addWebSearch), userHi),
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebSearch", "WebFetch"}, Native: []string{"WebSearch", "WebSearch"}}},
		{"pro hoists an addition", pro, all, []string{userHi, systemMessage(addWebSearch)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}}},
		{"an addition between tool_use and tool_result is hoisted", flash, all,
			[]string{userHi, callSearch, systemMessage(addWebSearch), searchResult(refWebSearch)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}, Text: []string{"WebSearch"}}},
		{"an addition that opens the conversation is hoisted", flash, all,
			[]string{systemMessage(addWebSearch), userHi},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}}},
		{"an addition in a user message is hoisted", flash, all,
			[]string{userHi, `{"role":"user","content":[` + addWebSearch + `]}`},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}}},
		{"an addition of an immediate tool is hoisted", flash, all,
			[]string{userHi, systemMessage(`{"type":"tool_addition","tool":{"type":"tool_reference","name":"ToolSearch"}}`)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebSearch", "WebFetch"}}},
		{"an addition to a tool whose references are text is hoisted", flash, all,
			[]string{userHi, callSearch, searchResult(`{"type":"text","text":"found"},` + refWebSearch), systemMessage(addWebSearch)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}, Text: []string{"WebSearch"}}},
		{"an inline definition hoists every change", flash, all,
			[]string{userHi, systemMessage(addWebSearch),
				systemMessage(`{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"late","input_schema":{"type":"object"}}}}`)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch", "late"}, Deferred: []string{"WebFetch"}}},
		// The removed tool is gone from the tools array, so its reference must be
		// text; WebFetch is still deferred, so its reference still loads it.
		{"a removal hoists, and leaves references to the removed tool as text", flash, all,
			append(append([]string{}, discovery...), callSearch,
				searchResult(`{"type":"tool_reference","tool_name":"WebFetch"}`),
				systemMessage(`{"type":"tool_removal","tool":{"type":"tool_reference","name":"WebSearch"}}`)),
			deferralOutcome{Tools: []string{"ToolSearch", "WebFetch"}, Deferred: []string{"WebFetch"}, Native: []string{"WebFetch"}, Text: []string{"WebSearch"}}},
		{"removing the only immediate tool leaves nothing to load natively", flash, all,
			append(append([]string{}, discovery...),
				systemMessage(`{"type":"tool_removal","tool":{"type":"tool_reference","name":"ToolSearch"}}`)),
			deferralOutcome{Tools: []string{"WebSearch", "WebFetch"}, Text: []string{"WebSearch"}}},
		{"an inline definition of a deferred tool makes it callable", flash, all,
			[]string{userHi, systemMessage(`{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"WebSearch","input_schema":{"type":"object","title":"second"}}}}`)},
			deferralOutcome{Tools: []string{"ToolSearch", "WebSearch", "WebFetch"}, Deferred: []string{"WebFetch"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, body := rewriteForDeferral(t, tc.model, tc.tools, tc.messages)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v\n%s", got, tc.want, body)
			}
			if strings.Contains(body, "second") {
				t.Errorf("a later definition replaced the first declaration: %s", body)
			}
		})
	}
}

// TestCustomToolTypeIsDropped: DeepSeek answers 422 to type "custom", on a
// declared tool and on one hoisted from an inline definition. A custom tool is a
// client tool, so it does not stop another tool from loading natively, and a
// server tool keeps the type that selects it.
func TestCustomToolTypeIsDropped(t *testing.T) {
	custom := func(tool string) string { return strings.Replace(tool, `{`, `{"type":"custom",`, 1) }
	for _, model := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		_, body := rewriteForDeferral(t, model, []string{custom(toolSearch), `{"type":"web_search_20250305","name":"web_search"}`},
			[]string{userHi, systemMessage(`{"type":"tool_addition","tool":{"type":"tool_definition","definition":` +
				custom(`{"name":"late","input_schema":{"type":"object"}}`) + `}}`)})
		if strings.Contains(body, "custom") || !strings.Contains(body, `"late"`) || !strings.Contains(body, "web_search_20250305") {
			t.Errorf("%s: body = %s", model, body)
		}
	}
	got, body := rewriteForDeferral(t, "deepseek-flash", []string{custom(toolSearch), custom(webSearch)},
		[]string{userHi, callSearch, searchResult(refWebSearch)})
	want := deferralOutcome{Tools: []string{"ToolSearch", "WebSearch"}, Deferred: []string{"WebSearch"}, Native: []string{"WebSearch"}}
	if !reflect.DeepEqual(got, want) || strings.Contains(body, "custom") {
		t.Errorf("got %+v, want %+v\n%s", got, want, body)
	}
}

// TestNativeToolChangesKeepTheToolsArray is the point of loading natively: the
// tools array, which opens the cached prefix, has the same bytes before and
// after a tool is loaded. The cache_control that Claude Code puts on the blocks
// is not documented for them, so it is dropped.
func TestNativeToolChangesKeepTheToolsArray(t *testing.T) {
	const breakpoint = `,"cache_control":{"type":"ephemeral"}}`
	send := func(extra ...string) (tools, body string) {
		messages := append([]string{userHi}, extra...)
		_, body = rewriteForDeferral(t, "deepseek-flash", []string{toolSearch, webSearch}, messages)
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &obj); err != nil {
			t.Fatal(err)
		}
		return string(obj["tools"]), body
	}
	before, _ := send()
	after, body := send(callSearch, searchResult(strings.TrimSuffix(refWebSearch, "}")+breakpoint),
		systemMessage(strings.TrimSuffix(addWebSearch, "}")+breakpoint+`,{"type":"text","text":"a server connected"}`))
	if before != after {
		t.Errorf("loading a tool changed the tools array:\n%s\n%s", before, after)
	}
	if strings.Contains(body, "cache_control") || !strings.Contains(body, "a server connected") {
		t.Errorf("body = %s", body)
	}
}

func TestToolAdditionOutsideMessagesIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"top-level system": `{"system":[` + addWebSearch + `],"tools":[` + toolSearch + `,` + webSearch + `],"messages":[` + userHi + `]}`,
		"in a tool_result": `{"tools":[` + toolSearch + `,` + webSearch + `],"messages":[` + userHi + `,` + callSearch + `,` + searchResult(addWebSearch) + `]}`,
	} {
		if out, _, err := rewriteRequest([]byte(body), "deepseek-flash", ""); err == nil {
			t.Errorf("%s: accepted as %s", name, out)
		}
	}
}
