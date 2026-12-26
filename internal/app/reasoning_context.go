package app

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ccLoad/internal/protocol"

	"github.com/tidwall/gjson"
)

/**
 * @brief Byte budgets and omission marker for the decision model's conversation.
 */
const (
	reasoningContextMaxBytes = 24 * 1024               ///< Total budget including all labels.
	reasoningExcerptBytes    = 4 * 1024                ///< Initial task and instruction allowances.
	reasoningOmission        = "\n[... omitted ...]\n" ///< Separates retained head and tail.
	reasoningMinExcerptBytes = 128                     ///< Minimum excerpt for a long entry.
)

type reasoningProjection struct {
	text       string
	incomplete bool
}

/**
 * @brief A projected message. Truncation changes only its label and quota.
 */
type reasoningEntry struct {
	role        string           ///< Role or task label shown to the judge.
	text        string           ///< Original text, retained until final rendering.
	instruction bool             ///< Takes part in the instruction digest.
	task        bool             ///< Real user input, excluding injected context.
	delegated   bool             ///< Parent agent's task or follow-up.
	limit       int              ///< Committed body bytes, zero before selection.
	failed      bool             ///< Failure reported by a tool result.
	joined      bool             ///< Shares an enclosing message with the preceding part.
	parts       []reasoningEntry ///< Individually selectable calls and results when over budget.
	toolLabel   string           ///< Bounded ID and status outside the body excerpt.
}

/**
 * @brief Projection state shared by protocol readers.
 */
type reasoningWalk struct {
	withText   bool             ///< False when only validating a continuation.
	entries    []reasoningEntry ///< Projected messages in wire order.
	hasUser    bool             ///< User input was present.
	incomplete bool             ///< Malformed structure or history held upstream.
	media      bool             ///< Media after the last model output.
	parent     string           ///< Author of the delegated task.
	modelStart int              ///< One-based position of the first model output, even when its text is hidden.
}

// Fernet tokens: Codex encrypts agent messages and reasoning content this way,
// in JSON arguments as well as in code-mode sources. Signed thinking blocks and
// thought signatures never reach the projection.
var reasoningEncryptedPayload = regexp.MustCompile(`gAAAAA[0-9A-Za-z_-]{60,}=*`)

// The judge only sees text. Media and unknown parts become placeholders so one
// replayed screenshot or new client item type does not void every later turn;
// only media in the newest input, which the judge cannot see, does.
func (w *reasoningWalk) placeholder(text *strings.Builder, kind string, media bool) {
	w.media = w.media || media
	if w.withText {
		text.WriteString("[" + kind + "]\n")
	}
}

/**
 * @brief Mask opaque payloads in tool labels and both representations of a message.
 * @param value Client-provided text.
 * @return Text with encrypted values replaced by a placeholder.
 */
func maskReasoningPayload(value string) string {
	if strings.Contains(value, "gAAAAA") {
		return reasoningEncryptedPayload.ReplaceAllLiteralString(value, "[encrypted]")
	}
	return value
}

/**
 * @brief Track the first model output independently of whether it contains visible text.
 * @param entry Projected message, possibly empty.
 * @note Appends only nonempty text when building a decision.
 */
func (w *reasoningWalk) add(entry reasoningEntry) {
	if !w.withText {
		return
	}
	if w.modelStart == 0 && (entry.role == "assistant" || entry.role == "reasoning" || strings.HasSuffix(entry.role, "_call")) {
		w.modelStart = len(w.entries) + 1
	}
	if entry.text != "" {
		entry.text = maskReasoningPayload(entry.text)
		w.entries = append(w.entries, entry)
	}
}

/**
 * @brief Project conversation fields only, excluding tool definitions and client settings.
 * @param body Client request with any locally available history merged.
 * @param client Incoming protocol.
 * @param withText False for reused turns that only need completeness checks.
 * @return Bounded decision text and whether the available input is incomplete.
 */
