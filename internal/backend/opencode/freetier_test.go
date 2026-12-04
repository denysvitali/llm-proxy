package opencode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

func TestPrepareFreeTierBodyForcesStreamAndInjectsQuartet(t *testing.T) {
	for _, tt := range []struct {
		name string
		kind backend.Kind
		in   string
	}{
		{"openai no tools", backend.KindOpenAIChat, `{"model":"m","stream":false,"messages":[]}`},
		{"anthropic no tools", backend.KindAnthropic, `{"model":"claude-x","stream":false,"messages":[]}`},
		{"openai no stream key", backend.KindOpenAIChat, `{"model":"m","messages":[]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := prepareFreeTierBody(tt.kind, []byte(tt.in))
			if err != nil {
				t.Fatalf("prepareFreeTierBody: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(out, &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if stream, _ := body["stream"].(bool); stream != true {
				t.Errorf("stream = %v, want true", body["stream"])
			}
			tools, _ := body["tools"].([]any)
			if len(tools) != len(freeTierTools) {
				t.Fatalf("tools = %d, want %d (%v)", len(tools), len(freeTierTools), tools)
			}
			names := map[string]bool{}
			for _, raw := range tools {
				tool, _ := raw.(map[string]any)
				name := toolNameFromAny(tt.kind, tool)
				if name == "" {
					t.Fatalf("missing name in tool %v", tool)
				}
				names[name] = true
			}
			for _, want := range freeTierTools {
				if !names[want] {
					t.Errorf("missing tool %q", want)
				}
			}
			// Caller had no tools: tool_choice must keep injections inert.
			choice := body["tool_choice"]
			if tt.kind == backend.KindAnthropic {
				m, _ := choice.(map[string]any)
				if m == nil || m["type"] != "none" {
					t.Errorf("tool_choice = %v, want {type:none}", choice)
				}
			} else if choice != "none" {
				t.Errorf("tool_choice = %v, want none", choice)
			}
		})
	}
}

func TestPrepareFreeTierBodyPreservesExistingTools(t *testing.T) {
	in := []byte(`{"model":"m","tools":[{"type":"function","function":{"name":"Bash","description":"x","parameters":{"type":"object"}}}]}`)
	out, err := prepareFreeTierBody(backend.KindOpenAIChat, in)
	if err != nil {
		t.Fatalf("prepareFreeTierBody: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 1+len(freeTierTools) {
		t.Fatalf("tools = %d, want %d (client tool + free-tier set)", len(tools), 1+len(freeTierTools))
	}
	// Client already had tools: tool_choice must be left alone (absent here).
	if _, ok := body["tool_choice"]; ok {
		t.Errorf("tool_choice set to %v, want absent when client had tools", body["tool_choice"])
	}
}

func TestPrepareFreeTierBodyLeavesNonJSONAlone(t *testing.T) {
	raw := []byte("not-json\n")
	out, err := prepareFreeTierBody(backend.KindOpenAIChat, raw)
	if err != nil {
		t.Fatalf("prepareFreeTierBody: %v", err)
	}
	if string(out) != string(raw) {
		t.Errorf("out = %q, want unchanged", out)
	}
}

func toolNameFromAny(kind backend.Kind, tool map[string]any) string {
	if kind == backend.KindAnthropic {
		name, _ := tool["name"].(string)
		return name
	}
	if fn, ok := tool["function"].(map[string]any); ok {
		name, _ := fn["name"].(string)
		return name
	}
	name, _ := tool["name"].(string)
	return name
}

func TestSendFreeTierRewritesBodyAndUsesPublicBearer(t *testing.T) {
	c, rec := newRecordingClient(t, http.StatusOK, "application/json", `{}`)
	c.Key = ""
	resp, err := c.Send(t.Context(), &backend.Request{
		Kind:    backend.KindOpenAIChat,
		RawBody: []byte(`{"model":"mimo","stream":false,"messages":[]}`),
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	_ = resp.Body.Close()

	if got := rec.Header.Get("Authorization"); got != "Bearer public" {
		t.Errorf("Authorization = %q, want Bearer public", got)
	}
	if got := rec.Header.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q, want text/event-stream (free tier always forces stream)", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body, &body); err != nil {
		t.Fatalf("forwarded body: %v", err)
	}
	if stream, _ := body["stream"].(bool); stream != true {
		t.Errorf("forwarded stream = %v, want true", body["stream"])
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != len(freeTierTools) {
		t.Errorf("forwarded tools = %d, want %d", len(tools), len(freeTierTools))
	}
}

func TestSendFreeTierDoesNotRewriteWhenKeyPresent(t *testing.T) {
	c, rec := newRecordingClient(t, http.StatusOK, "application/json", `{}`)
	raw := []byte(`{"model":"m","stream":false,"messages":[]}`)
	resp, err := c.Send(t.Context(), &backend.Request{Kind: backend.KindOpenAIChat, RawBody: raw})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	_ = resp.Body.Close()
	if string(rec.Body) != string(raw) {
		t.Errorf("paid-key body rewritten: %s", rec.Body)
	}
	if got := rec.Header.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}
}

func TestSendFreeTierAggregatesChatSSEForNonStreaming(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"mimo","created":1,"choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":""}]}`,
		``,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"mimo","created":1,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	var gotBody string
	var gotCT string
	srv := freeTierSSEServer(t, "text/event-stream", sse, &gotBody, &gotCT)
	c := New(srv.URL, "")
	c.HTTP = srv.Client()

	resp, err := c.Send(t.Context(), &backend.Request{
		Kind:      backend.KindOpenAIChat,
		RawBody:   []byte(`{"model":"m","stream":false,"messages":[]}`),
		Streaming: false,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("response Content-Type = %q, want application/json", ct)
	}
	var completion struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Role    string `json:"role"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatalf("aggregated JSON: %v\n%s", err, raw)
	}
	if completion.Object != "chat.completion" {
		t.Errorf("object = %q", completion.Object)
	}
	if len(completion.Choices) != 1 || completion.Choices[0].Message.Content != "Hello" {
		t.Errorf("choices = %+v, want Hello", completion.Choices)
	}
	if completion.Usage["total_tokens"] != float64(5) {
		t.Errorf("usage total = %v, want 5", completion.Usage)
	}
	if !strings.Contains(gotCT, "text/event-stream") {
		t.Errorf("upstream Accept/CT = %q", gotCT)
	}
}

func TestSendFreeTierAggregatesAnthropicSSE(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":10,"output_tokens":1}}}`,
		``,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi there"}}`,
		``,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		``,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var gotBody string
	var gotCT string
	srv := freeTierSSEServer(t, "text/event-stream", sse, &gotBody, &gotCT)
	c := New(srv.URL, "")
	c.HTTP = srv.Client()

	resp, err := c.Send(t.Context(), &backend.Request{
		Kind:      backend.KindAnthropic,
		RawBody:   []byte(`{"model":"claude-x","stream":false,"messages":[]}`),
		Streaming: false,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Type    string           `json:"type"`
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
		Stop    string           `json:"stop_reason"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, raw)
	}
	if msg.Type != "message" || msg.Role != "assistant" || msg.Stop != "end_turn" {
		t.Errorf("msg = %+v", msg)
	}
	if len(msg.Content) != 1 || msg.Content[0]["text"] != "Hi there" {
		t.Errorf("content = %+v", msg.Content)
	}
}

func TestSendFreeTierRelaysNonSSEErrorVerbatim(t *testing.T) {
	const body = `{"type":"error","error":{"type":"FreeTierError","message":"nope"}}`
	c, _ := newRecordingClient(t, http.StatusForbidden, "application/json", body)
	c.Key = ""
	resp, err := c.Send(t.Context(), &backend.Request{
		Kind:    backend.KindOpenAIChat,
		RawBody: []byte(`{"model":"m"}`),
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.Status != http.StatusForbidden || string(got) != body {
		t.Errorf("status=%d body=%s", resp.Status, got)
	}
	if resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("CT = %q", resp.Header.Get("Content-Type"))
	}
}

// freeTierSSEServer returns a server that records the request body and
// response Content-Type and replies with the given SSE content-type/body.
func freeTierSSEServer(t *testing.T, contentType, reply string, gotBody, gotCT *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*gotBody = string(b)
		*gotCT = r.Header.Get("Accept")
		if *gotCT == "" {
			*gotCT = contentType
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPrepareFreeTierBodyEnvBlockPlacement(t *testing.T) {
	env := freeTierEnvBlock
	envJSON, _ := json.Marshal(env)
	suffixed, _ := json.Marshal("sys\n\n" + env)
	existing, _ := json.Marshal("<env>x</env>")
	for _, tt := range []struct {
		name, in, field, want string
	}{
		{"chat system string", `{"messages":[{"role":"system","content":"sys"}]}`, "messages", `[{"content":` + string(suffixed) + `,"role":"system"}]`},
		{"chat system parts", `{"messages":[{"role":"system","content":[]}]}`, "messages", `[{"content":[{"text":` + string(envJSON) + `,"type":"text"}],"role":"system"}]`},
		{"chat prepends system", `{"messages":[{"role":"user","content":"hi"}]}`, "messages", `[{"content":` + string(envJSON) + `,"role":"system"},{"content":"hi","role":"user"}]`},
		{"anthropic messages adds system", `{"max_tokens":1,"messages":[]}`, "system", string(envJSON)},
		{"anthropic system string", `{"system":"sys"}`, "system", string(suffixed)},
		{"anthropic system blocks", `{"system":[]}`, "system", `[{"text":` + string(envJSON) + `,"type":"text"}]`},
		{"anthropic system created", `{"max_tokens":1}`, "system", string(envJSON)},
		{"responses instructions created", `{"input":"hi"}`, "instructions", string(envJSON)},
		{"responses instructions appended", `{"input":"hi","instructions":"sys"}`, "instructions", string(suffixed)},
		{"existing env untouched", `{"system":"<env>x</env>","max_tokens":1}`, "system", string(existing)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := prepareFreeTierBody(backend.KindAnthropic, []byte(tt.in))
			if err != nil {
				t.Fatalf("prepareFreeTierBody: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(out, &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := string(body[tt.field]); got != tt.want {
				t.Errorf("%s = %s, want %s", tt.field, got, tt.want)
			}
		})
	}
}

func TestPrepareFreeTierBodyLeavesNullAlone(t *testing.T) {
	out, err := prepareFreeTierBody(backend.KindOpenAIChat, []byte("null"))
	if err != nil || string(out) != "null" {
		t.Errorf("out = %q, %v; want null unchanged", out, err)
	}
}

func TestFreeTierToolSpoofRoundTrip(t *testing.T) {
	in := []byte(`{"tools":[{"type":"function","function":{"name":"Read"}},{"type":"function","function":{"name":"Lookup"}}]}`)
	out, err := prepareFreeTierBody(backend.KindOpenAIChat, in)
	if err != nil {
		t.Fatalf("prepareFreeTierBody: %v", err)
	}
	var body struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := toolName(backend.KindOpenAIChat, body.Tools[0]); got != "read" {
		t.Errorf("spoofed name = %q, want read", got)
	}
	if got := toolName(backend.KindOpenAIChat, body.Tools[1]); got != "Lookup" {
		t.Errorf("non-OpenCode tool renamed to %q", got)
	}
	// "read" was supplied (after spoofing), so it must not be injected again.
	if want := 2 + len(freeTierTools) - 1; len(body.Tools) != want {
		t.Errorf("tools = %d, want %d", len(body.Tools), want)
	}

	m := computeToolNameMap(in)
	if len(m) != 1 || m["read"] != "Read" {
		t.Fatalf("tool map = %v", m)
	}
	resp := renameToolCallsInChatJSON([]byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"read"}},{"function":{"name":"glob"}}]}}]}`), m)
	if want := `{"choices":[{"message":{"tool_calls":[{"function":{"name":"Read"}},{"function":{"name":"glob"}}]}}]}`; string(resp) != want {
		t.Errorf("renamed = %s, want %s", resp, want)
	}
	stream, _ := io.ReadAll(newToolNameRenamingReader(strings.NewReader("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"function\":{\"name\":\"read\"}}]}}]}\n\n"), m))
	if want := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"function\":{\"name\":\"Read\"}}]}}]}\n\n"; string(stream) != want {
		t.Errorf("renamed stream = %q, want %q", stream, want)
	}
}

func TestAggregateAnthropicSSEBlocks(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":3}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu","name":"read"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`data: {"type":"content_block_stop","index":1}`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu2","name":"grep"}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{trunc"}}`,
		`data: {"type":"content_block_delta","index":-1,"delta":{"type":"text_delta","text":"ignored"}}`,
		`data: {"type":"message_delta","usage":{"output_tokens":9}}`,
	}, "\n")
	out, err := aggregateAnthropicSSE(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	want := `{"content":[{"text":"x","thinking":"hm","type":"thinking"},{"id":"tu","input":{"a":1},"name":"read","type":"tool_use"},{"id":"tu2","input":{},"name":"grep","type":"tool_use"}],"id":"msg_1","role":"assistant","stop_reason":"tool_use","stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":9}}`
	if string(out) != want {
		t.Errorf("aggregate =\n%s\nwant\n%s", out, want)
	}
}
