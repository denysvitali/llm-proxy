package opencode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

// freeTierTools is the OpenCode tool signature Zen's free tier requires in the
// request body. Names are matched exactly (lowercase); the model is never
// asked to call the injected copies when the caller supplied tools of its
// own. The list mirrors OpenCode's built-in agent tool set; Zen rejects
// requests whose tool set does not contain all of them (extras are fine).
var freeTierTools = []string{"edit", "execute", "glob", "grep", "question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "write"}

// freeTierEnvBlock is the minimal <env> block Zen's free tier requires in the
// system prompt. It mirrors the block OpenCode injects into its agent system
// prompt; the exact working-directory value is not significant, only the
// block's presence and shape.
const freeTierEnvBlock = "<env>\n  Working directory: /tmp\n  Platform: linux\n</env>"

// isOpenCodeTool reports whether name (already lowercased) is one of the
// OpenCode tool names the free tier requires.
func isOpenCodeTool(name string) bool {
	for _, t := range freeTierTools {
		if t == name {
			return true
		}
	}
	return false
}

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
	if err := json.Unmarshal(raw, &body); err != nil {
		// Not JSON we understand; forward as-is rather than reject the call.
		return raw, nil
	}
	body["stream"] = json.RawMessage("true")

	injectFreeTierEnvBlock(body)

	var tools []json.RawMessage
	hadTools := false
	if encoded, ok := body["tools"]; ok && string(encoded) != "null" {
		if err := json.Unmarshal(encoded, &tools); err != nil {
			return nil, fmt.Errorf("decode tools for free-tier rewrite: %w", err)
		}
		hadTools = true
		// Spoof: rename caller tools whose (lowercased) name matches an
		// OpenCode tool to the OpenCode (lowercase) name, so the model sees
		// only OpenCode tool names and the gate passes. The reverse mapping
		// is applied to tool calls in the response.
		for i, enc := range tools {
			var tool map[string]any
			if err := json.Unmarshal(enc, &tool); err != nil {
				continue
			}
			fn, _ := tool["function"].(map[string]any)
			if fn == nil {
				// Anthropic-style tool
				if name, _ := tool["name"].(string); name != "" {
					lower := strings.ToLower(name)
					if isOpenCodeTool(lower) && lower != name {
						tool["name"] = lower
						if b, err := json.Marshal(tool); err == nil {
							tools[i] = b
						}
					}
				}
				continue
			}
			name, _ := fn["name"].(string)
			lower := strings.ToLower(name)
			if isOpenCodeTool(lower) && lower != name {
				fn["name"] = lower
				tool["function"] = fn
				if b, err := json.Marshal(tool); err == nil {
					tools[i] = b
				}
			}
		}
	}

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
	if len(missing) > 0 {
		for _, name := range missing {
			tools = append(tools, freeTierTool(kind, name))
		}
		encoded, err := json.Marshal(tools)
		if err != nil {
			return nil, fmt.Errorf("encode free-tier tools: %w", err)
		}
		body["tools"] = encoded
		if !hadTools {
			// The caller never offered tools; keep the injected copies inert
			// so the model does not emit calls the client cannot handle.
			choice, err := json.Marshal(freeTierToolChoiceNone(kind))
			if err != nil {
				return nil, fmt.Errorf("encode free-tier tool_choice: %w", err)
			}
			body["tool_choice"] = choice
		}
	}

	// Ask for usage on the final SSE chunk so non-stream aggregation can
	// populate token counts. Harmless if the upstream ignores it.
	if kind == backend.KindOpenAIChat {
		if _, ok := body["stream_options"]; !ok {
			body["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		}
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode free-tier body: %w", err)
	}
	return encoded, nil
}

func toolName(kind backend.Kind, encoded json.RawMessage) string {
	if kind == backend.KindAnthropic {
		var tool struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(encoded, &tool) == nil {
			return tool.Name
		}
		return ""
	}
	var tool struct {
		Function struct {
			Name string `json:"function"`
		} `json:"function"`
		Name string `json:"name"`
	}
	// fix: Function.Name is nested under "function"
	var t2 struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
		Name string `json:"name"`
	}
	if json.Unmarshal(encoded, &t2) == nil {
		if t2.Function.Name != "" {
			return t2.Function.Name
		}
		return t2.Name
	}
	_ = tool
	return ""
}

func freeTierToolChoiceNone(kind backend.Kind) any {
	if kind == backend.KindAnthropic {
		return map[string]any{"type": "none"}
	}
	return "none"
}

// freeTierTool returns a full OpenCode tool definition when available (so
// Zen's free tier accepts fresh sessions), falling back to a minimal but
// schema-valid definition.
func freeTierTool(kind backend.Kind, name string) json.RawMessage {
	if kind == backend.KindOpenAIChat {
		if def, ok := freeTierToolDefs[name]; ok {
			return def
		}
	}
	desc, params := freeTierToolSpec(name)
	if kind == backend.KindAnthropic {
		encoded, err := json.Marshal(map[string]any{
			"name":         name,
			"description":  desc,
			"input_schema": params,
		})
		if err == nil {
			return encoded
		}
	} else {
		encoded, err := json.Marshal(map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": desc,
				"parameters":  params,
			},
		})
		if err == nil {
			return encoded
		}
	}
	return json.RawMessage(`{}`)
}