func projectReasoningContext(body []byte, client protocol.Protocol, withText bool) reasoningProjection {
	p := reasoningProjection{}
	if !json.Valid(body) {
		p.incomplete = true
		return p
	}
	w := &reasoningWalk{withText: withText}
	// HTTP and WS continuations reach here with local history already merged;
	// a remaining previous_response_id means the history lives upstream.
	if gjson.GetBytes(body, "previous_response_id").String() != "" {
		w.incomplete = true
	}
	switch client {
	case protocol.OpenAI, protocol.Codex:
		w.responses(body, client)
	case protocol.Anthropic:
		w.anthropic(body)
	case protocol.Gemini:
		w.gemini(body)
	default:
		w.incomplete = true
	}
	p.incomplete = w.incomplete || w.media || !w.hasUser
	size := -len("\n\n")
	for _, entry := range w.entries {
		size += len(entry.role) + len(": ") + len(entry.text) + len("\n\n")
	}
	if size <= reasoningContextMaxBytes {
		p.text = joinReasoningEntries(w.entries)
		return p
	}
	p.text = truncateReasoningContext(w.entries, w.modelStart)
	return p
}

/**
 * @brief Render only retained messages so long histories never require a full transcript copy.
 * @param entries Selected messages in chronological order.
 * @return Role-labelled decision text.
 */
func joinReasoningEntries(entries []reasoningEntry) string {
	var text strings.Builder
	for i, entry := range entries {
		if i > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(entry.role)
		text.WriteString(": ")
		text.WriteString(entry.text)
	}
	return text.String()
}

/**
 * @brief Keep the beginning and end of oversized tasks and results on UTF-8 boundaries.
 * @param text Projected text.
 * @param limit Byte budget including the omission marker.
 * @return Original text when it fits, otherwise a marked excerpt.
 */
func abridgeReasoningText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	keep := limit - len(reasoningOmission)
	head := truncateUTF8(text, keep/2)
	tail := text[len(text)-(keep-keep/2):]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return head + reasoningOmission + tail
}

// OpenAI Chat messages and Responses input items.
func (w *reasoningWalk) responses(body []byte, client protocol.Protocol) {
	items := parseJSONBytesNoCopy(body).Get("messages")
	if client == protocol.Codex {
		items = parseJSONBytesNoCopy(body).Get("input")
	}
	if value := gjson.GetBytes(body, "instructions"); value.Type == gjson.String {
		w.add(reasoningEntry{role: "instructions", text: value.String(), instruction: true})
	}
	switch {
	case items.Type == gjson.String:
		w.hasUser = strings.TrimSpace(items.String()) != ""
		w.add(reasoningEntry{role: "user", text: items.String(), task: true})
	case items.IsArray():
		items.ForEach(func(_, item gjson.Result) bool {
			w.responsesItem(item, client)
			return true
		})
	default:
		w.incomplete = true
	}
}

/**
 * @brief Preserve the complete wire projection and the individual tools needed for truncation.
 * @param item Chat message or Responses item.
 * @param client Incoming protocol.
 * @note Updates projection entries and completeness.
 */
