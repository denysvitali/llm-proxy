package deepseek

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrUsageUnauthorized reports a rejected or revoked API key.
var ErrUsageUnauthorized = errors.New("DeepSeek rejected the API key")

// Usage is the account balance from GET /user/balance. Amounts stay decimal
// strings, as DeepSeek reports them, so no precision is lost in transit.
type Usage struct {
	// Available reports whether the balance can pay for API calls.
	Available bool      `json:"available"`
	Balances  []Balance `json:"balances"`
	FetchedAt time.Time `json:"fetchedAt"`
}

// Balance is one currency's balance; Granted is spent before ToppedUp.
type Balance struct {
	Currency string `json:"currency"`
	Total    string `json:"total"`
	Granted  string `json:"granted"`
	ToppedUp string `json:"toppedUp"`
}

func (c *Client) Usage(ctx context.Context) (Usage, error) {
	if c.Key == "" {
		return Usage{}, fmt.Errorf("deepseek backend has no API key configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/user/balance", nil)
	if err != nil {
		return Usage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Usage{}, fmt.Errorf("DeepSeek balance: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Usage{}, fmt.Errorf("DeepSeek balance: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return Usage{}, ErrUsageUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Usage{}, fmt.Errorf("DeepSeek balance returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		IsAvailable  bool `json:"is_available"`
		BalanceInfos []struct {
			Currency        string `json:"currency"`
			TotalBalance    string `json:"total_balance"`
			GrantedBalance  string `json:"granted_balance"`
			ToppedUpBalance string `json:"topped_up_balance"`
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return Usage{}, fmt.Errorf("decode DeepSeek balance: %w", err)
	}
	usage := Usage{Available: payload.IsAvailable, Balances: make([]Balance, 0, len(payload.BalanceInfos)), FetchedAt: time.Now().UTC()}
	for _, info := range payload.BalanceInfos {
		usage.Balances = append(usage.Balances, Balance{Currency: info.Currency, Total: info.TotalBalance, Granted: info.GrantedBalance, ToppedUp: info.ToppedUpBalance})
	}
	return usage, nil
}