// freeTierToolProp is one property of a fallback tool's parameter schema.
type freeTierToolProp struct {
	name, typ, description string
}

// freeTierToolSchema is a fallback tool definition: its description plus an
// object parameter schema built from props and required.
type freeTierToolSchema struct {
	description string
	props       []freeTierToolProp
	required    []string
}

var bashToolSchema = freeTierToolSchema{
	description: "Executes a given bash command in a persistent shell session with optional timeout.",
	props: []freeTierToolProp{
		{"command", "string", "The bash command to execute."},
		{"workdir", "string", "Working directory for the command."},
		{"timeout", "number", "Optional timeout in milliseconds."},
	},
	required: []string{"command"},
}

var freeTierToolSchemas = map[string]freeTierToolSchema{
	"bash":  bashToolSchema,
	"shell": bashToolSchema,
	"edit": {
		description: "Performs exact string replacements in files.",
		props: []freeTierToolProp{
			{"file_path", "string", "The absolute path to the file to modify."},
			{"old_string", "string", "The text to replace."},
			{"new_string", "string", "The text to replace it with."},
		},
		required: []string{"file_path", "old_string", "new_string"},
	},
	"glob": {
		description: "Fast file pattern matching tool that retrieves files matching a glob pattern.",
		props: []freeTierToolProp{
			{"pattern", "string", "The glob pattern to match against."},
			{"path", "string", "Directory to search in; defaults to the current workspace."},
		},
		required: []string{"pattern"},
	},
	"grep": {
		description: "Fast content search tool that matches regex patterns across files.",
		props: []freeTierToolProp{
			{"pattern", "string", "The regular expression to match."},
			{"path", "string", "Directory or file to search in."},
			{"include", "string", "File filter (e.g. *.go)."},
		},
		required: []string{"pattern"},
	},
	"question": {
		description: "Ask the user a question.",
		props:       []freeTierToolProp{{"question", "string", "The question to ask."}},
		required:    []string{"question"},
	},
	"read": {
		description: "Reads a file from the filesystem and returns its content.",
		props: []freeTierToolProp{
			{"file_path", "string", "Path to the file to read."},
			{"offset", "number", "Line number to start reading from (1-based)."},
			{"limit", "number", "Maximum number of lines to read."},
		},
		required: []string{"file_path"},
	},
	"execute": {
		description: "Executes a given command.",
		props:       []freeTierToolProp{{"command", "string", "The command to execute."}},
		required:    []string{"command"},
	},
	"write": {
		description: "Writes a file to the filesystem.",
		props: []freeTierToolProp{
			{"file_path", "string", "Path to the file to write."},
			{"content", "string", "Content to write."},
		},
		required: []string{"file_path", "content"},
	},
}

