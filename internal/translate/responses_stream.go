package translate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"
)

// Streaming half of the Responses translation: ResponsesStreamWriter turns an
// upstream Responses SSE stream into the Anthropic Messages event sequence,
// and ChatResponsesStreamWriter turns it into OpenAI chat-completions chunks.

// responsesEvent is one decoded Responses SSE payload.
type responsesEvent struct {
	Type         string               `json:"type"`
	OutputIndex  int                  `json:"output_index"`
	ContentIndex int                  `json:"content_index"`
	ItemID       string               `json:"item_id"`
	Arguments    string               `json:"arguments"`
	Text         string               `json:"text"`
	Refusal      string               `json:"refusal"`
	Delta        string               `json:"delta,omitempty"`
	Item         *responsesOutputItem `json:"item,omitempty"`
	Response     *responsesResponse   `json:"response,omitempty"`
	Error        *responsesErrorBody  `json:"error,omitempty"`
}

// responsesWriterPhase is the client-facing lifecycle shared by
// ResponsesStreamWriter and ChatResponsesStreamWriter.
//
//	idle         --first frame-->  streaming    (emits the opening frame)
//	idle         --Finish/Fail-->  closedEmpty  (emits nothing)
//	streaming    --Finish-->       closed       (emits the terminal frames)
//	streaming    --Fail-->         closed       (emits an error frame)
//	closedEmpty  --first frame-->  closed       (emits only the opening frame)
//
// The last edge mirrors the original started/finished flags: nothing in the
// server reaches it, because Consume is never resumed after Finish or Fail.
type responsesWriterPhase int

const (
	responsesWriterIdle responsesWriterPhase = iota
	responsesWriterStreaming
	responsesWriterClosedEmpty
	responsesWriterClosed
)

func (p responsesWriterPhase) String() string {
	switch p {
	case responsesWriterIdle:
		return "idle"
	case responsesWriterStreaming:
		return "streaming"
	case responsesWriterClosedEmpty:
		return "closed_empty"
	case responsesWriterClosed:
		return "closed"
	default:
		return fmt.Sprintf("responsesWriterPhase(%d)", int(p))
	}
}

// started reports whether the opening frame was emitted.
func (p responsesWriterPhase) started() bool {
	return p == responsesWriterStreaming || p == responsesWriterClosed
}

// finished reports whether Finish or Fail already ran.
func (p responsesWriterPhase) finished() bool {
	return p == responsesWriterClosedEmpty || p == responsesWriterClosed
}

// start applies the first-frame transition and reports whether the caller
// must emit the opening frame.
func (p *responsesWriterPhase) start() bool {
	switch *p {
	case responsesWriterIdle:
		*p = responsesWriterStreaming
	case responsesWriterClosedEmpty:
		*p = responsesWriterClosed
	default:
		return false
	}
	return true
}

// finish applies the Finish/Fail transition and reports whether the caller
// must emit terminal frames; it is false when already finished or when the
// stream never started.
func (p *responsesWriterPhase) finish() bool {
	switch *p {
	case responsesWriterIdle:
		*p = responsesWriterClosedEmpty
	case responsesWriterStreaming:
		*p = responsesWriterClosed
		return true
	}
	return false
}

// responsesOutBlock tracks one Anthropic content block and which upstream
// output index it came from.
type responsesOutBlock struct {
	index int
	kind  string // "text" or "tool_use"; empty while ignored
	phase responsesBlockPhase
}

// responsesBlockPhase is the lifecycle of the Anthropic block bound to one
// upstream output index.
//
//	(none)   --message/function_call/text delta-->  open     (content_block_start)
//	(none)   --reasoning item-->                    ignored  (nothing emitted)
//	ignored  --text delta-->                        open     (replaces the ignored slot)
//	open     --output_item.done / Finish / Fail-->  closed   (content_block_stop)
//
// Ignored and closed blocks swallow argument deltas and further closes.
type responsesBlockPhase int

const (
	responsesBlockIgnored responsesBlockPhase = iota
	responsesBlockOpen
	responsesBlockClosed
)

func (p responsesBlockPhase) String() string {
	switch p {
	case responsesBlockIgnored:
		return "ignored"
	case responsesBlockOpen:
		return "open"
	case responsesBlockClosed:
		return "closed"
	default:
		return fmt.Sprintf("responsesBlockPhase(%d)", int(p))
	}
}

