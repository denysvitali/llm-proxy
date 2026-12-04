package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	codexbackend "github.com/denysvitali/llm-proxy/internal/backend/codex"
	grokbackend "github.com/denysvitali/llm-proxy/internal/backend/grok"
	workbuddybackend "github.com/denysvitali/llm-proxy/internal/backend/workbuddy"
	"github.com/denysvitali/llm-proxy/internal/config"
)

func TestLoginPagesAreWebOnly(t *testing.T) {
	for _, tt := range []struct {
		name     string
		path     string
		accounts func(dir string) AccountProviders
		want     []string
	}{
		{
			name: "codex",
			path: "/login/codex",
			accounts: func(dir string) AccountProviders {
				return AccountProviders{Codex: codexbackend.NewManager(filepath.Join(dir, "codex-auth.json"))}
			},
			want: []string{"Sign in to Codex", "Sign in with ChatGPT", "one-time device code"},
		},
		{
			name: "grok",
			path: "/login",
			accounts: func(dir string) AccountProviders {
				return AccountProviders{Grok: grokbackend.NewManager(filepath.Join(dir, "grok-auth.json"))}
			},
			want: []string{"Sign in to Grok", "Sign in with xAI", "device authorization"},
		},
		{
			name: "workbuddy",
			path: "/login/workbuddy",
			accounts: func(dir string) AccountProviders {
				return AccountProviders{WorkBuddy: workbuddybackend.NewManager(filepath.Join(dir, "workbuddy-auth.json"))}
			},
			want: []string{"Sign in with WorkBuddy"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolatePrometheus(t)
			cfg := &config.Config{Server: config.ServerConfig{Listen: "127.0.0.1:8090"}}
			s := NewWithDependencies(Dependencies{Config: cfg, Logger: quietLogger(), Accounts: tt.accounts(t.TempDir())})
			rec := httptestGet(t, s, tt.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("login page does not contain %q", want)
				}
			}
		})
	}
}

func TestLoginRoutesWithoutAccountAreUnavailable(t *testing.T) {
	isolatePrometheus(t)
	s := NewWithDependencies(Dependencies{Config: &config.Config{}, Logger: quietLogger()})
	for _, path := range []string{"/login", "/login/codex", "/login/workbuddy", "/login/zcode", "/login/minimax-code"} {
		if rec := httptestGet(t, s, path); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "sign-in is unavailable") {
			t.Errorf("GET %s = %d %s, want 503", path, rec.Code, rec.Body.String())
		}
	}
}
