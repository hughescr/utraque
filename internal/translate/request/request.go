// Package request translates an Anthropic Messages API request into an OpenAI
// Responses API request for the Codex backend.
//
// The translation is defined by the plan's "Request translation" component and
// is deliberately faithful — Claude Code's own system prompt and tool schemas
// are what make its tools work, so they are carried through verbatim rather than
// replaced with Codex's own template. What the Responses backend cannot honour
// (sampling params, stop sequences) is dropped, but every drop is RECORDED in
// the returned Metadata so a later layer can DEBUG-log exactly what was
// discarded.
//
// This package holds behaviour, not wire types, so it may import the router
// (for the routing Decision), internal/effort (for the effort levels and
// their provenance) and both the aschema and cschema packages. Those packages
// themselves stay stdlib-only.
package request

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/codex/schema"
	"github.com/hughescr/utraque/internal/effort"
	"github.com/hughescr/utraque/internal/router"
	"github.com/hughescr/utraque/internal/synthetic"
	"github.com/hughescr/utraque/internal/toolschema"
)

// DefaultMutatingTools is the built-in set of tool names that, when present in
// a request, force parallel_tool_calls:false — running two of these at once
// against one workspace is a footgun. It is overridable via
// Options.MutatingTools.
var DefaultMutatingTools = map[string]bool{
	"Edit":         true,
	"MultiEdit":    true,
	"Write":        true,
	"NotebookEdit": true,
	"Bash":         true,
	"BashOutput":   true,
	"KillShell":    true,
}

// SummaryNone is the catalog's sentinel for "request no reasoning summary". It
// is not a valid Responses summary mode, so it is treated as "omit summary". It
// is exported so a caller that sets Options.Summary (internal/codex/leg) can
// name the sentinel rather than re-spell it.
const SummaryNone = "none"

// ParallelDisableReason records why parallel_tool_calls:false was sent, when
// it was. The codex leg logs it as parallel_tool_calls_reason (and, for one
// more release, folded to the bool parallel_tool_calls_disabled).
type ParallelDisableReason string

// The provenance of a parallel_tool_calls:false. ParallelDisableNone means the
// field was left unset.
const (
	ParallelDisableNone        ParallelDisableReason = ""
	ParallelDisableClientFlag  ParallelDisableReason = "client_flag"
	ParallelDisableToolTrigger ParallelDisableReason = "tool_trigger"
	ParallelDisableBoth        ParallelDisableReason = "both"
)

// The Anthropic parameters utraque drops because the Codex backend ignores
// them. Recorded in Metadata.DroppedParams when present so the caller can log
// them.
const (
	DroppedTemperature   = "temperature"
	DroppedTopP          = "top_p"
	DroppedTopK          = "top_k"
	DroppedMaxTokens     = "max_tokens"
	DroppedStopSequences = "stop_sequences"
	// DroppedThinking records that the client's thinking config (budget_tokens)
	// was discarded. Reasoning effort is resolved by precedence (suffix > body >
	// beta > config > catalog), never from the Anthropic thinking budget, so the budget
	// has no effect — but the package's contract is that every drop is recorded.
	DroppedThinking = "thinking"
)

// billingHeaderPrefix marks a system block Claude Code prepends carrying its own
// billing metadata for Anthropic — client version, entrypoint, a prompt id, and
// a "cch" value that CHANGES ON EVERY TURN of a conversation.
//
// It is dropped from the Codex leg's system prompt, for two reasons that point
// the same way. It is addressed to Anthropic's billing system and means nothing
// to the Codex backend, so it is not instruction content by any reading. And it
// sits FIRST, so a value that changes every turn changes the opening tokens of
// every prompt — which is the one place a prefix cache cannot tolerate a change.
// Left in, it would invalidate the whole cached prefix from its first token, and
// no amount of reasoning replay further down would matter.
//
// The Anthropic leg is untouched: that is a byte-for-byte passthrough, and the
// header reaches Anthropic exactly as Claude Code wrote it.
const billingHeaderPrefix = "x-anthropic-billing-header:"

// DroppedBillingHeader records that a client billing-metadata system block was
// dropped from the system prompt. See billingHeaderPrefix.
const DroppedBillingHeader = "system:billing-header"

// DroppedImageEmptyMediaType is the Metadata.DroppedImages reason recorded
// when a base64 image block's media_type or data is empty. Emitting a data
// URL in that case would produce a malformed "data:;base64,..." string that
// vision backends reject, so the image is dropped instead of emitted and this
// reason is recorded so the loss is visible to logging.
const DroppedImageEmptyMediaType = "image: empty media_type or data"

