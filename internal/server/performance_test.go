package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/denysvitali/llm-proxy/internal/shape"
)

func benchmarkServer(b *testing.B, fb *fakeOABackend) *Server {
	s := New(&config.Config{Backends: []config.BackendConfig{{Type: fb.name}}}, quietLogger(), nil, []backend.Backend{fb})
	b.Cleanup(func() { _ = s.Close() })
	return s
}

func BenchmarkCatalogRoute(b *testing.B) {
	fb := &fakeOABackend{name: "mock"}
	for i := range 2000 {
		fb.models = append(fb.models, fmt.Sprintf("vendor/model-%04d", i))
	}
	s := benchmarkServer(b, fb)
	if _, err := s.catalog(b.Context(), fb); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, ok := s.resolveChain(b.Context(), "vendor/model-1999"); !ok {
			b.Fatal("missing route")
		}
	}
}

// Include validation, dispatch, inspection, response relay and accounting.
// The in-process backend isolates proxy work from network and inference time.
func BenchmarkNative(b *testing.B) {
	for _, tc := range []struct{ name, path, field string }{
		{"Messages", "/v1/messages", "messages"},
		{"Chat", "/v1/chat/completions", "messages"},
		{"Responses", "/v1/responses", "input"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			fb := &fakeOABackend{name: "mock", body: `{"id":"ok","usage":{"input_tokens":10,"output_tokens":1}}`}
			body := fmt.Sprintf(`{"model":"mock/test","%s":[%s],"max_tokens":128}`, tc.field, benchmarkHistory())
			benchmarkRequest(b, fb, tc.path, body)
		})
	}
}

func BenchmarkShortChat(b *testing.B) {
	benchmarkRequest(b, &fakeOABackend{name: "mock", body: `{"id":"ok"}`}, "/v1/chat/completions", `{"model":"mock/test","messages":[{"role":"user","content":"hello"}]}`)
}

func BenchmarkClientTranslation(b *testing.B) {
	for _, tc := range []struct{ name, path string }{
		{"claude-code-cli-simple-1", "/v1/messages"},
		{"codex-cli-shell-1", "/v1/responses"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			data, err := os.ReadFile("testdata/transcripts/" + tc.name + "/request.json")
			if err != nil {
				b.Fatal(err)
			}
			var tr transcript
			if err := json.Unmarshal(data, &tr.request); err != nil {
				b.Fatal(err)
			}
			tr.request["model"] = json.RawMessage(`"mock/test"`)
			fb := &fakeOABackend{name: "mock", kinds: map[backend.Kind]bool{backend.KindOpenAIChat: true}, body: `{"id":"chat_1","model":"test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`}
			benchmarkRequest(b, fb, tc.path, tr.body(false))
		})
	}
}

func benchmarkRequest(b *testing.B, fb *fakeOABackend, path, body string) {
	b.Helper()
	h := benchmarkServer(b, fb).Handler()
	for b.Loop() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		if rec.Code != 200 {
			b.Fatal(rec.Body.String())
		}
		fb.gotReqs = fb.gotReqs[:0]
	}
}

func benchmarkHistory() string {
	const turn = `{"role":"user","content":[{"type":"text","text":"please continue"}]},{"role":"assistant","content":[{"type":"text","text":"here is the next step"}]},`
	return strings.TrimSuffix(strings.Repeat(turn, 256), ",")
}

func BenchmarkHistoryShape(b *testing.B) {
	data := []byte(`{"messages":[` + benchmarkHistory() + `]}`)
	for b.Loop() {
		if shape.Infer(data) == nil {
			b.Fatal("invalid shape")
		}
	}
}
