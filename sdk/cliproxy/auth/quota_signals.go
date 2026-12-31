package auth

import (
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"golang.org/x/net/http/httpguts"
)

const (
	maxQuotaSignalHeaders  = 64
	maxQuotaSignalValue    = 512
	maxRateLimitHeaderName = 128 // Bound names in open-ended provider header families.
)

func sameRateLimitCredential(a, b *Auth) bool {
	return a.Provider == b.Provider && !CredentialsChanged(a, b) &&
		authMetadataString(a, "account_id") == authMetadataString(b, "account_id")
}

// observeRateLimitHeaders retains raw limits from a single upstream batch.
func (a *Auth) observeRateLimitHeaders(receipt logging.ResponseHeadersReceipt) bool {
	previous := a.RateLimitReading
	if receipt.ReceivedAt.Before(previous.ObservedAt) || (receipt.ReceivedAt.Equal(previous.ObservedAt) && receipt.Sequence <= previous.sequence) {
		return false
	}
	raw := RateLimitHeaders(receipt.Batch)
	if len(raw) == 0 {
		return false
	}
	a.RateLimitReading = RateLimitReading{Headers: raw, ObservedAt: receipt.ReceivedAt, sequence: receipt.Sequence}
	return true
}

// ProviderSupportsQuotaObservation reports whether the named provider emits a
// passive credential-level quota snapshot understood by collectQuotaSignals.
func ProviderSupportsQuotaObservation(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude", "codex", "devin":
		return true
	default:
		return false
	}
}

// ObserveResponseHeadersForProvider replaces the passive quota snapshot with the
// signals carried by the current upstream response.
//
// The snapshot is replaced rather than merged: a watermark such as Retry-After
// or a "limit reached" flag only appears on the response that produced it, so
// accumulating signals across responses would leave an expired value visible
// indefinitely. Responses that carry no quota signal at all (transport
// failures, 5xx, unrelated endpoints) leave the previous snapshot untouched.
// A snapshot older than the current one is ignored, so a long stream that
// finishes after a newer response cannot restore its outdated watermark.
//
// Providers without quota headers discard stale header signals.
func (q *QuotaState) ObserveResponseHeadersForProvider(provider string, headers http.Header, observedAt time.Time) bool {
	return q.observeResponseHeaderTimesForProvider(provider, headers, nil, observedAt, true)
}

// ObserveResponseHeaderTimesForProvider replaces the snapshot using each header's receipt time.
func (q *QuotaState) ObserveResponseHeaderTimesForProvider(provider string, headers http.Header, headerTimes map[string]time.Time, observedAt time.Time) bool {
	return q.observeResponseHeaderTimesForProvider(provider, headers, headerTimes, observedAt, false)
}

