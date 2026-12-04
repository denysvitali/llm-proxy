package translate

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// sseFrames joins payloads into a well-formed SSE body.
func sseFrames(payloads ...string) string {
	var b strings.Builder
	for _, payload := range payloads {
		b.WriteString("data: " + payload + "\n\n")
	}
	return b.String()
}

func TestAggregateChatStream(t *testing.T) {
	body := sseFrames(
		`{"id":"chatcmpl-1","model":"mimo","created":7,"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think"}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"Hel"}},{"index":1,"delta":{"content":"other choice"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"lo","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read","arguments":"{\"p\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}},{"index":1,"id":"call_b","function":{"name":"glob","arguments":{"q":"*"}}}]}}]}`,
		// Index 0 reused for a different call starts a new one.
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_c","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"cost":0.1}}`,
		`not json`,
		`[DONE]`,
		`{"choices":[{"index":0,"delta":{"content":"after done"}}]}`,
	)
	out, err := AggregateChatStream(strings.NewReader(body))
	if err != nil {
		t.Fatalf("AggregateChatStream: %v", err)
	}
	want := `{"id":"chatcmpl-1","object":"chat.completion","created":7,"model":"mimo","choices":[{"index":0,"message":{"role":"assistant","content":"Hello","reasoning_content":"think","tool_calls":[` +
		`{"id":"call_a","type":"function","function":{"name":"read","arguments":"{\"p\":1}"}},` +
		`{"id":"call_b","type":"function","function":{"name":"glob","arguments":"{\"q\":\"*\"}"}},` +
		`{"id":"call_c","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],` +
		`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"cost":0.1}}`
	if string(out) != want {
		t.Errorf("aggregate =\n%s\nwant\n%s", out, want)
	}
}

func TestAggregateChatStreamDefaults(t *testing.T) {
	// No blank lines between events, no id/created/usage, no [DONE].
	body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"refusal\":\"no\"}}]}\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n"
	out, err := AggregateChatStream(strings.NewReader(body))
	if err != nil {
		t.Fatalf("AggregateChatStream: %v", err)
	}
	var got struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Choices []struct {
			Message      chatMessageOut `json:"message"`
			FinishReason string         `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if !strings.HasPrefix(got.ID, "chatcmpl-") || got.Created <= 0 {
		t.Errorf("id/created = %q/%d, want generated", got.ID, got.Created)
	}
	message := got.Choices[0].Message
	if message.Content != "x" || message.Refusal == nil || *message.Refusal != "no" || got.Choices[0].FinishReason != "stop" {
		t.Errorf("choice = %+v", got.Choices[0])
	}
	if got.Usage["prompt_tokens"] != 0 || got.Usage["total_tokens"] != 0 || len(got.Usage) != 3 {
		t.Errorf("usage = %v, want zero counts", got.Usage)
	}
}

func TestAggregateAnthropicStream(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-x","content":[],"usage":{"input_tokens":3,"cache_read_input_tokens":2}}}`,
		`data: {"type":"ping"}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"mismatched"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu","name":"read","input":{}}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`data: {"type":"content_block_stop","index":1}`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu2","name":"grep"}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{trunc"}}`,
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"tu3","name":"glob","input":{"q":"*"}}}`,
		`data: {"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":"late"}}`,
		`data: {"type":"content_block_delta","index":-1,"delta":{"type":"text_delta","text":"ignored"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"stop_sequence","stop_sequence":"END"},"usage":{"output_tokens":9}}`,
		`data: {"type":"message_stop"}`,
		`data: {"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":" after stop"}}`,
	}, "\n\n")
	out, err := AggregateAnthropicStream(strings.NewReader(body))
	if err != nil {
		t.Fatalf("AggregateAnthropicStream: %v", err)
	}
	want := `{"id":"msg_1","type":"message","role":"assistant","content":[` +
		`{"signature":"sig","thinking":"hm","type":"thinking"},` +
		`{"id":"tu","input":{"a":1},"name":"read","type":"tool_use"},` +
		`{"id":"tu2","input":{},"name":"grep","type":"tool_use"},` +
		`{"id":"tu3","input":{"q":"*"},"name":"glob","type":"tool_use"},` +
		`{"text":"late","type":"text"}],` +
		`"stop_reason":"stop_sequence","stop_sequence":"END","model":"claude-x","usage":{"cache_read_input_tokens":2,"input_tokens":3,"output_tokens":9}}`
	if string(out) != want {
		t.Errorf("aggregate =\n%s\nwant\n%s", out, want)
	}
}

func TestAggregateAnthropicStreamDefaults(t *testing.T) {
	// A bare tool block without message_start or stop_reason.
	body := sseFrames(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu","name":"read"}}`)
	out, err := AggregateAnthropicStream(strings.NewReader(body))
	if err != nil {
		t.Fatalf("AggregateAnthropicStream: %v", err)
	}
	var got AnthropicMessageOut
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if !strings.HasPrefix(got.ID, "msg_") || got.StopReason == nil || *got.StopReason != "tool_use" || got.StopSequence != nil {
		t.Errorf("message = %s", out)
	}
	if strings.Contains(string(out), `"model"`) {
		t.Errorf("model emitted without an upstream model: %s", out)
	}

	out, err = AggregateAnthropicStream(strings.NewReader(sseFrames(`{"type":"ping"}`)))
	if err != nil {
		t.Fatalf("ping-only stream: %v", err)
	}
	if want := `"content":[{"text":"","type":"text"}]`; !strings.Contains(string(out), want) {
		t.Errorf("empty stream content = %s, want %s", out, want)
	}
}

func TestAggregateStreamFailures(t *testing.T) {
	for _, tt := range []struct {
		name      string
		aggregate func(string) ([]byte, error)
		body      string
		upstream  *UpstreamError // nil: any non-upstream error
		ok        bool
	}{
		{"chat done only", aggregateChatString, sseFrames("[DONE]"), nil, true},
		{"chat finish only", aggregateChatString, sseFrames(`{"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`), nil, true},
		{"chat silent", aggregateChatString, ": keepalive\n\n", nil, false},
		{"chat role only", aggregateChatString, sseFrames(`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`), nil, false},
		{"chat error chunk", aggregateChatString, sseFrames(`{"choices":[{"index":0,"delta":{"content":"x"}}]}`, `{"error":{"type":"overloaded_error","message":"busy"}}`),
			&UpstreamError{Type: "overloaded_error", Message: "busy"}, false},
		{"anthropic event", aggregateAnthropicString, sseFrames(`{"type":"ping"}`), nil, true},
		{"anthropic silent", aggregateAnthropicString, sseFrames("[DONE]"), nil, false},
		{"anthropic error event", aggregateAnthropicString, sseFrames(`{"type":"message_start","message":{}}`, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`),
			&UpstreamError{Type: "overloaded_error", Message: "busy"}, false},
		{"anthropic bare error event", aggregateAnthropicString, sseFrames(`{"type":"error"}`),
			&UpstreamError{Type: "api_error", Message: "upstream stream failed"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.aggregate(tt.body)
			if tt.ok {
				if err != nil {
					t.Fatalf("err = %v, want success", err)
				}
				return
			}
			if err == nil {
				t.Fatal("err = nil, want failure")
			}
			var upstream *UpstreamError
			isUpstream := errors.As(err, &upstream)
			if tt.upstream == nil {
				if isUpstream {
					t.Errorf("err = %#v, want a non-upstream failure", upstream)
				}
				return
			}
			if !isUpstream || upstream.Type != tt.upstream.Type || upstream.Message != tt.upstream.Message {
				t.Errorf("err = %v, want upstream %v", err, tt.upstream)
			}
		})
	}
}

func TestAggregateAnthropicStreamBlockLimit(t *testing.T) {
	var b strings.Builder
	for i := 0; i <= maxTranslatedStreamItems; i++ {
		b.WriteString(`data: {"type":"content_block_delta","index":` + strconv.Itoa(i) + `,"delta":{"type":"text_delta","text":"x"}}` + "\n\n")
	}
	if _, err := AggregateAnthropicStream(strings.NewReader(b.String())); err == nil {
		t.Fatal("stream over the block limit succeeded")
	}
}

func TestStreamAggregateProgressString(t *testing.T) {
	for progress, want := range map[streamAggregateProgress]string{
		streamAggregateSilent: "silent", streamAggregateEvents: "events", streamAggregateDone: "done", 9: "streamAggregateProgress(9)",
	} {
		if got := progress.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", progress, got, want)
		}
	}
}

func aggregateChatString(body string) ([]byte, error) {
	return AggregateChatStream(strings.NewReader(body))
}

func aggregateAnthropicString(body string) ([]byte, error) {
	return AggregateAnthropicStream(strings.NewReader(body))
}
