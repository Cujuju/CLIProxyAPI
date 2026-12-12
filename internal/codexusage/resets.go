// Package codexusage looks up a Codex account's usage windows and reset credits from ChatGPT's usage endpoint.
package codexusage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/resetcredits"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// CheckInterval is how often credentials are checked for a stale lookup.
	CheckInterval = time.Minute
	// MaxAge matches the Claude usage lookups: a spent or granted credit shows within 15 minutes.
	MaxAge = 15 * time.Minute
	// requestSpacing keeps lookups for many accounts from bursting.
	requestSpacing = 2 * time.Second
	// requestTimeout bounds one control-plane lookup.
	requestTimeout = 20 * time.Second
	// maxBodyBytes bounds the usage document read; it is a few kilobytes.
	maxBodyBytes = 1 << 20

	// creditResetType and creditAvailable select the credits the usage document counts: unspent Codex rate-limit resets.
	creditResetType = "codex_rate_limits"
	creditAvailable = "available"

	accountIDHeader = "Chatgpt-Account-Id"
)

// usageURL is ChatGPT's account usage document, the one Codex's /status reads.
var usageURL = "https://chatgpt.com/backend-api/wham/usage"

// creditsURL lists the account's reset credits one by one, with their expiry; Codex's /usage panel reads it.
var creditsURL = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"

// usageDocument is the part of the usage document the tracker reads.
type usageDocument struct {
	RateLimit           *rateLimit `json:"rate_limit"`
	CodeReviewRateLimit *rateLimit `json:"code_review_rate_limit"`
	ResetCredits        *struct {
		Available  int `json:"available_count"`
		Applicable int `json:"applicable_available_count"`
	} `json:"rate_limit_reset_credits"`
}

// creditsDocument is the part of the reset-credit list the tracker reads.
type creditsDocument struct {
	Credits []struct {
		ResetType string `json:"reset_type"`
		Status    string `json:"status"`
		ExpiresAt string `json:"expires_at"`
	} `json:"credits"`
}

// expiries returns the unspent Codex credits' expiry times, soonest first.
func (doc creditsDocument) expiries() []time.Time {
	var times []time.Time
	for _, credit := range doc.Credits {
		if credit.ResetType != creditResetType || credit.Status != creditAvailable {
			continue
		}
		if at, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(credit.ExpiresAt)); errParse == nil {
			times = append(times, at.UTC())
		}
	}
	slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
	return times
}

type rateLimit struct {
	Allowed         *bool        `json:"allowed"`
	LimitReached    *bool        `json:"limit_reached"`
	PrimaryWindow   *usageWindow `json:"primary_window"`
	SecondaryWindow *usageWindow `json:"secondary_window"`
}

type usageWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	LimitWindowSeconds int64    `json:"limit_window_seconds"`
	ResetAt            int64    `json:"reset_at"`
}

func (doc usageDocument) quotaWindows(lookedUpAt time.Time) ([]coreauth.QuotaWindow, bool) {
	windows := doc.RateLimit.appendQuotaWindows(nil, "", lookedUpAt)
	windows = doc.CodeReviewRateLimit.appendQuotaWindows(windows, "code-review:", lookedUpAt)
	if len(windows) > 0 {
		return windows, true
	}
	if doc.RateLimit.hasFlags() || doc.CodeReviewRateLimit.hasFlags() {
		return []coreauth.QuotaWindow{}, true
	}
	return nil, false
}

func (limit *rateLimit) hasFlags() bool {
	return limit != nil && (limit.Allowed != nil || limit.LimitReached != nil)
}

func (window *usageWindow) isEmittable() bool {
	return window != nil && window.UsedPercent != nil && window.ResetAt > 0 && window.LimitWindowSeconds/int64(time.Minute/time.Second) > 0
}

func (limit *rateLimit) appendQuotaWindows(windows []coreauth.QuotaWindow, keyPrefix string, lookedUpAt time.Time) []coreauth.QuotaWindow {
	if limit == nil {
		return windows
	}
	rejected := (limit.LimitReached != nil && *limit.LimitReached) || (limit.Allowed != nil && !*limit.Allowed)
	primaryFull := limit.PrimaryWindow.isEmittable() && *limit.PrimaryWindow.UsedPercent >= 100
	secondaryFull := limit.SecondaryWindow.isEmittable() && *limit.SecondaryWindow.UsedPercent >= 100
	// Only an emitted full window attributes group-level rejection; otherwise mark emitted windows rejected.
	markAll := rejected && !primaryFull && !secondaryFull
	windows = limit.PrimaryWindow.appendQuotaWindow(windows, keyPrefix+"primary", lookedUpAt, rejected && (primaryFull || markAll))
	return limit.SecondaryWindow.appendQuotaWindow(windows, keyPrefix+"secondary", lookedUpAt, rejected && (secondaryFull || markAll))
}