// DroppedImageUnsupportedSource is the Metadata.DroppedImages reason for an
// image inside a document whose source the Codex backend cannot read, such as
// an Anthropic Files API id.
const DroppedImageUnsupportedSource = "image: missing or unsupported source"

// ErrToolChange wraps the error Translate returns for a malformed
// tool_addition or tool_removal block. It is the client's mistake, so a leg
// answers it with a 400 that carries the detail.
var ErrToolChange = errors.New("invalid tool change")

// Options tunes a translation. The zero value is valid: it uses
// DefaultMutatingTools and takes effort/summary entirely from the routing
// Decision and the catalog model.
type Options struct {
	// BetaEffort is an effort level extracted from the request's anthropic-beta
	// header by the caller. It sits below a model-name suffix and above the
	// per-model config override in the effort precedence.
	BetaEffort effort.Level
	// ConfigEffort is a per-model config override for the effort level. It sits
	// below the anthropic-beta signal and above the catalog default.
	ConfigEffort effort.Level
	// Summary overrides the reasoning summary mode. Empty falls back to the
	// model's default_reasoning_summary. A value of SummaryNone (from either
	// source) omits the summary field entirely.
	Summary string
	// MutatingTools overrides DefaultMutatingTools. Nil uses the default set; a
	// non-nil (even empty) map replaces it wholesale.
	MutatingTools map[string]bool
}

func (o Options) mutatingSet() map[string]bool {
	if o.MutatingTools != nil {
		return o.MutatingTools
	}
	return DefaultMutatingTools
}

// EffortResult records how the reasoning effort was resolved: the level chosen
// by precedence (Requested), the level actually sent after clamping to the
// model's supported set (Applied), which precedence source supplied it, and
// whether clamping changed it. Applied may be a token effort does not
// recognise when the catalog says the model supports it verbatim.
type EffortResult struct {
	Requested effort.Level
	Applied   effort.Level
	Source    effort.Source
	Clamped   bool
}

// Metadata is the non-wire byproduct of a translation: what was dropped and how
// effort/summary/parallelism were decided. It exists so a later layer can
// DEBUG-log the translation without re-deriving any of it.
type Metadata struct {
	// DroppedParams names the Anthropic parameters that were present in the
	// input and discarded because the backend ignores them (the Dropped*
	// parameter constants above), in the order droppedParams records them.
	DroppedParams []string
	// DroppedSystemBlocks records, as "system:<block_type>" markers (and
	// DroppedBillingHeader), each system block that was dropped from the joined
	// system prompt by joinSystem.
	DroppedSystemBlocks []string
	// SystemMessagesRemapped counts messages[] entries that arrived with role
	// "system" (the mid-conversation-system beta) and were emitted as developer
	// items instead, because the backend rejects role "system" on input.
	SystemMessagesRemapped int
	// Effort is the reasoning-effort resolution.
	Effort EffortResult
	// Summary is the reasoning summary mode actually applied ("" when none).
	Summary string
	// ParallelDisableReason records whether parallel_tool_calls:false was
	// forced and by what: a mutating tool (ParallelDisableToolTrigger), the
	// client's explicit tool_choice.disable_parallel_tool_use
	// (ParallelDisableClientFlag), or both. ParallelDisableNone means the field
	// was left unset.
	ParallelDisableReason ParallelDisableReason
	// ParallelDisableTriggers lists the request tool names that triggered the
	// disable, sorted, for logging. It is empty when the disable came solely
	// from the client's flag.
	ParallelDisableTriggers []string
	// OrphanedToolResults lists tool_result call_ids with no matching prior
	// tool_use in the same request. They are still emitted as
	// function_call_output items (structural passthrough), but recorded here
	// because they are a likely sign of a malformed history.
	OrphanedToolResults []string
	// DroppedImages records, one entry per image block that could not be
	// safely rendered as a data URL (see DroppedImageEmptyMediaType), why it
	// was dropped instead of emitted. The image itself is NOT emitted — this
	// is the only trace that it existed in the request.
	DroppedImages []string
	// DroppedDocuments records why each document block that could not be sent was
	// replaced by a "[document not delivered: ...]" note (see documentParts).
	DroppedDocuments []string
	// InlineToolsHoisted names, in conversation order, the tools that
	// tool_addition blocks defined inline and that were moved into the
	// Responses tools array (a tool removed afterwards is not listed).
	InlineToolsHoisted []string
	// ToolsRemoved names the declared tools that tool_removal blocks took out of
	// the Responses tools array and nothing re-added. Their earlier tool_use and
	// tool_result blocks stay in the input.
	ToolsRemoved []string
	// Patterns records, per tool schema node, each "pattern" keyword that was
	// translated for backend compatibility or dropped with its text folded
	// into the node's description (see toolschema.Report).
	Patterns toolschema.Report

	// ReasoningReplayed counts assistant thinking blocks that carried replayable
	// encrypted reasoning and were emitted as reasoning input items.
	// ReasoningUnreplayable counts those that carried none and were dropped.
	// Together they are the health of the prompt cache: a conversation whose
	// reasoning is replayed keeps matching the cached prefix as it grows, and one
	// whose reasoning is not stops matching at its first assistant turn.
	ReasoningReplayed     int
	ReasoningUnreplayable int
	// PromptCacheKey is the key sent as prompt_cache_key, recorded so a log line
	// can show which prefix a request claimed.
	PromptCacheKey string
}