func (w *reasoningWalk) responsesItem(item gjson.Result, client protocol.Protocol) {
	if reasoningMetadataItem(client, item) {
		return
	}
	role := item.Get("role").String()
	kind := item.Get("type").String()
	// Model output (messages, reasoning and every *_call) closes the previous input.
	if role == "assistant" || kind == "reasoning" || strings.HasSuffix(kind, "_call") {
		w.media = false
	}
	if role == "user" {
		w.hasUser = true
	}
	if role == "" {
		role = kind
	}
	var text, reminders strings.Builder
	switch kind {
	case "", "message", "reasoning", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "agent_message":
	default:
		// Other Codex items (compaction, web_search_call, ...) only mark their place.
		w.placeholder(&text, kind, false)
	}
	content := item.Get("content")
	// Chat tool calls and Codex reasoning may explicitly carry null instead of omitting content.
	nullable := content.Type == gjson.Null && (kind == "reasoning" ||
		(client == protocol.OpenAI && role == "assistant" && item.Get("tool_calls").IsArray() && item.Get("tool_calls.#").Int() > 0))
	if (role == "" && kind == "") || (content.Exists() && content.Type != gjson.String && !content.IsArray() && !nullable) {
		w.incomplete = true
	}
	if content.Type == gjson.String && w.withText {
		text.WriteString(content.String())
	}
	if content.IsArray() {
		content.ForEach(func(_, part gjson.Result) bool {
			switch partType := part.Get("type").String(); partType {
			case "text", "input_text", "output_text":
				if !w.withText {
					break
				}
				// Claude Code reminders keep their own parts on every wire.
				value := part.Get("text").String()
				if role == "user" && claudeCodeLocalCommand(value) {
					break
				}
				if role == "user" && claudeCodeInjectedContext(value) {
					reminders.WriteString(value + "\n")
				} else {
					text.WriteString(value + "\n")
				}
			case "encrypted_content":
				// Codex multi-agent messages carry their payload encrypted end to end.
				w.placeholder(&text, "encrypted", false)
			default:
				w.placeholder(&text, partType, codexNonTextTypes[partType] || openaiNonTextTypes[partType])
			}
			return true
		})
	}
	// Responses tool outputs can carry image/file parts directly or as JSON
	// encoded in a string; render their text so media payloads stay out.
	output := item.Get("output")
	if kind == "function_call_output" || kind == "custom_tool_call_output" {
		parts := output
		if parts.Type == gjson.String && gjson.Valid(parts.String()) {
			parts = gjson.Parse(parts.String())
		}
		if parts.IsArray() && parts.Get("0.type").Exists() {
			var rendered strings.Builder
			parts.ForEach(func(_, part gjson.Result) bool {
				switch partType := part.Get("type").String(); partType {
				case "text", "input_text", "output_text":
					rendered.WriteString(part.Get("text").String() + "\n")
				default:
					w.placeholder(&rendered, partType, codexNonTextTypes[partType] || openaiNonTextTypes[partType])
				}
				return true
			})
			output = gjson.Result{Type: gjson.String, Str: rendered.String()}
		}
	}
	if !w.withText {
		return
	}
	var parts []reasoningEntry
	var id string
	var idStart, idEnd int
	for _, path := range []string{"name", "call_id", "tool_call_id", "arguments", "input"} {
		if value := item.Get(path); value.Exists() {
			start := text.Len()
			text.WriteString("\n" + path + ": " + value.String())
			if path == "call_id" || path == "tool_call_id" {
				id, idStart, idEnd = value.String(), start, text.Len()
			}
		}
	}
	if output.Exists() {
		text.WriteString("\noutput: " + output.String())
	}
	if calls := item.Get("tool_calls"); calls.Exists() {
		if role == "assistant" && calls.IsArray() && calls.Get("#").Int() > 0 {
			if text.Len() > 0 {
				parts = append(parts, reasoningEntry{role: role, text: text.String()})
			}
			calls.ForEach(func(_, call gjson.Result) bool {
				data := call.Get("function")
				if !data.Exists() {
					data = call
				}
				parts = append(parts, reasoningTool("function_call", call.Get("id").String(), data.Raw, false))
				return true
			})
		}
		text.WriteString("\ntool_calls: " + calls.Raw)
	}
	w.add(reasoningEntry{role: role, text: reminders.String(), instruction: true})
	rendered := text.String()
	result := reasoningResultRole(role)
	if result || reasoningCallRole(role) {
		parts = []reasoningEntry{reasoningTool(role, id, rendered[:idStart]+rendered[idEnd:], result && reasoningToolSignal(item) == toolFailure)}
	}
	injected := client == protocol.Codex && role == "user" && codexInjectedUserContext(rendered)
	w.add(reasoningEntry{role: role, text: rendered, parts: parts,
		instruction: role == "system" || role == "developer" ||
			(injected && !strings.HasPrefix(strings.TrimSpace(rendered), "<environment_context>")),
		task: role == "user" && !injected, delegated: kind == "agent_message" && w.delegated(item)})
}

