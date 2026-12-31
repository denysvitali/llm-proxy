package zcode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend/devicelogin"
)

const (
	// Issuer is the ZCode web service that owns the browser OAuth flow.
	Issuer = "https://zcode.z.ai"

	defaultPollInterval = 2 * time.Second
	loginTimeout        = 15 * time.Minute
)

// Credentials is the ZCode session returned after browser authorization.
// The token is a ZCode JWT, not a Z.ai API key.
type Credentials struct {
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at,omitempty"`
	DeviceMID   string `json:"device_mid,omitempty"`
}

// Store persists a ZCode session with owner-only permissions.
type Store struct {
	Path string
	mu   sync.Mutex
}

func (s *Store) Load() (*Credentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadUnlocked()
}

func (s *Store) loadUnlocked() (*Credentials, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read ZCode credentials: %w", err)
	}
	var credentials Credentials
	if err := json.Unmarshal(b, &credentials); err != nil {
		return nil, fmt.Errorf("decode ZCode credentials: %w", err)
	}
	return &credentials, nil
}

func (s *Store) Save(credentials *Credentials) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if credentials == nil || strings.TrimSpace(credentials.AccessToken) == "" {
		return errors.New("cannot save empty ZCode credentials")
	}
	previous, err := s.loadUnlocked()
	if err != nil {
		return err
	}
	saved := *credentials
	saved.DeviceMID = persistentDeviceMID(previous, &saved)
	if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(&saved, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.Path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(s.Path, 0600)
}

// Manager performs the browser OAuth flow and supplies the saved ZCode JWT
// to the backend. There is no refresh token in this flow; expired sessions
// can be replaced by visiting the login page again.
type Manager struct {
	schedulerMu      sync.Mutex
	schedulerStatus  AutoClaimStatus
	Store            *Store
	Issuer           string
	HTTPClient       *http.Client
	CaptchaSolverURL string
	mu               sync.Mutex
	captchaMu        sync.Mutex
	captcha          CaptchaStore
	marketingSeq     atomic.Uint64
	// proofSaved wakes the auto-claim scheduler while a browser proof is fresh.
	proofSaved chan struct{}
}

func NewManager(path string) *Manager {
	return NewManagerWithCaptchaStore(path, nil)
}

// NewManagerWithCaptchaStore constructs a manager with an optional shared
// CAPTCHA store. A nil store uses the private sidecar file next to the auth
// file, which keeps local single-replica deployments self-contained.
func NewManagerWithCaptchaStore(path string, captcha CaptchaStore) *Manager {
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".config", "llm-proxy", "zcode-auth.json")
	}
	// A typed-nil *ValkeyCaptchaStore wrapped in the interface is non-nil to
	// `captcha != nil` checks, which made every model request panic inside
	// Take. Normalize it to a true nil so the sidecar file path is used.
	if store, ok := captcha.(*ValkeyCaptchaStore); ok && store == nil {
		captcha = nil
	}
	return &Manager{
		proofSaved:       make(chan struct{}, 1),
		Store:            &Store{Path: path},
		Issuer:           Issuer,
		HTTPClient:       &http.Client{Timeout: 30 * time.Second},
		CaptchaSolverURL: strings.TrimSpace(os.Getenv("LLM_PROXY_ZCODE_CAPTCHA_SOLVER_URL")),
		captcha:          captcha,
	}
}

// sessionExpiryMargin is how long before its expiry a session stops being
// handed out, so a request never leaves with a token about to lapse.
const sessionExpiryMargin = 5 * time.Minute

// sessionState is the stored ZCode session as seen by AccessToken. It is
// derived from the credentials file on every call; nothing is cached.
//
//	no_file  --browser sign-in (LoginDevice)-->     active
//	no_token --browser sign-in-->                   active
//	active   --within sessionExpiryMargin of exp--> expiring
//	expiring --browser sign-in-->                   active
//
// There is no refresh token, so leaving expiring needs a new sign-in. An
// ExpiresAt of 0 means "derive it from the JWT exp claim"; a JWT without a
// usable exp never expires.
type sessionState int

const (
	sessionNoFile sessionState = iota
	sessionNoToken
	sessionActive
	sessionExpiring
)

func (s sessionState) String() string {
	switch s {
	case sessionNoFile:
		return "no_file"
	case sessionNoToken:
		return "no_token"
	case sessionActive:
		return "active"
	case sessionExpiring:
		return "expiring"
	default:
		return "unknown"
	}
}

