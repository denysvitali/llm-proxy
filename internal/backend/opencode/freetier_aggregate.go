package opencode

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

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

// scanSSE feeds each SSE data payload in body to handle, stopping at the first
// handler error. With bareJSON, lines that are bare JSON objects (no "data:"
// prefix) are accepted as payloads too.
func scanSSE(body io.Reader, bareJSON bool, handle func(data string) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		data, ok := sseData(scanner.Text())
		if !ok && bareJSON {
			data = strings.TrimSpace(scanner.Text())
			ok = strings.HasPrefix(data, "{")
		}
		if !ok {
			continue
		}
		if err := handle(data); err != nil {
			return err
		}
	}
	return scanner.Err()
}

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

// chatChunk is the subset of a Chat Completions stream chunk the aggregator
// reads.
type chatChunk struct {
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

// chatAggregate accumulates Chat Completions stream chunks into one
// chat.completion.
type chatAggregate struct {
	id, model          string
	created            float64
	content, reasoning strings.Builder
	calls              []map[string]any
	finish             string
	usage              map[string]any
	progress           sseProgress
}

func aggregateChatSSE(body io.Reader) ([]byte, error) {
	agg := &chatAggregate{
		usage: map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	}
	if err := scanSSE(body, false, agg.add); err != nil {
		return nil, err
	}
	return agg.result()
}

func (a *chatAggregate) add(data string) error {
	if data == "[DONE]" {
		a.progress = sseDone
		return nil
	}
	var chunk chatChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return nil
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return fmt.Errorf("upstream stream error: %s", chunk.Error)
	}
	if chunk.ID != "" {
		a.id = chunk.ID
	}
	if chunk.Model != "" {
		a.model = chunk.Model
	}
	if chunk.Created != 0 {
		a.created = chunk.Created
	}
	if chunk.Usage != nil {
		a.usage = chunk.Usage
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]
	if choice.FinishReason != "" {
		a.finish = choice.FinishReason
	}
	a.content.WriteString(choice.Delta.Content)
	a.reasoning.WriteString(choice.Delta.ReasoningContent)
	if len(choice.Delta.ToolCalls) > 0 {
		a.calls = appendToolCalls(a.calls, choice.Delta.ToolCalls)
	}
	return nil
}

func (a *chatAggregate) result() ([]byte, error) {
	if a.progress != sseDone && a.content.Len() == 0 && len(a.calls) == 0 && a.finish == "" {
		return nil, errors.New("upstream chat stream ended without a completion")
	}
	finish := a.finish
	if finish == "" {
		finish = "stop"
		if len(a.calls) > 0 {
			finish = "tool_calls"
		}
	}
	message := map[string]any{"role": "assistant", "content": a.content.String()}
	if a.reasoning.Len() > 0 {
		message["reasoning_content"] = a.reasoning.String()
	}
	if len(a.calls) > 0 {
		message["tool_calls"] = a.calls
	}
	created := a.created
	if created == 0 {
		created = 1
	}
	return json.Marshal(map[string]any{
		"id":      a.id,
		"object":  "chat.completion",
		"created": created,
		"model":   a.model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": a.usage,
	})
}

// appendToolCalls merges streamed tool-call deltas into calls by index
// (deltas without an index start a new call).
func appendToolCalls(calls []map[string]any, deltas []map[string]any) []map[string]any {
	for _, delta := range deltas {
		idx := len(calls)
		if n, ok := delta["index"].(float64); ok {
			idx = int(n)
		}
		if idx < 0 {
			continue
		}
		for len(calls) <= idx {
			calls = append(calls, map[string]any{
				"type":     "function",
				"id":       "",
				"function": map[string]any{"name": "", "arguments": ""},
			})
		}
		mergeToolCallDelta(calls[idx], delta)
	}
	return calls
}

func mergeToolCallDelta(call, delta map[string]any) {
	if v, ok := delta["id"].(string); ok && v != "" {
		call["id"] = v
	}
	if v, ok := delta["type"].(string); ok && v != "" {
		call["type"] = v
	}
	fn, _ := call["function"].(map[string]any)
	incoming, _ := delta["function"].(map[string]any)
	if incoming == nil {
		return
	}
	if v, ok := incoming["name"].(string); ok && v != "" {
		fn["name"] = v
	}
	if v, ok := incoming["arguments"].(string); ok {
		fn["arguments"] = stringField(fn, "arguments") + v
	}
}

// anthropicEvent is the subset of an Anthropic Messages stream event the
// aggregator reads.
type anthropicEvent struct {
	Type         string                 `json:"type"`
	Message      anthropicStartMessage  `json:"message"`
	Index        int                    `json:"index"`
	ContentBlock *anthropicContentBlock `json:"content_block"`
	Delta        *anthropicDelta        `json:"delta"`
	Usage        map[string]any         `json:"usage"`
}

type anthropicStartMessage struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage map[string]any `json:"usage"`
}

type anthropicContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type anthropicDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	PartialJSON string `json:"partial_json"`
	Thinking    string `json:"thinking"`
	StopReason  string `json:"stop_reason"`
}