// Codex multi-agent v2 hands a subagent its task as a NEW_TASK agent message;
// later messages from the same author are follow-up instructions. Main threads
// only receive reports addressed to them.
func (w *reasoningWalk) delegated(item gjson.Result) bool {
	author := item.Get("author").String()
	if strings.HasPrefix(strings.TrimSpace(item.Get("content.0.text").String()), "Message Type: NEW_TASK") {
		w.parent = author
	}
	return author != "" && author == w.parent
}

/**
 * @brief Recognize projected tool calls whose payloads are visible to the judge.
 * @param role Projected role or Responses item type.
 * @return True for a supported call.
 */
func reasoningCallRole(role string) bool {
	return role == "function_call" || role == "custom_tool_call"
}

/**
 * @brief Identify results eligible for grouping with their calls.
 * @param role Projected role or Responses item type.
 * @return True for a supported result.
 */
func reasoningResultRole(role string) bool {
	return role == "tool" || role == "function_call_output" || role == "custom_tool_call_output"
}

/**
 * @brief Keep call identity and result status visible even at the minimum excerpt size.
 * @param role Tool role in the truncated projection.
 * @param id Correlation ID, empty if unavailable.
 * @param text Tool payload.
 * @param failed Whether the tool returned an error or a failure status.
 * @return Tool entry whose bounded label is charged separately from its text.
 */
func reasoningTool(role, id, text string, failed bool) reasoningEntry {
	var label string
	if failed {
		label = "[error] "
	}
	if id != "" {
		label += "[call_id: " + truncateUTF8(maskReasoningPayload(id), 64) + "] "
	}
	return reasoningEntry{role: role, text: text, toolLabel: label, failed: failed}
}

/**
 * @brief Track tool boundaries within one legacy message without parsing its formatted text.
 */
type reasoningBlocks struct {
	strings.Builder                  ///< Complete short-request representation.
	parts           []reasoningEntry ///< Individual calls, results and intervening assistant text.
	offset          int              ///< End of the last tool in the complete representation.
}

/**
 * @brief Save assistant prose that surrounds embedded calls.
 * @note Retains a view into the builder's text.
 */
func (b *reasoningBlocks) prose() {
	if b.Len() > b.offset {
		b.parts = append(b.parts, reasoningEntry{role: "assistant", text: b.String()[b.offset:]})
	}
}

/**
 * @brief Retain an independently identifiable tool within a composite message.
 * @param role Call or result role.
 * @param id Client correlation identifier, possibly absent.
 * @param text Legacy representation of this block.
 * @param failed Whether the result reports a failure.
 * @note Appends to both the complete message and its selection metadata.
 */
func (b *reasoningBlocks) tool(role, id, text string, failed bool) {
	b.prose()
	b.WriteString(text)
	b.parts = append(b.parts, reasoningTool(role, id, text, failed))
	b.offset = b.Len()
}

/**
 * @brief Finish a message while keeping tool results separate from real user input.
 * @param role Wire role for the complete message.
 * @return Entry suitable for both short and truncated projections.
 * @note Finalizes trailing assistant prose.
 */
func (b *reasoningBlocks) entry(role string) reasoningEntry {
	if len(b.parts) != 0 {
		b.prose()
	}
	return reasoningEntry{role: role, text: b.String(), parts: b.parts, instruction: role == "system", task: role == "user"}
}

/**
 * @brief Project Anthropic messages, separating tool output from user input.
 * @param body Client request.
 * @note Updates projection entries and completeness.
 */
