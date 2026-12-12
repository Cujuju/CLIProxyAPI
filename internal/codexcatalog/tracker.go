// Package codexcatalog keeps each Codex login's model list from chatgpt.com, the list Codex itself shows.
package codexcatalog

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexusage"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// CheckInterval is how often credentials are checked for a stale list.
	CheckInterval = time.Minute
	// MaxAge matches the shared model catalog cadence.
	MaxAge = registry.ModelsRefreshInterval
	// failureBackoff spaces retries after a failed lookup without waiting a full MaxAge.
	failureBackoff = 15 * time.Minute
	// requestSpacing keeps lookups for many accounts from bursting.
	requestSpacing = 2 * time.Second
	// requestTimeout bounds one lookup.
	requestTimeout = 20 * time.Second

	accountIDHeader = "Chatgpt-Account-Id"
)

// modelsURL is the model list Codex reads; tests point it at a local server.
var modelsURL = "https://chatgpt.com/backend-api/codex/models"

// FetchFunc reads one credential's model list body as a Codex client at clientVersion.
type FetchFunc func(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, clientVersion string) ([]byte, error)

// Tracker looks up stale Codex model lists and publishes them to the registry.
type Tracker struct {
	manager *coreauth.Manager
	config  func() *config.Config
	fetch   FetchFunc
	now     func() time.Time
	spacing time.Duration

	mu      sync.Mutex
	backoff map[string]codexusage.RegistrationTime
}

// NewTracker builds a tracker over manager. cfg supplies the live config.
func NewTracker(manager *coreauth.Manager, cfg func() *config.Config) *Tracker {
	return &Tracker{manager: manager, config: cfg, fetch: fetchModels, now: time.Now, spacing: requestSpacing, backoff: map[string]codexusage.RegistrationTime{}}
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

// RefreshStale looks up every eligible credential whose list is missing or older than MaxAge.
func (t *Tracker) RefreshStale(ctx context.Context) {
	for _, auth := range t.manager.List() {
		if ctx.Err() != nil {
			return
		}
		if !codexusage.Eligible(auth) || !t.isStale(auth) || t.inBackoff(auth) {
			continue
		}
		if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && !exp.After(t.now()) {
			continue // the auth manager renews it; the next check retries
		}
		if errRefresh := t.Refresh(ctx, auth); errRefresh != nil {
			log.Debugf("codex model list lookup for %s failed: %v", auth.ID, errRefresh)
		}
		t.wait(ctx)
	}
}

// Refresh looks up one credential's model list now and publishes it.
func (t *Tracker) Refresh(ctx context.Context, auth *coreauth.Auth) error {
	lookupCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	fetchedAt := t.now()
	clientVersion := registry.CodexClientVersion(executor.CodexClientVersion)
	body, errFetch := t.fetch(lookupCtx, t.config(), auth, clientVersion)
	var models []*registry.ModelInfo
	if errFetch == nil {
		models, errFetch = registry.ParseCodexAccountModels(body)
	}
	if errFetch != nil {
		t.setBackoff(auth, t.now().Add(failureBackoff))
		return errFetch
	}
	t.setBackoff(auth, time.Time{})
	registry.PublishCodexAccountModels(auth.ID, registry.CodexAccountModelList{
		Models: models, AccountID: AccountID(auth), ClientVersion: clientVersion, FetchedAt: fetchedAt,
	}, false)
	return nil
}

// AccountID is the ChatGPT account a Codex credential signs in as.
func AccountID(auth *coreauth.Auth) string {
	return metadataString(auth, "account_id")
}

// ExpireAllExcept makes every other credential's list stale, so the next check looks them up.
// A Codex client seeing a changed list for one account means the others may have changed too.
func (t *Tracker) ExpireAllExcept(authID string) {
	registry.ExpireCodexAccountModels(authID)
	t.mu.Lock()
	for id := range t.backoff {
		if id != authID {
			delete(t.backoff, id)
		}
	}
	t.mu.Unlock()
}

func (t *Tracker) isStale(auth *coreauth.Auth) bool {
	list, ok := registry.CodexAccountModels(auth.ID)
	return !ok || list.Due() || list.AccountID != AccountID(auth) || t.now().Sub(list.FetchedAt) > MaxAge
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
	t.backoff[auth.ID] = codexusage.RegistrationTime{Epoch: auth.RegistrationEpoch, At: until}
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

func fetchModels(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, clientVersion string) ([]byte, error) {
	target, errURL := url.Parse(modelsURL)
	if errURL != nil {
		return nil, errURL
	}
	query := target.Query()
	query.Set("client_version", clientVersion)
	target.RawQuery = query.Encode()
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+metadataString(auth, "access_token"))
	req.Header.Set("User-Agent", executor.CodexUserAgent)
	if accountID := AccountID(auth); accountID != "" {
		req.Header.Set(accountIDHeader, accountID)
	}
	resp, errDo := helps.NewUtlsHTTPClient(ctx, cfg, auth, requestTimeout).Do(req)
	if errDo != nil {
		return nil, errDo
	}
	// DecodeResponseBody closes resp.Body through the decoder, or itself on failure.
	decoded, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		return nil, errDecode
	}
	defer func() { _ = decoded.Close() }()
	body, errRead := io.ReadAll(io.LimitReader(decoded, registry.MaxCodexAccountModelsBytes))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lookup %s: HTTP %d", target.Path, resp.StatusCode)
	}
	return body, nil
}

func metadataString(auth *coreauth.Auth, key string) string {
	value, _ := auth.Metadata[key].(string)
	return strings.TrimSpace(value)
}
