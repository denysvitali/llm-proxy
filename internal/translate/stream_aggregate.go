package translate

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

// Stream aggregation folds a native SSE stream into the same wire format's
// non-streaming JSON body, for backends that must stream upstream while the
// client asked for one buffered response. Unlike the translating stream
// writers it is deliberately lenient: undecodable payloads and unknown
// events are skipped, and a stream cut short still yields what arrived. Only
// a stream that produced nothing, an in-band upstream error, or an
// unrepresentable amount of state is an error.

// streamAggregateProgress is how far an aggregated stream got. It decides
// whether a stream that produced no content is an error.
//
//	aggregator                from      event                  to
//	AggregateChatStream       silent    "data: [DONE]"         done
//	AggregateAnthropicStream  silent    any decodable event    events
//	both                      any       other payloads         unchanged
//
// events and done are sticky. The Chat aggregator fails a stream that is still
// silent and produced no content, tool calls or finish reason; the Anthropic
// aggregator fails any stream that is still silent.
type streamAggregateProgress uint8

const (
	streamAggregateSilent streamAggregateProgress = iota
	streamAggregateEvents
	streamAggregateDone
)

func (p streamAggregateProgress) String() string {
	switch p {
	case streamAggregateSilent:
		return "silent"
	case streamAggregateEvents:
		return "events"
	case streamAggregateDone:
		return "done"
	}
	return fmt.Sprintf("streamAggregateProgress(%d)", uint8(p))
}

// scanAggregatePayloads feeds each SSE data payload to add. Upstreams that
// omit the blank line between events make the SSE decoder join consecutive
// data lines into one payload; when that joined payload is not valid JSON,
// each of its lines is fed separately instead.
func scanAggregatePayloads(body io.Reader, add func([]byte) (bool, error)) error {
	return scanSSE(body, func(payload []byte) (bool, error) {
		if json.Valid(payload) || !bytes.Contains(payload, []byte("\n")) {
			return add(payload)
		}
		for line := range bytes.Lines(payload) {
			if stop, err := add(line); stop || err != nil {
				return stop, err
			}
		}
		return false, nil
	})
}

// ---------------------------------------------------------------------------
// Chat Completions SSE -> chat.completion JSON.

// AggregateChatStream collapses a Chat Completions SSE stream into one
// chat.completion body. Only choice 0 is kept. The last usage object is
// relayed verbatim (zero counts when none arrived), tool-call deltas are
// merged per upstream index (a reused index announcing a different call
// starts a new one), and an in-band error chunk returns an *UpstreamError.
func AggregateChatStream(body io.Reader) ([]byte, error) {
	agg := chatAggregate{slots: map[int]int{}}
	if err := scanAggregatePayloads(body, agg.add); err != nil {
		return nil, err
	}
	return agg.result()
}

// chatAggregateChunk is one upstream chunk; usage stays raw so provider
// extensions survive aggregation.
type chatAggregateChunk struct {
	openAIChunk
	Created float64         `json:"created"`
	Usage   json.RawMessage `json:"usage"`
}

type chatAggregate struct {
	id, model          string
	created            int64
	content, reasoning strings.Builder
	refusal            strings.Builder
	calls              []chatToolCallOut
	slots              map[int]int // upstream tool index -> position in calls
	finish             string
	usage              json.RawMessage
	progress           streamAggregateProgress
}

func (a *chatAggregate) add(payload []byte) (bool, error) {
	if string(bytes.TrimSpace(payload)) == "[DONE]" {
		a.progress = streamAggregateDone
		return true, nil
	}
	var chunk chatAggregateChunk
	if json.Unmarshal(payload, &chunk) != nil {
		return false, nil
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return false, chatChunkError(chunk.Error)
	}
	a.id = cmp.Or(chunk.ID, a.id)
	a.model = cmp.Or(chunk.Model, a.model)
	if chunk.Created > 0 {
		a.created = int64(chunk.Created)
	}
	if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
		a.usage = chunk.Usage
	}
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		a.finish = cmp.Or(choice.FinishReason, a.finish)
		if err := a.addDelta(choice.Delta); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (a *chatAggregate) addDelta(delta openAIMessageOut) error {
	a.content.WriteString(delta.Content)
	a.reasoning.WriteString(delta.ReasoningContent)
	if delta.Refusal != nil {
		a.refusal.WriteString(*delta.Refusal)
	}
	for _, call := range delta.ToolCalls {
		if err := a.addToolCall(call); err != nil {
			return err
		}
	}
	return nil
}