// signedIn reports whether a token is stored, regardless of its expiry.
func (s sessionState) signedIn() bool {
	return s == sessionActive || s == sessionExpiring
}

// classifySession derives the session state of loaded credentials at now.
// A nil credentials value means the file does not exist.
func classifySession(credentials *Credentials, now time.Time) sessionState {
	if credentials == nil {
		return sessionNoFile
	}
	if strings.TrimSpace(credentials.AccessToken) == "" {
		return sessionNoToken
	}
	expiresAt := credentials.ExpiresAt
	if expiresAt == 0 {
		expiresAt, _ = jwtExpiration(credentials.AccessToken)
	}
	if expiresAt > 0 && expiresAt <= now.Add(sessionExpiryMargin).Unix() {
		return sessionExpiring
	}
	return sessionActive
}

func (m *Manager) HasSession() bool {
	credentials, err := m.Store.Load()
	return err == nil && classifySession(credentials, time.Now()).signedIn()
}

func (m *Manager) AccessToken(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	credentials, err := m.Store.Load()
	if err != nil {
		return "", err
	}
	switch classifySession(credentials, time.Now()) {
	case sessionNoFile, sessionNoToken:
		return "", errors.New("not signed in to ZCode; use the dashboard to sign in with ZCode")
	case sessionExpiring:
		return "", errors.New("ZCode session expired; sign in again from the dashboard")
	}
	return credentials.AccessToken, nil
}

// DeviceMIDForToken returns the persistent device identity associated with the
// current stored session. Legacy credential files fall back to the original
// token-derived identity until the next successful sign-in stores it.
func (m *Manager) DeviceMIDForToken(token string) string {
	token = strings.TrimSpace(token)
	if m != nil && m.Store != nil {
		credentials, err := m.Store.Load()
		if err == nil && credentials != nil &&
			strings.TrimSpace(credentials.AccessToken) == token && isUUID(credentials.DeviceMID) {
			return credentials.DeviceMID
		}
	}
	return deviceMID(token)
}

func persistentDeviceMID(previous, next *Credentials) string {
	if previous != nil {
		if isUUID(previous.DeviceMID) {
			return previous.DeviceMID
		}
		if token := strings.TrimSpace(previous.AccessToken); token != "" {
			return deviceMID(token)
		}
	}
	if next != nil {
		if isUUID(next.DeviceMID) {
			return next.DeviceMID
		}
		return deviceMID(next.AccessToken)
	}
	return ""
}

func isUUID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for i, r := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		hexDigit := r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'
		if !hexDigit {
			return false
		}
	}
	return true
}

type oauthEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type initData struct {
	FlowID          string        `json:"flow_id"`
	AuthorizeURL    string        `json:"authorize_url"`
	ExpiresAt       int64         `json:"expires_at"`
	PollIntervalSec flexibleFloat `json:"poll_interval_sec"`
}

type pollData struct {
	Status string `json:"status"`
	Token  string `json:"token"`
}

// oauthPollState is the CLI OAuth flow status reported by one poll. The flow
// in LoginDevice:
//
//	pending  --poll-->                       pending, ready, rejected or unknown
//	pending  --deadline (min of loginTimeout
//	           and the flow's expires_at)--> timed out (error)
//	ready    --token stored-->               signed in (terminal)
//	rejected (failed, expired, denied)       error (terminal)
//	unknown  (any other status)              error (terminal)
//
// An empty status counts as pending.
type oauthPollState int

const (
	oauthPollPending oauthPollState = iota
	oauthPollReady
	oauthPollRejected
	oauthPollUnknown
)

func (s oauthPollState) String() string {
	switch s {
	case oauthPollPending:
		return "pending"
	case oauthPollReady:
		return "ready"
	case oauthPollRejected:
		return "rejected"
	case oauthPollUnknown:
		return "unknown"
	default:
		return "invalid"
	}
}

func parseOAuthPollStatus(status string) oauthPollState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "":
		return oauthPollPending
	case "failed", "expired", "denied":
		return oauthPollRejected
	case "ready":
		return oauthPollReady
	default:
		return oauthPollUnknown
	}
}

