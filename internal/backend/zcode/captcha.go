package zcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// captchaTTL is deliberately shorter than the verification parameter's
	// usual lifetime. A fresh browser verification is cheap compared with
	// sending a stale parameter and receiving code 3007 from ZCode.
	captchaTTL = 40 * time.Second

	captchaFileSuffix = ".captcha"
)

// CaptchaStore is the optional shared store used to pass the short-lived
// browser proof between proxy replicas. Implementations must not log or
// expose the parameter.
type CaptchaStore interface {
	Set(context.Context, string, time.Time) error
	Get(context.Context) (string, time.Time, error)
	DeleteIfMatch(context.Context, string, time.Time) error
}

// captchaTaker is implemented by stores that can atomically hand a proof to
// one request. It is deliberately separate from CaptchaStore so existing
// private store implementations remain source-compatible.
type captchaTaker interface {
	Take(context.Context) (string, time.Time, error)
}

type captchaRecord struct {
	VerifyParam string    `json:"verify_param"`
	IssuedAt    time.Time `json:"issued_at"`
}

// captchaProofSource is the single source consulted for a CAPTCHA proof. It
// is fixed by configuration, not by availability: a configured solver is
// exclusive, and browser proofs are neither used nor consumed while it is,
// even when the solver fails.
//
//	browser_cache --CaptchaSolverURL set-->   solver
//	solver        --CaptchaSolverURL unset--> browser_cache
type captchaProofSource int

const (
	captchaFromBrowserCache captchaProofSource = iota
	captchaFromSolver
)

func (s captchaProofSource) String() string {
	switch s {
	case captchaFromBrowserCache:
		return "browser_cache"
	case captchaFromSolver:
		return "solver"
	default:
		return "unknown"
	}
}

func (m *Manager) captchaProofSource() captchaProofSource {
	if strings.TrimSpace(m.CaptchaSolverURL) != "" {
		return captchaFromSolver
	}
	return captchaFromBrowserCache
}

// CaptchaSolverConfigured reports whether an automatic CAPTCHA solver is
// wired up for optional plan claims and model-request challenge recovery.
// Browser-minted proofs are not used when the solver exists.
func (m *Manager) CaptchaSolverConfigured() bool {
	return m.captchaProofSource() == captchaFromSolver
}

// SetCaptchaVerifyParam stores a browser-generated Aliyun verification
// parameter for the short period in which ZCode accepts it. The short-lived
// proof is written to the configured shared store when available, or beside
// the session file for a local single-replica deployment. It is never
// included in logs or API responses.
func (m *Manager) SetCaptchaVerifyParam(param string) error {
	return m.SetCaptchaVerifyParamContext(context.Background(), param)
}

// SetCaptchaVerifyParamContext is the request-context variant used by the
// HTTP callback handler.
func (m *Manager) SetCaptchaVerifyParamContext(ctx context.Context, param string) error {
	param = strings.TrimSpace(param)
	if param == "" {
		return errors.New("cannot save an empty ZCode CAPTCHA verification parameter")
	}
	if len(param) > 64<<10 {
		return errors.New("ZCode CAPTCHA verification parameter is too large")
	}
	issuedAt := time.Now()
	record, err := json.Marshal(captchaRecord{VerifyParam: param, IssuedAt: issuedAt})
	if err != nil {
		return fmt.Errorf("encode ZCode CAPTCHA verification parameter: %w", err)
	}
	if m.captcha != nil {
		if err := m.captcha.Set(ctx, param, issuedAt); err != nil {
			return fmt.Errorf("save ZCode CAPTCHA verification parameter: %w", err)
		}
	} else {
		m.captchaMu.Lock()
		defer m.captchaMu.Unlock()
		if err := writePrivateFile(m.captchaPath(), append(record, '\n')); err != nil {
			return fmt.Errorf("save ZCode CAPTCHA verification parameter: %w", err)
		}
	}
	select {
	case m.proofSaved <- struct{}{}:
	default: // A wake-up is already pending.
	}
	return nil
}

// CaptchaVerifyParam returns the verification parameter for an optional plan
// claim.
//
// When an automatic solver is configured it is the only source consulted: a
// solver proof is minted in the same egress context the claim request leaves
// from, while a browser-minted proof was solved from the operator's own
// browser. Presenting that foreign proof from the proxy correlated with
// code-3012 unusual-activity blocks on 2026-09-02 (three blocks, each 19-84 s
// after a manual browser verification), so browser proofs are deliberately
// not used — and not consumed — when a solver exists. Without a solver, the
// cached browser proof from /login/zcode remains the only source.
func (m *Manager) CaptchaVerifyParam(ctx context.Context) (string, error) {
	return m.captchaVerifyParam(ctx, m.cachedCaptchaVerifyParam)
}

