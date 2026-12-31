package zcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sirupsen/logrus"
)

// Offers lists every claimable offer ZCode advertises to the account. The
// billing preview carries structured grants; the marketing feed is where the
// official UI discovers campaign offers. A failing source is reported only
// when the other found nothing, so an empty list always means both answered.
func (m *Manager) Offers(ctx context.Context) ([]PreviewPlan, error) {
	var (
		wg                      sync.WaitGroup
		plans, campaigns        []PreviewPlan
		previewErr, campaignErr error
	)
	wg.Go(func() { plans, previewErr = m.PreviewPlans(ctx) })
	wg.Go(func() { campaigns, campaignErr = m.campaignOffers(ctx) })
	wg.Wait()

	// Preview entries win over a campaign for the same plan: they know the
	// grants. Duplicates within the preview stay, as auto-claim refuses them.
	offers := append(make([]PreviewPlan, 0, len(plans)+len(campaigns)), plans...)
	for _, campaign := range campaigns {
		if !slices.ContainsFunc(offers, func(o PreviewPlan) bool { return o.PlanID == campaign.PlanID }) {
			offers = append(offers, campaign)
		}
	}
	if len(offers) == 0 {
		if err := errors.Join(previewErr, campaignErr); err != nil {
			return nil, err
		}
	}
	return offers, nil
}

// campaignOffers reads the official client's marketing feed and keeps the
// campaigns whose buttons claim a plan. It never reports impressions or
// actions back.
func (m *Manager) campaignOffers(ctx context.Context) ([]PreviewPlan, error) {
	token, err := m.AccessToken(ctx)
	if err != nil {
		return nil, err
	}
	// The official client numbers its feed reads from zero in each process.
	seq := strconv.FormatUint(m.marketingSeq.Add(1)-1, 10)
	req, err := m.newPlanBillingRequest(ctx, "/api/v1/marketing/touch?seq="+seq, token)
	if err != nil {
		return nil, err
	}
	client := *m.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request ZCode campaign offers: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read ZCode campaign offers: %w", err)
	}
	// Like the preview diagnostic: counts and codes only, never feed content.
	diagnostic := logrus.Fields{"http_status": resp.StatusCode, "outcome": "failed"}
	defer func() { logrus.WithFields(diagnostic).Info("ZCode campaign offers completed") }()
	offers, err := decodeCampaignOffers(resp.StatusCode, raw, diagnostic)
	if err == nil {
		diagnostic["outcome"] = "ok"
		diagnostic["offer_count"] = len(offers)
	}
	return offers, err
}

type marketingText struct {
	Format  string `json:"format"`
	Content string `json:"content"`
}

type marketingButton struct {
	Text   marketingText `json:"text"`
	Action struct {
		Type string `json:"type"`
		Args struct {
			PlanID string `json:"plan_id"`
		} `json:"args"`
	} `json:"action"`
}

type marketingPopup struct {
	Title       marketingText     `json:"title"`
	Description marketingText     `json:"description"`
	Buttons     []marketingButton `json:"buttons"`
}

// marketingDelivery is one campaign placement. Only the member named by the
// feed's resource_position is populated.
type marketingDelivery struct {
	CampaignID string `json:"campaign_id"`
	Priority   int    `json:"priority"`
	Banner     struct {
		Buttons []marketingButton `json:"buttons"`
	} `json:"banner"`
	Popup       marketingPopup `json:"popup"`
	ProfileMenu struct {
		Popup marketingPopup `json:"popup"`
	} `json:"profile_menu"`
}

func decodeCampaignOffers(status int, raw []byte, diagnostic logrus.Fields) ([]PreviewPlan, error) {
	var envelope struct {
		Code any    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Deliveries []json.RawMessage `json:"deliveries"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode ZCode campaign offers (HTTP %d)", status)
	}
	code := numericCode(envelope.Code)
	diagnostic["envelope_code"] = code
	if status < 200 || status >= 300 || code != 0 {
		message := strings.TrimSpace(envelope.Msg)
		if message == "" {
			message = http.StatusText(status)
		}
		return nil, fmt.Errorf("ZCode campaign offers failed (code %v, HTTP %d): %s", envelope.Code, status, message)
	}
	invalid := 0
	var offers []PreviewPlan
	for _, item := range envelope.Data.Deliveries {
		// One malformed campaign must not hide the others.
		var delivery marketingDelivery
		if err := json.Unmarshal(item, &delivery); err != nil {
			invalid++
			continue
		}
		offers = append(offers, delivery.offers()...)
	}
	diagnostic["delivery_count"] = len(envelope.Data.Deliveries)
	diagnostic["invalid_count"] = invalid
	return offers, nil
}

func (d marketingDelivery) offers() []PreviewPlan {
	var offers []PreviewPlan
	for _, popup := range []marketingPopup{
		// A banner's copy lives in its artwork, so only its button has text.
		{Buttons: d.Banner.Buttons}, d.Popup, d.ProfileMenu.Popup,
	} {
		for _, button := range popup.Buttons {
			planID := strings.TrimSpace(button.Action.Args.PlanID)
			if button.Action.Type != "claim_zcode_plan" || planID == "" {
				continue
			}
			offer := PreviewPlan{
				PlanID: planID, Priority: d.Priority, campaign: true,
				Name: popup.Title.plain(), Description: popup.Description.plain(),
			}
			if offer.Name == "" {
				offer.Name = d.CampaignID
			}
			if offer.Description == "" {
				offer.Description = button.Text.plain()
			}
			offers = append(offers, offer)
		}
	}
	return offers
}

var htmlTag = regexp.MustCompile(`<[^>]*>`)

func (t marketingText) plain() string {
	if t.Format != "html" {
		return strings.TrimSpace(t.Content)
	}
	text := html.UnescapeString(htmlTag.ReplaceAllString(t.Content, " "))
	return strings.Join(strings.Fields(text), " ")
}