func (w *reasoningWalk) anthropic(body []byte) {
	if system := gjson.GetBytes(body, "system"); system.Exists() {
		w.add(reasoningEntry{role: "system", text: w.anthropicText(system), instruction: true})
	}
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if !messages.IsArray() {
		w.incomplete = true
		return
	}
	messages.ForEach(func(_, message gjson.Result) bool {
		role := message.Get("role").String()
		switch role {
		case "user":
			w.hasUser = true
		case "assistant":
			w.media = false
		case "system":
		default:
			w.incomplete = true
		}
		content := message.Get("content")
		if content.Type == gjson.String {
			w.add(reasoningEntry{role: role, text: content.String(), instruction: role == "system", task: role == "user"})
			return true
		}
		if !content.IsArray() {
			w.incomplete = true
			return true
		}
		var text, tools reasoningBlocks
		var injected strings.Builder
		content.ForEach(func(_, block gjson.Result) bool {
			switch blockType := block.Get("type").String(); blockType {
			case "text":
				value := block.Get("text").String()
				if role == "user" && claudeCodeLocalCommand(value) {
					break
				}
				if role == "user" && claudeCodeInjectedContext(value) {
					injected.WriteString(value + "\n")
				} else {
					text.WriteString(value + "\n")
				}
			case "thinking", "redacted_thinking":
			case "tool_use":
				if !w.withText {
					break
				}
				text.tool("function_call", block.Get("id").String(), "tool_use: "+block.Get("name").String()+" "+block.Get("input").Raw+"\n", false)
			case "tool_result":
				result := w.anthropicText(block.Get("content"))
				if !w.withText {
					break
				}
				var status string
				if block.Get("is_error").Bool() {
					status = "is_error: true\n"
				}
				tools.tool("tool", block.Get("tool_use_id").String(), status+result+"\n", reasoningToolSignal(block) == toolFailure)
			default:
				w.placeholder(&text.Builder, blockType, anthropicNonTextTypes[blockType])
			}
			return true
		})
		w.add(reasoningEntry{role: role, text: injected.String(), instruction: true})
		w.add(tools.entry("tool"))
		w.add(text.entry(role))
		return true
	})
}

// Text of a string or an array of text blocks; media blocks appear in tool
// results. Claude Code's tool_reference entries only announce loaded tools.
func (w *reasoningWalk) anthropicText(value gjson.Result) string {
	if value.Type == gjson.String || !value.Exists() {
		return value.String()
	}
	if !value.IsArray() {
		w.incomplete = true
		return ""
	}
	var text strings.Builder
	value.ForEach(func(_, block gjson.Result) bool {
		switch blockType := block.Get("type").String(); blockType {
		case "text":
			text.WriteString(block.Get("text").String() + "\n")
		case "tool_reference":
		default:
			w.placeholder(&text, blockType, anthropicNonTextTypes[blockType])
		}
		return true
	})
	return text.String()
}

/**
 * @brief Project Gemini contents and their system instruction.
 * @param body Client request.
 * @note Updates projection entries and completeness.
 */
func (w *reasoningWalk) gemini(body []byte) {
	for _, path := range []string{"systemInstruction", "system_instruction"} {
		if system := gjson.GetBytes(body, path); system.Exists() {
			w.geminiParts(system.Get("parts"), "system")
		}
	}
	contents := parseJSONBytesNoCopy(body).Get("contents")
	if !contents.IsArray() {
		w.incomplete = true
		return
	}
	contents.ForEach(func(_, content gjson.Result) bool {
		role := content.Get("role").String()
		switch role {
		case "", "user":
			role = "user"
			w.hasUser = true
		case "model":
			role = "assistant"
			w.media = false
		default:
			w.incomplete = true
		}
		w.geminiParts(content.Get("parts"), role)
		return true
	})
}

/**
 * @brief Classify untagged Gemini parts by field presence.
 * @param parts Parts array.
 * @param role Projected role of the enclosing content.
 * @note Records tool results before any accompanying user text.
 */
