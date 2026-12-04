package minimaxtokenplan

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

func TestDefaultsAndSupports(t *testing.T) {
	c := New("", "k")
	if c.BaseURL != defaultBaseURL {
		t.Errorf("BaseURL = %q", c.BaseURL)
	}
	if got := New("https://api.minimaxi.com/", "k").BaseURL; got != "https://api.minimaxi.com" {
		t.Errorf("trailing slash kept: %q", got)
	}
	for _, kind := range []backend.Kind{backend.KindAnthropic, backend.KindOpenAIChat, backend.KindOpenAIResponses} {
		if !c.Supports(kind) {
			t.Errorf("%s not supported", kind)
		}
	}
}

func TestSendRoutesAndAuthenticatesPerKind(t *testing.T) {
	for _, tc := range []struct {
		kind backend.Kind
		path string
	}{
		{backend.KindAnthropic, anthropicPath},
		{backend.KindOpenAIChat, chatPath},
		{backend.KindOpenAIResponses, responsesPath},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != tc.path {
				t.Errorf("%s: path = %q, want %q", tc.kind, r.URL.Path, tc.path)
			}
			anthropic := tc.kind == backend.KindAnthropic
			if anthropic && (r.Header.Get("X-Api-Key") != "key" || r.Header.Get("Anthropic-Version") == "" || r.Header.Get("Authorization") != "") {
				t.Errorf("%s: wrong Anthropic auth headers %v", tc.kind, r.Header)
			}
			if !anthropic && (r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Api-Key") != "") {
				t.Errorf("%s: wrong bearer auth headers %v", tc.kind, r.Header)
			}
			_, _ = io.WriteString(w, `{}`)
		}))
		resp, err := New(srv.URL, "key").Send(context.Background(), &backend.Request{Kind: tc.kind, RawBody: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		srv.Close()
	}
	if _, err := New("", "").Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic}); err == nil {
		t.Error("missing key accepted")
	}
}

func TestModelsLiveAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != modelsPath || r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"MiniMax-M5"},{"id":"MiniMax-M4"}]}`)
	}))
	defer srv.Close()
	got, err := New(srv.URL, "good").Models(context.Background())
	if err != nil || !reflect.DeepEqual(got, []string{"MiniMax-M5", "MiniMax-M4"}) {
		t.Fatalf("live models = %v, %v", got, err)
	}
	got, err = New(srv.URL, "bad").Models(context.Background())
	if err != nil || !reflect.DeepEqual(got, fallbackModels) {
		t.Fatalf("fallback models = %v, %v", got, err)
	}
}

func TestUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != remainsPath {
			t.Errorf("path = %q", r.URL.Path)
		}
		switch r.Header.Get("Authorization") {
		case "Bearer good":
			_, _ = io.WriteString(w, `{"model_remains":[{"model_name":"MiniMax-M*","current_interval_total_count":100,"current_interval_usage_count":40,"end_time":1770000000000,"current_weekly_remaining_percent":75,"weekly_end_time":1770500000000}],"base_resp":{"status_code":0,"status_msg":"success"}}`)
		case "Bearer empty":
			_, _ = io.WriteString(w, `{"model_remains":[],"base_resp":{"status_code":0}}`)
		default:
			_, _ = io.WriteString(w, `{"base_resp":{"status_code":1004,"status_msg":"login fail"}}`)
		}
	}))
	defer srv.Close()

	usage, err := New(srv.URL, "good").Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q := usage.Quota
	if q == nil || q.FiveHour.RemainingPercent == nil || *q.FiveHour.RemainingPercent != 40 || q.Weekly.RemainingPercent == nil || *q.Weekly.RemainingPercent != 75 || q.FiveHour.ResetAtMS == nil {
		t.Fatalf("quota = %+v", q)
	}
	if usage, err := New(srv.URL, "empty").Usage(context.Background()); err != nil || usage.Quota != nil {
		t.Fatalf("empty usage = %+v, %v", usage, err)
	}
	if _, err := New(srv.URL, "bad").Usage(context.Background()); !errors.Is(err, ErrUsageUnauthorized) {
		t.Fatalf("err = %v, want unauthorized", err)
	}
}
