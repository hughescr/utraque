package deepseek

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/apierr"
	"github.com/hughescr/utraque/internal/deepseek/models"
	"github.com/hughescr/utraque/internal/effort"
	"github.com/hughescr/utraque/internal/sse"
	"github.com/hughescr/utraque/internal/toolschema"
)

const toolErrorMarker = "[tool error]"

// deepseekEffort maps an effort level to the value DeepSeek's Anthropic-compatible
// endpoint takes in output_config.effort. DeepSeek documents three levels
// (low, high, max) and a server-side table folding the rest onto them
// (https://api-docs.deepseek.com/guides/thinking_mode): minimal and low run low;
// medium, high and xhigh run high; max and ultra run max. utraque applies the
// same table itself, so the value on the wire is always one of the three and
// does not depend on DeepSeek keeping that table.
func deepseekEffort(l effort.Level) string {
	switch l {
	case effort.Low:
		return "low"
	case effort.Medium, effort.High, effort.XHigh:
		return "high"
	case effort.Max, effort.Ultra:
		return "max"
	default:
		return ""
	}
}

// rewriteEffort makes obj's output_config.effort the DeepSeek spelling of the
// level the dispatcher resolved. requested is the Decision's effort, which the
// dispatcher already parsed from the body, so a body effort utraque does not
// recognise arrives here as "" and is removed rather than forwarded for
// DeepSeek to reject or silently ignore. An output_config left empty by that is
// dropped. It returns the level applied ("" when none was sent).
func rewriteEffort(obj map[string]json.RawMessage, requested effort.Level) (string, error) {
	applied := deepseekEffort(requested)
	var oc map[string]json.RawMessage
	if raw := obj["output_config"]; present(raw) {
		// rejectUnsupportedFields already proved this is an object.
		if err := json.Unmarshal(raw, &oc); err != nil || oc == nil {
			return "", apierr.InvalidRequest("deepseek output_config must be an object")
		}
	}
	if applied == "" {
		if oc != nil {
			delete(oc, "effort")
		}
	} else {
		if oc == nil {
			oc = map[string]json.RawMessage{}
		}
		oc["effort"], _ = json.Marshal(applied)
	}
	switch {
	case oc == nil:
	case len(oc) == 0:
		delete(obj, "output_config")
	default:
		encoded, err := json.Marshal(oc)
		if err != nil {
			return "", apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek output_config")
		}
		obj["output_config"] = encoded
	}
	return applied, nil
}

// rewriteReport is what rewriteRequest changed, for the leg to log the way the
// codex leg logs its translation metadata.
type rewriteReport struct {
	// Patterns is what rewriteContent (via rewriteTools) changed in the tool
	// schemas.
	Patterns toolschema.Report
	// Effort is the output_config.effort sent upstream ("" when none; see
	// rewriteEffort).
	Effort string
	// InlineToolsHoisted names the tools tool_addition blocks defined inline
	// that were moved into the top-level tools array, and ToolsRemoved names the
	// declared tools tool_removal blocks took out of it and nothing re-added (see
	// hoistToolChanges).
	InlineToolsHoisted []string
	ToolsRemoved       []string
}

// rewriteRequest rewrites one request body for DeepSeek and reports what it
// changed. requested is the Decision's effort.
func rewriteRequest(raw []byte, canonical string, requested effort.Level) ([]byte, rewriteReport, error) {
	var report rewriteReport
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, report, apierr.InvalidRequest("deepseek request body must be a JSON object")
	}
	if err := rejectUnsupportedFields(obj); err != nil {
		return nil, report, err
	}
	loadable := loadableTools(obj, canonical)
	if !toolChangesLoadNatively(obj["messages"], loadable) {
		// Before rewriteContent, so a tool defined inline is declared by the time a
		// tool_reference to it is checked.
		hoisted, removed, err := hoistToolChanges(obj)
		if err != nil {
			return nil, report, err
		}
		report.InlineToolsHoisted, report.ToolsRemoved = hoisted, removed
		// The tools array may have changed, and with it what is still deferred.
		loadable = loadableTools(obj, canonical)
	}
	if err := rewriteContent(obj, canonical, report.ToolsRemoved, loadable, &report.Patterns); err != nil {
		return nil, report, err
	}
	var err error
	if report.Effort, err = rewriteEffort(obj, requested); err != nil {
		return nil, report, err
	}
	model, _ := json.Marshal(canonical)
	obj["model"] = model
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, report, apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek request")
	}
	return out, report, nil
}

