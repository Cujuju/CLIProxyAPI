package cliproxy

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Quota-only mode (antigravity.direct-api off) never calls Google's Cloud Code
// API: no executor, no models, no probes. Quota comes from the official CLI,
// which reports only the account it is signed into.

const (
	antigravityProvider = "antigravity"
	// antigravityCLIQuotaInterval spaces background CLI runs. A run takes about
	// 3s, starts no model turn and runs off every request path.
	antigravityCLIQuotaInterval = 5 * time.Minute
	// antigravityCLIQuotaActiveInterval spaces runs while quota is being used: a
	// 5-hour limit can be spent within minutes.
	antigravityCLIQuotaActiveInterval = time.Minute
	// antigravityCLIQuotaActiveHold keeps that pace after the last drop, since
	// quota can hold still between model turns.
	antigravityCLIQuotaActiveHold = 5 * time.Minute
)

var (
	errAntigravityCLIQuotaNoCredential = errors.New("antigravity quota-only mode needs one enabled Antigravity OAuth credential")
	errAntigravityCLIQuotaAmbiguous    = errors.New("antigravity quota-only mode supports one enabled credential: the CLI reports only its own account")
)

// antigravityCLIQuotaFetcher reads quota from the official CLI. Tests replace it.
var antigravityCLIQuotaFetcher func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error)

// antigravityCLIQuotaAccountFetcher is the default account-checked CLI fetcher.
var antigravityCLIQuotaAccountFetcher = sdkauth.FetchAntigravityCLIQuotaForAccount

// antigravityCLIQuota schedules CLI runs. One CLI login serves the process, like
// the package-level capability cache serves direct mode.
var antigravityCLIQuota antigravityCLIQuotaSchedule

type antigravityCLIQuotaSchedule struct {
	run     sync.Mutex                // serializes CLI runs
	last    antigravityCLIQuotaResult // guarded by run
	mu      sync.Mutex                // guards the fields below
	nextRun time.Time
	failure antigravityFailureState
	// remaining is the latest successful reading by bucket ID.
	remaining   map[string]float64
	activeUntil time.Time
}

// antigravityCLIQuotaResult is the outcome of the latest CLI run.
type antigravityCLIQuotaResult struct {
	finishedAt time.Time
	shareable  bool // false when the runner's own context ended the run
	id         string
	version    uint64
	epoch      uint64
	email      string
	err        error
}

func (s *Service) antigravityDirectAPIEnabled() bool {
	return s.currentConfig().AntigravityDirectAPIEnabled()
}

// retireAntigravityExecutor removes the executor so nothing can route to,
// refresh or probe Antigravity credentials through it.
func (s *Service) retireAntigravityExecutor() {
	if s == nil || s.coreManager == nil {
		return
	}
	s.coreManager.UnregisterExecutor(antigravityProvider)
	delete(s.ownedExecutors, antigravityProvider)
	delete(s.ownedRevisions, antigravityProvider)
}

func isAntigravityOAuthCredential(auth *coreauth.Auth) bool {
	return auth != nil && !isAntigravityAuthDisabled(auth) &&
		strings.EqualFold(strings.TrimSpace(auth.Provider), antigravityProvider) &&
		auth.AuthKind() == coreauth.AuthKindOAuth && strings.TrimSpace(auth.Attributes[coreauth.AttributeAPIKey]) == ""
}

func isAntigravityQuotaOnlyCredential(auth *coreauth.Auth) bool {
	if auth == nil || isAntigravityAuthDisabled(auth) {
		return false
	}
	return coreauth.IsAntigravityCLIAuth(auth) || isAntigravityOAuthCredential(auth)
}

// antigravityCLIQuotaCredential returns the single credential the CLI's quota describes.
// An explicit CLI-mode credential (`auth_mode: "cli"`) takes precedence over legacy OAuth
// credentials so a fresh install or mixed setup binds unambiguously to the CLI entry.
func (s *Service) antigravityCLIQuotaCredential() (*coreauth.Auth, error) {
	var foundCLI *coreauth.Auth
	var foundOAuth *coreauth.Auth
	oauthCount := 0
	for _, auth := range s.coreManager.List() {
		if auth == nil || isAntigravityAuthDisabled(auth) {
			continue
		}
		if coreauth.IsAntigravityCLIAuth(auth) {
			if foundCLI != nil {
				return nil, errAntigravityCLIQuotaAmbiguous
			}
			foundCLI = auth
			continue
		}
		if isAntigravityOAuthCredential(auth) {
			oauthCount++
			if foundOAuth == nil {
				foundOAuth = auth
			}
		}
	}
	if foundCLI != nil {
		return foundCLI, nil
	}
	if oauthCount > 1 {
		return nil, errAntigravityCLIQuotaAmbiguous
	}
	if foundOAuth == nil {
		return nil, errAntigravityCLIQuotaNoCredential
	}
	return foundOAuth, nil
}

func (s *Service) hasEnabledAntigravityCLICredential() bool {
	if s == nil || s.coreManager == nil {
		return false
	}
	for _, auth := range s.coreManager.List() {
		if auth != nil && !isAntigravityAuthDisabled(auth) && coreauth.IsAntigravityCLIAuth(auth) {
			return true
		}
	}
	return false
}

