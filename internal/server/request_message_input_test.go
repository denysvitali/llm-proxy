package server

import (
	"testing"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

func TestRequestMessageInputBoundary(t *testing.T) {
	for _, api := range []struct {
		path string
		kind backend.Kind
	}{
		{"/v1/messages", backend.KindAnthropic},
		{"/v1/chat/completions", backend.KindOpenAIChat},
	} {
		for _, tc := range []struct {
			name, fields string
			valid        bool
		}{
			{"missing", ``, false},
			{"null", `,"messages":null`, false},
			{"empty", `,"messages":[]`, false},
			{"object", `,"messages":{}`, false},
			{"null entry", `,"messages":[null]`, false},
			{"string entry", `,"messages":["hello"]`, false},
			{"empty text", `,"messages":[{"role":"user","content":""}]`, true},
			{"whitespace", `,"messages":[{"role":"user","content":"  "}]`, true},
		} {
			t.Run(string(api.kind)+"/"+tc.name, func(t *testing.T) {
				requireNativeValidation(t, api.kind, api.path, `{"model":"alias"`+tc.fields+`}`, tc.valid)
			})
		}
	}
}

func TestNativeResponsesContinuationWithoutInput(t *testing.T) {
	requireNativeValidation(t, backend.KindOpenAIResponses, "/v1/responses", `{"model":"alias","previous_response_id":"resp_previous"}`, true)
}