// ResponsesStreamWriter converts an OpenAI Responses SSE stream into the
// Anthropic Messages event stream clients expect, mirroring StreamWriter.
type ResponsesStreamWriter struct {
	writer          io.Writer
	flush           func()
	model           string
	includeThinking bool

	phase    responsesWriterPhase
	failure  error
	writeErr error
	state    responsesStreamState

	blocks         map[int]*responsesOutBlock
	nextBlockIndex int
	stopReason     string
	usage          AnthropicUsage
}

func NewResponsesStreamWriter(writer io.Writer, flush func(), model string, includeThinking bool) *ResponsesStreamWriter {
	return &ResponsesStreamWriter{
		writer:          writer,
		flush:           flush,
		model:           model,
		includeThinking: includeThinking,
		blocks:          map[int]*responsesOutBlock{},
	}
}

// Consume reads the upstream SSE stream to completion, emitting Anthropic
// events as it goes.
func (s *ResponsesStreamWriter) Consume(body io.Reader) error {
	if err := scanSSE(body, s.consumePayload); err != nil {
		// The upstream broke mid-stream; leave the response unfinished so the
		// caller can end it with an explicit failure instead of a
		// "completed" envelope that hides the truncation.
		return err
	}
	if s.failure != nil {
		return s.failure
	}
	if s.phase.finished() {
		return s.writeErr
	}
	if s.phase.started() {
		return errors.New("upstream stream ended without completing the response")
	}
	return errors.New("upstream ended the stream without emitting any events")
}

// consumePayload handles one upstream SSE payload and reports whether the
// stream is terminal.
func (s *ResponsesStreamWriter) consumePayload(payload []byte) (bool, error) {
	if string(payload) == "[DONE]" {
		return false, errors.New("responses stream requires a terminal response event")
	}
	var event responsesEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return false, fmt.Errorf("invalid upstream Responses event: %w", err)
	}
	if event.Type == "response.failed" || event.Type == "error" {
		s.failure = ResponsesFailure(payload)
		return true, nil
	}
	if event.Response != nil {
		if err := validateResponsesUsage(event.Response.Usage); err != nil {
			return false, err
		}
	}
	if s.includeThinking && responsesEventCarriesReasoning(event) {
		return false, errUnsignedThinking
	}
	frames, err := s.state.consume(event)
	if err != nil {
		return false, err
	}
	terminal := false
	for _, frame := range frames {
		terminal = s.consumeEvent(frame)
		if s.writeErr != nil {
			return false, s.writeErr
		}
	}
	return terminal, nil
}

// responsesEventCarriesReasoning reports whether an event carries reasoning
// text, which cannot become an Anthropic thinking block without a signature.
func responsesEventCarriesReasoning(event responsesEvent) bool {
	if (event.Type == "response.reasoning_summary_text.delta" || event.Type == "response.reasoning_text.delta") && event.Delta != "" {
		return true
	}
	if event.Item != nil && event.Item.Type == "reasoning" && reasoningText(event.Item.Summary, event.Item.Content) != "" {
		return true
	}
	if event.Response == nil {
		return false
	}
	for _, item := range event.Response.Output {
		if item.Type == "reasoning" && reasoningText(item.Summary, item.Content) != "" {
			return true
		}
	}
	return false
}

// consumeEvent handles one upstream event and reports whether the stream is
// terminal (nothing further should be consumed).
func (s *ResponsesStreamWriter) consumeEvent(event responsesEvent) bool {
	switch event.Type {
	case "response.created", "response.in_progress":
		if event.Response != nil {
			s.ensureStarted(event.Response.ID, event.Response.Model)
		}

	case "response.output_item.added":
		if event.Item == nil {
			return false
		}
		switch event.Item.Type {
		case "message":
			s.openUpstreamBlock(event.OutputIndex, "text", nil)
		case "function_call":
			s.openUpstreamBlock(event.OutputIndex, "tool_use", map[string]any{
				"type":  "tool_use",
				"id":    event.Item.CallID,
				"name":  event.Item.Name,
				"input": map[string]any{},
			})
			s.stopReason = "tool_use"
		case "reasoning":
			s.blocks[event.OutputIndex] = &responsesOutBlock{phase: responsesBlockIgnored}
		}

	case "response.output_text.delta", "response.refusal.delta":
		block := s.openUpstreamBlock(event.OutputIndex, "text", nil)
		if event.Type == "response.refusal.delta" {
			s.stopReason = "refusal"
		}
		s.emitDelta(block.index, map[string]any{"type": "text_delta", "text": event.Delta})

	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return false

	case "response.function_call_arguments.delta":
		block := s.blocks[event.OutputIndex]
		if block == nil || block.kind != "tool_use" || block.phase != responsesBlockOpen {
			return false
		}
		s.emitDelta(block.index, map[string]any{"type": "input_json_delta", "partial_json": event.Delta})

	case "response.output_item.done":
		s.closeUpstreamBlock(event.OutputIndex)

	case "response.completed", "response.incomplete":
		if event.Response != nil {
			s.captureUsage(event.Response.Usage)
			finish, _ := responsesFinish(*event.Response, s.stopReason == "tool_use")
			switch finish {
			case "length":
				s.stopReason = "max_tokens"
			case "content_filter":
				s.stopReason = "refusal"
			}
			s.ensureStarted(event.Response.ID, event.Response.Model)
		}
		s.Finish()
		return true

	}
	return false
}

