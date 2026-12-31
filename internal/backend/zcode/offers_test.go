package zcode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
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
			m := offersTestManager(t, func(w http.ResponseWriter, r *http.Request) {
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
	m := offersTestManager(t, func(w http.ResponseWriter, r *http.Request) {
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

func TestSelectAutoClaim(t *testing.T) {
	now := claimTestTime()
	daily := claimTestOffer(now)
	low := PreviewPlan{PlanID: "low", Priority: 1, campaign: true}
	high := PreviewPlan{PlanID: "high", Priority: 9, campaign: true}
	unknown := PreviewPlan{PlanID: "unknown", Priority: 99}
	for _, tc := range []struct {
		name  string
		plans []PreviewPlan
		want  string
	}{
		{"highest priority campaign", []PreviewPlan{low, high, unknown}, "high"},
		{"daily grant before campaigns", []PreviewPlan{high, daily}, daily.PlanID},
		{"unrecognized preview plan", []PreviewPlan{unknown}, ""},
		{"nothing", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectAutoClaim(tc.plans, now)
			if tc.want == "" {
				if schedulerReason(err) != reasonNoEligibleOffer.String() {
					t.Fatalf("selected %v, err %v", got, err)
				}
				return
			}
			if err != nil || got.PlanID != tc.want {
				t.Fatalf("selected %v, err %v, want %s", got, err, tc.want)
			}
		})
	}
}

// A verification saved just before a campaign opens must still claim it, once.
func TestSavedProofClaimsCampaignThatOpensMomentsLater(t *testing.T) {
	previous := autoClaimProofRetry
	autoClaimProofRetry = 5 * time.Millisecond
	t.Cleanup(func() { autoClaimProofRetry = previous })

	var feedReads, claims atomic.Int32
	claimed := make(chan string, 1)
	m := offersTestManager(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			claims.Add(1)
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = io.WriteString(w, `{"code":0}`)
			claimed <- body["plan_id"] + " " + r.Header.Get(aliyunCaptchaHeader)
		case r.URL.Path == "/api/v1/marketing/touch" && feedReads.Add(1) > 3:
			_, _ = io.WriteString(w, campaignFeed)
		default:
			_, _ = io.WriteString(w, `{"code":0}`)
		}
	})
	log := logrus.New()
	log.SetOutput(io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.runAutoClaim(ctx, log, time.Hour, claimTestTime) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(2 * time.Second); m.AutoClaimStatus().LastCheckUnix == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no startup check")
		}
		time.Sleep(time.Millisecond)
	}
	if err := m.SetCaptchaVerifyParam("later-proof"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-claimed:
		if got != "banner-plan later-proof" {
			t.Fatalf("claimed %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("campaign was not claimed")
	}
	if err := m.autoClaim(ctx, claimTestTime()); schedulerReason(err) != reasonAlreadyAttempted.String() || claims.Load() != 1 {
		t.Fatalf("second attempt: %v, claims %d", err, claims.Load())
	}
}