// rejectUnsupportedFields returns an invalid-request error for any Anthropic
// Messages field the DeepSeek endpoint would silently ignore, so a request
// whose meaning utraque cannot honor is refused rather than degraded. It never
// mutates obj.
func rejectUnsupportedFields(obj map[string]json.RawMessage) error {
	for _, field := range []string{"container", "mcp_servers", "top_k"} {
		if present(obj[field]) {
			return apierr.InvalidRequest("deepseek ignores %q, so utraque cannot honor that request", field)
		}
	}
	if raw := obj["service_tier"]; present(raw) {
		var tier string
		if err := json.Unmarshal(raw, &tier); err != nil || tier != "auto" {
			return apierr.InvalidRequest("deepseek ignores service_tier=%s; only the default \"auto\" is safe to pass", string(raw))
		}
	}
	if raw := obj["output_config"]; present(raw) {
		var output map[string]json.RawMessage
		if err := json.Unmarshal(raw, &output); err != nil || output == nil {
			return apierr.InvalidRequest("deepseek output_config must be an object")
		}
		for field := range output {
			if field != "effort" {
				return apierr.InvalidRequest("deepseek output_config supports only effort, not %q", field)
			}
		}
	}
	if raw := obj["tool_choice"]; present(raw) {
		var choice struct {
			DisableParallel bool `json:"disable_parallel_tool_use"`
		}
		if err := json.Unmarshal(raw, &choice); err == nil && choice.DisableParallel {
			return apierr.InvalidRequest("deepseek ignores tool_choice.disable_parallel_tool_use=true")
		}
	}
	return nil
}

// rewriteContent mutates obj in place: it rewrites the system prompt and each
// message's content (contentRewriter) and the tool schemas (rewriteTools),
// recording the schema changes in report. removed names the tools a
// tool_removal block took out of the tools array: history may still hold a
// tool_reference to one (it was discovered before it was removed), which is kept
// as text, so removal does not turn old history into a 400. loadable names the
// tools whose references DeepSeek resolves itself (see loadableTools).
func rewriteContent(obj map[string]json.RawMessage, canonical string, removed []string, loadable map[string]struct{}, report *toolschema.Report) error {
	toolSchemas := declaredToolSchemas(obj["tools"])
	if len(removed) > 0 && toolSchemas == nil {
		toolSchemas = make(map[string]struct{}, len(removed))
	}
	for _, name := range removed {
		toolSchemas[name] = struct{}{}
	}
	rw := contentRewriter{
		canonical:   canonical,
		toolSchemas: toolSchemas,
		loadable:    loadable,
		textOnly:    make(map[string]struct{}),
	}
	if raw := obj["system"]; len(raw) > 0 {
		rewritten, changed, err := rw.rewrite(raw, "system", "", false)
		if err != nil {
			return err
		}
		if changed {
			obj["system"] = rewritten
		}
	}
	if raw := obj["messages"]; len(raw) > 0 {
		var messages []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &messages); err != nil {
			return apierr.InvalidRequest("deepseek messages must be an array")
		}
		changed := false
		for i, message := range messages {
			var role string
			_ = json.Unmarshal(message["role"], &role) // a missing role stays ""
			rewritten, contentChanged, err := rw.rewrite(message["content"], fmt.Sprintf("messages[%d].content", i), role, false)
			if err != nil {
				return err
			}
			if contentChanged {
				message["content"] = rewritten
				changed = true
			}
		}
		if changed {
			encoded, err := json.Marshal(messages)
			if err != nil {
				return apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek messages")
			}
			obj["messages"] = encoded
		}
	}
	if present(obj["tools"]) {
		rewritten, changed, err := rewriteTools(obj["tools"], rw.textOnly, report)
		if err != nil {
			return err
		}
		if changed {
			obj["tools"] = rewritten
		}
	}
	return nil
}

