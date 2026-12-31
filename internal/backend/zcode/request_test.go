package zcode

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTransformStartPlanRequestAddsGatewayIdentityAndCacheControl(t *testing.T) {
	original := []byte(`{"model":"glm-5.3-flash","system":[{"type":"text","text":"client system"}],"messages":[{"role":"user","content":"hello"}]}`)
	transformed := transformStartPlanRequest(original, zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"})

	var body map[string]any
	if err := json.Unmarshal(transformed, &body); err != nil {
		t.Fatalf("decode transformed request: %v", err)
	}
	system, ok := body["system"].([]any)
	if !ok || len(system) != 3 {
		t.Fatalf("system blocks = %#v, want 3 blocks", body["system"])
	}
	encodedSystem, _ := json.Marshal(system)
	for i, want := range []string{"You are ZCode, an interactive agent", "\nYou are an agent working with the user", "\n\nWrite code that reads like the surrounding code"} {
		block := system[i].(map[string]any)
		if text, _ := block["text"].(string); !strings.HasPrefix(text, want) || strings.HasSuffix(text, "\n") {
			t.Errorf("system block %d = %q, want prefix %q and no trailing newline", i, text, want)
		}
		if _, cached := block["cache_control"]; cached != (i > 0) {
			t.Errorf("system block %d cached = %v", i, cached)
		}
	}
	if strings.Contains(string(encodedSystem), "client system") {
		t.Errorf("system blocks leak the inbound client prompt: %s", encodedSystem)
	}
	if got := body["model"]; got != "GLM-5.3-Flash" {
		t.Errorf("model = %v, want canonical GLM-5.3-Flash", got)
	}
	if got := body["max_tokens"]; got != float64(128000) {
		t.Errorf("max_tokens = %v, want captured value 128000", got)
	}
	if thinking, _ := body["thinking"].(map[string]any); thinking["type"] != "enabled" {
		t.Errorf("thinking = %#v, want enabled", body["thinking"])
	}
	if output, _ := body["output_config"].(map[string]any); output["effort"] != "max" {
		t.Errorf("output_config = %#v, want max effort", body["output_config"])
	}
	messages := body["messages"].([]any)
	message := messages[0].(map[string]any)
	content := message["content"].([]any)
	block := content[0].(map[string]any)
	cache := block["cache_control"].(map[string]any)
	if cache["type"] != "ephemeral" {
		t.Errorf("cache_control = %#v, want ephemeral", cache)
	}
}

func TestTransformStartPlanRequestReplacesArraySystemPrompt(t *testing.T) {
	original := []byte(`{"model":"glm-5.3-flash","system":[{"type":"text","text":"You are Claude Code"},{"type":"text","text":"client-only instructions"}],"messages":[{"role":"user","content":"hello"}]}`)
	transformed := transformStartPlanRequest(original, zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"})

	if strings.Contains(string(transformed), "Claude Code") || strings.Contains(string(transformed), "client-only instructions") {
		t.Fatalf("transformed body leaks the inbound client system prompt: %s", transformed)
	}
	var body map[string]any
	if err := json.Unmarshal(transformed, &body); err != nil {
		t.Fatalf("decode transformed request: %v", err)
	}
	system, ok := body["system"].([]any)
	if !ok || len(system) != 3 {
		t.Fatalf("system blocks = %#v, want the captured 3-block ZCode envelope", body["system"])
	}
}

func TestTransformStartPlanRequestPreservesMalformedBody(t *testing.T) {
	original := []byte(`{"model":`)
	if got := transformStartPlanRequest(original, zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"}); string(got) != string(original) {
		t.Errorf("malformed body changed to %q", got)
	}
}

func TestTransformStartPlanRequestReplacesClientMetadata(t *testing.T) {
	// Claude Code stamps metadata.user_id with user_<hash>_account_<uuid>_
	// session_<uuid>; the official client replaces it with a device identity
	// JSON string and drops every other metadata key. The transform must do
	// the same so client identifiers never reach the plan gateway.
	original := []byte(`{"model":"glm-5.3-flash","metadata":{"user_id":"user_5f3a_account_1e2d3c4b-5a6b-7c8d-9e0f-1a2b3c4d5e6f_session_0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0","other":"keep-out"},"messages":[]}`)
	transformed := transformStartPlanRequest(original, zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"})

	var body map[string]any
	if err := json.Unmarshal(transformed, &body); err != nil {
		t.Fatalf("decode transformed request: %v", err)
	}
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("metadata = %#v, want object", body["metadata"])
	}
	wantUserID := `{"device_id":"device-mid","account_uuid":"","session_id":"session-1"}`
	if got := metadata["user_id"]; got != wantUserID {
		t.Errorf("metadata.user_id = %v, want %s", got, wantUserID)
	}
	if len(metadata) != 1 {
		t.Errorf("metadata = %#v, want exactly the user_id key", metadata)
	}
	if strings.Contains(string(transformed), "_account_") || strings.Contains(string(transformed), "keep-out") {
		t.Errorf("transformed body leaks client identifiers: %s", transformed)
	}
}

func TestTransformStartPlanRequestAddsMetadataWhenClientSentNone(t *testing.T) {
	// The official client always emits metadata.user_id for Anthropic model
	// requests, so requests without inbound metadata gain the device identity.
	original := []byte(`{"model":"glm-5.3-flash","messages":[]}`)
	transformed := transformStartPlanRequest(original, zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"})

	var body map[string]any
	if err := json.Unmarshal(transformed, &body); err != nil {
		t.Fatalf("decode transformed request: %v", err)
	}
	metadata, ok := body["metadata"].(map[string]any)
	if !ok || metadata["user_id"] != `{"device_id":"device-mid","account_uuid":"","session_id":"session-1"}` {
		t.Fatalf("metadata = %#v, want synthesized device identity", body["metadata"])
	}
}

func TestTransformStartPlanRequestCanonicalizesAndPassesThroughModels(t *testing.T) {
	for _, test := range []struct {
		name  string
		model string
		want  string
	}{
		{name: "known lowercase", model: "glm-5.3-flash", want: "GLM-5.3-Flash"},
		{name: "newest model", model: "glm-5.4", want: "GLM-5.4"},
		{name: "known with whitespace", model: " glm-5.3-flash ", want: "GLM-5.3-Flash"},
		{name: "already canonical", model: "GLM-5.3-Flash", want: "GLM-5.3-Flash"},
		{name: "start plan legacy model", model: "glm-5.2", want: "GLM-5.2"},
		{name: "start plan turbo model", model: "glm-5-turbo", want: "GLM-5-Turbo"},
		{name: "unknown model passes through", model: "glm-4.7", want: "glm-4.7"},
	} {
		t.Run(test.name, func(t *testing.T) {
			transformed := transformStartPlanRequest([]byte(`{"model":"`+strings.TrimSpace(test.model)+`","messages":[]}`), zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"})
			var body map[string]any
			if err := json.Unmarshal(transformed, &body); err != nil {
				t.Fatalf("decode transformed request: %v", err)
			}
			if got := body["model"]; got != test.want {
				t.Errorf("model = %v, want %v", got, test.want)
			}
		})
	}
}

func TestInsertSessionContext(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ name, messages, want string }{
		{"single turn", `[{"role":"user"}]`, "user system"},
		{"before the first reply", `[{"role":"user"},{"role":"assistant"},{"role":"user"}]`, "user system assistant user"},
		{"after consecutive user messages", `[{"role":"user"},{"role":"user"},{"role":"assistant"}]`, "user user system assistant"},
		{"after a leading system message", `[{"role":"system"},{"role":"user"}]`, "system user system"},
		{"no user message", `[{"role":"assistant"}]`, "assistant"},
		{"empty", `[]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var messages []any
			if err := json.Unmarshal([]byte(tc.messages), &messages); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"messages": messages}
			insertSessionContext(request, "GLM-5.4", now)
			var roles []string
			for _, raw := range request["messages"].([]any) {
				message := raw.(map[string]any)
				roles = append(roles, message["role"].(string))
				content, inserted := message["content"].([]any)
				if !inserted {
					continue
				}
				text := content[0].(map[string]any)["text"].(string)
				if !strings.HasPrefix(text, "# Environment\n") ||
					!strings.HasSuffix(text, "\n\nYou are powered by the model named account:zai-start-plan/GLM-5.4.\n\nToday's date is 2026-12-31.") {
					t.Errorf("session context = %q", text)
				}
			}
			if got := strings.Join(roles, " "); got != tc.want {
				t.Errorf("roles = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTransformStartPlanRequestOmitsModelLineWithoutModel(t *testing.T) {
	transformed := transformStartPlanRequest([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), zcodeIdentity{DeviceMid: "device-mid", SessionID: "session-1"})
	if strings.Contains(string(transformed), "powered by the model named") {
		t.Errorf("model line present without a model: %s", transformed)
	}
}