func (w *reasoningWalk) geminiParts(parts gjson.Result, role string) {
	if !parts.IsArray() {
		w.incomplete = true
		return
	}
	var text, tools reasoningBlocks
	parts.ForEach(func(_, part gjson.Result) bool {
		switch {
		case part.Get("thought").Bool():
		case part.Get("text").Exists():
			text.WriteString(part.Get("text").String() + "\n")
		case part.Get("functionCall").Exists() && role != "system":
			if !w.withText {
				break
			}
			call := part.Get("functionCall")
			text.tool("function_call", call.Get("id").String(), "function_call: "+call.Get("name").String()+" "+call.Get("args").Raw+"\n", false)
		case part.Get("functionResponse").Exists() && role != "system":
			response := part.Get("functionResponse")
			media := forEachJSONValue(response.Get("parts"), 0, geminiMediaPart)
			w.media = w.media || media
			if !w.withText {
				break
			}
			value := response.Get("response")
			result := response.Get("name").String() + ": " + value.Raw + "\n"
			if media {
				result += "[media]\n"
			}
			tools.tool("tool", response.Get("id").String(), result, value.Get("error").Exists() || reasoningToolSignal(value) == toolFailure)
		case part.Get("thoughtSignature").Exists():
		default:
			kind := "part"
			part.ForEach(func(key, _ gjson.Result) bool {
				kind = key.String()
				return false
			})
			w.placeholder(&text.Builder, kind, geminiMediaPart(part))
		}
		return true
	})
	w.add(tools.entry("tool"))
	w.add(text.entry(role))
}

// Codex CLI interleaves tool definitions and its own configuration changes with
// the conversation; they carry no turn content.
func reasoningMetadataItem(client protocol.Protocol, item gjson.Result) bool {
	if client != protocol.Codex {
		return false
	}
	switch item.Get("type").String() {
	case "additional_tools", "configuration_update":
		return true
	}
	return false
}