func (window *usageWindow) appendQuotaWindow(windows []coreauth.QuotaWindow, key string, lookedUpAt time.Time, rejected bool) []coreauth.QuotaWindow {
	if window == nil || window.UsedPercent == nil || window.ResetAt <= 0 {
		return windows
	}
	minutes := window.LimitWindowSeconds / int64(time.Minute/time.Second)
	if minutes <= 0 {
		return windows
	}
	w := coreauth.NewCodexQuotaWindow(key, "", int(minutes), window.UsedPercent, time.Unix(window.ResetAt, 0), lookedUpAt)
	if rejected {
		w.Status = coreauth.QuotaWindowStatusRejected
	}
	return append(windows, w)
}

// FetchFunc returns the raw document at url for one credential.
type FetchFunc func(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, url string) ([]byte, error)

// Tracker keeps Codex credentials' usage windows and reset credits current.
type Tracker struct {
	manager *coreauth.Manager
	config  func() *config.Config
	fetch   FetchFunc
	now     func() time.Time
	spacing time.Duration

	mu      sync.Mutex
	backoff map[string]RegistrationTime
	// lookedUp is each credential's last successful lookup by this process. Usage windows live
	// only in memory, so a lookup saved before a restart does not count as fresh.
	lookedUp map[string]RegistrationTime
}

// RegistrationTime is a time recorded for one registration of a credential ID. A credential
// re-registered under the same ID gets a new RegistrationEpoch, so the time no longer applies.
type RegistrationTime struct {
	Epoch uint64
	At    time.Time
}

// For returns the recorded time when it belongs to auth's current registration.
func (r RegistrationTime) For(auth *coreauth.Auth) (time.Time, bool) {
	return r.At, !r.At.IsZero() && r.Epoch == auth.RegistrationEpoch
}

// NewTracker builds a tracker over manager. cfg supplies the live config.
func NewTracker(manager *coreauth.Manager, cfg func() *config.Config) *Tracker {
	return &Tracker{manager: manager, config: cfg, fetch: fetchDocument, now: time.Now, spacing: requestSpacing, backoff: map[string]RegistrationTime{}, lookedUp: map[string]RegistrationTime{}}
}

