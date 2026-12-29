package deepseek

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/apierr"
)

const textSource = `"source":{"type":"text","media_type":"text/plain","data":"the body"}`

func TestTextDocuments(t *testing.T) {
	const plain = `{"type":"document",` + textSource + `}`
	cases := []struct{ name, content, want string }{
		{"passes through", `[` + plain + `]`, `[` + plain + `]`},
		{"title and context become a preceding text block",
			`[{"type":"text","text":"read"},{"type":"document",` + textSource + `,"title":"Plan","context":"draft 3","citations":{"enabled":false}}]`,
			`[{"text":"read","type":"text"},{"text":"Document title: Plan\nDocument context: draft 3","type":"text"},` +
				`{"source":{"type":"text","media_type":"text/plain","data":"the body"},"type":"document"}]`},
		{"null fields are dropped",
			`[{"type":"document",` + textSource + `,"title":null,"context":null,"citations":null}]`,
			`[{"source":{"type":"text","media_type":"text/plain","data":"the body"},"type":"document"}]`},
		{"becomes text inside a tool_result",
			`[{"type":"tool_result","tool_use_id":"t1","content":[` + plain + `]}]`,
			`[{"content":[{"text":"the body","type":"text"}],"tool_use_id":"t1","type":"tool_result"}]`},
		{"keeps title and context inside a tool_result",
			`[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document",` + textSource + `,"title":"Plan","context":"draft 3"}]}]`,
			`[{"content":[{"text":"Document title: Plan\nDocument context: draft 3\n\nthe body","type":"text"}],"tool_use_id":"t1","type":"tool_result"}]`},
	}
	for _, model := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		for _, tc := range cases {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				out, _, err := rewriteRequest([]byte(`{"messages":[{"role":"user","content":`+tc.content+`}]}`), model, "")
				if err != nil {
					t.Fatal(err)
				}
				var sent rewritten
				if err := json.Unmarshal(out, &sent); err != nil {
					t.Fatal(err)
				}
				if got := string(sent.Messages[0].Content); got != tc.want {
					t.Errorf("content:\n got %s\nwant %s", got, tc.want)
				}
			})
		}
	}
}

func TestRefusedDocuments(t *testing.T) {
	user := func(block string) string { return `{"role":"user","content":[` + block + `]}` }
	cases := []struct {
		name, message string
		want          []string // substrings of the client-facing message
	}{
		{"PDF", user(`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"x"}}`),
			[]string{`"base64"`, "the PDF was not sent", `"text" source`, "Paste the PDF's text"}},
		{"PDF in a tool_result", user(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"x"}}]}`),
			[]string{"messages[0].content[0].content[0]", "the PDF was not sent"}},
		{"url", user(`{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}}`),
			[]string{`"url"`, "the document was not sent", `"text" source`}},
		{"content", user(`{"type":"document","source":{"type":"content","content":"x"}}`), []string{`"content"`, `"text" source`}},
		{"file", user(`{"type":"document","source":{"type":"file","file_id":"file_1"}}`), []string{`"file"`, "Files API"}},
		{"no source", user(`{"type":"document"}`), []string{"no valid document source"}},
		{"no data", user(`{"type":"document","source":{"type":"text"}}`), []string{"no valid data"}},
		{"citations", user(`{"type":"document",` + textSource + `,"citations":{"enabled":true}}`), []string{"citations"}},
		{"citations in a tool_result", user(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document",` + textSource + `,"citations":{"enabled":true}}]}`),
			[]string{"citations"}},
		{"title that is not a string", user(`{"type":"document",` + textSource + `,"title":7}`), []string{"title must be a string"}},
		{"assistant message", `{"role":"assistant","content":[{"type":"document",` + textSource + `}]}`, []string{"only in user messages"}},
		{"tool_result in an assistant message", `{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document",` + textSource + `}]}]}`,
			[]string{"only in user messages"}},
		{"tool_result in a system message", `{"role":"system","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document",` + textSource + `}]}]}`,
			[]string{"only in user messages"}},
	}
	for _, model := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		for _, tc := range cases {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				out, _, err := rewriteRequest([]byte(`{"messages":[`+tc.message+`]}`), model, "")
				var ae *apierr.Error
				if !errors.As(err, &ae) || ae.HTTPStatus() != http.StatusBadRequest {
					t.Fatalf("error = %v, want a 400 (body %s)", err, out)
				}
				for _, want := range tc.want {
					if !strings.Contains(ae.Message, want) {
						t.Errorf("message %q does not contain %q", ae.Message, want)
					}
				}
			})
		}
	}
}

// TestCountTokensCountsDocumentText: a text document costs what its text costs,
// wherever it is, and native tool blocks do not break the estimate.
func TestCountTokensCountsDocumentText(t *testing.T) {
	l := testLeg(t, "http://127.0.0.1:1") // count_tokens never contacts it
	count := func(messages string) int {
		t.Helper()
		body := `{"model":"deepseek-flash","tools":[` + toolSearch + `,` + webSearch + `],"messages":[` + messages + `]}`
		rec, err := callLeg(t, l, "deepseek-flash", body, false, true, nil)
		if err != nil {
			t.Fatalf("CountTokens: %v", err)
		}
		var resp aschema.CountTokensResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.InputTokens
	}
	data := strings.Repeat("word ", 4000)
	text := `{"type":"text","text":"` + data + `"}`
	document := `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"` + data + `"}}`
	top := func(block string) string { return `{"role":"user","content":[` + block + `]}` }

	if got, want := count(top(document)), count(top(text)); got != want {
		t.Errorf("document in a user message counts %d, want %d as for its text", got, want)
	}
	if got, want := count(callSearch+`,`+searchResult(document)), count(callSearch+`,`+searchResult(text)); got != want {
		t.Errorf("document in a tool_result counts %d, want %d as for its text", got, want)
	}
	// The definition a native block loads is already counted in the tools array,
	// so the blocks add nothing to the messages that carry them. A text marker, or
	// a system message dropped by hoisting, would change the count.
	native := count(userHi + `,` + callSearch + `,` + searchResult(refWebSearch) + `,` + systemMessage(addWebSearch))
	if want := count(userHi + `,` + callSearch + `,` + searchResult(``) + `,` + systemMessage(``)); native != want {
		t.Errorf("history with native tool blocks counts %d, want %d as for the same messages without them", native, want)
	}
}
