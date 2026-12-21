package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestResponsesToChatReplaysReasoning covers thinking models (DeepSeek) that
// reject tool loops unless every earlier assistant turn returns its
// reasoning_content.
func TestResponsesToChatReplaysReasoning(t *testing.T) {
	body := []byte(`{"input":[
		{"role":"user","content":"go"},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":null},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"calling"}]},
		{"type":"function_call","call_id":"a","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"ok"},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"dup"}],"content":[{"type":"reasoning_text","text":"again"}]},
		{"type":"function_call","call_id":"b","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"b","output":"ok"},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"orphan"}]},
		{"role":"user","content":"next"}
	]}`)
	out, err := ResponsesToChat(body, "m")
	if err != nil {
		t.Fatal(err)
	}
	var got openAIRequest
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 6 {
		t.Fatalf("messages = %d: %s", len(got.Messages), out)
	}
	first, second := got.Messages[1], got.Messages[3]
	if first.ReasoningContent != "plan" || first.Content != "calling" || len(first.ToolCalls) != 1 {
		t.Fatalf("text, call and reasoning must form one assistant turn: %s", out)
	}
	if second.ReasoningContent != "again" || len(second.ToolCalls) != 1 {
		t.Fatalf("reasoning content must win over its summary: %s", out)
	}
	if strings.Contains(string(out), "orphan") {
		t.Fatalf("reasoning must not attach to a user message: %s", out)
	}
}

// TestResponsesStreamReasoningSurvivesCodexReplay streams a thinking tool call
// to a Responses client, replays the finished items the way Codex does (it
// drops reasoning_text content and keeps the summary), and checks the chat
// request carries the reasoning back.
func TestResponsesStreamReasoningSurvivesCodexReplay(t *testing.T) {
	upstream := strings.Join([]string{
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think"},"finish_reason":null}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		``,
	}, "\n\n")
	var stream strings.Builder
	w := NewResponsesStreamFromChat(&stream, func() {}, "m")
	if err := w.Consume(strings.NewReader(upstream)); err != nil {
		t.Fatal(err)
	}
	w.Finish()

	input := []map[string]any{{"role": "user", "content": "go"}}
	for _, line := range strings.Split(stream.String(), "\n") {
		var event struct {
			Type string         `json:"type"`
			Item map[string]any `json:"item"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) != nil || event.Type != "response.output_item.done" {
			continue
		}
		delete(event.Item, "content") // Codex never replays reasoning_text
		input = append(input, event.Item)
	}
	input = append(input, map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "ok"})
	body, _ := json.Marshal(map[string]any{"input": input})
	out, err := ResponsesToChat(body, "m")
	if err != nil {
		t.Fatal(err)
	}
	var got openAIRequest
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 3 || got.Messages[1].ReasoningContent != "think" || len(got.Messages[1].ToolCalls) != 1 {
		t.Fatalf("reasoning lost across replay: %s", out)
	}
}