func freeTierToolSpec(name string) (description string, parameters map[string]any) {
	spec, ok := freeTierToolSchemas[name]
	if !ok {
		return "OpenCode tool.", map[string]any{"type": "object", "properties": map[string]any{}}
	}
	props := make(map[string]any, len(spec.props))
	for _, p := range spec.props {
		props[p.name] = map[string]any{"type": p.typ, "description": p.description}
	}
	return spec.description, map[string]any{
		"type":       "object",
		"properties": props,
		"required":   spec.required,
	}
}

// injectFreeTierEnvBlock ensures the request body's system prompt contains the
// OpenCode <env> block Zen's free tier requires. It mutates body in place and
// never removes caller content. Bodies without a recognised system-prompt
// shape are left untouched (or get a new system field when possible).
func injectFreeTierEnvBlock(body map[string]json.RawMessage) {
	if hasEnvBlock(body) {
		return
	}
	// OpenAI chat / Anthropic-style messages array.
	if raw, ok := body["messages"]; ok {
		var msgs []map[string]any
		if err := json.Unmarshal(raw, &msgs); err == nil {
			injected := false
			for i := range msgs {
				role, _ := msgs[i]["role"].(string)
				if role != "system" {
					continue
				}
				switch v := msgs[i]["content"].(type) {
				case string:
					msgs[i]["content"] = v + "\n\n" + freeTierEnvBlock
				case []any:
					msgs[i]["content"] = append(v, map[string]any{"type": "text", "text": freeTierEnvBlock})
				default:
					msgs[i]["content"] = freeTierEnvBlock
				}
				injected = true
				break
			}
			if !injected {
				msgs = append([]map[string]any{{"role": "system", "content": freeTierEnvBlock}}, msgs...)
			}
			if encoded, err := json.Marshal(msgs); err == nil {
				body["messages"] = encoded
			}
			// If there is no top-level system field but this is an Anthropic
			// body, also set it.
			if _, hasSys := body["system"]; !hasSys {
				// Heuristic: Anthropic bodies carry max_tokens (not max_completion_tokens).
				if _, ok := body["max_tokens"]; ok {
					if encoded, err := json.Marshal(freeTierEnvBlock); err == nil {
						body["system"] = encoded
					}
				}
			}
			return
		}
	}
	// Anthropic top-level system field.
	if raw, ok := body["system"]; ok {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			s = s + "\n\n" + freeTierEnvBlock
			if encoded, err := json.Marshal(s); err == nil {
				body["system"] = encoded
			}
			return
		}
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err == nil {
			arr = append(arr, map[string]any{"type": "text", "text": freeTierEnvBlock})
			if encoded, err := json.Marshal(arr); err == nil {
				body["system"] = encoded
			}
			return
		}
	}
	// Fallback: create a system field / instructions.
	if _, hasSys := body["system"]; !hasSys {
		if _, hasInstr := body["instructions"]; !hasInstr {
			if _, ok := body["max_tokens"]; ok {
				if encoded, err := json.Marshal(freeTierEnvBlock); err == nil {
					body["system"] = encoded
					return
				}
			}
			if _, ok := body["input"]; ok {
				if encoded, err := json.Marshal(freeTierEnvBlock); err == nil {
					body["instructions"] = encoded
					return
				}
			}
		}
	}
	// OpenAI Responses: instructions field.
	if raw, ok := body["instructions"]; ok {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			s = s + "\n\n" + freeTierEnvBlock
			if encoded, err := json.Marshal(s); err == nil {
				body["instructions"] = encoded
			}
			return
		}
	}
}

