package stats

import (
	"strings"
	"testing"
)

func TestParseUsageReportAnthropicStream(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":40,"cache_creation_input_tokens":5}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Rome\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":17}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rep := ParseUsage([]byte(sse), true)
	if rep.Input != 100 || rep.Output != 17 || rep.CacheRead != 40 || rep.CacheWrite != 5 {
		t.Fatalf("usage = %+v", rep)
	}
	if rep.ToolCalls != 1 {
		t.Fatalf("toolCalls = %d, want 1", rep.ToolCalls)
	}
}

func TestParseUsageReportOpenAIChatStream(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		``,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"f","arguments":""}}]}}]}`,
		``,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
		``,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"g","arguments":""}}]}}]}`,
		``,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":25}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	rep := ParseUsage([]byte(sse), true)
	if rep.Input != 50 || rep.Output != 9 || rep.CacheRead != 25 {
		t.Fatalf("usage = %+v", rep)
	}
	if rep.ToolCalls != 2 { // fragmented call_a counted once via id, call_b once
		t.Fatalf("toolCalls = %d, want 2", rep.ToolCalls)
	}
}

func TestParseUsageReportResponsesStream(t *testing.T) {
	sse := strings.Join([]string{
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","item":{"type":"function_call","name":"f"}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":30,"output_tokens":6,"input_tokens_details":{"cached_tokens":12}},"output":[{"type":"function_call"},{"type":"message"}]}}`,
		``,
	}, "\n")

	rep := ParseUsage([]byte(sse), true)
	if rep.Input != 30 || rep.Output != 6 || rep.CacheRead != 12 {
		t.Fatalf("usage = %+v", rep)
	}
	if rep.ToolCalls != 1 { // output array in completed must not double-count the added item
		t.Fatalf("toolCalls = %d, want 1", rep.ToolCalls)
	}
}

func TestParseUsageReportJSONDocuments(t *testing.T) {
	anthropic := `{"content":[{"type":"text"},{"type":"tool_use","id":"t1"}],"usage":{"input_tokens":11,"output_tokens":4,"cache_read_input_tokens":3}}`
	rep := ParseUsage([]byte(anthropic), false)
	if rep.Input != 11 || rep.Output != 4 || rep.CacheRead != 3 || rep.ToolCalls != 1 {
		t.Fatalf("anthropic usage = %+v", rep)
	}

	chat := `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"a"},{"id":"b"}]}}],"usage":{"prompt_tokens":8,"completion_tokens":2}}`
	rep = ParseUsage([]byte(chat), false)
	if rep.Input != 8 || rep.Output != 2 || rep.ToolCalls != 2 {
		t.Fatalf("chat usage = %+v", rep)
	}

	responses := `{"object":"response","output":[{"type":"function_call"},{"type":"function_call"}],"usage":{"input_tokens":7,"output_tokens":3}}`
	rep = ParseUsage([]byte(responses), false)
	if rep.Input != 7 || rep.Output != 3 || rep.ToolCalls != 2 {
		t.Fatalf("responses usage = %+v", rep)
	}

	errBody := `{"error":{"message":"overloaded"}}`
	if rep := ParseUsage([]byte(errBody), false); rep != (Usage{}) {
		t.Fatalf("error body produced stats: %+v", rep)
	}
}