func declaredToolSchemas(raw json.RawMessage) map[string]struct{} {
	var tools []map[string]json.RawMessage
	if !present(raw) || json.Unmarshal(raw, &tools) != nil {
		return nil
	}
	declared := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		var name string
		var inputSchema map[string]json.RawMessage
		if json.Unmarshal(tool["name"], &name) != nil || strings.TrimSpace(name) == "" ||
			json.Unmarshal(tool["input_schema"], &inputSchema) != nil || inputSchema == nil {
			continue
		}
		declared[name] = struct{}{}
	}
	return declared
}

// rewriteTools makes every tool declaration acceptable to DeepSeek. A tool in
// textOnly, whose tool_reference became text and so will not load it, loses its
// defer_loading flag; so does every tool when the array may not hold deferred
// ones (deferralAllowed). The type "custom" is dropped, because DeepSeek answers
// 422 to a client tool that has a type. Each input_schema has its "pattern"
// keywords translated to the DeepSeek regex dialect (see internal/toolschema):
// DeepSeek validates every pattern before the model runs, so one rejected
// pattern would fail the whole request. When nothing needs to change the input
// bytes are returned as-is.
func rewriteTools(raw json.RawMessage, textOnly map[string]struct{}, report *toolschema.Report) (json.RawMessage, bool, error) {
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, false, apierr.InvalidRequest("deepseek tools must be an array")
	}
	changed := false
	mayDefer := deferralAllowed(tools)
	for _, tool := range tools {
		if isCustomTool(tool) {
			delete(tool, "type")
			changed = true
		}
		if !mayDefer && isDeferred(tool) {
			delete(tool, "defer_loading")
			changed = true
		}
		var name string
		if json.Unmarshal(tool["name"], &name) != nil {
			continue
		}
		if _, ok := textOnly[name]; ok {
			if _, ok := tool["defer_loading"]; ok {
				delete(tool, "defer_loading")
				changed = true
			}
		}
		schema, res := toolschema.Rewrite(toolschema.DeepSeek, tool["input_schema"])
		if res.Empty() {
			continue
		}
		tool["input_schema"] = schema
		changed = true
		report.Add(name, res)
	}
	if !changed {
		return raw, false, nil
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return nil, false, apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek tools")
	}
	return encoded, true, nil
}

// contentRewriter rewrites the content values of one request.
type contentRewriter struct {
	canonical   string
	toolSchemas map[string]struct{} // tools a tool_reference may name
	loadable    map[string]struct{} // tools whose references go upstream natively
	textOnly    map[string]struct{} // collects tools whose references became text
}