// Translate converts an Anthropic Messages request into a Codex Responses
// request. dec supplies the upstream model slug and the suffix-effort signal;
// model is the catalog entry for that slug (used to clamp effort and to source
// the default summary) — pass the zero Model when the catalog has no entry, and
// effort is left unclamped. It never mutates its inputs.
func Translate(req *aschema.MessagesRequest, dec router.Decision, model cschema.CatalogModel, opts Options) (*cschema.ResponsesRequest, Metadata, error) {
	if req == nil {
		return nil, Metadata{}, fmt.Errorf("translate: nil request")
	}

	var meta Metadata

	system, systemDropped := joinSystem(req.System)
	out := &cschema.ResponsesRequest{
		Model:  dec.UpstreamModel,
		Store:  false,
		Stream: true,
	}

	walk, err := translateMessages(req.Messages)
	if err != nil {
		return nil, Metadata{}, err
	}
	out.Input = walk.items
	// How many leading input items stay the same as the conversation grows: the
	// opening item, plus the system prompt when there is one.
	stableItems := 1
	if system != "" {
		// A developer message at the start of the input, not the top-level
		// instructions field, because only the former is cacheable from GPT-6.2 on
		// (see cschema.ResponsesRequest).
		item := cschema.MessageItem(cschema.RoleDeveloper, cschema.InputText(system))
		out.Input = append([]cschema.InputItem{item}, out.Input...)
		stableItems = 2
	}
	meta.OrphanedToolResults = walk.orphans
	meta.DroppedImages = walk.droppedImages
	meta.DroppedDocuments = walk.droppedDocuments
	meta.SystemMessagesRemapped = walk.systemRemapped
	meta.ReasoningReplayed = walk.reasoningReplayed
	meta.ReasoningUnreplayable = walk.reasoningUnreplayable

	// Ask for every reasoning item's encrypted content. Under store:false it is
	// the only form of a reasoning item that can be replayed on the next turn,
	// and replaying it is what keeps the backend's prompt cache matching past
	// the first assistant message.
	out.Include = []string{cschema.IncludeReasoningEncryptedContent}

	// Tools a client adds mid-conversation (tool_addition blocks carrying a
	// definition) belong in the Responses tools array, which has no per-turn
	// form: without them the model is told nothing about the tool and can never
	// call it. They follow the tools the request declared, in conversation order.
	// A removal takes its tool out of the tools array: the array advertises the
	// tools active after every change, applied in message order, and a tool a
	// later block re-adds is back in it. Earlier tool_use and tool_result blocks
	// for a removed tool stay in the history as they were.
	//
	// A malformed change (unknown target, nameless definition, a reference to a
	// tool nothing declares) is refused, as on the DeepSeek leg: dropping it
	// would leave the model without a tool and nothing to say so.
	changes, err := aschema.ResolveToolChanges(req.Messages, req.Tools)
	if err != nil {
		return nil, Metadata{}, fmt.Errorf("%w: %v", ErrToolChange, err)
	}
	tools := changes.Tools
	meta.InlineToolsHoisted = changes.Hoisted
	meta.ToolsRemoved = changes.Removed

	out.Tools, meta.Patterns = translateTools(tools)
	out.ToolChoice = translateToolChoice(req.ToolChoice)
	if len(tools) == 0 && len(changes.Removed) > 0 {
		// Every tool was removed: a tool_choice over no tools would be refused.
		out.ToolChoice = nil
	}

	disabled, names := disableParallel(tools, opts.mutatingSet())
	clientDisableParallel := req.ToolChoice != nil && req.ToolChoice.DisableParallelToolUse
	// Either a mutating tool (the local footgun heuristic) or the client's
	// explicit tool_choice.disable_parallel_tool_use forces serial calls. Both
	// are kept in the reason so a heuristic-only disable stays distinguishable
	// from one the client also asked for.
	reason := ParallelDisableNone
	switch {
	case disabled && clientDisableParallel:
		reason = ParallelDisableBoth
	case disabled:
		reason = ParallelDisableToolTrigger
	case clientDisableParallel:
		reason = ParallelDisableClientFlag
	}
	if reason != ParallelDisableNone {
		f := false
		out.ParallelToolCalls = &f
		meta.ParallelDisableReason = reason
		meta.ParallelDisableTriggers = names
	}

	out.Reasoning, meta.Effort, meta.Summary = translateReasoning(dec, model, opts)

	// The cache key is derived last, once the parts it names are all in place.
	out.PromptCacheKey = promptCacheKey(out, stableItems)
	meta.PromptCacheKey = out.PromptCacheKey

	meta.DroppedParams = droppedParams(req)
	meta.DroppedSystemBlocks = systemDropped

	return out, meta, nil
}