// addToolCall merges one tool-call delta into the call open at its upstream
// index. Negative indexes are skipped.
func (a *chatAggregate) addToolCall(call openAIToolCall) error {
	if call.Index < 0 {
		return nil
	}
	position, ok := a.slots[call.Index]
	if !ok || chatAggregateRestarts(a.calls[position], call) {
		if len(a.calls) >= maxTranslatedStreamItems {
			return errors.New("upstream stream has too many tool calls")
		}
		a.calls = append(a.calls, chatToolCallOut{Type: "function"})
		position = len(a.calls) - 1
		a.slots[call.Index] = position
	}
	merged := &a.calls[position]
	merged.ID = cmp.Or(call.ID, merged.ID)
	merged.Type = cmp.Or(call.Type, merged.Type)
	merged.Function.Name = cmp.Or(call.Function.Name, merged.Function.Name)
	merged.Function.Arguments += call.Function.Arguments
	return nil
}

// chatAggregateRestarts reports whether a named delta at an existing index
// announces a different call (new name or new id) rather than continuing it.
func chatAggregateRestarts(open chatToolCallOut, call openAIToolCall) bool {
	if call.Function.Name == "" || open.Function.Name == "" {
		return false
	}
	return call.Function.Name != open.Function.Name || (call.ID != "" && open.ID != "" && call.ID != open.ID)
}

func (a *chatAggregate) result() ([]byte, error) {
	if a.progress != streamAggregateDone && a.content.Len() == 0 && len(a.calls) == 0 && a.finish == "" {
		return nil, errors.New("upstream chat stream ended without a completion")
	}
	finish := a.finish
	if finish == "" {
		finish = "stop"
		if len(a.calls) > 0 {
			finish = "tool_calls"
		}
	}
	message := chatMessageOut{Role: "assistant", Content: a.content.String(), ReasoningContent: a.reasoning.String(), ToolCalls: a.calls}
	if a.refusal.Len() > 0 {
		refusal := a.refusal.String()
		message.Refusal = &refusal
	}
	created := a.created
	if created == 0 {
		created = time.Now().Unix()
	}
	usage := a.usage
	if usage == nil {
		usage = json.RawMessage(`{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`)
	}
	return json.Marshal(struct {
		chatResponseOut
		Usage json.RawMessage `json:"usage"`
	}{
		chatResponseOut: chatResponseOut{
			ID:      responseID(a.id, "chatcmpl-"),
			Object:  "chat.completion",
			Created: created,
			Model:   a.model,
			Choices: []chatChoiceOut{{Message: message, FinishReason: finish}},
		},
		Usage: usage,
	})
}

// ---------------------------------------------------------------------------
// Anthropic Messages SSE -> message JSON.

// AggregateAnthropicStream collapses an Anthropic Messages SSE stream into one
// message body. Content blocks keep every field their content_block_start
// carried; text, thinking, signature and tool-input deltas are appended to
// the block at their index. Tool input is the streamed JSON once it parses
// ({} otherwise). Usage merges message_start's object with each
// message_delta's fields. An in-band error event returns an *UpstreamError.
func AggregateAnthropicStream(body io.Reader) ([]byte, error) {
	agg := anthropicAggregate{
		blocks: map[int]*anthropicAggregateBlock{},
		usage:  map[string]any{"input_tokens": 0, "output_tokens": 0},
	}
	if err := scanAggregatePayloads(body, agg.add); err != nil {
		return nil, err
	}
	return agg.result()
}

// anthropicAggregateEvent is one upstream event; blocks and usage stay
// generic so fields the proxy does not model survive aggregation.
type anthropicAggregateEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID      string           `json:"id"`
		Model   string           `json:"model"`
		Content []map[string]any `json:"content"`
		Usage   map[string]any   `json:"usage"`
	} `json:"message"`
	ContentBlock map[string]any        `json:"content_block"`
	Delta        *anthropicStreamDelta `json:"delta"`
	Usage        map[string]any        `json:"usage"`
}

// anthropicAggregateBlock is one content block; a tool block's streamed input
// is buffered in partial until the block stops or the stream ends.
type anthropicAggregateBlock struct {
	fields   map[string]any
	partial  strings.Builder
	streamed bool
}

type anthropicAggregate struct {
	id, model    string
	usage        map[string]any
	blocks       map[int]*anthropicAggregateBlock
	stopReason   string
	stopSequence *string
	progress     streamAggregateProgress
}

func (a *anthropicAggregate) add(payload []byte) (bool, error) {
	var event anthropicAggregateEvent
	if json.Unmarshal(payload, &event) != nil {
		return false, nil
	}
	a.progress = streamAggregateEvents
	switch event.Type {
	case "message_start":
		return false, a.start(event)
	case "content_block_start":
		return false, a.startBlock(event.Index, event.ContentBlock)
	case "content_block_delta":
		return false, a.applyDelta(event.Index, event.Delta)
	case "content_block_stop":
		if block := a.blocks[event.Index]; block != nil {
			block.finish()
		}
	case "message_delta":
		a.messageDelta(event)
	case "message_stop":
		return true, nil
	case "error":
		var failure anthropicEvent
		_ = json.Unmarshal(payload, &failure)
		return false, anthropicStreamUpstreamError(failure)
	}
	return false, nil
}