// LoginDevice starts ZCode's CLI OAuth flow. The announce callback receives
// browser-safe progress messages; it never receives the temporary poll token
// or the resulting JWT.
func (m *Manager) LoginDevice(ctx context.Context, announce func(string)) error {
	pollToken, err := randomPollToken()
	if err != nil {
		return fmt.Errorf("create ZCode OAuth session: %w", err)
	}

	var init initData
	if err := m.oauthJSON(ctx, http.MethodPost, "/api/v1/oauth/cli/init", pollToken, map[string]string{"provider": "zai"}, &init); err != nil {
		return fmt.Errorf("start ZCode OAuth: %w", err)
	}
	if init.FlowID == "" || init.AuthorizeURL == "" {
		return errors.New("ZCode OAuth response omitted the flow or authorization URL")
	}
	if err := validateAuthorizeURL(init.AuthorizeURL); err != nil {
		return fmt.Errorf("ZCode OAuth returned an unsafe authorization URL: %w", err)
	}

	announceLogin(announce, "Open: "+init.AuthorizeURL)
	announceLogin(announce, "Approve sign-in in the new browser tab, then keep this page open.")

	interval := time.Duration(float64(init.PollIntervalSec) * float64(time.Second))
	if interval <= 0 {
		interval = defaultPollInterval
	}
	deadline := time.Now().Add(loginTimeout)
	if init.ExpiresAt > 0 {
		expires := time.Unix(init.ExpiresAt, 0)
		if !expires.After(time.Now()) {
			return errors.New("ZCode OAuth authorization flow has already expired")
		}
		if expires.Before(deadline) {
			deadline = expires
		}
	}

	loop := devicelogin.Loop{
		Order:    devicelogin.WaitFirst,
		Interval: interval,
		Deadline: deadline,
		Expired:  errors.New("ZCode OAuth authorization timed out"),
	}
	return loop.Run(ctx, func(ctx context.Context) error {
		return m.pollOAuth(ctx, init.FlowID, pollToken)
	})
}

// pollOAuth performs one CLI OAuth poll, storing the session token once the
// flow is ready.
func (m *Manager) pollOAuth(ctx context.Context, flowID, pollToken string) error {
	var poll pollData
	path := "/api/v1/oauth/cli/poll/" + url.PathEscape(flowID)
	if err := m.oauthJSON(ctx, http.MethodGet, path, pollToken, nil, &poll); err != nil {
		return fmt.Errorf("poll ZCode OAuth: %w", err)
	}
	switch parseOAuthPollStatus(poll.Status) {
	case oauthPollPending:
		return devicelogin.ErrPending
	case oauthPollRejected:
		return errors.New("ZCode OAuth authorization was not completed")
	case oauthPollReady:
		if strings.TrimSpace(poll.Token) == "" {
			return errors.New("ZCode OAuth response omitted the session token")
		}
		credentials := &Credentials{AccessToken: strings.TrimSpace(poll.Token)}
		credentials.ExpiresAt, _ = jwtExpiration(credentials.AccessToken)
		if err := m.Store.Save(credentials); err != nil {
			return fmt.Errorf("save ZCode credentials: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("ZCode OAuth returned unknown status %q", poll.Status)
	}
}

func (m *Manager) oauthJSON(ctx context.Context, method, path, pollToken string, body, out any) error {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(m.Issuer, "/")+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+pollToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := m.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var envelope oauthEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		if envelope.Msg == "" {
			return fmt.Errorf("API code %d", envelope.Code)
		}
		return fmt.Errorf("API code %d: %s", envelope.Code, envelope.Msg)
	}
	if out != nil && len(envelope.Data) != 0 && string(envelope.Data) != "null" {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return err
		}
	}
	return nil
}

type flexibleFloat float64

func (n *flexibleFloat) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		parsed, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return err
		}
		*n = flexibleFloat(parsed)
		return nil
	}
	var parsed float64
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	*n = flexibleFloat(parsed)
	return nil
}

func randomPollToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func validateAuthorizeURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return errors.New("authorization URL must be an HTTPS URL without embedded credentials")
	}
	return nil
}

func announceLogin(announce func(string), message string) {
	if announce != nil {
		announce(message)
	}
}

func jwtExpiration(token string) (int64, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return 0, errors.New("invalid JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, err
	}
	var claims map[string]any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&claims); err != nil {
		return 0, err
	}
	switch value := claims["exp"].(type) {
	case json.Number:
		return value.Int64()
	case float64:
		return int64(value), nil
	default:
		return 0, nil
	}
}

var _ interface {
	AccessToken(context.Context) (string, error)
} = (*Manager)(nil)