// joinSystem renders the system field into the text of the opening developer
// message: a scalar string passes through verbatim; an array joins its text blocks with
// a blank line between them. Non-text system blocks (rare) are dropped from
// the joined string, but each drop is returned as a "system:<block_type>"
// reason so the caller can record it in Metadata.DroppedSystemBlocks rather
// than lose it silently.
func joinSystem(system *aschema.Content) (text string, dropped []string) {
	if system.IsEmpty() {
		return "", nil
	}
	parts := make([]string, 0, len(system.Blocks))
	for _, b := range system.Blocks {
		if b.Type == aschema.BlockText {
			if strings.HasPrefix(strings.TrimSpace(b.Text), billingHeaderPrefix) {
				dropped = append(dropped, DroppedBillingHeader)
				continue
			}
			parts = append(parts, b.Text)
		} else {
			dropped = append(dropped, "system:"+b.Type)
		}
	}
	return strings.Join(parts, "\n\n"), dropped
}

// translateMessages walks every message's content in order, flattening it into
// the Responses input[] array. Text/image blocks accumulate into a message item
// carrying the message's role; a tool_use flushes any pending message and emits
// a function_call; a tool_result flushes and emits a function_call_output
// (plus, when the result carries images, a following user message holding those
// images). thinking/redacted_thinking history and cache_control are dropped.
//
// LIMITATION: when a turn contains more than one image-bearing tool_result,
// each result's function_call_output is immediately followed by its own
// image-carrying user message, interleaving them (fco_A, imgA, fco_B, imgB)
// rather than grouping all outputs before all images. This is pinned by the
// two_image_tool_results golden fixture rather than changed, to avoid
// reordering call_id/output linkage without a concrete need.
// messagesResult is what one walk of the conversation produced: the Responses
// input items, plus everything about the walk the caller has to record in
// Metadata. It is a struct rather than a run of return values because the walk
// now reports on reasoning replay as well, and six positional results is a
// signature nobody can read.
type messagesResult struct {
	items            []cschema.InputItem
	orphans          []string
	droppedImages    []string
	droppedDocuments []string
	systemRemapped   int
	// reasoningReplayed counts thinking blocks that carried replayable encrypted
	// reasoning and became reasoning input items. reasoningUnreplayable counts
	// those that did not and were dropped — the two together are the prompt
	// cache's health, so both are logged.
	reasoningReplayed     int
	reasoningUnreplayable int
}