// rewrite rewrites one string-or-array content value. role is the message's
// role, "" for the top-level system prompt; inToolResult marks the content of a
// tool_result.
func (rw *contentRewriter) rewrite(raw json.RawMessage, field, role string, inToolResult bool) (json.RawMessage, bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || raw[0] == '"' {
		return raw, false, nil
	}
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, false, apierr.InvalidRequest("deepseek %s must be a string or content-block array", field)
	}
	changed := false
	out := make([]map[string]json.RawMessage, 0, len(blocks))
	for i, block := range blocks {
		var kind string
		if err := json.Unmarshal(block["type"], &kind); err != nil || kind == "" {
			return nil, false, apierr.InvalidRequest("deepseek %s[%d] has no valid content-block type", field, i)
		}
		switch kind {
		case "text", "thinking", "tool_use", "server_tool_use", "web_search_tool_result":
			if kind == "text" && present(block["citations"]) {
				return nil, false, apierr.InvalidRequest("deepseek ignores text-block citations")
			}
		case "image":
			if m, ok := models.Lookup(rw.canonical); ok && !m.SupportsImages {
				return nil, false, apierr.InvalidRequest("%s does not support image content", m.ID)
			}
		case "tool_result":
			if isErrorRaw, hasIsError := block["is_error"]; hasIsError {
				var isError bool
				if present(isErrorRaw) {
					if err := json.Unmarshal(isErrorRaw, &isError); err != nil {
						return nil, false, apierr.InvalidRequest("deepseek %s[%d].is_error must be a boolean", field, i)
					}
				}
				if isError {
					marked, err := markToolErrorContent(block["content"], fmt.Sprintf("%s[%d].content", field, i))
					if err != nil {
						return nil, false, err
					}
					block["content"] = marked
				}
				delete(block, "is_error")
				changed = true
			}
			if nested := block["content"]; len(nested) > 0 {
				rewritten, nestedChanged, err := rw.rewrite(nested, fmt.Sprintf("%s[%d].content", field, i), role, true)
				if err != nil {
					return nil, false, err
				}
				if nestedChanged {
					block["content"] = rewritten
					changed = true
				}
			}
		case typeToolReference:
			// This block loads a deferred schema into the model context. DeepSeek
			// resolves it for a loadable tool. For any other tool, retain the result as
			// text and make the independently supplied schema non-deferred.
			if !inToolResult {
				return nil, false, apierr.InvalidRequest("deepseek compatibility for %q content blocks is unknown", kind)
			}
			var toolName string
			if err := json.Unmarshal(block["tool_name"], &toolName); err != nil || strings.TrimSpace(toolName) == "" {
				return nil, false, apierr.InvalidRequest("deepseek %s[%d] has no valid tool_name", field, i)
			}
			if _, ok := rw.toolSchemas[toolName]; !ok {
				return nil, false, apierr.InvalidRequest("deepseek cannot preserve discovered tool %q without its top-level input_schema", toolName)
			}
			if _, ok := rw.loadable[toolName]; ok {
				changed = dropCacheControl(block) || changed
				break
			}
			rw.textOnly[toolName] = struct{}{}
			block = textBlock(fmt.Sprintf("[tool available: %q]", toolName))
			changed = true
		case aschema.BlockToolAddition:
			// hoistToolChanges strips these from messages unless DeepSeek is to apply
			// them all, so one that is left in a system message is known to be valid.
			if inToolResult || role != aschema.RoleSystem {
				return nil, false, apierr.InvalidRequest("deepseek compatibility for %q content blocks is unknown", kind)
			}
			changed = dropCacheControl(block) || changed
		case aschema.BlockDocument:
			if role != aschema.RoleUser {
				return nil, false, apierr.InvalidRequest("deepseek supports %q content blocks only in user messages", kind)
			}
			preamble, text, documentChanged, err := rewriteDocument(block, fmt.Sprintf("%s[%d]", field, i))
			if err != nil {
				return nil, false, err
			}
			changed = changed || documentChanged
			switch {
			case inToolResult:
				// DeepSeek does not say that a tool_result may hold a document.
				if preamble != "" {
					text = preamble + "\n\n" + text
				}
				block = textBlock(text)
				changed = true
			case preamble != "":
				out = append(out, textBlock(preamble))
			}
		case "search_result", "redacted_thinking", "code_execution_tool_result",
			"mcp_tool_use", "mcp_tool_result", "container_upload":
			return nil, false, apierr.InvalidRequest("deepseek does not support %q content blocks", kind)
		default:
			return nil, false, apierr.InvalidRequest("deepseek compatibility for %q content blocks is unknown", kind)
		}
		out = append(out, block)
	}
	if !changed {
		return raw, false, nil
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, false, apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek content blocks")
	}
	return encoded, true, nil
}

// dropCacheControl removes a cache breakpoint, which DeepSeek ignores where it
// documents it, from a block type for which it does not.
func dropCacheControl(block map[string]json.RawMessage) bool {
	_, ok := block["cache_control"]
	delete(block, "cache_control")
	return ok
}

func markToolErrorContent(raw json.RawMessage, field string) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		encoded, _ := json.Marshal(toolErrorMarker)
		return encoded, nil
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, apierr.InvalidRequest("deepseek %s must be a string or content-block array", field)
		}
		encoded, _ := json.Marshal(markToolError(text))
		return encoded, nil
	}

	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, apierr.InvalidRequest("deepseek %s must be a string or content-block array", field)
	}
	for _, block := range blocks {
		var kind string
		if json.Unmarshal(block["type"], &kind) != nil || kind != "text" {
			continue
		}
		var text string
		if err := json.Unmarshal(block["text"], &text); err != nil {
			return nil, apierr.InvalidRequest("deepseek %s has a text block with no valid text", field)
		}
		block["text"], _ = json.Marshal(markToolError(text))
		return json.Marshal(blocks)
	}
	marker, _ := json.Marshal(map[string]string{"type": "text", "text": toolErrorMarker})
	var markerBlock map[string]json.RawMessage
	_ = json.Unmarshal(marker, &markerBlock)
	blocks = append([]map[string]json.RawMessage{markerBlock}, blocks...)
	return json.Marshal(blocks)
}

