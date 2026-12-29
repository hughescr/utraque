package deepseek

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/apierr"
)

// Mid-conversation tool changes (Claude Code's betas
// mid-conversation-tool-changes-2026-07-01 and inline-tools-2026-09-15) arrive
// as blocks inside a role "system" message in messages[]:
//
//	{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"x","description":"...","input_schema":{...}}}}
//	{"type":"tool_addition","tool":{"type":"tool_reference","name":"x"}}
//	{"type":"tool_removal","tool":{"type":"tool_reference","name":"x"}}
//
// DeepSeek's Anthropic-compatible endpoint applies only the second, and only
// for a deferred tool on deepseek-flash. A request whose changes are all of that
// kind keeps its blocks (toolChangesLoadNatively decides). For any other, the
// mapping that keeps their meaning is to advertise, in the top-level tools
// array, the tools that are active once every block has been applied in message
// order (aschema.ToolSet holds the rules, shared with the Codex leg):
//
//   - an addition with a definition is hoisted into the tools array, after the
//     tools the request declared and in conversation order, so the model can
//     call the tool; a name that is already active keeps its first declaration,
//     without its defer_loading flag;
//   - an addition by reference names a tool the request or an earlier block
//     declared (deferred, typically, or removed since); the block that would
//     load it is taken out, so the declaration loses its defer_loading flag and
//     the tool is active and callable;
//   - a removal takes the tool out of the tools array. Its definition stays
//     known, so a later addition by reference or by definition brings it back.
//     Earlier tool_use and tool_result blocks for the tool stay in the history;
//   - the blocks leave the message, and a message left with no content is
//     dropped, since an empty content array would be refused.
//
// Anything else in the block (an unknown target type, a definition without a
// name, a reference to a tool nothing declares) is an invalid request: the
// alternative is to lose a tool silently.

// hoistToolChanges rewrites obj in place as described above and reports the
// names it hoisted (in order) and the declared tools it left out. A request
// with no such blocks is returned untouched; finding that out decodes only the
// block types (hasToolChanges), never searches the raw bytes, because JSON lets
// any character of a type name be written as an escape.
func hoistToolChanges(obj map[string]json.RawMessage) (hoisted, removed []string, err error) {
	rawMessages := obj["messages"]
	if !hasToolChanges(rawMessages) {
		return nil, nil, nil
	}
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(rawMessages, &messages); err != nil {
		return nil, nil, apierr.InvalidRequest("deepseek messages must be an array")
	}
	var tools []map[string]json.RawMessage
	if present(obj["tools"]) {
		if err := json.Unmarshal(obj["tools"], &tools); err != nil {
			return nil, nil, apierr.InvalidRequest("deepseek tools must be an array")
		}
	}
	names := make([]string, len(tools))
	for i, tool := range tools {
		_ = json.Unmarshal(tool["name"], &names[i]) // a missing name stays ""
	}
	set := aschema.NewToolSet(names)

	kept := make([]map[string]json.RawMessage, 0, len(messages))
	for mi, message := range messages {
		rewritten, remaining, changed, err := hoistFromMessage(message, mi, &tools, set)
		if err != nil {
			return nil, nil, err
		}
		if changed && !remaining {
			continue // nothing left to say: drop the message
		}
		if changed {
			message["content"] = rewritten
		}
		kept = append(kept, message)
	}

	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, nil, apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek messages")
	}
	obj["messages"] = encoded

	active := make([]map[string]json.RawMessage, 0, len(tools))
	for slot, tool := range tools {
		if set.Active(slot) {
			active = append(active, tool)
		}
	}
	removed = set.Removed()
	switch {
	case len(active) > 0:
		encoded, err := json.Marshal(active)
		if err != nil {
			return nil, nil, apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek tools")
		}
		obj["tools"] = encoded
	case len(removed) > 0:
		// Every tool was removed: an empty tools array, or a tool_choice over no
		// tools, is not something to send.
		delete(obj, "tools")
		delete(obj, "tool_choice")
	}
	return set.Hoisted(), removed, nil
}

// hasToolChanges reports whether any message's content carries a tool_addition
// or tool_removal block, judged by the DECODED type. A body that is not the
// expected shape reports false and is left for the later stages to refuse.
func hasToolChanges(rawMessages json.RawMessage) bool {
	var messages []struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(rawMessages, &messages) != nil {
		return false
	}
	for _, m := range messages {
		if c := bytes.TrimSpace(m.Content); len(c) == 0 || c[0] != '[' {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == aschema.BlockToolAddition || b.Type == aschema.BlockToolRemoval {
				return true
			}
		}
	}
	return false
}

// hoistFromMessage strips the tool_addition and tool_removal blocks out of one
// message's content, applying each to set and keeping *tools in step with the
// set's slots (a definition is stored in its slot). It reports the new content,
// whether any block remains, and whether the message changed at all.
func hoistFromMessage(message map[string]json.RawMessage, mi int, tools *[]map[string]json.RawMessage,
	set *aschema.ToolSet,
) (content json.RawMessage, remaining, changed bool, err error) {
	raw := bytes.TrimSpace(message["content"])
	if len(raw) == 0 || raw[0] != '[' {
		return nil, true, false, nil // a string or absent content carries no blocks
	}
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, false, false, apierr.InvalidRequest("deepseek messages[%d].content must be a string or content-block array", mi)
	}
	out := make([]map[string]json.RawMessage, 0, len(blocks))
	for bi, block := range blocks {
		var kind string
		_ = json.Unmarshal(block["type"], &kind)
		if kind != aschema.BlockToolAddition && kind != aschema.BlockToolRemoval {
			out = append(out, block)
			continue
		}
		changed = true
		field := fmt.Sprintf("messages[%d].content[%d]", mi, bi)
		// The rules live in aschema.ToolSet, shared with the Codex leg. The
		// target is decoded twice on purpose: typed for the rules, raw so the
		// hoisted definition keeps every field the client sent.
		var checked *aschema.ToolTarget
		if present(block["tool"]) {
			checked = new(aschema.ToolTarget)
			if err := json.Unmarshal(block["tool"], checked); err != nil {
				return nil, false, false, apierr.InvalidRequest("deepseek %s has no valid tool object", field)
			}
		}
		before := set.Len()
		edit, err := set.Apply(kind, checked)
		if err != nil {
			return nil, false, false, apierr.InvalidRequest("deepseek %s %v", field, err)
		}
		switch {
		case edit.Store:
			var target struct {
				Definition map[string]json.RawMessage `json:"definition"`
			}
			_ = json.Unmarshal(block["tool"], &target)
			delete(target.Definition, "defer_loading")
			if edit.Slot == before {
				*tools = append(*tools, target.Definition)
			} else {
				(*tools)[edit.Slot] = target.Definition
			}
		case kind == aschema.BlockToolAddition:
			// An addition by reference, or a definition of a tool that is already
			// active: the first declaration stands, but the tool is callable now, so
			// it cannot stay deferred.
			delete((*tools)[edit.Slot], "defer_loading")
		}
	}
	if !changed {
		return nil, true, false, nil
	}
	if len(out) == 0 {
		return nil, false, true, nil
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, false, false, apierr.Wrap(err, apierr.TypeInvalidRequest, "encode deepseek content blocks")
	}
	return encoded, true, true, nil
}