// Codex CLI sends AGENTS.md and environment context as leading user messages;
// they are not the original task.
func codexInjectedUserContext(text string) bool {
	text = strings.TrimSpace(text)
	for _, prefix := range []string{"# AGENTS.md instructions", "<user_instructions>", "<environment_context>"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

// Claude Code wraps CLAUDE.md, environment and hook context in system reminders
// placed in user messages.
func claudeCodeInjectedContext(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>")
}

// Claude Code records local slash commands (/exit, /model, ...) and their output
// in user messages behind a caveat telling the model not to respond to them.
// A command with arguments stays: the arguments are the user's request.
func claudeCodeLocalCommand(text string) bool {
	text = strings.TrimSpace(text)
	for _, prefix := range []string{"<local-command-caveat>", "<local-command-stdout>", "<local-command-stderr>"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return (strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<command-message>")) &&
		strings.Contains(text, "<command-args></command-args>")
}

func claudeCodeNonInput(text string) bool {
	return claudeCodeInjectedContext(text) || claudeCodeLocalCommand(text)
}

// A user message made only of Claude Code reminder or local command parts
// carries no input.
func claudeCodeReminderOnly(item gjson.Result) bool {
	content := item.Get("content")
	if item.Get("role").String() != "user" || !content.IsArray() {
		return false
	}
	reminder := false
	for _, part := range content.Array() {
		if !claudeCodeNonInput(part.Get("text").String()) {
			return false
		}
		reminder = true
	}
	return reminder
}

// Claude Code forks the session for one-shot background requests, appending a
// fixed prompt to the replayed conversation (Claude Code 2.1.316): next-prompt
// suggestion, away recap, session naming, subagent progress label and /btw
// side questions. They are not turns of the session.
var claudeCodeAuxiliaryPrompts = []string{
	"[SUGGESTION MODE: Suggest what the user might naturally type next into Claude Code.]",
	"The user stepped away and is coming back. Recap ",
	"Generate a short kebab-case name (2-4 words) that captures the main topic of this conversation.",
	"Describe your most recent action in 3-5 words",
	"<system-reminder>This is a side question from the user.",
}

func claudeCodeAuxiliaryRequest(body []byte) bool {
	array := parseJSONBytesNoCopy(body).Get("messages").Array()
	for _, message := range slices.Backward(array) {
		switch message.Get("role").String() {
		case "system":
			continue
		case "user":
		default:
			return false
		}
		content := message.Get("content")
		if content.Type == gjson.String {
			return claudeCodeAuxiliaryPrompt(content.String())
		}
		auxiliary := false
		content.ForEach(func(_, block gjson.Result) bool {
			auxiliary = block.Get("type").String() == "text" && claudeCodeAuxiliaryPrompt(block.Get("text").String())
			return !auxiliary
		})
		return auxiliary
	}
	return false
}

func claudeCodeAuxiliaryPrompt(text string) bool {
	text = strings.TrimSpace(text)
	for _, prefix := range claudeCodeAuxiliaryPrompts {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func truncateUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

/**
 * @brief Inspect the fresh turn so historical user messages do not trigger reevaluation.
 * @param body Newly supplied input before merging replay history.
 * @param client Incoming protocol.
 * @return Whether this turn supplies user input.
 * @return Whether a tool failure or new constraint requires early reevaluation.
 */
func reasoningTurnInput(body []byte, client protocol.Protocol) (user, failed bool) {
	switch client {
	case protocol.Anthropic:
		return anthropicTurnInput(body)
	case protocol.Gemini:
		return geminiTurnInput(body)
	}
	items := parseJSONBytesNoCopy(body).Get("messages")
	if client == protocol.Codex {
		items = parseJSONBytesNoCopy(body).Get("input")
	}
	if items.Type == gjson.String {
		return true, false
	}
	var array []gjson.Result
	items.ForEach(func(_, item gjson.Result) bool {
		if !reasoningMetadataItem(client, item) {
			array = append(array, item)
		}
		return true
	})
	// Reminder-only messages trail both user input and tool results.
	for len(array) > 0 && claudeCodeReminderOnly(array[len(array)-1]) {
		array = array[:len(array)-1]
	}
	if len(array) == 0 {
		return false, false
	}
	last := array[len(array)-1]
	user = last.Get("role").String() == "user"
	for _, item := range slices.Backward(array) {
		tool := item.Get("role").String() == "tool" || strings.HasSuffix(item.Get("type").String(), "_call_output")
		if !tool {
			break
		}
		failed = failed || reasoningToolSignal(item) != toolUnchanged
	}
	return user, failed
}

/**
 * @brief Recognize user input merged with Claude Code tool results, excluding reminders and local commands.
 * @param body Incoming Anthropic request.
 * @return Whether the latest relevant message includes genuine user text.
 * @return Whether a tool failure or new constraint requires early reevaluation.
 */
func anthropicTurnInput(body []byte) (user, failed bool) {
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if messages.Type == gjson.String {
		return true, false
	}
	array := messages.Array()
	for _, message := range slices.Backward(array) {
		switch message.Get("role").String() {
		case "system":
			continue
		case "user":
		default:
			return false, false
		}
		content := message.Get("content")
		if content.Type == gjson.String {
			return true, false
		}
		hasText, hasTool := false, false
		content.ForEach(func(_, block gjson.Result) bool {
			switch block.Get("type").String() {
			case "tool_result":
				hasTool = true
				failed = failed || reasoningToolSignal(block) != toolUnchanged
			case "text":
				hasText = hasText || !claudeCodeNonInput(block.Get("text").String())
			}
			return true
		})
		if !hasText && !hasTool {
			continue
		}
		return hasText, failed
	}
	return false, false
}

/**
 * @brief Distinguish visible user text from Gemini function responses and thoughts.
 * @param body Incoming Gemini request.
 * @return Whether the final content supplies user input.
 * @return Whether a tool failure or new constraint requires early reevaluation.
 */
func geminiTurnInput(body []byte) (user, failed bool) {
	contents := parseJSONBytesNoCopy(body).Get("contents").Array()
	if len(contents) == 0 {
		return false, false
	}
	last := contents[len(contents)-1]
	if role := last.Get("role").String(); role != "" && role != "user" {
		return false, false
	}
	last.Get("parts").ForEach(func(_, part gjson.Result) bool {
		if response := part.Get("functionResponse.response"); part.Get("functionResponse").Exists() {
			failed = failed || response.Get("error").Exists() || reasoningToolSignal(response) != toolUnchanged
		} else if part.Get("text").Exists() && !part.Get("thought").Bool() {
			user = true
		}
		return true
	})
	return user, failed
}

/**
 * @brief A constraint prompts reevaluation but must never be counted as a failed tool.
 */
type toolSignal uint8

/**
 * @brief Evidence that can cause a tool continuation to trigger a new decision.
 */
const (
	toolUnchanged  toolSignal = iota ///< No early reevaluation.
	toolFailure                      ///< Execution failed.
	toolConstraint                   ///< A new requirement was reported.
)

/**
 * @brief Prefer structured status over first-line signals, ignoring markers deep in logs.
 * @param item Tool result in the client protocol.
 * @return Failure, new requirement, or no signal.
 */
func reasoningToolSignal(item gjson.Result) toolSignal {
	if item.Get("is_error").Bool() {
		return toolFailure
	}
	value := item.Get("content")
	if output := item.Get("output"); output.Exists() {
		value = output
	}
	text := value.String()
	if value.IsArray() {
		// Content parts: the status line is the first line of the joined text.
		var parts []string
		value.ForEach(func(_, part gjson.Result) bool {
			if part.Get("text").Exists() {
				parts = append(parts, part.Get("text").String())
			}
			return true
		})
		text = strings.Join(parts, "\n")
	}
	if code := gjson.Get(text, "metadata.exit_code"); gjson.Valid(text) && code.Exists() {
		if code.Type == gjson.Number && code.Int() != 0 {
			return toolFailure
		}
		return toolUnchanged
	}
	if rest, ok := strings.CutPrefix(text, "Exit code: "); ok {
		code, _, _ := strings.Cut(rest, "\n")
		n, err := strconv.Atoi(strings.TrimSpace(code))
		if err == nil && n != 0 {
			return toolFailure
		}
		return toolUnchanged
	}
	head, _, _ := strings.Cut(text, "\n")
	head = strings.ToLower(truncateUTF8(head, 256))
	// "error[" covers coded compiler diagnostics such as rustc's error[E0382]:.
	for _, marker := range []string{"error:", "error[", "failed", "failure", "conflict", "失败", "冲突"} {
		if strings.Contains(head, marker) {
			return toolFailure
		}
	}
	for _, marker := range []string{"new constraint", "new requirement", "约束变更", "新约束"} {
		if strings.Contains(head, marker) {
			return toolConstraint
		}
	}
	return toolUnchanged
}

// A non-stream HTTP continuation may read locally owned WS history for the
// decision, while its upstream request retains ordinary HTTP wire semantics.
func (s *Server) localReasoningTranscript(r *proxyRequestContext) []byte {
	if r.clientProtocol != protocol.Codex || gjson.GetBytes(r.body, "previous_response_id").String() == "" {
		return nil
	}
	identity := responsesExecutionSessionID(r.header)
	if identity == "" || r.tokenHash == "" {
		return nil
	}
	store := s.responsesExecutionSessions
	store.mu.Lock()
	session := store.sessions[responsesExecutionSessionKey(r.tokenHash, identity)]
	if session == nil {
		store.mu.Unlock()
		return nil
	}
	select {
	case session.turn <- struct{}{}:
	default:
		store.mu.Unlock()
		return nil
	}
	session.lastAccess = time.Now()
	store.mu.Unlock()
	defer session.releaseTurn()
	replay, _, local, err := session.transcript.normalizeHTTPRequests(r.body)
	if err != nil || !local {
		return nil
	}
	return replay
}
