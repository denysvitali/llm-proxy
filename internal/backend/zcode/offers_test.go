package zcode

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const campaignFeed = `{"code":0,"data":{"server_time":1,"language":"en-US","deliveries":[
	{"campaign_id":"c-banner","priority":9,"resource_position":"banner","banner":{"buttons":[
		{"text":{"format":"","content":"Dismiss"},"action":{"type":"close"}},
		{"text":{"format":"","content":"Claim now"},"action":{"type":"claim_zcode_plan","args":{"plan_id":"banner-plan"}}}]}},
	{"campaign_id":"c-popup","priority":5,"resource_position":"popup","popup":{
		"title":{"format":"html","content":"<b>Daily</b> tokens &amp; more"},
		"description":{"format":"plaintext","content":"300M"},
		"buttons":[{"text":{"format":"plaintext","content":"Get"},"action":{"type":"claim_zcode_plan","args":{"plan_id":"shared-plan"}}}]}},
	{"campaign_id":"c-menu","resource_position":"profile_menu","profile_menu":{"popup":{
		"title":{"format":"plaintext","content":"Menu"},
		"buttons":[{"text":{"content":"Go"},"action":{"type":"claim_zcode_plan","args":{"plan_id":"menu-plan"}}},
			{"text":{"content":"Blank"},"action":{"type":"claim_zcode_plan","args":{"plan_id":" "}}}]}}},
	{"campaign_id":"c-link","resource_position":"popup","popup":{"buttons":[{"action":{"type":"open_url","args":{"url":"https://example.com"}}}]}},
	"malformed"
]}}`

func TestOffersMergePreviewAndCampaigns(t *testing.T) {
	const (
		noOffers  = `{"code":0}`
		rejected  = `{"code":3001,"msg":"parameter error"}`
		preview   = `{"code":0,"data":{"plans":[{"plan_id":"shared-plan","name":"From preview"}]}}`
		malformed = `not-json`
	)
	for _, tc := range []struct {
		name, preview, feed string
		want                []string
		wantErr             string
	}{
		{"merged without duplicates", preview, campaignFeed, []string{"shared-plan:From preview:", "banner-plan:c-banner:Claim now", "menu-plan:Menu:Go"}, ""},
		{"campaigns only", noOffers, campaignFeed, []string{"banner-plan:c-banner:Claim now", "shared-plan:Daily tokens & more:300M", "menu-plan:Menu:Go"}, ""},
		{"campaigns survive preview failure", rejected, campaignFeed, []string{"banner-plan:c-banner:Claim now", "shared-plan:Daily tokens & more:300M", "menu-plan:Menu:Go"}, ""},
		{"preview survives feed failure", preview, malformed, []string{"shared-plan:From preview:"}, ""},
		{"nothing offered", noOffers, noOffers, []string{}, ""},
		{"feed failure is not an empty list", noOffers, rejected, nil, "campaign offers failed"},
		{"preview failure is not an empty list", rejected, noOffers, nil, "plan preview failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := autoClaimTestManager(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("listing offers sent %s %s", r.Method, r.URL.Path)
				}
				if r.URL.Path == "/api/v1/marketing/touch" {
					_, _ = io.WriteString(w, tc.feed)
					return
				}
				_, _ = io.WriteString(w, tc.preview)
			})
			offers, err := m.Offers(context.Background())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(offers))
			for _, offer := range offers {
				got = append(got, offer.PlanID+":"+offer.Name+":"+offer.Description)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("offers = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCampaignOffersIdentifyAsCurrentClient(t *testing.T) {
	var seqs []string
	m := autoClaimTestManager(t, func(w http.ResponseWriter, r *http.Request) {
		seqs = append(seqs, r.URL.Query().Get("seq"))
		if r.Header.Get("X-ZCode-App-Version") != "4.2.3" || r.Header.Get("X-Client-Language") != "en-US" ||
			!isUUID(r.Header.Get("X-Device-Mid")) || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("feed request lacks the official client identity")
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	for range 2 {
		if _, err := m.campaignOffers(context.Background()); err == nil {
			t.Fatal("a redirect must not be followed or read as no offers")
		}
	}
	if !reflect.DeepEqual(seqs, []string{"0", "1"}) {
		t.Fatalf("seq = %v, want one unfollowed request per read", seqs)
	}
}