// TakeCaptchaVerifyParam returns a proof for an optional plan claim and
// consumes cached browser proofs atomically. Aliyun verification parameters
// are one-use credentials. Solver proofs are already minted one per call, so
// they do not need to be stored.
func (m *Manager) TakeCaptchaVerifyParam(ctx context.Context) (string, error) {
	return m.captchaVerifyParam(ctx, m.takeCachedCaptchaVerifyParam)
}

// captchaVerifyParam mints a solver proof when a solver is configured and
// otherwise reads a browser proof via cached (which may peek or consume).
func (m *Manager) captchaVerifyParam(ctx context.Context, cached func(context.Context) (string, error)) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	default:
	}
	if m.captchaProofSource() == captchaFromSolver {
		// A solver failure surfaces as an error rather than falling back to a
		// browser proof: the fallback is precisely what armed the blocks.
		return m.freshCaptchaVerifyParam(ctx)
	}
	if param, err := cached(ctx); err == nil {
		return param, nil
	}
	return "", captchaVerificationRequiredError()
}

func (m *Manager) takeCachedCaptchaVerifyParam(ctx context.Context) (string, error) {
	if m.captcha != nil {
		return m.takeStoredCaptcha(ctx)
	}
	m.captchaMu.Lock()
	defer m.captchaMu.Unlock()
	record, err := readCaptchaRecord(m.captchaPath())
	if err != nil {
		return "", err
	}
	if !isFreshCaptcha(record.VerifyParam, record.IssuedAt) {
		_ = os.Remove(m.captchaPath())
		return "", captchaVerificationRequiredError()
	}
	if err := os.Remove(m.captchaPath()); err != nil {
		return "", err
	}
	return strings.TrimSpace(record.VerifyParam), nil
}

// takeStoredCaptcha consumes the proof held by the shared CaptchaStore.
func (m *Manager) takeStoredCaptcha(ctx context.Context) (string, error) {
	if taker, ok := m.captcha.(captchaTaker); ok {
		param, issuedAt, err := taker.Take(ctx)
		if err != nil {
			return "", err
		}
		if isFreshCaptcha(param, issuedAt) {
			return strings.TrimSpace(param), nil
		}
		return "", captchaVerificationRequiredError()
	}

	// Fallback for an older store implementation. The built-in Valkey
	// store implements the atomic path above; this branch is only a
	// compatibility fallback and may race if its implementation is shared.
	param, issuedAt, err := m.captcha.Get(ctx)
	if err != nil {
		return "", err
	}
	if !isFreshCaptcha(param, issuedAt) {
		_ = m.captcha.DeleteIfMatch(ctx, param, issuedAt)
		return "", captchaVerificationRequiredError()
	}
	if err := m.captcha.DeleteIfMatch(ctx, param, issuedAt); err != nil {
		return "", err
	}
	return strings.TrimSpace(param), nil
}

// captchaProofState is the lifecycle of a cached browser proof, whether it
// lives in the sidecar file or a shared CaptchaStore (see valkey.go):
//
//	absent   --SetCaptchaVerifyParam-->              fresh
//	fresh    --captchaTTL elapses or clock skew-->   stale
//	fresh    --Take (one-use hand-off)-->            consumed = absent
//	stale    --any read-->                           absent (deleted)
//	fresh    --InvalidateCaptcha with this proof-->  absent
//
// Only fresh proofs are ever returned. Expiry is lazy: a stale proof stays
// stored until the next read deletes it (Valkey also expires it server-side
// after captchaTTL). A proof is never consulted while the solver is the
// configured captchaProofSource.
type captchaProofState int

const (
	captchaProofAbsent captchaProofState = iota
	captchaProofFresh
	captchaProofStale
)

func (s captchaProofState) String() string {
	switch s {
	case captchaProofAbsent:
		return "absent"
	case captchaProofFresh:
		return "fresh"
	case captchaProofStale:
		return "stale"
	default:
		return "unknown"
	}
}

// classifyCaptchaProof derives the proof state from whether a proof value is
// present and when it was issued. Callers decide presence because the
// sidecar-file read path historically does not trim the stored value.
func classifyCaptchaProof(present bool, issuedAt time.Time) captchaProofState {
	if !present {
		return captchaProofAbsent
	}
	age := time.Since(issuedAt)
	if age < 0 || age >= captchaTTL {
		return captchaProofStale
	}
	return captchaProofFresh
}

func isFreshCaptcha(param string, issuedAt time.Time) bool {
	return classifyCaptchaProof(strings.TrimSpace(param) != "", issuedAt) == captchaProofFresh
}

