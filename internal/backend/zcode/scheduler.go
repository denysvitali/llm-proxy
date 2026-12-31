package zcode

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

var errAutoClaimAttempted = errors.New("ZCode automatic claim already attempted today")
var errAutoClaimUnavailable = errors.New("ZCode daily free offer unavailable")

const autoClaimInterval = time.Hour

// autoClaimProofRetry spaces the checks made while a browser proof is fresh,
// so verifying moments before an offer opens still claims it.
var autoClaimProofRetry = 10 * time.Second

// RunAutoClaim checks at startup, hourly, and whenever a browser proof is
// saved. See selectAutoClaim for the eligible offers; manual claims remain
// available for other plans.
func (m *Manager) RunAutoClaim(ctx context.Context, log *logrus.Logger) {
	m.runAutoClaim(ctx, log, autoClaimInterval, time.Now)
}

func (m *Manager) runAutoClaim(ctx context.Context, log *logrus.Logger, interval time.Duration, now func() time.Time) {
	if log == nil {
		log = logrus.StandardLogger()
	}
	if interval <= 0 {
		interval = autoClaimInterval
	}
	check := func() (reason string) {
		if ctx.Err() != nil {
			return
		}
		attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		err := m.autoClaim(attemptCtx, now().UTC())
		outcome := classifyAutoClaimOutcome(err)
		if outcome == autoClaimFailed && ctx.Err() != nil {
			// The scheduler is shutting down; this is not a claim result.
			return
		}
		reason = schedulerReason(err)
		m.noteSchedulerResult(outcome.String(), reason)
		fields := logrus.Fields{"outcome": outcome.String(), "reason": reason}
		// Never log upstream errors, plan text, JWTs, CAPTCHA proofs or account IDs.
		if outcome == autoClaimFailed {
			log.WithFields(fields).Warn("ZCode automatic claim failed")
		} else {
			log.WithFields(fields).Info("ZCode automatic claim completed")
		}
		return reason
	}
	select {
	case <-m.proofSaved: // The startup check already covers this proof.
	default:
	}
	check()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var proofUntil time.Time
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.proofSaved:
			proofUntil = time.Now().Add(captchaTTL)
		case <-retry:
		}
		retry = nil
		if check() == reasonNoEligibleOffer.String() && time.Now().Add(autoClaimProofRetry).Before(proofUntil) {
			retry = time.After(autoClaimProofRetry)
		}
	}
}

func (m *Manager) autoClaim(ctx context.Context, now time.Time) error {
	now = now.UTC()
	if err := ctx.Err(); err != nil {
		return err
	}
	if now.Hour() < 11 {
		return schedulerError(reasonBeforeClaimWindow, errAutoClaimUnavailable)
	}
	if !m.HasSession() {
		return schedulerError(reasonSignedOut, errAutoClaimUnavailable)
	}
	token, err := m.AccessToken(ctx)
	if err != nil {
		return schedulerError(reasonAuthenticationFailed, err)
	}
	subject, err := autoClaimSubject(token)
	if err != nil {
		return schedulerError(reasonIdentityUnavailable, err)
	}
	path := autoClaimMarkerPath(m.Store.Path, subject, now)
	switch state, err := autoClaimMarker(path); state {
	case autoClaimMarkerPresent:
		return schedulerError(reasonAlreadyAttempted, errAutoClaimAttempted)
	case autoClaimMarkerUnknown:
		return schedulerError(reasonMarkerFailed, err)
	}
	plans, err := m.Offers(ctx)
	if err != nil {
		return schedulerError(reasonPreviewFailed, err)
	}
	selected, err := selectAutoClaim(plans, now)
	if err != nil {
		return err
	}
	outcome, err := m.claimPlan(ctx, selected.PlanID, token, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := createAutoClaimMarker(path); err != nil {
			if errors.Is(err, errAutoClaimAttempted) {
				return schedulerError(reasonAlreadyAttempted, err)
			}
			return schedulerError(reasonMarkerFailed, err)
		}
		m.noteSchedulerAttempt()
		return nil
	})
	if err != nil {
		return err
	}
	if !outcome.OK {
		return claimRejectedError(outcome.FailureKind, errors.New("ZCode automatic claim rejected"))
	}
	return nil
}