// Run refreshes stale credentials immediately and then every CheckInterval until ctx ends.
func (t *Tracker) Run(ctx context.Context) {
	for {
		t.RefreshStale(ctx)
		timer := time.NewTimer(CheckInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// RefreshStale looks up every eligible credential whose lookup is missing or older than MaxAge.
func (t *Tracker) RefreshStale(ctx context.Context) {
	for _, auth := range t.manager.List() {
		if ctx.Err() != nil {
			return
		}
		if !Eligible(auth) || !t.isStale(auth) || t.inBackoff(auth) {
			continue
		}
		if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && !exp.After(t.now()) {
			continue // the auth manager renews it; the next check retries
		}
		if errRefresh := t.Refresh(ctx, auth); errRefresh != nil {
			log.Debugf("codex reset credit lookup for %s failed: %v", auth.ID, errRefresh)
		}
		t.wait(ctx)
	}
}

// RefreshAll looks up every eligible credential now, ignoring staleness and backoff.
// Errors are returned per credential ID.
func (t *Tracker) RefreshAll(ctx context.Context) map[string]error {
	failures := map[string]error{}
	first := true
	for _, auth := range t.manager.List() {
		if !Eligible(auth) {
			continue
		}
		if !first {
			t.wait(ctx)
		}
		first = false
		if ctx.Err() != nil {
			return failures
		}
		if errRefresh := t.Refresh(ctx, auth); errRefresh != nil {
			failures[auth.ID] = errRefresh
		}
	}
	return failures
}

// Refresh looks up one credential now, records its usage windows and stores its reset credits.
func (t *Tracker) Refresh(ctx context.Context, auth *coreauth.Auth) error {
	lookupCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	// Conservatively date the lookup before dispatch so a live 429 during fetch is never lifted by older headroom.
	lookedUpAt := t.now()
	body, errFetch := t.fetch(lookupCtx, t.config(), auth, usageURL)
	var doc usageDocument
	if errFetch == nil {
		errFetch = json.Unmarshal(body, &doc)
	}
	if errFetch != nil {
		t.setBackoff(auth, t.now().Add(MaxAge))
		return errFetch
	}
	if windows, ok := doc.quotaWindows(lookedUpAt); ok {
		accept := func(current *coreauth.Auth) (bool, error) {
			if !strings.EqualFold(strings.TrimSpace(current.Provider), "codex") ||
				(auth.RegistrationEpoch != 0 && current.RegistrationEpoch != auth.RegistrationEpoch) {
				return false, coreauth.ErrQuotaLookupCredentialChanged
			}
			if lookedUpAt.Before(current.Quota.LookedUpAt) {
				return false, nil
			}
			return true, nil
		}
		recorded, errObserve := t.manager.ObserveQuotaLookupWindows(ctx, auth.ID, windows, lookedUpAt, accept)
		if errObserve != nil {
			if !recorded {
				return errObserve
			}
			log.Warnf("failed to record Codex quota lookup: %v", errObserve)
		}
	}
	var credits *resetcredits.Credits
	if doc.ResetCredits != nil {
		credits = &resetcredits.Credits{Available: doc.ResetCredits.Available, Applicable: doc.ResetCredits.Applicable, Expiries: t.lookUpExpiries(ctx, auth, doc)}
	}
	errSkipCredits := errors.New("skip stale credit write")
	_, _, errModify := t.manager.Modify(ctx, auth.ID, 0, func(current *coreauth.Auth) error {
		if !strings.EqualFold(strings.TrimSpace(current.Provider), "codex") ||
			(auth.RegistrationEpoch != 0 && current.RegistrationEpoch != auth.RegistrationEpoch) {
			return coreauth.ErrQuotaLookupCredentialChanged
		}
		if lookedUpAt.Before(current.Quota.LookedUpAt) {
			return errSkipCredits
		}
		if prevChecked, okChecked := resetcredits.CheckedAt(current); okChecked && lookedUpAt.Before(prevChecked) {
			return errSkipCredits
		}
		if current.Metadata == nil {
			current.Metadata = map[string]any{}
		}
		resetcredits.Store(current.Metadata, lookedUpAt, credits)
		return nil
	})
	if errors.Is(errModify, errSkipCredits) {
		return nil
	}
	if errModify == nil {
		t.setBackoff(auth, time.Time{})
		t.mu.Lock()
		t.lookedUp[auth.ID] = RegistrationTime{Epoch: auth.RegistrationEpoch, At: lookedUpAt}
		t.mu.Unlock()
	}
	return errModify
}

// lookUpExpiries reads the credit list when the usage document reports credits held. A failed list
// lookup leaves the expiries unknown rather than failing the usage lookup.
func (t *Tracker) lookUpExpiries(ctx context.Context, auth *coreauth.Auth, doc usageDocument) []time.Time {
	if doc.ResetCredits == nil || doc.ResetCredits.Available <= 0 {
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	body, errFetch := t.fetch(lookupCtx, t.config(), auth, creditsURL)
	var credits creditsDocument
	if errFetch == nil {
		errFetch = json.Unmarshal(body, &credits)
	}
	if errFetch != nil {
		log.Debugf("codex reset credit list for %s failed: %v", auth.ID, errFetch)
		return nil
	}
	return credits.expiries()
}

// Eligible reports an enabled Codex ChatGPT login; API-key credentials have no account usage.
func Eligible(auth *coreauth.Auth) bool {
	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthKind() == coreauth.AuthKindAPIKey {
		return false
	}
	return metadataString(auth, "access_token") != ""
}

func (t *Tracker) isStale(auth *coreauth.Auth) bool {
	t.mu.Lock()
	lookedUpAt, ok := t.lookedUp[auth.ID].For(auth)
	t.mu.Unlock()
	return !ok || t.now().Sub(lookedUpAt) > MaxAge
}

func (t *Tracker) inBackoff(auth *coreauth.Auth) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	until, ok := t.backoff[auth.ID].For(auth)
	return ok && t.now().Before(until)
}

func (t *Tracker) setBackoff(auth *coreauth.Auth, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if until.IsZero() {
		delete(t.backoff, auth.ID)
		return
	}
	t.backoff[auth.ID] = RegistrationTime{Epoch: auth.RegistrationEpoch, At: until}
}

func (t *Tracker) wait(ctx context.Context) {
	if t.spacing <= 0 {
		return
	}
	timer := time.NewTimer(t.spacing)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func fetchDocument(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, url string) ([]byte, error) {
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header.Set("Authorization", "Bearer "+metadataString(auth, "access_token"))
	req.Header.Set("User-Agent", executor.CodexUserAgent)
	if accountID := metadataString(auth, "account_id"); accountID != "" {
		req.Header.Set(accountIDHeader, accountID)
	}
	resp, errDo := helps.NewUtlsHTTPClient(ctx, cfg, auth, requestTimeout).Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = resp.Body.Close() }()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lookup %s: HTTP %d", url, resp.StatusCode)
	}
	return body, nil
}

func metadataString(auth *coreauth.Auth, key string) string {
	value, _ := auth.Metadata[key].(string)
	return strings.TrimSpace(value)
}