func translateMessages(messages []aschema.Message) (messagesResult, error) {
	var items []cschema.InputItem
	var orphans, droppedImages, droppedDocuments []string
	var systemRemapped, replayed, unreplayable int
	seenCalls := map[string]bool{}

	for mi := range messages {
		msg := messages[mi]
		role := msg.Role
		remapped := false
		if msg.Content == nil {
			continue
		}
		if role == aschema.RoleSystem {
			// The mid-conversation-system beta puts system-role messages inside
			// messages[]. The Responses API refuses role "system" on an input
			// item; developer is its positional equivalent, so the instruction
			// keeps both its content and its place in the turn order. Translate
			// puts the top-level system field ahead of all of these.
			role = cschema.RoleDeveloper
			remapped = true
		}

		var pending []cschema.ContentPart
		flush := func() {
			if len(pending) > 0 {
				items = append(items, cschema.MessageItem(role, pending...))
				pending = nil
				if remapped {
					// Counted when the item is emitted, not when the message is
					// seen: a system message that carries only tool_addition or
					// tool_removal blocks produces no item at all.
					systemRemapped++
					remapped = false
				}
			}
		}

		for _, blk := range msg.Content.Blocks {
			switch blk.Type {
			case aschema.BlockText:
				// The role selects the content union. An assistant message is an
				// output message, whose only text part is output_text; user and
				// developer messages take input_text. Sending input_text under
				// role assistant is rejected outright ("Invalid value:
				// 'input_text'. Supported values are: 'output_text' and
				// 'refusal'.").
				if role == aschema.RoleAssistant {
					pending = append(pending, cschema.OutputText(blk.Text))
				} else {
					pending = append(pending, cschema.InputText(blk.Text))
				}

			case aschema.BlockImage:
				url, drop, ierr := imageURL(blk.Source)
				if ierr != nil {
					return messagesResult{}, ierr
				}
				if drop {
					droppedImages = append(droppedImages, DroppedImageEmptyMediaType)
					continue
				}
				pending = append(pending, cschema.InputImage(url))

			case aschema.BlockDocument:
				parts, drop, imgDropped := documentParts(blk)
				if drop != "" {
					droppedDocuments = append(droppedDocuments, drop)
				}
				droppedImages = append(droppedImages, imgDropped...)
				pending = append(pending, parts...)

			case aschema.BlockToolUse:
				flush()
				args, aerr := toolArguments(blk.Input)
				if aerr != nil {
					return messagesResult{}, aerr
				}
				seenCalls[blk.ID] = true
				items = append(items, cschema.FunctionCall(blk.ID, blk.Name, args))

			case aschema.BlockToolResult:
				flush()
				if !seenCalls[blk.ToolUseID] {
					orphans = append(orphans, blk.ToolUseID)
				}
				res, terr := flattenToolResult(blk.Content)
				if terr != nil {
					return messagesResult{}, terr
				}
				text := res.text
				droppedImages = append(droppedImages, res.droppedImages...)
				droppedDocuments = append(droppedDocuments, res.droppedDocuments...)
				if blk.IsError {
					// A Responses function_call_output has no is_error field, so
					// the failure signal is preserved as an explicit text marker.
					text = markToolError(text)
				}
				output := withAttachmentNote(text, res.images, "image")
				output = withAttachmentNote(output, res.documents, "document")
				items = append(items, cschema.FunctionCallOutput(blk.ToolUseID, output))
				if len(res.attachments) > 0 {
					// Images and documents can't ride inside a
					// function_call_output, so they follow as a user message
					// referenced by the note. See the LIMITATION note on this
					// function's doc comment for the interleaving this produces
					// across multiple results.
					items = append(items, cschema.MessageItem(aschema.RoleUser, res.attachments...))
				}

			case aschema.BlockThinking, aschema.BlockRedactedThinking:
				// A thinking block utraque itself minted carries the reasoning
				// item's encrypted_content in its signature (or, for a redacted
				// block, its data). Replaying it as a reasoning item keeps the
				// prompt identical to the token sequence the model actually saw,
				// which is what lets the backend's prompt cache keep matching
				// past the first assistant turn instead of stopping there for the
				// rest of the conversation.
				//
				// Anything else is still dropped. A genuine Anthropic-signed
				// block from a Claude turn is not ours to replay, and one of ours
				// minted before its encrypted content arrived (a stream that
				// broke early, or a response predating the include) carries
				// nothing to replay. Both cost a cache miss, never correctness.
				sig := blk.Signature
				if blk.Type == aschema.BlockRedactedThinking {
					sig = blk.Data
				}
				if id, enc, ok := synthetic.DecodeReasoningSignature(sig); ok {
					flush()
					items = append(items, cschema.ReasoningItem(id, enc))
					replayed++
				} else {
					unreplayable++
				}

			case aschema.BlockToolAddition, aschema.BlockToolRemoval:
				// Tool changes emit no input item. Translate has already applied them
				// to the tools array (aschema.ResolveToolChanges, which also refused
				// any malformed block): inline definitions were hoisted in, removed
				// tools left out. Skipped here on purpose, not by falling through as
				// an unknown type.

			default:
				// Unknown block types are skipped rather than fatal — an input
				// the translator doesn't model shouldn't sink the whole request.
			}
		}

		flush()
	}

	return messagesResult{
		items:                 items,
		orphans:               orphans,
		droppedImages:         droppedImages,
		droppedDocuments:      droppedDocuments,
		systemRemapped:        systemRemapped,
		reasoningReplayed:     replayed,
		reasoningUnreplayable: unreplayable,
	}, nil
}