// selectAutoClaim picks the one offer worth the day's attempt: the daily free
// grant, else the highest-priority campaign. Campaigns carry no
// grant to check, but claiming one never involves a payment.
func selectAutoClaim(plans []PreviewPlan, now time.Time) (*PreviewPlan, error) {
	var daily, campaign *PreviewPlan
	for i := range plans {
		plan := &plans[i]
		if dailyFreeOffer(*plan, now) {
			// An ambiguous preview is not permission to make multiple mutations.
			if daily != nil {
				return nil, schedulerError(reasonAmbiguousOffer, errAutoClaimUnavailable)
			}
			daily = plan
		}
		if plan.campaign && (campaign == nil || plan.Priority > campaign.Priority) {
			campaign = plan
		}
	}
	if daily != nil {
		return daily, nil
	}
	if campaign != nil {
		return campaign, nil
	}
	return nil, schedulerError(reasonNoEligibleOffer, errAutoClaimUnavailable)
}

// The announcement opens claims at 11:00 UTC independently of the later usage
// window. The official client's normalized preview has no usage timestamps.
// Require an explicit free offer and the exact daily model grant instead.
func dailyFreeOffer(plan PreviewPlan, now time.Time) bool {
	nameWords := strings.FieldsFunc(strings.ToLower(plan.Name), func(r rune) bool { return r < 'a' || r > 'z' })
	free := false
	for _, word := range nameWords {
		if word == "free" {
			free = true
		}
	}
	text := strings.ToLower(plan.Name + " " + plan.Description)
	if now.UTC().Hour() < 11 || strings.TrimSpace(plan.PlanID) == "" || !free ||
		strings.Contains(text, "paid") || strings.Contains(text, "not free") {
		return false
	}
	// Never combine the model from one entitlement with another's grant.
	// Flattened manual-preview fields are deliberately not used here.
	for _, grant := range plan.EntitlementDetails {
		model := dailyFreeModel(grant.EntitlementID) || dailyFreeModel(grant.ShowName)
		if model && grant.GrantUnits == 300_000_000 &&
			(strings.EqualFold(grant.UnitType, "tokens") || strings.EqualFold(grant.UnitType, "token") || strings.EqualFold(grant.UnitType, "units")) &&
			(strings.EqualFold(grant.Period, "daily") || strings.EqualFold(grant.Period, "day")) {
			return true
		}
	}
	return false
}

// Normalize only model-name separators, not arbitrary surrounding display text.
// In particular, retain the version dot and reject suffixes for other variants.
func dailyFreeModel(name string) bool {
	name = strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(name)))
	return name == "glm5.3flash"
}

// Only a nonempty string JWT subject is currently supported as account identity.
// Never substitute the rotating raw token or a device-only identifier.
func autoClaimSubject(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("missing ZCode account identity")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("missing ZCode account identity")
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if json.Unmarshal(payload, &claims) != nil || strings.TrimSpace(claims.Subject) == "" {
		return "", errors.New("missing ZCode account identity")
	}
	return claims.Subject, nil
}

func autoClaimMarkerPath(storePath, subject string, now time.Time) string {
	hash := sha256.Sum256([]byte(subject))
	return filepath.Join(storePath+".autoclaim", now.UTC().Format("2006-01-02")+"-"+hex.EncodeToString(hash[:]))
}

// autoClaimMarkerState is the durable once-per-day reservation for one
// account. The marker file is the only cross-replica deduplication:
//
//	absent  --createAutoClaimMarker (O_EXCL), just before the claim POST--> present
//	present stays present for the rest of the UTC day; it is never removed,
//	        even when the POST or its response fails, because the outcome
//	        may be unknown. The next day uses a new marker path.
//	unknown the marker could not be checked; treated as a failure.
type autoClaimMarkerState int

const (
	autoClaimMarkerAbsent autoClaimMarkerState = iota
	autoClaimMarkerPresent
	autoClaimMarkerUnknown
)

func (s autoClaimMarkerState) String() string {
	switch s {
	case autoClaimMarkerAbsent:
		return "absent"
	case autoClaimMarkerPresent:
		return "present"
	default:
		return "unknown"
	}
}

// autoClaimMarker reports the marker state at path; err is set only for
// autoClaimMarkerUnknown.
func autoClaimMarker(path string) (autoClaimMarkerState, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return autoClaimMarkerPresent, nil
	case errors.Is(err, os.ErrNotExist):
		return autoClaimMarkerAbsent, nil
	default:
		return autoClaimMarkerUnknown, err
	}
}

func createAutoClaimMarker(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	if err := syncAutoClaimDir(filepath.Dir(dir)); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return errAutoClaimAttempted
	}
	if err != nil {
		return err
	}
	// Retain even on write, sync, POST or response errors: outcome may be unknown.
	_, writeErr := file.WriteString("attempted\n")
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	return syncAutoClaimDir(dir)
}

func syncAutoClaimDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
