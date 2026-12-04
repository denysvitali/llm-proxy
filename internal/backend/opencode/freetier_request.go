package opencode

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

// freeTierEnvBlock is the minimal <env> block Zen's free tier requires in the
// system prompt. It mirrors the block OpenCode injects into its agent system
// prompt; the exact working-directory value is not significant, only the
// block's presence and shape.
const freeTierEnvBlock = "<env>\n  Working directory: /tmp\n  Platform: linux\n</env>"

// prepareFreeTierBody rewrites a request body for Zen's free-tier gates:
// stream is forced true, the OpenCode <env> block is injected into the system
// prompt, caller tools are renamed to their OpenCode (lowercase) equivalents,
// and any missing OpenCode tools are injected so the tool-signature check
// passes. A body that is not a JSON object is returned unchanged. Errors only
// when the body claims to be JSON but cannot be decoded into an object shape
// we can safely rewrite.
func prepareFreeTierBody(kind backend.Kind, raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		// Not a JSON object we understand; forward as-is rather than reject the call.
		return raw, nil
	}
	body["stream"] = json.RawMessage("true")

	injectFreeTierEnvBlock(body)
	if err := ensureFreeTierTools(kind, body); err != nil {
		return nil, err
	}

	// Ask for usage on the final SSE chunk so non-stream aggregation can
	// populate token counts. Harmless if the upstream ignores it.
	if kind == backend.KindOpenAIChat && !hasKey(body, "stream_options") {
		body["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode free-tier body: %w", err)
	}
	return encoded, nil
}

// ensureFreeTierTools makes body's tool list carry the full OpenCode tool
// signature. The (spoofed) tool list is written back only when tools had to be
// injected. When the caller offered no tools, tool_choice is forced to none so
// the injected copies stay inert.
func ensureFreeTierTools(kind backend.Kind, body map[string]json.RawMessage) error {
	tools, hadTools, err := spoofedCallerTools(body)
	if err != nil {
		return err
	}
	missing := missingFreeTierTools(kind, tools)
	if len(missing) == 0 {
		return nil
	}
	for _, name := range missing {
		tools = append(tools, freeTierTool(kind, name))
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return fmt.Errorf("encode free-tier tools: %w", err)
	}
	body["tools"] = encoded
	if hadTools {
		return nil
	}
	choice, err := json.Marshal(freeTierToolChoiceNone(kind))
	if err != nil {
		return fmt.Errorf("encode free-tier tool_choice: %w", err)
	}
	body["tool_choice"] = choice
	return nil
}

// spoofedCallerTools decodes the caller's tools (absent or null means none)
// and renames each one whose lowercased name is an OpenCode tool, so the
// model sees only OpenCode tool names and the gate passes. The reverse
// mapping is applied to tool calls in the response.
func spoofedCallerTools(body map[string]json.RawMessage) (tools []json.RawMessage, hadTools bool, err error) {
	encoded, ok := body["tools"]
	if !ok || string(encoded) == "null" {
		return nil, false, nil
	}
	if err := json.Unmarshal(encoded, &tools); err != nil {
		return nil, false, fmt.Errorf("decode tools for free-tier rewrite: %w", err)
	}
	for i, tool := range tools {
		tools[i] = spoofToolName(tool)
	}
	return tools, true, nil
}

// spoofToolName lowercases an OpenAI (function.name) or Anthropic (name) tool
// name when the lowercased form is an OpenCode tool. Undecodable or
// unaffected tools are returned byte-for-byte.
func spoofToolName(encoded json.RawMessage) json.RawMessage {
	var tool map[string]any
	if json.Unmarshal(encoded, &tool) != nil {
		return encoded
	}
	named := tool
	if fn, _ := tool["function"].(map[string]any); fn != nil {
		named = fn
	}
	name, _ := named["name"].(string)
	lower := strings.ToLower(name)
	if lower == name || !isOpenCodeTool(lower) {
		return encoded
	}
	named["name"] = lower
	renamed, err := json.Marshal(tool)
	if err != nil {
		return encoded
	}
	return renamed
}