// anthropicAggregate accumulates Anthropic stream events into one message.
// Content blocks stay generic maps so the output keeps exactly the fields each
// block type carries; a tool_use block's streamed input is buffered under the
// transient "partial" key until the block stops.
type anthropicAggregate struct {
	id, model  string
	usage      map[string]any
	blocks     []map[string]any
	stopReason string
	progress   sseProgress
}

func aggregateAnthropicSSE(body io.Reader) ([]byte, error) {
	agg := &anthropicAggregate{
		id:    "msg_llm_proxy",
		usage: map[string]any{"input_tokens": 0, "output_tokens": 0},
	}
	if err := scanSSE(body, true, agg.add); err != nil {
		return nil, err
	}
	return agg.result()
}

func (a *anthropicAggregate) add(data string) error {
	var event anthropicEvent
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return nil
	}
	a.progress = sseEvents
	switch event.Type {
	case "message_start":
		a.startMessage(event.Message)
	case "content_block_start":
		if a.blockAt(event.Index) != nil {
			a.blocks[event.Index] = newAnthropicBlock(event.ContentBlock)
		}
	case "content_block_delta":
		if event.Delta != nil {
			applyAnthropicDelta(a.blockAt(event.Index), event.Delta)
		}
	case "content_block_stop":
		if event.Index >= 0 && event.Index < len(a.blocks) {
			finalizeToolInput(a.blocks[event.Index])
		}
	case "message_delta":
		if event.Delta != nil && event.Delta.StopReason != "" {
			a.stopReason = event.Delta.StopReason
		}
		for k, v := range event.Usage {
			a.usage[k] = v
		}
	case "error":
		return errors.New("upstream anthropic stream error event")
	}
	return nil
}

func (a *anthropicAggregate) startMessage(msg anthropicStartMessage) {
	if msg.ID != "" {
		a.id = msg.ID
	}
	if msg.Model != "" {
		a.model = msg.Model
	}
	for _, block := range msg.Content {
		a.blocks = append(a.blocks, map[string]any{"type": block.Type, "text": block.Text})
	}
	if msg.Usage != nil {
		a.usage = msg.Usage
	}
}

// blockAt returns the block at index, padding with empty text blocks as
// needed; nil for a negative index.
func (a *anthropicAggregate) blockAt(index int) map[string]any {
	if index < 0 {
		return nil
	}
	for len(a.blocks) <= index {
		a.blocks = append(a.blocks, map[string]any{"type": "text", "text": ""})
	}
	return a.blocks[index]
}

func newAnthropicBlock(cb *anthropicContentBlock) map[string]any {
	if cb == nil {
		return map[string]any{"type": "text", "text": ""}
	}
	block := map[string]any{"type": cb.Type}
	switch cb.Type {
	case "text":
		block["text"] = cb.Text
	case "thinking":
		block["thinking"] = cb.Text
	case "tool_use":
		block["id"] = cb.ID
		block["name"] = cb.Name
		block["input"] = json.RawMessage(`{}`)
		if len(cb.Input) > 0 {
			block["input"] = cb.Input
		}
	}
	return block
}

func applyAnthropicDelta(block map[string]any, delta *anthropicDelta) {
	if block == nil {
		return
	}
	switch delta.Type {
	case "text_delta":
		block["text"] = stringField(block, "text") + delta.Text
	case "thinking_delta":
		if block["type"] == "thinking" {
			block["thinking"] = stringField(block, "thinking") + delta.Thinking
			return
		}
		block["type"] = "thinking"
		block["thinking"] = delta.Thinking
		delete(block, "text")
	case "input_json_delta":
		block["partial"] = stringField(block, "partial") + delta.PartialJSON
	}
}

// finalizeToolInput replaces a block's buffered partial input JSON with the
// parsed input ({} when empty or invalid).
func finalizeToolInput(block map[string]any) {
	partial, ok := block["partial"].(string)
	if !ok {
		return
	}
	delete(block, "partial")
	block["input"] = json.RawMessage(`{}`)
	if trimmed := strings.TrimSpace(partial); json.Valid([]byte(trimmed)) {
		block["input"] = json.RawMessage(trimmed)
	}
}

func (a *anthropicAggregate) result() ([]byte, error) {
	if a.progress == sseSilent {
		return nil, errors.New("upstream anthropic stream ended without events")
	}
	// Drop unfinished partial markers and normalize tool_use inputs.
	for _, block := range a.blocks {
		finalizeToolInput(block)
	}
	blocks := a.blocks
	if len(blocks) == 0 {
		blocks = []map[string]any{{"type": "text", "text": ""}}
	}
	stopReason := a.stopReason
	if stopReason == "" {
		stopReason = "end_turn"
		if hasToolUse(blocks) {
			stopReason = "tool_use"
		}
	}
	out := map[string]any{
		"type":          "message",
		"role":          "assistant",
		"id":            a.id,
		"content":       blocks,
		"stop_sequence": nil,
		"usage":         a.usage,
		"stop_reason":   stopReason,
	}
	if a.model != "" {
		out["model"] = a.model
	}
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

// stringField returns m[key] as a string, or "" when absent or not a string.
func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}