func (s *ResponsesStreamWriter) captureUsage(usage responsesUsage) {
	s.usage = responsesUsageToAnthropic(usage)
}

// openUpstreamBlock returns the Anthropic block bound to an upstream output
// index, opening a new content block of the given kind on first sight. The
// lazy path covers upstreams that send deltas without output_item.added;
// start overrides the content_block_start payload when non-nil (used for
// tool_use blocks carrying their id and name).
func (s *ResponsesStreamWriter) openUpstreamBlock(outputIndex int, kind string, start map[string]any) *responsesOutBlock {
	if block, ok := s.blocks[outputIndex]; ok && block.phase != responsesBlockIgnored {
		return block
	}
	block := &responsesOutBlock{index: s.nextBlockIndex, kind: kind, phase: responsesBlockOpen}
	s.nextBlockIndex++
	s.blocks[outputIndex] = block

	if start == nil {
		switch kind {
		case "text":
			start = map[string]any{"type": "text", "text": ""}
		default:
			start = map[string]any{"type": kind}
		}
	}
	s.ensureStarted("", "")
	s.emit("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         block.index,
		"content_block": start,
	})
	return block
}

func (s *ResponsesStreamWriter) closeUpstreamBlock(outputIndex int) {
	if block, ok := s.blocks[outputIndex]; ok {
		s.closeBlock(block)
	}
}

func (s *ResponsesStreamWriter) closeBlock(block *responsesOutBlock) {
	if block.phase != responsesBlockOpen {
		return
	}
	block.phase = responsesBlockClosed
	s.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": block.index})
}

func (s *ResponsesStreamWriter) emitDelta(index int, delta map[string]any) {
	s.emit("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": delta,
	})
}

func (s *ResponsesStreamWriter) emitError(errType, message string) {
	s.emit("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	})
}

func (s *ResponsesStreamWriter) ensureStarted(id, model string) {
	if !s.phase.start() {
		return
	}
	if model != "" {
		s.model = model
	}
	s.emit("message_start", map[string]any{
		"type": "message_start",
		"message": AnthropicMessageOut{
			ID:      messageID(id),
			Type:    "message",
			Role:    "assistant",
			Model:   s.model,
			Content: []map[string]any{},
		},
	})
}

// closeOpenBlocks closes every still-open content block in emission order.
func (s *ResponsesStreamWriter) closeOpenBlocks() {
	open := make([]*responsesOutBlock, 0, len(s.blocks))
	for _, block := range s.blocks {
		if block.phase == responsesBlockOpen {
			open = append(open, block)
		}
	}
	sort.Slice(open, func(i, j int) bool { return open[i].index < open[j].index })
	for _, block := range open {
		s.closeBlock(block)
	}
}

// Finish closes any dangling content block and ends the message. It is safe
// to call more than once, and is a no-op when nothing was ever emitted.
func (s *ResponsesStreamWriter) Finish() {
	if !s.phase.finish() {
		return
	}

	s.closeOpenBlocks()

	reason := s.stopReason
	if reason == "" {
		reason = "end_turn"
	}
	s.emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": reason, "stop_sequence": nil},
		"usage": s.usage,
	})
	s.emit("message_stop", map[string]any{"type": "message_stop"})
}

// Fail aborts the stream with an explicit Anthropic error event instead of a
// normal completion, so a mid-stream break reaches the client as a real
// failure it can retry rather than a truncated answer that looks finished.
func (s *ResponsesStreamWriter) Fail(message string) {
	if !s.phase.finish() {
		return
	}
	s.closeOpenBlocks()
	errType := "api_error"
	var upstream *UpstreamError
	if errors.As(s.failure, &upstream) {
		errType = upstream.Type
	}
	s.emitError(errType, message)
}

