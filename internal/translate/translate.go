// Package translate converts between the Anthropic Messages API and the
// OpenAI chat-completions API.
//
// Upstream providers expose both, but their /messages endpoints forward Anthropic
// tool definitions verbatim to OpenAI-shaped upstreams, which reject them
// ("[1210] Invalid API parameter", "tools[0].function.name is invalid or
// missing"). Requests for those models are therefore translated here and sent
// to /chat/completions instead, and the response is translated back so the
// client still speaks pure Anthropic.
package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Request is the subset of the Anthropic Messages API the proxy understands.
// Raw field presence is retained for cross-wire capability validation.
type Request struct {
	fields        map[string]json.RawMessage
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	Messages      []AnthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system"`
	Temperature   *float64           `json:"temperature"`
	TopP          *float64           `json:"top_p"`
	TopK          *int               `json:"top_k"`
	StopSequences []string           `json:"stop_sequences"`
	Stream        bool               `json:"stream"`
	Tools         []AnthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Thinking      json.RawMessage    `json:"thinking"`
}

type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type AnthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicBlock struct {
	Type      string           `json:"type"`
	Text      string           `json:"text"`
	Thinking  string           `json:"thinking"`
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	Input     json.RawMessage  `json:"input"`
	ToolUseID string           `json:"tool_use_id"`
	Content   json.RawMessage  `json:"content"`
	IsError   bool             `json:"is_error"`
	Source    *anthropicSource `json:"source"`
	Tool      json.RawMessage  `json:"-"`
	// Document marks text decoded from a plain-text document block, which
	// system content must still refuse.
	Document bool `json:"-"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type openAIRequest struct {
	Model              string          `json:"model"`
	Messages           []openAIMessage `json:"messages"`
	MaxTokens          int             `json:"max_tokens,omitempty"`
	Temperature        *float64        `json:"temperature,omitempty"`
	TopP               *float64        `json:"top_p,omitempty"`
	Stop               []string        `json:"stop,omitempty"`
	Stream             bool            `json:"stream,omitempty"`
	Tools              []openAITool    `json:"tools,omitempty"`
	ToolChoice         any             `json:"tool_choice,omitempty"`
	ParallelToolCalls  *bool           `json:"parallel_tool_calls,omitempty"`
	ReasoningEffort    string          `json:"reasoning_effort,omitempty"`
	ResponseFormat     any             `json:"response_format,omitempty"`
	StreamOptionsUsage *streamOptions  `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	// ReasoningContent returns an assistant turn's reasoning, which thinking
	// models such as DeepSeek require back in tool loops.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type openAIToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ParseRequest decodes an Anthropic Messages request body.
func ParseRequest(body []byte) (*Request, error) {
	fields, err := validatedFields(body, "anthropic")
	if err != nil {
		return nil, err
	}
	var request Request
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	request.fields = fields
	return &request, nil
}

// WantsThinking reports whether the client asked for extended thinking, which
// decides whether upstream reasoning traces are surfaced as thinking blocks.
func (r *Request) WantsThinking() bool {
	if len(r.Thinking) == 0 {
		return false
	}
	var thinking struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(r.Thinking, &thinking); err != nil {
		return false
	}
	return thinking.Type != "" && thinking.Type != "disabled"
}

// ToOpenAI renders an Anthropic request as an OpenAI chat-completions request.
func ToOpenAI(request *Request, model string) ([]byte, error) {
	messages, err := validateAnthropicTranslation(request, false)
	if err != nil {
		return nil, err
	}
	if err := validateAnthropicHistory(messages); err != nil {
		return nil, err
	}
	converted := openAIRequest{
		Model:       model,
		MaxTokens:   request.MaxTokens,
		Temperature: request.Temperature,
		TopP:        request.TopP,
		Stop:        request.StopSequences,
		Stream:      request.Stream,
	}
	if request.Stream {
		converted.StreamOptionsUsage = &streamOptions{IncludeUsage: true}
	}
	effort, schema, _ := anthropicOutputConfig(request.fields["output_config"])
	converted.ReasoningEffort = effort
	if schema != nil {
		converted.ResponseFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": outputSchemaName, "schema": schema, "strict": true,
		}}
	}

	system, err := anthropicSystemContent(request.System)
	if err != nil {
		return nil, err
	}
	if system != nil {
		converted.Messages = append(converted.Messages, openAIMessage{Role: "system", Content: system})
	}
	for _, message := range messages {
		translated, err := translateMessage(message)
		if err != nil {
			return nil, err
		}
		converted.Messages = append(converted.Messages, translated...)
	}
	if len(converted.Messages) == 0 {
		return nil, fmt.Errorf("request contains no messages")
	}

	for _, tool := range request.Tools {
		if tool.Name == "" {
			continue
		}
		schema, err := sanitizeSchema(tool.InputSchema)
		if err != nil {
			return nil, err
		}
		converted.Tools = append(converted.Tools, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  schema,
			},
		})
	}
	converted.ToolChoice, converted.ParallelToolCalls, err = anthropicToolChoice(request.ToolChoice, false)
	if err != nil {
		return nil, err
	}

	return json.Marshal(converted)
}

