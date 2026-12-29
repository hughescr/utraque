package deepseek

import (
	"encoding/json"
	"strings"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/apierr"
)

// Documents. DeepSeek takes a document block only in a user message and only
// with a "text" source, or a "file" source naming an upload to its own Files
// API; any other source is a 400
// (https://api-docs.deepseek.com/guides/anthropic_api). Utraque has no part in
// that Files API, so a client's file_id belongs to another provider and only
// "text" can go through.

// rewriteDocument checks one document block and drops the fields DeepSeek does
// not document: title, context and citations. It returns the title and context
// as preamble ("" when there are none), so the caller can still show them to
// the model, and the document's text.
func rewriteDocument(block map[string]json.RawMessage, field string) (preamble, text string, changed bool, err error) {
	var source struct {
		Type      string          `json:"type"`
		MediaType string          `json:"media_type"`
		Data      json.RawMessage `json:"data"`
	}
	if json.Unmarshal(block["source"], &source) != nil || source.Type == "" {
		return "", "", false, apierr.InvalidRequest("deepseek %s has no valid document source", field)
	}
	if source.Type != "text" {
		what, paste := "the document", "the document's text"
		if strings.EqualFold(source.MediaType, "application/pdf") {
			what, paste = "the PDF", "the PDF's text"
		}
		return "", "", false, apierr.InvalidRequest("deepseek %s has a document source of type %q, so %s was not sent; "+
			"DeepSeek accepts a \"text\" source, or a file from its own Files API, which utraque does not use. Paste %s instead",
			field, source.Type, what, paste)
	}
	if !present(source.Data) || json.Unmarshal(source.Data, &text) != nil {
		return "", "", false, apierr.InvalidRequest("deepseek %s has a text document with no valid data", field)
	}
	if raw := block["citations"]; present(raw) {
		var citations struct {
			Enabled bool `json:"enabled"`
		}
		if json.Unmarshal(raw, &citations) != nil {
			return "", "", false, apierr.InvalidRequest("deepseek %s.citations must be an object", field)
		}
		if citations.Enabled {
			return "", "", false, apierr.InvalidRequest("deepseek does not document citations, so utraque cannot honor them on a document")
		}
	}
	var lines []string
	for _, extra := range []struct{ key, label string }{{"title", "Document title: "}, {"context", "Document context: "}} {
		var value string
		if raw := block[extra.key]; present(raw) && json.Unmarshal(raw, &value) != nil {
			return "", "", false, apierr.InvalidRequest("deepseek %s.%s must be a string", field, extra.key)
		}
		if value != "" {
			lines = append(lines, extra.label+value)
		}
	}
	for _, key := range []string{"title", "context", "citations"} {
		if _, ok := block[key]; ok {
			delete(block, key)
			changed = true
		}
	}
	return strings.Join(lines, "\n"), text, changed, nil
}

func textBlock(text string) map[string]json.RawMessage {
	kind, _ := json.Marshal(aschema.BlockText)
	encoded, _ := json.Marshal(text)
	return map[string]json.RawMessage{"type": kind, "text": encoded}
}

// countDocumentsAsText turns each text document into the text block that costs
// the same, because the estimator charges a document block the flat price of an
// image. rewriteRequest has already refused every other source and flattened
// documents nested in a tool_result.
func countDocumentsAsText(request *aschema.CountTokensRequest) {
	for _, message := range request.Messages {
		if message.Content == nil {
			continue
		}
		for i, block := range message.Content.Blocks {
			if block.Type == aschema.BlockDocument && block.Source != nil {
				message.Content.Blocks[i] = aschema.TextBlock(block.Source.Data)
			}
		}
	}
}