// missingFreeTierTools lists the OpenCode tools absent from tools, in
// freeTierTools order.
func missingFreeTierTools(kind backend.Kind, tools []json.RawMessage) []string {
	present := make(map[string]bool, len(tools))
	for _, encoded := range tools {
		if name := toolName(kind, encoded); name != "" {
			present[name] = true
		}
	}
	var missing []string
	for _, name := range freeTierTools {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

// injectFreeTierEnvBlock ensures the request body's system prompt contains the
// OpenCode <env> block Zen's free tier requires. It mutates body in place and
// never removes caller content. Targets, in order: a decodable messages array
// (system message), the Anthropic system field, a new system/instructions
// field, and finally an existing Responses instructions string.
func injectFreeTierEnvBlock(body map[string]json.RawMessage) {
	if hasEnvBlock(body) {
		return
	}
	if injectEnvIntoMessages(body) || injectEnvIntoSystem(body) || createEnvField(body) {
		return
	}
	appendEnvToString(body, "instructions")
}

// injectEnvIntoMessages adds the env block to the first system message (or
// prepends one). Anthropic-looking bodies (max_tokens, no system field) also
// get a top-level system field. Reports false when messages is absent or not
// an array of objects.
func injectEnvIntoMessages(body map[string]json.RawMessage) bool {
	msgs, ok := decodeAs[[]map[string]any](body["messages"])
	if !ok {
		return false
	}
	setJSON(body, "messages", withEnvSystemMessage(msgs))
	// Heuristic: Anthropic bodies carry max_tokens (not max_completion_tokens).
	if !hasKey(body, "system") && hasKey(body, "max_tokens") {
		setJSON(body, "system", freeTierEnvBlock)
	}
	return true
}

func withEnvSystemMessage(msgs []map[string]any) []map[string]any {
	for _, msg := range msgs {
		if role, _ := msg["role"].(string); role == "system" {
			msg["content"] = withEnvContent(msg["content"])
			return msgs
		}
	}
	return append([]map[string]any{{"role": "system", "content": freeTierEnvBlock}}, msgs...)
}

// withEnvContent appends the env block to a message content value: string
// content gets a suffix, part arrays get a text part, anything else is
// replaced.
func withEnvContent(content any) any {
	switch v := content.(type) {
	case string:
		return v + "\n\n" + freeTierEnvBlock
	case []any:
		return append(v, envTextPart())
	default:
		return freeTierEnvBlock
	}
}

func envTextPart() map[string]any {
	return map[string]any{"type": "text", "text": freeTierEnvBlock}
}

// injectEnvIntoSystem appends the env block to an Anthropic system field that
// is a string or an array of blocks.
func injectEnvIntoSystem(body map[string]json.RawMessage) bool {
	if !hasKey(body, "system") {
		return false
	}
	if appendEnvToString(body, "system") {
		return true
	}
	blocks, ok := decodeAs[[]map[string]any](body["system"])
	if !ok {
		return false
	}
	setJSON(body, "system", append(blocks, envTextPart()))
	return true
}

// createEnvField adds a fresh system (Anthropic: max_tokens) or instructions
// (Responses: input) field when the body has neither.
func createEnvField(body map[string]json.RawMessage) bool {
	if hasKey(body, "system") || hasKey(body, "instructions") {
		return false
	}
	switch {
	case hasKey(body, "max_tokens"):
		setJSON(body, "system", freeTierEnvBlock)
	case hasKey(body, "input"):
		setJSON(body, "instructions", freeTierEnvBlock)
	default:
		return false
	}
	return true
}

// appendEnvToString appends the env block to body[key] when it decodes as a
// string (JSON null decodes as the empty string).
func appendEnvToString(body map[string]json.RawMessage, key string) bool {
	raw, ok := body[key]
	if !ok {
		return false
	}
	s, ok := decodeAs[string](raw)
	if !ok {
		return false
	}
	setJSON(body, key, s+"\n\n"+freeTierEnvBlock)
	return true
}

// hasEnvBlock reports whether a system message, the system field, or the
// instructions field already carries an <env> block.
func hasEnvBlock(body map[string]json.RawMessage) bool {
	return envInMessages(body["messages"]) || envInSystem(body["system"]) || envInString(body["instructions"])
}

func envInMessages(raw json.RawMessage) bool {
	msgs, ok := decodeAs[[]map[string]any](raw)
	if !ok {
		return false
	}
	for _, msg := range msgs {
		if role, _ := msg["role"].(string); role == "system" && envInContent(msg["content"]) {
			return true
		}
	}
	return false
}

func envInContent(content any) bool {
	switch v := content.(type) {
	case string:
		return containsEnv(v)
	case []any:
		for _, part := range v {
			if pm, ok := part.(map[string]any); ok && envInPart(pm) {
				return true
			}
		}
	}
	return false
}

func envInSystem(raw json.RawMessage) bool {
	if envInString(raw) {
		return true
	}
	blocks, ok := decodeAs[[]map[string]any](raw)
	if !ok {
		return false
	}
	for _, block := range blocks {
		if envInPart(block) {
			return true
		}
	}
	return false
}

func envInString(raw json.RawMessage) bool {
	s, ok := decodeAs[string](raw)
	return ok && containsEnv(s)
}

func envInPart(part map[string]any) bool {
	text, _ := part["text"].(string)
	return containsEnv(text)
}

func containsEnv(s string) bool { return strings.Contains(s, "<env>") }

// decodeAs decodes raw into a T; ok is false for absent (nil) or mismatched
// values.
func decodeAs[T any](raw json.RawMessage) (T, bool) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err == nil
}

// setJSON stores v's encoding under key, leaving body untouched if v cannot be
// encoded.
func setJSON(body map[string]json.RawMessage, key string, v any) {
	if encoded, err := json.Marshal(v); err == nil {
		body[key] = encoded
	}
}

func hasKey(body map[string]json.RawMessage, key string) bool {
	_, ok := body[key]
	return ok
}
