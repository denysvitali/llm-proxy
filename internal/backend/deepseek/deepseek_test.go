package deepseek

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

var _ backend.Backend = (*Client)(nil)

func TestRegistrationAndDefaults(t *testing.T) {
	b, err := backend.New("deepseek", backend.Options{APIKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	client := b.(*Client)
	if client.Name() != "deepseek" || client.BaseURL != defaultBaseURL {
		t.Fatalf("name=%s base=%s", client.Name(), client.BaseURL)
	}
	if got := New("https://example.test/", "k").BaseURL; got != "https://example.test" {
		t.Fatal(got)
	}
	for kind, want := range map[backend.Kind]bool{
		backend.KindAnthropic: true, backend.KindOpenAIChat: true, backend.KindOpenAIResponses: false, "": false,
	} {
		if client.Supports(kind) != want {
			t.Errorf("Supports(%q) != %v", kind, want)
		}
	}
}

func TestSendNativeEndpoints(t *testing.T) {
	const body = `{"model":"deepseek-flash","messages":[]}`
	for kind, path := range map[backend.Kind]string{
		backend.KindOpenAIChat: "/chat/completions",
		backend.KindAnthropic:  "/anthropic/v1/messages",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, _ := io.ReadAll(r.Body)
			if r.Method != http.MethodPost || r.URL.Path != path || string(got) != body || r.Header.Get("Authorization") != "Bearer secret" {
				t.Errorf("%s: got %s %s auth=%q body=%s", kind, r.Method, r.URL.Path, r.Header.Get("Authorization"), got)
			}
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Errorf("%s: Accept=%q", kind, r.Header.Get("Accept"))
			}
			_, _ = io.WriteString(w, "ok")
		}))
		resp, err := New(server.URL, "secret").Send(context.Background(), &backend.Request{Kind: kind, RawBody: []byte(body), Streaming: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		server.Close()
	}
}

func TestSendRejectsWithoutKeyOrUnsupportedKind(t *testing.T) {
	ctx := context.Background()
	if _, err := New("", "").Send(ctx, &backend.Request{Kind: backend.KindOpenAIChat}); !backend.IsTerminal(err) {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := New("", "k").Send(ctx, &backend.Request{Kind: backend.KindOpenAIResponses}); !backend.IsTerminal(err) {
		t.Fatalf("responses kind: %v", err)
	}
}

func TestModels(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("got %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-flash"},{"id":"deepseek-v4-pro"}]}`)
	}))
	defer server.Close()
	models, err := New(server.URL, "secret").Models(context.Background())
	if err != nil || !reflect.DeepEqual(models, []string{"deepseek-flash", "deepseek-v4-pro"}) {
		t.Fatalf("models=%v err=%v", models, err)
	}
	status = http.StatusUnauthorized
	var httpErr *HTTPError
	if _, err := New(server.URL, "secret").Models(context.Background()); !errors.As(err, &httpErr) || httpErr.Status != status {
		t.Fatalf("err=%v", err)
	}
}