func (a *anthropicAggregate) start(event anthropicAggregateEvent) error {
	if event.Message == nil {
		return nil
	}
	a.id = cmp.Or(event.Message.ID, a.id)
	a.model = cmp.Or(event.Message.Model, a.model)
	maps.Copy(a.usage, event.Message.Usage)
	for index, block := range event.Message.Content {
		if err := a.startBlock(index, block); err != nil {
			return err
		}
	}
	return nil
}

// startBlock (re)opens the block at index; negative indexes are skipped.
func (a *anthropicAggregate) startBlock(index int, content map[string]any) error {
	if index < 0 {
		return nil
	}
	if a.blocks[index] == nil && len(a.blocks) >= maxTranslatedStreamItems {
		return errors.New("upstream stream has too many blocks")
	}
	fields := maps.Clone(content)
	if fields == nil {
		fields = map[string]any{"type": "text", "text": ""}
	}
	if kind, _ := fields["type"].(string); strings.HasSuffix(kind, "tool_use") && fields["input"] == nil {
		fields["input"] = map[string]any{}
	}
	a.blocks[index] = &anthropicAggregateBlock{fields: fields}
	return nil
}

// applyDelta appends one delta to its block. A text or thinking delta for a
// block that never started opens one; a delta that does not fit its block's
// type is dropped.
func (a *anthropicAggregate) applyDelta(index int, delta *anthropicStreamDelta) error {
	if delta == nil || index < 0 {
		return nil
	}
	block := a.blocks[index]
	if block == nil {
		kind := strings.TrimSuffix(delta.Type, "_delta")
		if kind != "text" && kind != "thinking" {
			return nil
		}
		if err := a.startBlock(index, map[string]any{"type": kind, kind: ""}); err != nil {
			return err
		}
		block = a.blocks[index]
	}
	block.apply(delta)
	return nil
}

func (b *anthropicAggregateBlock) apply(delta *anthropicStreamDelta) {
	kind, _ := b.fields["type"].(string)
	switch {
	case delta.Type == "text_delta" && kind == "text":
		b.appendField("text", delta.Text)
	case delta.Type == "thinking_delta" && kind == "thinking":
		b.appendField("thinking", delta.Thinking)
	case delta.Type == "signature_delta" && kind == "thinking":
		b.appendField("signature", delta.Signature)
	case delta.Type == "input_json_delta" && strings.HasSuffix(kind, "tool_use"):
		b.partial.WriteString(delta.PartialJSON)
		b.streamed = true
	}
}

func (b *anthropicAggregateBlock) appendField(key, text string) {
	current, _ := b.fields[key].(string)
	b.fields[key] = current + text
}

// finish replaces a tool block's start-time input with its streamed input
// JSON ({} when that is empty or invalid). It is idempotent.
func (b *anthropicAggregateBlock) finish() {
	if !b.streamed {
		return
	}
	b.streamed = false
	b.fields["input"] = map[string]any{}
	if partial := strings.TrimSpace(b.partial.String()); json.Valid([]byte(partial)) {
		b.fields["input"] = json.RawMessage(partial)
	}
	b.partial.Reset()
}

func (a *anthropicAggregate) messageDelta(event anthropicAggregateEvent) {
	if event.Delta != nil {
		a.stopReason = cmp.Or(event.Delta.StopReason, a.stopReason)
		if event.Delta.StopSequence != nil {
			a.stopSequence = event.Delta.StopSequence
		}
	}
	maps.Copy(a.usage, event.Usage)
}

func (a *anthropicAggregate) result() ([]byte, error) {
	if a.progress == streamAggregateSilent {
		return nil, errors.New("upstream anthropic stream ended without events")
	}
	content := make([]map[string]any, 0, len(a.blocks))
	toolUse := false
	for _, index := range slices.Sorted(maps.Keys(a.blocks)) {
		block := a.blocks[index]
		block.finish()
		content = append(content, block.fields)
		toolUse = toolUse || block.fields["type"] == "tool_use"
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	stopReason := a.stopReason
	if stopReason == "" {
		stopReason = "end_turn"
		if toolUse {
			stopReason = "tool_use"
		}
	}
	return json.Marshal(struct {
		AnthropicMessageOut
		Model string         `json:"model,omitempty"`
		Usage map[string]any `json:"usage"`
	}{
		AnthropicMessageOut: AnthropicMessageOut{
			ID:           responseID(a.id, "msg_"),
			Type:         "message",
			Role:         "assistant",
			Content:      content,
			StopReason:   &stopReason,
			StopSequence: a.stopSequence,
		},
		Model: a.model,
		Usage: a.usage,
	})
}