func antigravityCLIQuotaEmail(auth *coreauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	email, _ := auth.Metadata["email"].(string)
	return strings.TrimSpace(email)
}

// refreshAntigravityCLIQuota runs the CLI once and records its windows on the
// single eligible credential. It returns that credential's ID when one was bound.
// A caller that waited on a run in flight shares its result instead of running
// the CLI again, provided the target credential did not change.
func (s *Service) refreshAntigravityCLIQuota(ctx context.Context) (string, error) {
	calledAt := antigravityNowFunc()
	antigravityCLIQuota.run.Lock()
	defer antigravityCLIQuota.run.Unlock()
	auth, err := s.antigravityCLIQuotaCredential()
	if err != nil {
		return "", err
	}
	targetVersion := auth.CredentialVersion
	targetEpoch := auth.RegistrationEpoch
	targetEmail := antigravityCLIQuotaEmail(auth)
	if last := antigravityCLIQuota.last; last.shareable && last.finishedAt.After(calledAt) &&
		last.id == auth.ID && last.version == targetVersion && last.epoch == targetEpoch && last.email == targetEmail {
		return last.id, last.err
	}
	requestedAt := antigravityNowFunc()
	var buckets []sdkauth.AntigravityQuotaBucket
	if antigravityCLIQuotaFetcher != nil {
		buckets, err = antigravityCLIQuotaFetcher(ctx)
	} else {
		buckets, err = antigravityCLIQuotaAccountFetcher(ctx, targetEmail)
	}
	if err == nil {
		lookedUpAt := antigravityNowFunc()
		_, err = s.coreManager.ObserveQuotaLookupWindows(ctx, auth.ID, antigravitySummaryWindows(buckets, requestedAt), lookedUpAt,
			func(current *coreauth.Auth) (bool, error) {
				if !isAntigravityQuotaOnlyCredential(current) ||
					current.CredentialVersion != targetVersion ||
					current.RegistrationEpoch != targetEpoch ||
					antigravityCLIQuotaEmail(current) != targetEmail {
					return false, coreauth.ErrQuotaLookupCredentialChanged
				}
				return !lookedUpAt.Before(current.Quota.LookedUpAt), nil
			})
	}
	finishedAt := antigravityNowFunc()
	antigravityCLIQuota.last = antigravityCLIQuotaResult{
		finishedAt: finishedAt,
		shareable:  ctx.Err() == nil,
		id:         auth.ID,
		version:    targetVersion,
		epoch:      targetEpoch,
		email:      targetEmail,
		err:        err,
	}
	antigravityCLIQuota.finish(finishedAt, buckets, err == nil)
	return auth.ID, err
}

// finish schedules the next run: the CLI interval after success, shorter while
// quota is dropping, and the shared transient backoff after failure.
func (q *antigravityCLIQuotaSchedule) finish(now time.Time, buckets []sdkauth.AntigravityQuotaBucket, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ok {
		q.failure = antigravityFailureState{}
		remaining := make(map[string]float64, len(buckets))
		for _, bucket := range buckets {
			remaining[bucket.ID] = bucket.RemainingFraction
			if before, seen := q.remaining[bucket.ID]; seen && bucket.RemainingFraction < before {
				q.activeUntil = now.Add(antigravityCLIQuotaActiveHold)
			}
		}
		q.remaining = remaining
		interval := antigravityCLIQuotaInterval
		if now.Before(q.activeUntil) {
			interval = antigravityCLIQuotaActiveInterval
		}
		q.nextRun = now.Add(interval)
		return
	}
	q.failure = nextAntigravityFailure(q.failure, now, rand.Int64N)
	q.nextRun = q.failure.nextRetry
}

func (q *antigravityCLIQuotaSchedule) next() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.nextRun
}

// refreshAntigravityCLIQuotaIfDue is the background loop's quota-only scan.
func (s *Service) refreshAntigravityCLIQuotaIfDue(ctx context.Context) {
	if antigravityNowFunc().Before(antigravityCLIQuota.next()) {
		return
	}
	_, _ = s.refreshAntigravityCLIQuota(ctx)
}

// nextAntigravityCLIQuotaDelay mirrors direct mode: a past deadline runs on the
// next scan tick, so a missing credential never spins the loop.
func (s *Service) nextAntigravityCLIQuotaDelay() time.Duration {
	now := antigravityNowFunc()
	if next := antigravityCLIQuota.next(); next.After(now) && next.Before(now.Add(antigravityRefreshScanInterval)) {
		return next.Sub(now)
	}
	return antigravityRefreshScanInterval
}

// refreshAllAntigravityCLIQuota reports a binding error on every eligible credential.
func (s *Service) refreshAllAntigravityCLIQuota(ctx context.Context) map[string]error {
	failures := map[string]error{}
	id, err := s.refreshAntigravityCLIQuota(ctx)
	switch {
	case err == nil, errors.Is(err, errAntigravityCLIQuotaNoCredential):
	case id != "":
		failures[id] = err
	default:
		for _, auth := range s.coreManager.List() {
			if isAntigravityQuotaOnlyCredential(auth) {
				failures[auth.ID] = err
			}
		}
	}
	return failures
}