func (q *QuotaState) observeResponseHeaderTimesForProvider(provider string, headers http.Header, headerTimes map[string]time.Time, observedAt time.Time, singleBatch bool) bool {
	if q == nil {
		return false
	}
	if !ProviderSupportsQuotaObservation(provider) {
		return q.ClearObservationSignals()
	}
	var sourceKeys map[string]string
	if len(headerTimes) > 0 {
		sourceKeys = make(map[string]string, len(headers))
	}
	next := collectQuotaSignalsWithSourceKeys(provider, headers, sourceKeys)
	if len(next) == 0 {
		return false
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	if observedAt.Before(q.ObservedAt) {
		return false
	}
	signalTimes := make(map[string]time.Time, len(next))
	for name := range next {
		if singleBatch {
			signalTimes[name] = observedAt
		} else {
			signalTimes[name] = headerTimes[sourceKeys[name]]
		}
	}
	q.Signals = next
	q.SignalObservedAt = signalTimes
	q.ObservedAt = observedAt
	return true
}

// ObserveLookupForProvider replaces the usage-lookup snapshot. It leaves the
// response snapshot alone, so traffic never erases windows only a lookup reports.
func (q *QuotaState) ObserveLookupForProvider(provider string, headers http.Header, lookedUpAt time.Time) bool {
	if q == nil || !ProviderSupportsQuotaObservation(provider) {
		return false
	}
	next := collectQuotaSignals(provider, headers)
	if len(next) == 0 {
		return false
	}
	if lookedUpAt.IsZero() {
		lookedUpAt = time.Now()
	}
	q.LookupSignals = next
	q.LookupWindows = nil
	q.LookedUpAt = lookedUpAt
	return true
}

// ClearObservationSignals removes header snapshots and preserves normalized lookup windows.
func (q *QuotaState) ClearObservationSignals() bool {
	if q == nil {
		return false
	}
	clearLookupTime := len(q.LookupWindows) == 0 && !q.LookedUpAt.IsZero()
	if len(q.Signals) == 0 && len(q.SignalObservedAt) == 0 && q.ObservedAt.IsZero() && len(q.LookupSignals) == 0 && !clearLookupTime {
		return false
	}
	q.Signals = nil
	q.SignalObservedAt = nil
	q.ObservedAt = time.Time{}
	q.LookupSignals = nil
	if clearLookupTime {
		q.LookedUpAt = time.Time{}
	}
	return true
}

// applyObservationFields writes only observation fields, leaving cooldown state alone.
func applyObservationFields(dst *QuotaState, observation QuotaState) {
	if dst == nil {
		return
	}
	dst.ObservedAt = observation.ObservedAt
	dst.Signals = observation.Signals
	dst.SignalObservedAt = observation.SignalObservedAt
	dst.LookedUpAt = observation.LookedUpAt
	dst.LookupSignals = observation.LookupSignals
	dst.LookupWindows = observation.LookupWindows
}

// cooldownFieldsOf copies only scheduler cooldown fields. Observation data is
// omitted so cooldown persistence and restore cannot replace a live snapshot.
func cooldownFieldsOf(q QuotaState) QuotaState {
	return QuotaState{
		Exceeded:      q.Exceeded,
		Reason:        q.Reason,
		NextRecoverAt: q.NextRecoverAt,
		BackoffLevel:  q.BackoffLevel,
	}
}

// applyCooldownFields writes only scheduler cooldown fields. ObservedAt and
// Signals are left untouched so a cooldown transition cannot erase the last
// upstream watermark.
func applyCooldownFields(dst *QuotaState, cooldown QuotaState) {
	if dst == nil {
		return
	}
	dst.Exceeded = cooldown.Exceeded
	dst.Reason = cooldown.Reason
	dst.NextRecoverAt = cooldown.NextRecoverAt
	dst.BackoffLevel = cooldown.BackoffLevel
	dst.cooldownSignals = maps.Clone(cooldown.cooldownSignals)
	dst.cooldownEvaluated = cooldown.Exceeded || cooldown.cooldownEvaluated
}

// copyCooldownFields copies scheduler cooldown fields from an existing
// QuotaState verbatim without altering cooldownEvaluated or touching passive
// observation fields (ObservedAt and Signals).
func copyCooldownFields(dst *QuotaState, source QuotaState) {
	if dst == nil {
		return
	}
	dst.Exceeded = source.Exceeded
	dst.Reason = source.Reason
	dst.NextRecoverAt = source.NextRecoverAt
	dst.BackoffLevel = source.BackoffLevel
	dst.cooldownSignals = maps.Clone(source.cooldownSignals)
	dst.cooldownEvaluated = source.cooldownEvaluated
}

func rejectedClaudeSignalsForCooldown(provider string, headers http.Header) map[string]string {
	if !strings.EqualFold(strings.TrimSpace(provider), "claude") {
		return nil
	}
	signals := collectQuotaSignals("claude", headers)
	if !hasRejectedClaudeUnifiedSignals(signals) {
		return nil
	}
	return signals
}

func sanitizePersistedClaudeCooldownSignals(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	headers := make(http.Header, len(raw))
	for key, val := range raw {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(key)), "anthropic-ratelimit-unified-") {
			headers.Set(key, val)
		}
	}
	return rejectedClaudeSignalsForCooldown("claude", headers)
}

// collectQuotaSignals builds the bounded snapshot for a single response.
func collectQuotaSignals(provider string, headers http.Header) map[string]string {
	return collectQuotaSignalsWithSourceKeys(provider, headers, nil)
}

func collectQuotaSignalsWithSourceKeys(provider string, headers http.Header, sourceKeys map[string]string) map[string]string {
	return collectSignalHeaders(headers, func(key string) string {
		name := http.CanonicalHeaderKey(strings.TrimSpace(key))
		if isQuotaSignalHeaderForProvider(provider, name) {
			return name
		}
		return ""
	}, strings.TrimSpace, sourceKeys)
}

