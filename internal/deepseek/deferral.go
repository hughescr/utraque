package deepseek

import (
	"bytes"
	"encoding/json"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/deepseek/models"
)

// Deferred tools. DeepSeek documents defer_loading for deepseek-flash
// (https://api-docs.deepseek.com/guides/tool_calls): a deferred definition
// stays out of the prompt until a tool_reference names it, either in a
// tool_result of a user message or as the target of a tool_addition in a
// mid-conversation system message. Loading appends the schema after the
// history, so it leaves the cached prefix valid, which rewriting the tools
// array does not. The endpoint requires that:
//
//   - the reference names a client tool in the top-level tools array, which
//     keeps defer_loading:true on every request;
//   - at least one tool in the request is not deferred;
//   - DeepSeek's web server tools are not declared beside deferred ones;
//   - a system message does not come between a tool_use and its tool_result;
//   - there are no tool_removal and no inline tool_definition blocks.
//
// Whether a tool is loaded natively is decided once per request, for every
// reference to it (loadableTools). A tool is either loadable, and then keeps its
// flag and all its references, or it is not, and then a reference to it becomes
// text and its flag is dropped. A mixture would leave the model told of a tool
// that it cannot call, or the endpoint given a reference it cannot resolve.
//
// A tools array that breaks the second or third rule cannot defer anything, so
// rewriteTools clears the flag on every tool in it, referenced or not. It judges
// the array before it clears any flag for a text reference: otherwise that one
// tool would become the immediate tool that the rule wants, and the others,
// callable until then, would become deferred in the middle of a conversation.

const typeToolReference = aschema.ToolTargetReference

// scannedBlock is what the deferral decision needs of one content block.
type scannedBlock struct {
	Type      string              `json:"type"`
	ID        string              `json:"id"`
	ToolUseID string              `json:"tool_use_id"`
	ToolName  string              `json:"tool_name"`
	Tool      *aschema.ToolTarget `json:"tool"`
	IsError   bool                `json:"is_error"`
	Content   json.RawMessage     `json:"content"`
}

type scannedMessage struct {
	Role   string
	Blocks []scannedBlock
}

// scanBlocks decodes a string-or-array content value; a string has no blocks.
func scanBlocks(raw json.RawMessage) ([]scannedBlock, bool) {
	raw = bytes.TrimSpace(raw)
	if !present(raw) || raw[0] == '"' {
		return nil, true
	}
	var blocks []scannedBlock
	return blocks, json.Unmarshal(raw, &blocks) == nil
}

// scanMessages reports ok=false for messages it cannot read. The callers then
// load nothing natively, and the rewrite stages judge the body as they would
// for a model without deferral.
func scanMessages(raw json.RawMessage) (scanned []scannedMessage, ok bool) {
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &messages) != nil {
		return nil, false
	}
	for _, m := range messages {
		blocks, ok := scanBlocks(m.Content)
		if !ok {
			return nil, false
		}
		scanned = append(scanned, scannedMessage{Role: m.Role, Blocks: blocks})
	}
	return scanned, true
}

// loadableTools names the tools whose references go upstream natively.
func loadableTools(obj map[string]json.RawMessage, canonical string) map[string]struct{} {
	if m, ok := models.Lookup(canonical); !ok || !m.SupportsDeferredTools {
		return nil
	}
	loadable := deferredTools(obj["tools"])
	if len(loadable) == 0 {
		return nil
	}
	messages, ok := scanMessages(obj["messages"])
	if !ok {
		return nil
	}
	for _, message := range messages {
		for _, block := range message.Blocks {
			if block.Type != aschema.BlockToolResult {
				continue
			}
			nested, ok := scanBlocks(block.Content)
			if !ok {
				return nil
			}
			// The docs show a reference only in a result that holds nothing else,
			// in a user message. A failed result gains a text marker (see
			// markToolErrorContent), so it counts as mixed.
			native := message.Role == aschema.RoleUser && !block.IsError
			for _, n := range nested {
				native = native && n.Type == typeToolReference
			}
			if native {
				continue
			}
			for _, n := range nested {
				if n.Type == typeToolReference {
					delete(loadable, n.ToolName)
				}
			}
		}
	}
	return loadable
}

// deferredTools names the client tools declared with defer_loading:true, or
// none when the tools array as a whole breaks the endpoint's rules for it.
func deferredTools(raw json.RawMessage) map[string]struct{} {
	var tools []map[string]json.RawMessage
	if !present(raw) || json.Unmarshal(raw, &tools) != nil {
		return nil
	}
	if !deferralAllowed(tools) {
		return nil
	}
	declared := declaredToolSchemas(raw)
	deferred := make(map[string]struct{})
	var immediate []string
	for _, tool := range tools {
		var name string
		_ = json.Unmarshal(tool["name"], &name) // a missing name stays ""
		if !isDeferred(tool) {
			immediate = append(immediate, name)
			continue
		}
		if _, ok := declared[name]; ok {
			deferred[name] = struct{}{}
		}
	}
	for _, name := range immediate {
		delete(deferred, name) // a name declared both ways is not deferred
	}
	return deferred
}

// deferralAllowed reports whether a tools array may hold deferred tools: it has
// a tool that is not deferred, and no server tool. Only DeepSeek's own web tools
// are documented as incompatible with deferral, but nothing says that another
// server tool is compatible.
func deferralAllowed(tools []map[string]json.RawMessage) bool {
	immediate := false
	for _, tool := range tools {
		if present(tool["type"]) && !isCustomTool(tool) {
			return false
		}
		immediate = immediate || !isDeferred(tool)
	}
	return immediate
}

func isDeferred(tool map[string]json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(tool["defer_loading"]), []byte("true"))
}

// isCustomTool reports whether a tool spells out Anthropic's default type for a
// client tool. Any other type names a server tool.
func isCustomTool(tool map[string]json.RawMessage) bool {
	var kind string
	return json.Unmarshal(tool["type"], &kind) == nil && kind == "custom"
}

// toolChangesLoadNatively reports whether every tool change in messages is one
// that DeepSeek applies itself: a tool_addition by reference to a loadable
// tool, in a system message that is mid-conversation and not between a tool_use
// and its tool_result. One change that is not makes hoistToolChanges take them
// all, because the tools array it writes is the set after every change.
func toolChangesLoadNatively(rawMessages json.RawMessage, loadable map[string]struct{}) bool {
	if len(loadable) == 0 {
		return false
	}
	messages, ok := scanMessages(rawMessages)
	if !ok {
		return false
	}
	pending := make(map[string]struct{}) // tool_use ids with no tool_result yet
	for i, message := range messages {
		for _, block := range message.Blocks {
			switch block.Type {
			case aschema.BlockToolUse:
				pending[block.ID] = struct{}{}
			case aschema.BlockToolResult:
				delete(pending, block.ToolUseID)
			case aschema.BlockToolRemoval:
				return false
			case aschema.BlockToolAddition:
				if i == 0 || message.Role != aschema.RoleSystem || len(pending) > 0 ||
					block.Tool == nil || block.Tool.Type != aschema.ToolTargetReference {
					return false
				}
				if _, ok := loadable[block.Tool.Name]; !ok {
					return false
				}
			}
		}
	}
	return true
}