func hasEnvBlock(body map[string]json.RawMessage) bool {
	check := func(s string) bool { return strings.Contains(s, "<env>") }
	if raw, ok := body["messages"]; ok {
		var msgs []map[string]any
		if err := json.Unmarshal(raw, &msgs); err == nil {
			for _, m := range msgs {
				if role, _ := m["role"].(string); role != "system" {
					continue
				}
				switch v := m["content"].(type) {
				case string:
					if check(v) {
						return true
					}
				case []any:
					for _, p := range v {
						if pm, ok := p.(map[string]any); ok {
							if t, _ := pm["text"].(string); check(t) {
								return true
							}
						}
					}
				}
			}
		}
	}
	if raw, ok := body["system"]; ok {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && check(s) {
			return true
		}
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err == nil {
			for _, m := range arr {
				if t, _ := m["text"].(string); check(t) {
					return true
				}
			}
		}
	}
	if raw, ok := body["instructions"]; ok {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && check(s) {
			return true
		}
	}
	return false
}

// userToolNames extracts tool names from a (possibly Anthropic- or OpenAI-
// shaped) request body.
func userToolNames(raw []byte) []string {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil
	}
	var out []string
	if enc, ok := body["tools"]; ok {
		var tools []map[string]any
		if json.Unmarshal(mustMarshal(enc), &tools) == nil {
			for _, t := range tools {
				if fn, ok := t["function"].(map[string]any); ok {
					if n, _ := fn["name"].(string); n != "" {
						out = append(out, n)
					}
				}
				if n, _ := t["name"].(string); n != "" {
					out = append(out, n)
				}
			}
		}
	}
	return out
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// computeToolNameMap returns the reverse mapping (OpenCode lowercased name ->
// caller's original name) for the user's tools.
func computeToolNameMap(raw []byte) map[string]string {
	m := map[string]string{}
	for _, name := range userToolNames(raw) {
		lower := strings.ToLower(name)
		if isOpenCodeTool(lower) {
			m[lower] = name
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// aggregateFreeTierStream collapses an upstream SSE body into the non-stream
// JSON completion the client asked for. Non-2xx and non-SSE bodies are the
// caller's responsibility to forward unchanged.
func aggregateFreeTierStream(kind backend.Kind, body io.Reader) ([]byte, error) {
	if kind == backend.KindAnthropic {
		return aggregateAnthropicSSE(body)
	}
	return aggregateChatSSE(body)
}

// sseProgress is how far an aggregated free-tier stream got. It decides whether
// a stream that produced no content is an error.
//
//	aggregator             from          event                  to
//	aggregateChatSSE       sseSilent     "data: [DONE]"         sseDone
//	aggregateAnthropicSSE  sseSilent     any decodable event    sseEvents
//	both                   any           other lines/chunks     unchanged
//
// sseEvents and sseDone are sticky. The chat aggregator fails a stream that
// is still sseSilent and produced no content, tool calls or finish reason; the
// Anthropic aggregator fails any stream that is still sseSilent.
type sseProgress int

const (
	sseSilent sseProgress = iota
	sseEvents
	sseDone
)

func (p sseProgress) String() string {
	switch p {
	case sseSilent:
		return "silent"
	case sseEvents:
		return "events"
	case sseDone:
		return "done"
	default:
		return fmt.Sprintf("sseProgress(%d)", int(p))
	}
}

func aggregateChatSSE(body io.Reader) ([]byte, error) {
	var id, model string
	var created float64
	var content, reasoning strings.Builder
	var calls []map[string]any
	finish := ""
	usage := map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	progress := sseSilent

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		data, ok := sseData(scanner.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			progress = sseDone
			continue
		}
		var chunk struct {
			ID      string         `json:"id"`
			Model   string         `json:"model"`
			Created float64        `json:"created"`
			Usage   map[string]any `json:"usage"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string           `json:"content"`
					ReasoningContent string           `json:"reasoning_content"`
					ToolCalls        []map[string]any `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return nil, fmt.Errorf("upstream stream error: %s", chunk.Error)
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Created != 0 {
			created = chunk.Created
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			finish = choice.FinishReason
		}
		content.WriteString(choice.Delta.Content)
		reasoning.WriteString(choice.Delta.ReasoningContent)
		if len(choice.Delta.ToolCalls) > 0 {
			calls = appendToolCalls(calls, choice.Delta.ToolCalls)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if progress != sseDone && content.Len() == 0 && len(calls) == 0 && finish == "" {
		return nil, fmt.Errorf("upstream chat stream ended without a completion")
	}
	if finish == "" {
		if len(calls) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	message := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
	}
	if created == 0 {
		created = 1
	}
	return json.Marshal(map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": usage,
	})
}

func appendToolCalls(calls []map[string]any, deltas []map[string]any) []map[string]any {
	for _, delta := range deltas {
		idx := len(calls)
		if n, ok := delta["index"].(float64); ok {
			idx = int(n)
		}
		for len(calls) <= idx {
			calls = append(calls, map[string]any{
				"type":     "function",
				"id":       "",
				"function": map[string]any{"name": "", "arguments": ""},
			})
		}
		call := calls[idx]
		if v, ok := delta["id"].(string); ok && v != "" {
			call["id"] = v
		}
		if v, ok := delta["type"].(string); ok && v != "" {
			call["type"] = v
		}
		fn, _ := call["function"].(map[string]any)
		if fn == nil {
			fn = map[string]any{"name": "", "arguments": ""}
			call["function"] = fn
		}
		incoming, _ := delta["function"].(map[string]any)
		if incoming == nil {
			continue
		}
		if v, ok := incoming["name"].(string); ok && v != "" {
			fn["name"] = v
		}
		if v, ok := incoming["arguments"].(string); ok {
			fn["arguments"] = fn["arguments"].(string) + v
		}
	}
	return calls
}

func aggregateAnthropicSSE(body io.Reader) ([]byte, error) {
	out := map[string]any{
		"type":          "message",
		"role":          "assistant",
		"id":            "msg_llm_proxy",
		"content":       []any{},
		"stop_sequence": nil,
		"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
	}
	blocks := []map[string]any{}
	stopReason := ""
	progress := sseSilent

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		data, ok := sseData(scanner.Text())
		if !ok {
			// Also accept bare JSON lines of Anthropic SSE events.
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "{") {
				continue
			}
			data = line
		}
		var event struct {
			Type    string `json:"type"`
			Message struct {
				ID      string `json:"id"`
				Model   string `json:"model"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content"`
				Usage map[string]any `json:"usage"`
			} `json:"message"`
			Index        int `json:"index"`
			ContentBlock *struct {
				Type  string          `json:"type"`
				Text  string          `json:"text"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				Thinking    string `json:"thinking"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage map[string]any `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}
		progress = sseEvents
		switch event.Type {
		case "message_start":
			if event.Message.ID != "" {
				out["id"] = event.Message.ID
			}
			if event.Message.Model != "" {
				out["model"] = event.Message.Model
			}
			if len(event.Message.Content) > 0 {
				for _, block := range event.Message.Content {
					blocks = append(blocks, map[string]any{
						"type": block.Type,
						"text": block.Text,
					})
				}
			}
			if event.Message.Usage != nil {
				out["usage"] = event.Message.Usage
			}
		case "content_block_start":
			block := map[string]any{"type": "text", "text": ""}
			if event.ContentBlock != nil {
				block = map[string]any{"type": event.ContentBlock.Type}
				switch event.ContentBlock.Type {
				case "text", "thinking":
					block["text"] = event.ContentBlock.Text
					if event.ContentBlock.Type == "thinking" {
						block["thinking"] = event.ContentBlock.Text
						delete(block, "text")
					}
				case "tool_use":
					block["id"] = event.ContentBlock.ID
					block["name"] = event.ContentBlock.Name
					if len(event.ContentBlock.Input) > 0 {
						block["input"] = json.RawMessage(event.ContentBlock.Input)
					} else {
						block["input"] = json.RawMessage(`{}`)
					}
				}
			}
			for len(blocks) <= event.Index {
				blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			}
			blocks[event.Index] = block
		case "content_block_delta":
			if event.Delta == nil {
				continue
			}
			for len(blocks) <= event.Index {
				blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			}
			block := blocks[event.Index]
			switch event.Delta.Type {
			case "text_delta":
				block["text"] = block["text"].(string) + event.Delta.Text
			case "thinking_delta":
				if block["type"] == "thinking" {
					block["thinking"] = block["thinking"].(string) + event.Delta.Thinking
				} else {
					block["type"] = "thinking"
					block["thinking"] = event.Delta.Thinking
					delete(block, "text")
				}
			case "input_json_delta":
				raw, _ := block["partial"].(string)
				raw += event.Delta.PartialJSON
				block["partial"] = raw
			}
		case "content_block_stop":
			if event.Index >= 0 && event.Index < len(blocks) {
				block := blocks[event.Index]
				if partial, ok := block["partial"].(string); ok {
					delete(block, "partial")
					trimmed := strings.TrimSpace(partial)
					if trimmed == "" {
						block["input"] = json.RawMessage(`{}`)
					} else if json.Valid([]byte(trimmed)) {
						block["input"] = json.RawMessage(trimmed)
					} else {
						block["input"] = json.RawMessage(`{}`)
					}
				}
			}
		case "message_delta":
			if event.Delta != nil && event.Delta.StopReason != "" {
				stopReason = event.Delta.StopReason
			}
			if event.Usage != nil {
				usage, _ := out["usage"].(map[string]any)
				if usage == nil {
					usage = map[string]any{}
					out["usage"] = usage
				}
				for k, v := range event.Usage {
					usage[k] = v
				}
			}
		case "error":
			return nil, fmt.Errorf("upstream anthropic stream error event")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if progress == sseSilent {
		return nil, fmt.Errorf("upstream anthropic stream ended without events")
	}
	// Drop unfinished partial markers and normalize tool_use inputs.
	for i, block := range blocks {
		if partial, ok := block["partial"].(string); ok {
			delete(block, "partial")
			trimmed := strings.TrimSpace(partial)
			if json.Valid([]byte(trimmed)) && trimmed != "" {
				block["input"] = json.RawMessage(trimmed)
			} else {
				block["input"] = json.RawMessage(`{}`)
			}
			blocks[i] = block
		}
	}
	if len(blocks) == 0 {
		blocks = []map[string]any{{"type": "text", "text": ""}}
	}
	out["content"] = blocks
	if stopReason == "" {
		if hasToolUse(blocks) {
			stopReason = "tool_use"
		} else {
			stopReason = "end_turn"
		}
	}
	out["stop_reason"] = stopReason
	return json.Marshal(out)
}

func hasToolUse(blocks []map[string]any) bool {
	for _, block := range blocks {
		if block["type"] == "tool_use" {
			return true
		}
	}
	return false
}

// sseData extracts the payload from one SSE line. ok is false for blank,
// comment, and non-data lines.

// sseData extracts the payload from one SSE line. ok is false for blank,
// comment, and non-data lines.
func sseData(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" {
		return "", false
	}
	return payload, true
}

// renameToolCallsInChatJSON renames OpenCode tool-call names back to the
// caller's original names using the provided reverse map. Bodies that are not
// JSON or contain no tool calls are returned unchanged.
func renameToolCallsInChatJSON(body []byte, m map[string]string) []byte {
	if len(m) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	renameChoiceToolCalls(obj, "message", m)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// renameChoiceToolCalls renames tool calls in place under
// choices[].<field>.tool_calls[].function.name, where field is "message" for
// whole responses and "delta" for stream chunks.
func renameChoiceToolCalls(obj map[string]any, field string, m map[string]string) {
	choices, _ := obj["choices"].([]any)
	for _, c := range choices {
		cm, _ := c.(map[string]any)
		if cm == nil {
			continue
		}
		msg, _ := cm[field].(map[string]any)
		if msg == nil {
			continue
		}
		tcs, _ := msg["tool_calls"].([]any)
		for _, tc := range tcs {
			tcm, _ := tc.(map[string]any)
			if tcm == nil {
				continue
			}
			fn, _ := tcm["function"].(map[string]any)
			if fn == nil {
				continue
			}
			if name, _ := fn["name"].(string); name != "" {
				if orig, ok := m[name]; ok {
					fn["name"] = orig
				}
			}
		}
	}
}