func (m *Manager) cachedCaptchaVerifyParam(ctx context.Context) (string, error) {
	if m.captcha != nil {
		param, issuedAt, err := m.captcha.Get(ctx)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", captchaVerificationRequiredError()
			}
			return "", fmt.Errorf("read ZCode CAPTCHA verification parameter: %w", err)
		}
		if isFreshCaptcha(param, issuedAt) {
			return param, nil
		}
		_ = m.captcha.DeleteIfMatch(ctx, param, issuedAt)
		return "", captchaVerificationRequiredError()
	}
	m.captchaMu.Lock()
	defer m.captchaMu.Unlock()
	if record, err := readCaptchaRecord(m.captchaPath()); err == nil {
		if classifyCaptchaProof(record.VerifyParam != "", record.IssuedAt) == captchaProofFresh {
			return record.VerifyParam, nil
		}
		removeCaptchaRecord(m.captchaPath(), record)
	}
	return "", captchaVerificationRequiredError()
}

func captchaVerificationRequiredError() error {
	return errors.New("ZCode CAPTCHA verification is required for this optional plan claim; open /login/zcode and click Verify for plan claim")
}

// RefreshCaptchaVerifyParam returns a distinct proof after an upstream 3007
// during the optional plan-claim flow.
// Manual browser proofs cannot be refreshed without user interaction, while
// the optional localhost solver mints one-use proofs on demand.
func (m *Manager) RefreshCaptchaVerifyParam(ctx context.Context, rejected string) (string, error) {
	if m.captchaProofSource() != captchaFromSolver {
		return "", errors.New("automatic ZCode CAPTCHA solver is not configured")
	}
	return m.freshCaptchaVerifyParam(ctx)
}

func (m *Manager) freshCaptchaVerifyParam(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(m.CaptchaSolverURL), nil)
	if err != nil {
		return "", fmt.Errorf("create ZCode CAPTCHA solver request: %w", err)
	}
	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request ZCode CAPTCHA solver: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("read ZCode CAPTCHA solver response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("ZCode CAPTCHA solver returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		VerifyParam string `json:"verify_param"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("decode ZCode CAPTCHA solver response: %w", err)
	}
	result.VerifyParam = strings.TrimSpace(result.VerifyParam)
	if result.VerifyParam == "" || len(result.VerifyParam) > 64<<10 {
		return "", errors.New("ZCode CAPTCHA solver returned an invalid verification parameter")
	}
	return result.VerifyParam, nil
}

// InvalidateCaptcha clears a rejected proof, but only when it is still the
// proof currently cached. A concurrent browser verification must not be
// discarded just because an older request finished with an error.
func (m *Manager) InvalidateCaptcha(param string) {
	m.InvalidateCaptchaContext(context.Background(), param)
}

// InvalidateCaptchaContext removes a rejected proof without touching a newer
// verification that may have arrived concurrently.
func (m *Manager) InvalidateCaptchaContext(ctx context.Context, param string) {
	param = strings.TrimSpace(param)
	if param == "" {
		return
	}
	if m.captcha != nil {
		storedParam, issuedAt, err := m.captcha.Get(ctx)
		if err == nil && storedParam == param {
			_ = m.captcha.DeleteIfMatch(ctx, storedParam, issuedAt)
		}
		return
	}
	m.captchaMu.Lock()
	defer m.captchaMu.Unlock()
	record, err := readCaptchaRecord(m.captchaPath())
	if err == nil && record.VerifyParam == param {
		removeCaptchaRecord(m.captchaPath(), record)
	}
}

func (m *Manager) captchaPath() string {
	if m == nil || m.Store == nil {
		return ""
	}
	return m.Store.Path + captchaFileSuffix
}

func readCaptchaRecord(path string) (captchaRecord, error) {
	if path == "" {
		return captchaRecord{}, os.ErrNotExist
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return captchaRecord{}, err
	}
	var record captchaRecord
	if err := json.Unmarshal(b, &record); err != nil {
		return captchaRecord{}, err
	}
	return record, nil
}

func removeCaptchaRecord(path string, expected captchaRecord) {
	record, err := readCaptchaRecord(path)
	if err != nil || record.VerifyParam != expected.VerifyParam || !record.IssuedAt.Equal(expected.IssuedAt) {
		return
	}
	_ = os.Remove(path)
}

// writePrivateFile atomically writes a mode-0600 file. A unique temporary
// name matters when more than one proxy replica shares the credentials volume.
func writePrivateFile(path string, data []byte) error {
	if path == "" {
		return errors.New("ZCode CAPTCHA verification path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	removeTemp := true
	defer func() {
		_ = tmp.Close()
		if removeTemp {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	removeTemp = false
	return os.Chmod(path, 0600)
}
