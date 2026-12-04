package stats

// Wire parsing: extraction of usage and tool-call statistics from upstream
// bodies in the three wire dialects.

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/denysvitali/llm-proxy/internal/sse"
)

// Usage is the stat-bearing content extracted from one upstream response (or
// folded over a stream): token counts by kind and observed tool calls.
type Usage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	ToolCalls  int64
}

// MergeMax folds another report in, keeping the high-water mark per field.
// Providers repeat growing cumulative values across stream events
// (Anthropic message_delta re-sends output totals), so max is both the right
// fold and idempotent for values that arrive once.
func (u *Usage) MergeMax(o Usage) {
	u.Input = max(u.Input, o.Input)
	u.Output = max(u.Output, o.Output)
	u.CacheRead = max(u.CacheRead, o.CacheRead)
	u.CacheWrite = max(u.CacheWrite, o.CacheWrite)
	u.ToolCalls = max(u.ToolCalls, o.ToolCalls)
}

// wireUsageFields unions the usage shapes of Anthropic Messages, OpenAI Chat
// Completions, and the OpenAI Responses API.
type wireUsageFields struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	PromptTokens             int64 `json:"prompt_tokens"`
	CompletionTokens         int64 `json:"completion_tokens"`
	PromptTokensDetails      *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// wireTyped is any {type: ...} discriminator: content blocks, Responses
// output items, streamed item announcements.
type wireTyped struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	CallID string `json:"call_id"`
}

type wireToolRef struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
}

type wireDelta struct {
	ToolCalls []wireToolRef `json:"tool_calls"`
}

type wireChoice struct {
	Index   int        `json:"index"`
	Delta   *wireDelta `json:"delta"`   // streaming chunks
	Message *wireDelta `json:"message"` // non-streaming
}

// wireDoc unions the event/response envelopes that can carry usage or tool
// calls across the three dialects. Everything is optional; unknown shapes
// contribute nothing.
type wireDoc struct {
	Type        string           `json:"type"`
	Index       int              `json:"index"`
	OutputIndex int              `json:"output_index"`
	Usage       *wireUsageFields `json:"usage"` // Anthropic root, chat chunk, Responses root
	Message     *struct {
		Usage *wireUsageFields `json:"usage"` // Anthropic message_start
	} `json:"message"`
	Response *struct {
		Usage  *wireUsageFields `json:"usage"`
		Output []wireTyped      `json:"output"`
	} `json:"response"`
	Output       []wireTyped  `json:"output"` // Responses non-stream: items sit at the top level
	Choices      []wireChoice `json:"choices"`
	Content      []wireTyped  `json:"content"`       // Anthropic non-stream content blocks
	ContentBlock *wireTyped   `json:"content_block"` // Anthropic content_block_start
	Item         *wireTyped   `json:"item"`          // Responses response.output_item.added
}

// ParseUsage extracts usage and tool-call counts from a full Anthropic,
// OpenAI Chat, or OpenAI Responses response body, splitting SSE frames when
// streamed is true. Undecodable or signal-free documents contribute nothing.
func ParseUsage(data []byte, streamed bool) Usage {
	var rep Usage
	seenTools := map[string]bool{}
	for _, doc := range iterWireDocs(data, streamed) {
		if u := doc.usageFields(); u != nil {
			rep.MergeMax(u.usage())
		}
		rep.ToolCalls += doc.toolCalls(streamed, seenTools)
	}
	return rep
}

// usageFields returns the document's usage object, wherever its dialect
// carries it.
func (d *wireDoc) usageFields() *wireUsageFields {
	switch {
	case d.Usage != nil:
		return d.Usage
	case d.Message != nil:
		return d.Message.Usage
	case d.Response != nil:
		return d.Response.Usage
	}
	return nil
}

// usage normalizes the union of dialect usage fields.
func (u *wireUsageFields) usage() Usage {
	part := Usage{
		Input:      max(u.InputTokens, u.PromptTokens),
		Output:     max(u.OutputTokens, u.CompletionTokens),
		CacheRead:  u.CacheReadInputTokens,
		CacheWrite: u.CacheCreationInputTokens,
	}
	if u.PromptTokensDetails != nil {
		part.CacheRead = max(part.CacheRead, u.PromptTokensDetails.CachedTokens)
	}
	if u.InputTokensDetails != nil {
		part.CacheRead = max(part.CacheRead, u.InputTokensDetails.CachedTokens)
	}
	return part
}

// toolCalls counts the tool calls one document announces. seenTools carries
// OpenAI chat identities across the documents of one body.
func (d *wireDoc) toolCalls(streamed bool, seenTools map[string]bool) int64 {
	var n int64
	// Anthropic stream: each tool_use opens with a content_block_start.
	if d.ContentBlock != nil && d.ContentBlock.Type == "tool_use" {
		n++
	}
	// Anthropic non-stream: tool_use blocks live in content.
	n += countTyped(d.Content, "tool_use")
	// Responses stream: each function call announces its output item.
	if d.Item != nil && d.Item.Type == "function_call" {
		n++
	}
	// Responses non-stream: function_call items sit in the output array
	// (top level on the response object, nested in response.completed).
	if !streamed {
		n += countTyped(d.Output, "function_call")
		if d.Response != nil {
			n += countTyped(d.Response.Output, "function_call")
		}
	}
	for _, ch := range d.Choices {
		n += ch.toolCalls(seenTools)
	}
	return n
}

// countTyped counts items of one discriminator type.
func countTyped(items []wireTyped, typ string) int64 {
	var n int64
	for _, item := range items {
		if item.Type == typ {
			n++
		}
	}
	return n
}

// toolCalls counts first sightings of OpenAI chat tool calls: stream deltas
// fragment tool calls — the index is the stable identity across fragments;
// non-stream messages list them complete, keyed by id.
func (ch wireChoice) toolCalls(seenTools map[string]bool) int64 {
	var n int64
	see := func(key string) {
		if !seenTools[key] {
			seenTools[key] = true
			n++
		}
	}
	if ch.Delta != nil {
		for _, tc := range ch.Delta.ToolCalls {
			see("idx:" + strconv.Itoa(tc.Index))
		}
	}
	if ch.Message != nil {
		for _, tc := range ch.Message.ToolCalls {
			key := tc.ID
			if key == "" {
				key = "msg:" + strconv.Itoa(len(seenTools))
			}
			see(key)
		}
	}
	return n
}

// iterWireDocs yields each JSON document in the body: SSE data payloads when
// streamed, otherwise the whole body as one document. Undecodable payloads
// are skipped silently — parsing must never affect the proxied response.
func iterWireDocs(data []byte, streamed bool) []wireDoc {
	if !streamed {
		var doc wireDoc
		if err := json.Unmarshal(data, &doc); err != nil || !doc.hasSignal() {
			return nil
		}
		return []wireDoc{doc}
	}
	var docs []wireDoc
	_ = sse.Scan(bytes.NewReader(data), func(event sse.Event) (bool, error) {
		var doc wireDoc
		if json.Unmarshal(event.Data, &doc) == nil {
			docs = append(docs, doc)
		}
		return false, nil
	})
	return docs
}

// hasSignal keeps bare documents (error bodies, unknown envelopes) out of the
// stats.
func (d *wireDoc) hasSignal() bool {
	return d.Usage != nil || d.Message != nil || d.Response != nil ||
		len(d.Choices) > 0 || len(d.Content) > 0 || d.ContentBlock != nil || d.Item != nil
}