// imageURL renders an Anthropic image source as a Responses input_image URL: a
// base64 source becomes a data URL; a url source passes through unchanged. drop
// reports that the source could not be safely rendered — currently, a base64
// source with an empty media_type or empty data, which would otherwise
// produce a malformed "data:;base64,..." URL that vision backends reject. The
// caller must skip emitting the image in that case and record the loss
// instead of treating it as a translation error.
func imageURL(src *aschema.Source) (url string, drop bool, err error) {
	if src == nil {
		return "", false, fmt.Errorf("translate: image block has no source")
	}
	switch src.Type {
	case "url":
		return src.URL, false, nil
	case "base64", "":
		// Anthropic's inline image source is base64; an empty type is treated
		// as base64 for tolerance.
		if src.MediaType == "" || src.Data == "" {
			return "", true, nil
		}
		return "data:" + src.MediaType + ";base64," + src.Data, false, nil
	default:
		return "", false, fmt.Errorf("translate: unsupported image source type %q", src.Type)
	}
}

// toolArguments renders a tool_use input (arbitrary JSON) as the JSON STRING the
// Responses function_call expects. A nil/empty input becomes "{}". The bytes are
// re-compacted so formatting never leaks into the golden output.
func toolArguments(input json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(input))
	if trimmed == "" || trimmed == "null" {
		return "{}", nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err != nil {
		return "", fmt.Errorf("translate: tool_use input is not valid JSON: %w", err)
	}
	return buf.String(), nil
}

// toolResult is a tool_result's content split into what a function_call_output
// can hold (text) and the attachments that must follow it in a user message.
type toolResult struct {
	text string
	// attachments holds the parts of images and documents in block order; images
	// and documents count the blocks they came from.
	attachments       []cschema.ContentPart
	images, documents int
	// droppedImages and droppedDocuments hold the reason for each block that was
	// not sent (see DroppedImageEmptyMediaType and documentParts).
	droppedImages, droppedDocuments []string
}

// flattenToolResult splits a tool_result's content. A scalar-string content is
// its text; an array concatenates text blocks (blank-line separated) and
// collects images and documents. A document that cannot be sent leaves its note
// in the text.
func flattenToolResult(content *aschema.Content) (toolResult, error) {
	var res toolResult
	if content.IsEmpty() {
		return res, nil
	}
	var texts []string
	for _, b := range content.Blocks {
		switch b.Type {
		case aschema.BlockText:
			texts = append(texts, b.Text)
		case aschema.BlockImage:
			url, drop, ierr := imageURL(b.Source)
			if ierr != nil {
				return res, ierr
			}
			if drop {
				res.droppedImages = append(res.droppedImages, DroppedImageEmptyMediaType)
				continue
			}
			res.attachments = append(res.attachments, cschema.InputImage(url))
			res.images++
		case aschema.BlockDocument:
			parts, drop, imgDropped := documentParts(b)
			res.droppedImages = append(res.droppedImages, imgDropped...)
			if drop != "" {
				res.droppedDocuments = append(res.droppedDocuments, drop)
				for _, p := range parts {
					texts = append(texts, p.Text)
				}
				continue
			}
			res.attachments = append(res.attachments, parts...)
			res.documents++
		default:
			// Other block types in a tool_result are ignored.
		}
	}
	res.text = strings.Join(texts, "\n\n")
	return res, nil
}

// ToolErrorMarker prefixes the flattened text of a tool_result whose is_error
// flag is set. The Responses function_call_output carries no error field, so
// this explicit marker is the only way to preserve that the tool failed.
const ToolErrorMarker = "[tool error]"

// markToolError prepends ToolErrorMarker to a failed tool result's text.
func markToolError(text string) string {
	if text == "" {
		return ToolErrorMarker
	}
	return ToolErrorMarker + "\n\n" + text
}