// RateLimitHeaders selects the raw upstream rate-limit fields shared by desktop request and credential payloads.
func RateLimitHeaders(headers http.Header) map[string]string {
	return collectSignalHeaders(headers, rateLimitHeaderName, func(value string) string { return value }, nil)
}

func rateLimitHeaderName(key string) string {
	if len(key) > maxRateLimitHeaderName || !httpguts.ValidHeaderFieldName(key) || strings.HasSuffix(key, "-") {
		return ""
	}
	name := strings.ToLower(key)
	if name == "retry-after" || strings.HasPrefix(name, "x-ratelimit-") {
		return name
	}
	field, ok := strings.CutPrefix(name, "anthropic-ratelimit-")
	if ok && (field == "unified-fallback" || field == "unified-fallback-percentage" ||
		strings.HasPrefix(field, "requests-") || strings.HasPrefix(field, "tokens-") || strings.Contains(field, "-tokens-")) {
		return name
	}
	return ""
}

func collectSignalHeaders(headers http.Header, selectName, normalizeValue func(string) string, sourceKeys map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	names := make([]string, 0, len(headers))
	values := make(map[string]string, len(headers))
	for key, headerValues := range headers {
		canonicalKey := selectName(key)
		if canonicalKey == "" || len(headerValues) == 0 {
			continue
		}
		value := normalizeValue(headerValues[len(headerValues)-1])
		if !validQuotaSignalValue(value) {
			continue
		}
		if _, exists := values[canonicalKey]; !exists {
			names = append(names, canonicalKey)
		}
		values[canonicalKey] = value
		if sourceKeys != nil {
			sourceKeys[canonicalKey] = key
		}
	}
	if len(names) == 0 {
		return nil
	}
	// Rank then sort so truncation is deterministic and keeps credential-level
	// watermarks (plan, credits, primary) ahead of additional-limit namespaces.
	sort.Slice(names, func(i, j int) bool {
		ri, rj := quotaSignalRetentionRank(names[i]), quotaSignalRetentionRank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	if len(names) > maxQuotaSignalHeaders {
		names = names[:maxQuotaSignalHeaders]
	}
	signals := make(map[string]string, len(names))
	for _, name := range names {
		signals[name] = values[name]
	}
	return signals
}

// validQuotaSignalValue rejects empty, oversized, and control-character values.
// Observed values reach the plain-text upstream request log, so a value
// containing CR/LF could otherwise forge a header line there.
func validQuotaSignalValue(value string) bool {
	if len(value) > maxQuotaSignalValue || strings.TrimSpace(value) == "" {
		return false
	}
	for _, char := range value {
		if char < 0x20 || char == 0x7f {
			return false
		}
	}
	return true
}

func quotaSignalRetentionRank(name string) int {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "retry-after", strings.HasPrefix(lower, "anthropic-ratelimit-unified-"):
		return 0
	case lower == "x-codex-plan-type", lower == "x-codex-active-limit", strings.HasPrefix(lower, "x-codex-credits-"):
		return 1
	case lower == "x-codex-allowed", lower == "x-codex-limit-reached",
		strings.HasPrefix(lower, "x-codex-primary-"), strings.HasPrefix(lower, "x-codex-secondary-"):
		return 2
	case strings.HasPrefix(lower, "x-codex-code-review-"):
		return 3
	case strings.HasPrefix(lower, "x-codex-additional-"):
		return 5
	case strings.HasPrefix(lower, "x-codex-"):
		return 4
	default:
		return 6
	}
}

func isQuotaSignalHeaderForProvider(provider, name string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "retry-after" {
		return provider == "claude" || provider == "codex"
	}
	if strings.HasPrefix(name, "anthropic-ratelimit-unified-") {
		return provider == "claude"
	}
	if strings.HasPrefix(name, "x-ratelimit-") {
		// Observed Codex responses do not carry x-ratelimit-* headers; the only
		// upstream seen emitting them is Grok, which is excluded from quota
		// observation. The rule is kept so a future Codex rollout is captured
		// without another change, but it is expected to be inert today.
		return provider == "codex"
	}
	if !strings.HasPrefix(name, "x-codex-") {
		return false
	}
	if provider != "codex" {
		return false
	}
	if name == "x-codex-active-limit" || name == "x-codex-plan-type" ||
		strings.HasPrefix(name, "x-codex-credits-") {
		return true
	}
	// Codex namespaces each additional limit by a short name on the HTTP path
	// (x-codex-bengalfox-primary-used-percent) and by limit name on the
	// websocket path (x-codex-additional-<limit>-primary-used-percent), so the
	// suffix is matched instead of an exhaustive header list.
	for _, marker := range []string{
		"-allowed",
		"-limit-reached",
		"-limit-name",
		"-used-percent",
		"-window-minutes",
		"-reset-after-seconds",
		"-reset-at",
		"-over-secondary-limit-percent",
	} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// mergeQuotaObservation keeps the newest response and lookup snapshots, each
// independently, instead of unioning signals captured at different times, so
// merging an older snapshot can never resurrect a stale watermark.
func mergeQuotaObservation(target, source QuotaState) QuotaState {
	if !source.ObservedAt.IsZero() && !source.ObservedAt.Before(target.ObservedAt) {
		target.ObservedAt = source.ObservedAt
		target.Signals = cloneSignals(source.Signals)
		target.SignalObservedAt = maps.Clone(source.SignalObservedAt)
	}
	if !source.LookedUpAt.IsZero() && !source.LookedUpAt.Before(target.LookedUpAt) {
		target.LookedUpAt = source.LookedUpAt
		target.LookupSignals = cloneSignals(source.LookupSignals)
		target.LookupWindows = cloneQuotaWindows(source.LookupWindows)
	}
	return target
}

func rejectedQuotaSignalsForCooldown(provider string, headers http.Header) map[string]string {
	if strings.EqualFold(strings.TrimSpace(provider), "codex") {
		signals := collectQuotaSignals("codex", headers)
		if hasRejectedCodexSignals(signals) {
			return signals
		}
		return nil
	}
	return rejectedClaudeSignalsForCooldown(provider, headers)
}

func sanitizePersistedCooldownSignals(provider string, raw map[string]string) map[string]string {
	if !strings.EqualFold(provider, "codex") {
		return sanitizePersistedClaudeCooldownSignals(raw)
	}
	headers := make(http.Header, len(raw))
	for key, value := range raw {
		headers.Set(key, value)
	}
	return rejectedQuotaSignalsForCooldown("codex", headers)
}

var quotaObservationIdentityKeys = []string{
	AttributeConfiguredAccountID,
	"account_id",
	"account_uuid",
	"organization_uuid",
	"org_id",
	"team_id",
	"user_id",
	"user_name",
	"sub",
	"email",
}

func authQuotaIdentityField(auth *Auth, key string) string {
	if auth == nil || key == "" {
		return ""
	}
	if key == AttributeConfiguredAccountID {
		return auth.ConfiguredAccountID()
	}
	if value := authMetadataString(auth, key); value != "" {
		return value
	}
	return authAttribute(auth, key)
}

// sameQuotaObservationAccount reports whether existing and incoming still
// belong to the same provider account so passive quota observations can be
// carried across updates (including disable and re-enable transitions).
func sameQuotaObservationAccount(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	existingProvider := strings.ToLower(strings.TrimSpace(existing.Provider))
	incomingProvider := strings.ToLower(strings.TrimSpace(incoming.Provider))
	if existingProvider == "" || existingProvider != incomingProvider {
		return false
	}
	if existing.AuthKind() != incoming.AuthKind() {
		return false
	}
	if authQuotaIdentityField(existing, "base_url") != authQuotaIdentityField(incoming, "base_url") {
		return false
	}
	secretsChanged := secretGrantChanged(existing, incoming) ||
		authQuotaIdentityField(existing, "session_token") != authQuotaIdentityField(incoming, "session_token") ||
		(existingProvider == "devin" && DevinSessionToken(existing) != DevinSessionToken(incoming))
	matchedIdentity := false
	for _, key := range quotaObservationIdentityKeys {
		existingVal := authQuotaIdentityField(existing, key)
		incomingVal := authQuotaIdentityField(incoming, key)
		if existingVal == "" && incomingVal == "" {
			continue
		}
		if existingVal != "" && incomingVal != "" {
			equal := existingVal == incomingVal
			if key == "email" {
				equal = strings.EqualFold(existingVal, incomingVal)
			}
			if !equal {
				return false
			}
			matchedIdentity = true
			continue
		}
		if secretsChanged {
			return false
		}
	}
	if !secretsChanged || matchedIdentity {
		return true
	}
	existingRT := authRefreshToken(existing)
	return existingRT != "" && existingRT == authRefreshToken(incoming)
}