func (s *ResponsesStreamWriter) emit(event string, payload any) {
	if s.writeErr == nil {
		s.writeErr = writeStreamFrame(s.writer, s.flush, event, payload)
	}
}

// ---------------------------------------------------------------------------
// Chat-completions chunk stream.

type chatChunk struct {
	ID      string            `json:"id"`
	Object  string            `json:"object"`
	Created int64             `json:"created"`
	Model   string            `json:"model"`
	Choices []chatChunkChoice `json:"choices"`
	Usage   *chatUsageOut     `json:"usage,omitempty"`
	Error   json.RawMessage   `json:"error,omitempty"`
}

type chatChunkChoice struct {
	Index        int          `json:"index"`
	Delta        chatDeltaOut `json:"delta"`
	FinishReason *string      `json:"finish_reason"`
}

type chatDeltaOut struct {
	Role             string              `json:"role,omitempty"`
	Content          *string             `json:"content,omitempty"`
	Refusal          *string             `json:"refusal,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ToolCalls        []chatChunkToolCall `json:"tool_calls,omitempty"`
}

type chatChunkToolCall struct {
	Index    int         `json:"index"`
	ID       string      `json:"id,omitempty"`
	Type     string      `json:"type,omitempty"`
	Function chatFuncOut `json:"function"`
}

// chatChunkSink writes OpenAI chat-completions chunks for one streamed
// completion. It is shared by every translator that emits chat streams; after
// the first write error it drops further output and keeps that error.
type chatChunkSink struct {
	writer   io.Writer
	flush    func()
	model    string
	id       string
	created  int64
	writeErr error
}

func newChatChunkSink(writer io.Writer, flush func(), model string) chatChunkSink {
	return chatChunkSink{
		writer:  writer,
		flush:   flush,
		model:   model,
		id:      responseID("", "chatcmpl_"),
		created: time.Now().Unix(),
	}
}

// writeChunk emits one single-choice chunk carrying delta, finishReason and
// (on the final chunk) usage.
func (c *chatChunkSink) writeChunk(delta chatDeltaOut, finishReason *string, usage *chatUsageOut) {
	c.writeData(chatChunk{
		ID:      c.id,
		Object:  "chat.completion.chunk",
		Created: c.created,
		Model:   c.model,
		Choices: []chatChunkChoice{{Index: 0, Delta: delta, FinishReason: finishReason}},
		Usage:   usage,
	})
}

func (c *chatChunkSink) writeData(payload any) {
	if c.writeErr == nil {
		c.writeErr = writeStreamFrame(c.writer, c.flush, "", payload)
	}
}

func (c *chatChunkSink) writeString(text string) {
	if c.writeErr == nil {
		c.writeErr = writeStreamBytes(c.writer, c.flush, []byte(text))
	}
}

// ChatResponsesStreamWriter converts an OpenAI Responses SSE stream into
// OpenAI chat-completions chunks terminated by [DONE].
type ChatResponsesStreamWriter struct {
	chatChunkSink

	phase      responsesWriterPhase
	failure    error
	state      responsesStreamState
	stopReason string
	usage      *chatUsageOut
	// toolIndex allocates client tool_calls indices densely in first-seen
	// order of upstream output indices; nextTool > 0 means a tool was seen.
	toolIndex map[int]int
	nextTool  int
}

func ChatStreamFromResponses(writer io.Writer, flush func(), model string) *ChatResponsesStreamWriter {
	return &ChatResponsesStreamWriter{
		chatChunkSink: newChatChunkSink(writer, flush, model),
		toolIndex:     map[int]int{},
	}
}

// Consume reads the upstream Responses SSE stream to completion, emitting
// chat chunks as it goes.
func (c *ChatResponsesStreamWriter) Consume(body io.Reader) error {
	err := scanSSE(body, func(payload []byte) (bool, error) {
		if string(payload) == "[DONE]" {
			return false, errors.New("responses stream requires a terminal response event")
		}
		var event responsesEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			return false, fmt.Errorf("invalid upstream Responses event: %w", err)
		}
		if event.Type == "response.failed" || event.Type == "error" {
			c.failure = ResponsesFailure(payload)
			return true, nil
		}
		if event.Response != nil {
			if err := validateResponsesUsage(event.Response.Usage); err != nil {
				return false, err
			}
		}
		frames, err := c.state.consume(event)
		if err != nil {
			return false, err
		}
		terminal := false
		for _, frame := range frames {
			terminal = c.consumeEvent(frame)
			if c.writeErr != nil {
				return false, c.writeErr
			}
		}
		return terminal, nil
	})
	if err != nil {
		// The upstream broke mid-stream; leave the stream unfinished so the
		// caller can end it with an explicit failure instead of a finished
		// turn that hides the truncation.
		return err
	}
	if c.failure != nil {
		return c.failure
	}
	if c.phase.finished() {
		return c.writeErr
	}
	if c.phase.started() {
		return errors.New("upstream stream ended before the completion marker")
	}
	return errors.New("upstream ended the stream without emitting any events")
}

func (c *ChatResponsesStreamWriter) consumeEvent(event responsesEvent) bool {
	switch event.Type {
	case "response.created", "response.in_progress":
		if event.Response != nil {
			c.ensureStarted(event.Response.ID, event.Response.Model)
		}

	case "response.output_item.added":
		if event.Item == nil || event.Item.Type != "function_call" {
			return false
		}
		c.ensureStarted("", "")
		index := c.toolFor(event.OutputIndex)
		c.emitChunk(chatDeltaOut{ToolCalls: []chatChunkToolCall{{
			Index:    index,
			ID:       event.Item.CallID,
			Type:     "function",
			Function: chatFuncOut{Name: event.Item.Name},
		}}}, nil)

	case "response.output_text.delta":
		text := event.Delta
		c.emitChunk(chatDeltaOut{Content: &text}, nil)

	case "response.refusal.delta":
		text := event.Delta
		c.emitChunk(chatDeltaOut{Refusal: &text}, nil)

	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		c.emitChunk(chatDeltaOut{ReasoningContent: event.Delta}, nil)

	case "response.function_call_arguments.delta":
		index := c.toolFor(event.OutputIndex)
		c.emitChunk(chatDeltaOut{ToolCalls: []chatChunkToolCall{{
			Index:    index,
			Function: chatFuncOut{Arguments: event.Delta},
		}}}, nil)

	case "response.completed", "response.incomplete":
		if event.Response != nil {
			usage := responsesUsageToChat(event.Response.Usage)
			c.usage = &usage
			c.stopReason, _ = responsesFinish(*event.Response, c.sawTool())
			c.ensureStarted(event.Response.ID, event.Response.Model)
		}
		c.Finish()
		return true

	}
	return false
}

// toolFor maps an upstream output index to a monotonically increasing
// tool_calls array index for the client.
func (c *ChatResponsesStreamWriter) toolFor(outputIndex int) int {
	if index, ok := c.toolIndex[outputIndex]; ok {
		return index
	}
	index := c.nextTool
	c.nextTool++
	c.toolIndex[outputIndex] = index
	return index
}

// sawTool reports whether any tool call was forwarded to the client.
func (c *ChatResponsesStreamWriter) sawTool() bool { return c.nextTool > 0 }

func (c *ChatResponsesStreamWriter) ensureStarted(id, model string) {
	if !c.phase.start() {
		return
	}
	if id != "" {
		c.id = id
	}
	if model != "" {
		c.model = model
	}
	c.emitChunk(chatDeltaOut{Role: "assistant"}, nil)
}

func (c *ChatResponsesStreamWriter) emitChunk(delta chatDeltaOut, finishReason *string) {
	if !c.phase.started() {
		c.ensureStarted("", "")
	}
	c.writeChunk(delta, finishReason, nil)
}

// Finish emits the terminating finish_reason chunk and [DONE]. It is safe to
// call more than once, and emits nothing when no content was streamed.
func (c *ChatResponsesStreamWriter) Finish() {
	if !c.phase.finish() {
		return
	}

	reason := c.stopReason
	if reason == "" {
		if c.sawTool() {
			reason = "tool_calls"
		} else {
			reason = "stop"
		}
	}
	finishReason := reason
	c.writeChunk(chatDeltaOut{}, &finishReason, c.usage)
	c.writeString("data: [DONE]\n\n")
}

// Fail aborts the stream with an error chunk instead of the terminating
// finish_reason chunk and [DONE], so a mid-stream break reaches the client
// as a real failure rather than a completed turn.
func (c *ChatResponsesStreamWriter) Fail(message string) {
	if !c.phase.finish() {
		return
	}
	errType := "api_error"
	var code any
	var upstream *UpstreamError
	if errors.As(c.failure, &upstream) {
		errType = upstream.Type
		code = upstream.Code
	}
	c.writeData(map[string]any{"error": map[string]any{
		"message": message,
		"type":    errType,
		"code":    code,
	}})
}