func markToolError(text string) string {
	if text == "" {
		return toolErrorMarker
	}
	if text == toolErrorMarker || strings.HasPrefix(text, toolErrorMarker+"\n\n") {
		return text
	}
	return toolErrorMarker + "\n\n" + text
}

func present(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// errUpstreamErrorObject is returned by rewriteMessageResponse for a body whose
// top-level type is "error": it is not a message to rewrite, and its text must
// go through the error pipeline instead of being relayed as-is.
var errUpstreamErrorObject = errors.New("upstream returned an error object")

// isErrorType decodes a JSON "type" value (so an escaped spelling counts) and
// reports whether it is "error".
func isErrorType(raw json.RawMessage) bool {
	var typ string
	return json.Unmarshal(raw, &typ) == nil && typ == aschema.EventError
}

func rewriteMessageResponse(raw []byte, canonical string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, errorsForResponse(err)
	}
	if isErrorType(obj["type"]) {
		return nil, errUpstreamErrorObject
	}
	modelName, err := responseModel(obj["model"], canonical)
	if err != nil {
		return nil, err
	}
	model, _ := json.Marshal(modelName)
	obj["model"] = model
	return json.Marshal(obj)
}

func (l *Leg) rewriteStreamFrame(frame sse.Frame, canonical string) ([]byte, string, error) {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame.Data, &envelope); err != nil {
		// Keep non-JSON extension frames byte-for-byte. Core lifecycle events are
		// different: accepting a named event with a truncated payload can make an
		// incomplete stream appear successful.
		if isCoreStreamEvent(frame.Event) {
			return nil, "", err
		}
		return frame.Data, frame.Event, nil
	}
	eventType := envelope.Type
	if frame.Event != "" {
		eventType = frame.Event
	}
	if isCoreStreamEvent(frame.Event) || isCoreStreamEvent(envelope.Type) {
		if frame.Event != "" && frame.Event != envelope.Type {
			return nil, "", fmt.Errorf("SSE event %q contains payload type %q", frame.Event, envelope.Type)
		}
	}

	switch eventType {
	case aschema.EventMessageStop:
		return frame.Data, eventType, nil
	case aschema.EventError:
		var event aschema.ErrorEvent
		if err := json.Unmarshal(frame.Data, &event); err != nil || event.Error.Type == "" || event.Error.Message == "" {
			return nil, "", fmt.Errorf("error event has no valid error object")
		}
		e := &apierr.Error{Type: apierr.TypeAPI}
		l.setPublicDetail(e, event.Error.Type, event.Error.Message)
		data, err := json.Marshal(e.Envelope())
		return data, eventType, err
	case aschema.EventMessageStart:
		// Continue below to normalize and validate the response identity.
	default:
		return frame.Data, eventType, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(frame.Data, &obj); err != nil || obj == nil {
		return nil, "", errorsForResponse(err)
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(obj["message"], &message); err != nil || message == nil {
		return nil, "", fmt.Errorf("message_start has no message object")
	}
	modelName, err := responseModel(message["model"], canonical)
	if err != nil {
		return nil, "", err
	}
	model, _ := json.Marshal(modelName)
	message["model"] = model
	encoded, err := json.Marshal(message)
	if err != nil {
		return nil, "", err
	}
	obj["message"] = encoded
	out, err := json.Marshal(obj)
	return out, eventType, err
}

func isCoreStreamEvent(event string) bool {
	return event == aschema.EventMessageStart || event == aschema.EventMessageStop || event == aschema.EventError
}

func responseModel(raw json.RawMessage, requested string) (string, error) {
	var served string
	if present(raw) {
		if err := json.Unmarshal(raw, &served); err != nil {
			return "", fmt.Errorf("response model is not a string")
		}
	}
	servedCanonical, known := models.Canonical(served)
	if !known {
		return requested, nil
	}
	if servedCanonical != requested {
		return "", fmt.Errorf("deepseek served model %q contradicts requested model %q", served, requested)
	}
	return servedCanonical, nil
}

func errorsForResponse(err error) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("response is not a JSON object")
}