// withAttachmentNote appends a note to a tool result's text saying its n images
// or documents follow in the next message, so the flattened output doesn't
// silently lose the fact that they were present. With none, text is unchanged.
func withAttachmentNote(text string, n int, kind string) string {
	if n == 0 {
		return text
	}
	note := fmt.Sprintf("[%d %s(s) provided in the following user message]", n, kind)
	if text == "" {
		return note
	}
	return text + "\n\n" + note
}

// translateTools maps Anthropic tool declarations onto Responses function
// tools, carrying the input_schema through as the parameters. The schema's
// content is unchanged (the encoder compacts its formatting) unless it carries
// a "pattern" the backend cannot accept (see internal/toolschema), in which
// case the pattern is rewritten for compatibility or, failing that, dropped.
// The affected nodes are named "<tool>.<path>" in the returned report. A nil
// tool list yields nil (the field is omitted).
func translateTools(tools []aschema.Tool) (out []cschema.Tool, report toolschema.Report) {
	if len(tools) == 0 {
		return nil, report
	}
	out = make([]cschema.Tool, 0, len(tools))
	for _, t := range tools {
		params, res := toolschema.Rewrite(toolschema.Codex, t.InputSchema)
		report.Add(t.Name, res)
		out = append(out, cschema.FunctionTool(t.Name, t.Description, params))
	}
	return out, report
}

// translateToolChoice maps Anthropic tool_choice onto the Responses form:
// auto->"auto", any->"required", none->"none", {type:tool,name}->{function,name}.
// A nil choice yields nil (omitted).
func translateToolChoice(tc *aschema.ToolChoice) *cschema.ToolChoice {
	if tc == nil {
		return nil
	}
	switch tc.Type {
	case aschema.ToolChoiceAuto:
		return cschema.AutoChoice()
	case aschema.ToolChoiceAny:
		return cschema.RequiredChoice()
	case aschema.ToolChoiceNone:
		return cschema.NoneChoice()
	case aschema.ToolChoiceTool:
		return cschema.FunctionChoice(tc.Name)
	default:
		// An unrecognised choice type is left to the backend default (omitted).
		return nil
	}
}

// disableParallel reports whether any request tool is in the mutating set, and
// returns the sorted list of matching tool names for logging.
func disableParallel(tools []aschema.Tool, mutating map[string]bool) (bool, []string) {
	var hits []string
	for _, t := range tools {
		if mutating[t.Name] {
			hits = append(hits, t.Name)
		}
	}
	if len(hits) == 0 {
		return false, nil
	}
	sort.Strings(hits)
	return true, hits
}

// translateReasoning resolves the reasoning block: the effort by precedence
// (suffix > body > anthropic-beta > config > catalog default), clamped to the model's
// supported levels, and the summary (config override else catalog default,
// with SummaryNone meaning omit). It returns nil reasoning only when there is no
// effort and no summary to send.
func translateReasoning(dec router.Decision, model cschema.CatalogModel, opts Options) (*cschema.Reasoning, EffortResult, string) {
	requested, source := chooseEffort(dec, model, opts)
	applied, clamped := clampEffort(requested, model)
	res := EffortResult{Requested: requested, Applied: applied, Source: source, Clamped: clamped}

	summary := opts.Summary
	if summary == "" {
		summary = model.DefaultReasoningSummary
	}
	emitSummary := summary
	if emitSummary == SummaryNone {
		emitSummary = ""
	}

	if applied == "" && emitSummary == "" {
		return nil, res, emitSummary
	}
	return &cschema.Reasoning{Effort: string(applied), Summary: emitSummary}, res, emitSummary
}

// chooseEffort applies the effort precedence and returns the chosen level and
// its provenance, before any clamping. A model-name suffix (already parsed by
// the router into the Decision) wins; then the request body's
// output_config.effort (which the dispatcher folded into the Decision, see
// router.Decision.WithBodyEffort); then the anthropic-beta signal; then the
// per-model config override; then the catalog default. The catalog default is
// a raw token converted here, at the boundary: it need not be a level effort
// recognises, and clampEffort tolerates one that is not.
func chooseEffort(dec router.Decision, model cschema.CatalogModel, opts Options) (effort.Level, effort.Source) {
	if dec.Effort != "" && (dec.EffortSource == effort.SourceSuffix || dec.EffortSource == effort.SourceBody) {
		return dec.Effort, dec.EffortSource
	}
	if opts.BetaEffort != "" {
		return opts.BetaEffort, effort.SourceBeta
	}
	if opts.ConfigEffort != "" {
		return opts.ConfigEffort, effort.SourceConfig
	}
	if model.DefaultReasoningLevel != "" {
		return effort.Level(model.DefaultReasoningLevel), effort.SourceCatalog
	}
	return "", effort.SourceNone
}

