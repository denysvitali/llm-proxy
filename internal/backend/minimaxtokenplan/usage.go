package minimaxtokenplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend/minimaxcode"
)

// remainsPath is the documented plan quota endpoint. It answers HTTP 200 with
// a base_resp status even when the key is rejected.
const remainsPath = "/v1/token_plan/remains"

// MiniMax's "login fail" status for missing or rejected credentials.
const statusUnauthorized = 1004

// ErrUsageUnauthorized reports a rejected or revoked plan key.
var ErrUsageUnauthorized = errors.New("MiniMax rejected the Token Plan API key")

// Usage is the plan quota state. Quota is nil when MiniMax reports no model
// quota; that must not be presented as zero remaining.
type Usage struct {
	Quota     *minimaxcode.AccountQuota `json:"quota,omitempty"`
	FetchedAt time.Time                 `json:"fetchedAt"`
}

func (c *Client) Usage(ctx context.Context) (Usage, error) {
	if c.Key == "" {
		return Usage{}, fmt.Errorf("MiniMax Token Plan backend has no API key configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+remainsPath, nil)
	if err != nil {
		return Usage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Usage{}, fmt.Errorf("MiniMax Token Plan usage: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Usage{}, fmt.Errorf("MiniMax Token Plan usage: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return Usage{}, ErrUsageUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Usage{}, fmt.Errorf("MiniMax Token Plan usage returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return Usage{}, fmt.Errorf("decode MiniMax Token Plan usage: %w", err)
	}
	if base, _ := payload["base_resp"].(map[string]any); base != nil {
		code, _ := base["status_code"].(float64)
		switch {
		case code == statusUnauthorized:
			return Usage{}, ErrUsageUnauthorized
		case code != 0:
			msg, _ := base["status_msg"].(string)
			return Usage{}, fmt.Errorf("MiniMax Token Plan usage: %s (code %.0f)", strings.TrimSpace(msg), code)
		}
	}
	return Usage{Quota: minimaxcode.QuotaFromRemains(payload), FetchedAt: time.Now().UTC()}, nil
}