// translateMessage converts one Anthropic message into the one or more OpenAI
// messages it corresponds to. Anthropic carries tool results inside a user
// message; OpenAI needs a separate "tool" message per result.
func translateMessage(message AnthropicMessage) ([]openAIMessage, error) {
	role := message.Role
	if role == "system" {
		// Claude Code places mid-conversation system messages (hook context)
		// in messages; they carry text only, like the top-level system.
		content, err := anthropicSystemContent(message.Content)
		if err != nil {
			return nil, fmt.Errorf("system message: %w", err)
		}
		if content == nil {
			return nil, fmt.Errorf("system message requires text content")
		}
		return []openAIMessage{{Role: "system", Content: content}}, nil
	}
	if role != "user" && role != "assistant" {
		return nil, fmt.Errorf("unsupported Messages role %q", role)
	}
	if text, ok := plainString(message.Content); ok {
		// A model that answered with reasoning only reaches the client as an
		// empty text block, which the client replays. Chat upstreams reject
		// empty assistant content (Open Design: "The request is invalid"),
		// failing every later turn of the session, while the text carries
		// nothing: it is dropped, and an assistant message left empty is
		// omitted like a thinking-only one.
		if role == "assistant" && text == "" {
			return nil, nil
		}
		return []openAIMessage{{Role: role, Content: text}}, nil
	}
	blocks, err := anthropicInputBlocks(message.Content)
	if err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		if bytes.Equal(bytes.TrimSpace(message.Content), []byte("[]")) {
			return nil, fmt.Errorf("message content must not be an empty array")
		}
		// Only replayed thinking, which was dropped; the turn adds nothing.
		return nil, nil
	}
	builder := chatMessageBuilder{role: role}
	for _, block := range blocks {
		if err := builder.add(block); err != nil {
			return nil, err
		}
	}
	return builder.finish(), nil
}

// chatMessageBuilder splits one Anthropic message's blocks into Chat
// messages: content and tool calls accumulate into a pending message of the
// original role, and each tool_result becomes its own tool message.
type chatMessageBuilder struct {
	role           string
	messages       []openAIMessage
	parts          []any
	calls          []openAIToolCall
	deferredImages []map[string]any
}

func (b *chatMessageBuilder) add(block anthropicBlock) error {
	switch block.Type {
	case "text", "image", "file":
		return b.addContent(block)
	case "tool_use":
		return b.addToolUse(block)
	case "tool_result":
		return b.addToolResult(block)
	}
	return nil
}

func (b *chatMessageBuilder) addContent(block anthropicBlock) error {
	if len(b.calls) > 0 {
		return fmt.Errorf("chat cannot preserve content following tool_use within an assistant message")
	}
	switch block.Type {
	case "text":
		if b.role == "assistant" && block.Text == "" {
			return nil // replayed empty answer; see the plain-string case
		}
		b.parts = append(b.parts, map[string]any{"type": "text", "text": block.Text})
	case "file":
		if b.role != "user" {
			return fmt.Errorf("chat cannot represent assistant documents")
		}
		b.parts = append(b.parts, chatFilePart(block))
	default:
		if b.role != "user" {
			return fmt.Errorf("chat cannot represent assistant images")
		}
		url, err := anthropicImageURL(block.Source)
		if err != nil {
			return err
		}
		b.parts = append(b.parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}})
	}
	return nil
}

func (b *chatMessageBuilder) addToolUse(block anthropicBlock) error {
	if b.role != "assistant" {
		return fmt.Errorf("tool_use requires an assistant message")
	}
	call := openAIToolCall{ID: block.ID, Type: "function"}
	call.Function.Name = block.Name
	arguments, err := compactJSON(block.Input)
	if err != nil {
		return err
	}
	call.Function.Arguments = arguments
	b.calls = append(b.calls, call)
	return nil
}

func (b *chatMessageBuilder) addToolResult(block anthropicBlock) error {
	if b.role != "user" {
		return fmt.Errorf("tool_result requires a user message")
	}
	b.flush()
	output, images, err := anthropicChatToolOutput(block)
	if err != nil {
		return err
	}
	b.messages = append(b.messages, openAIMessage{Role: "tool", ToolCallID: block.ToolUseID, Content: output})
	b.deferredImages = append(b.deferredImages, images...)
	return nil
}

// flush emits the pending content and tool calls as one message.
func (b *chatMessageBuilder) flush() {
	if len(b.parts) == 0 && len(b.calls) == 0 {
		return
	}
	msg := openAIMessage{Role: b.role, ToolCalls: b.calls}
	if b.parts != nil {
		msg.Content = b.parts
	}
	b.messages = append(b.messages, msg)
	b.parts, b.calls = nil, nil
}

func (b *chatMessageBuilder) finish() []openAIMessage {
	// Tool-result images go in one user message after every tool message of
	// the turn (parallel results must stay contiguous), ahead of any text the
	// client sent alongside them.
	if len(b.deferredImages) > 0 {
		trailing := b.parts
		b.parts = make([]any, 0, len(b.deferredImages)+len(trailing))
		for _, image := range b.deferredImages {
			b.parts = append(b.parts, image)
		}
		b.parts = append(b.parts, trailing...)
	}
	b.flush()
	return b.messages
}

// sanitizeSchema validates the schema envelope without changing its meaning.
// Composition keywords, dialect declarations and numeric lexemes stay intact.
func sanitizeSchema(schema json.RawMessage) (json.RawMessage, error) {
	if len(schema) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	trimmed := bytes.TrimSpace(schema)
	if !json.Valid(trimmed) || len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("tool parameters must be a JSON Schema object")
	}
	return schema, nil
}

// compactJSON preserves numeric lexemes and rejects non-object tool inputs.
func compactJSON(raw json.RawMessage) (string, error) {
	input, err := argumentsJSON(string(raw))
	if err != nil {
		return "", err
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, input); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

func plainString(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, `"`) {
		return "", false
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false
	}
	return text, true
}