// clampEffort clamps a requested effort to the model's supported levels via
// effort.Clamp: if the model supports it, it passes unchanged; otherwise it is
// clamped DOWN to the highest supported level not exceeding the request (or,
// if the request sits below every supported level, UP to the lowest supported
// one). A model that declares no supported levels leaves the request unchanged
// (nothing to clamp against). An effort the canonical order does not know
// (e.g. a config or header typo like "hgh") that the model does not support
// verbatim ranks below the floor, so it clamps DOWN rather than escalating to
// the model's max. Returns the applied level and whether clamping changed it.
//
// Ultra is never sent: it is a Codex setting (maximum effort plus delegation to
// sub-agents), not a backend level. As in the Codex CLI, it becomes the model's
// multi_agent_reasoning_effort when that names another supported level, and
// otherwise the highest real level, max where the model has it. With no catalog
// data it becomes max.
func clampEffort(requested effort.Level, model cschema.CatalogModel) (applied effort.Level, clamped bool) {
	// Without ultra in the list, no request can be clamped to it either.
	supported := slices.DeleteFunc(model.SupportedEfforts(), func(s string) bool { return s == string(effort.Ultra) })
	if requested == effort.Ultra {
		if m := model.MultiAgentReasoningEffort; slices.Contains(supported, m) {
			return effort.Level(m), true
		}
		applied, _ = effort.Clamp(effort.Max, supported)
		return applied, true
	}
	applied, clamped = effort.Clamp(requested, supported)
	if applied == cschema.EffortPersistent {
		// Never sent, and the model lists no level to clamp it to: leave the
		// effort to the backend's default.
		return "", true
	}
	return applied, clamped
}

// droppedParams lists the Anthropic sampling/limit params present in req that
// the backend ignores, in a stable order. max_tokens is required by the
// Anthropic schema so it is always present and always listed.
func droppedParams(req *aschema.MessagesRequest) []string {
	var dropped []string
	if req.Temperature != nil {
		dropped = append(dropped, DroppedTemperature)
	}
	if req.TopP != nil {
		dropped = append(dropped, DroppedTopP)
	}
	if req.TopK != nil {
		dropped = append(dropped, DroppedTopK)
	}
	dropped = append(dropped, DroppedMaxTokens)
	if len(req.StopSequences) > 0 {
		dropped = append(dropped, DroppedStopSequences)
	}
	if req.Thinking != nil {
		dropped = append(dropped, DroppedThinking)
	}
	return dropped
}

// promptCacheKey names the prompt PREFIX this request shares with the other
// turns of the same conversation.
//
// The backend routes a request to whichever machine already holds a cached
// prefix by hashing the prompt's opening tokens, and spills to a different
// machine when one prefix draws too much concurrent traffic. prompt_cache_key
// makes that routing explicit instead of incidental, which matters here because
// a fleet of subagents can put many conversations through one backend at once.
//
// It hashes exactly the part of a request that does NOT change as the
// conversation grows: the model, the system prompt, the tool declarations, and
// the opening conversation item. The system prompt and that item are the first
// stableItems of the input. Hashing anything later would mint a new key on
// every turn, which is worse than sending no key at all — each turn would claim
// a prefix nothing had cached under that name.
//
// A conversation whose opening item is rewritten (by the client compacting its
// history, say) earns a new key. That is correct rather than unfortunate: the
// prefix genuinely changed, so the old cache entry could not have matched it.
func promptCacheKey(r *cschema.ResponsesRequest, stableItems int) string {
	prefix := struct {
		Model   string              `json:"model"`
		Tools   []cschema.Tool      `json:"tools"`
		Opening []cschema.InputItem `json:"opening"`
	}{Model: r.Model, Tools: r.Tools, Opening: r.Input[:min(stableItems, len(r.Input))]}
	// Marshalling rather than concatenating keeps the fields unambiguously
	// separated: no run of tool schemas can be rearranged into the same bytes as
	// a different run.
	b, err := json.Marshal(prefix)
	if err != nil {
		// Every field here already survived being marshalled into the request
		// body, so this cannot fire. An empty key omits prompt_cache_key rather
		// than sending a key that names nothing.
		return ""
	}
	sum := sha256.Sum256(b)
	return "utq-" + hex.EncodeToString(sum[:16])
}
