package grok

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestManagerUsage(t *testing.T) {
	// Each dashboard endpoint must carry one query parameter and one identity
	// header; the body is the canned upstream response.
	type endpoint struct {
		query, queryWant, header, headerWant, body string
	}
	endpoints := map[string]endpoint{
		"/user": {
			"include", "subscription", "Authorization", "Bearer test-token",
			`{"data":{"user":{"id":"user-1","email":"person@example.com","firstName":"Test","lastName":"User","subscription":{"tier":"super"}}}}`,
		},
		"/billing": {
			"format", "credits", "X-Userid", "user-1",
			`{"data":{"billing":{"credits":{"creditUsagePercent":42.5,"monthlyLimit":10000,"used":4250,"prepaidBalance":250,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_MONTHLY","start":"2026-08-01","end":"2026-09-01"}}}}}`,
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-grok-client-version"); got != "1.0.13" {
			t.Errorf("x-grok-client-version = %q, want 1.0.13", got)
		}
		w.Header().Set("Content-Type", "application/json")
		ep, ok := endpoints[r.URL.Path]
		if !ok {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get(ep.query); got != ep.queryWant {
			t.Errorf("%s %s = %q, want %q", r.URL.Path, ep.query, got, ep.queryWant)
		}
		if got := r.Header.Get(ep.header); got != ep.headerWant {
			t.Errorf("%s %s = %q, want %q", r.URL.Path, ep.header, got, ep.headerWant)
		}
		_, _ = w.Write([]byte(ep.body))
	}))
	defer server.Close()

	path := t.TempDir() + "/auth.json"
	manager := NewManager(path)
	if err := manager.Store.Save(&Token{AccessToken: "test-token"}); err != nil {
		t.Fatalf("save token: %v", err)
	}

	usage, err := manager.Usage(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	view := NewUsageView(usage, time.Unix(0, 0).UTC())
	if !view.Available || !view.HasPercent || view.PercentUsed != 42.5 {
		t.Fatalf("usage view = %+v", view)
	}
	if view.Email != "person@example.com" || view.SubscriptionTier != "super" {
		t.Errorf("identity = %q %q", view.Email, view.SubscriptionTier)
	}
	if view.LimitCents == nil || *view.LimitCents != 10000 || view.UsedCents == nil || *view.UsedCents != 4250 {
		t.Errorf("credit amounts = %+v", view)
	}
	if view.RemainingCents == nil || *view.RemainingCents != 5750 {
		t.Errorf("remaining = %+v", view.RemainingCents)
	}
}
