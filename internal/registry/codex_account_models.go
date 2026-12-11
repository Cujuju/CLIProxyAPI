package registry

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
)

// MaxCodexAccountModelsBytes bounds a chatgpt.com model list read; it shares the Codex client catalog's limit.
const MaxCodexAccountModelsBytes = maxCodexClientModelsSize

// codexAccountModelOwner is the owner and type static Codex entries carry.
const codexAccountModelOwner = "openai"

// CodexAccountModelsChangeHook runs after an account's model list changes.
// fromClient reports that the list came from a Codex client's model-list call.
type CodexAccountModelsChangeHook func(authID string, fromClient bool)

// CodexAccountLookup reports the ChatGPT account a credential currently signs in as; ok is false once it is removed.
type CodexAccountLookup func(authID string) (accountID string, ok bool)

// CodexAccountModelList is one lookup of a Codex login's chatgpt.com model list.
type CodexAccountModelList struct {
	Models []*ModelInfo
	// AccountID is the ChatGPT account the list belongs to; a credential file can be replaced by another login.
	AccountID string
	// ClientVersion is the client_version the list was requested with; chatgpt.com lists more to newer clients.
	ClientVersion string
	// FetchedAt is when the lookup started; it orders lookups at the same version.
	FetchedAt time.Time
	// ExpiredAt is the newest expiry that targeted this credential; it survives replacements.
	// A list whose lookup started at or before it is due for a new lookup, and stays routable meanwhile.
	ExpiredAt time.Time
}

// Due reports whether a lookup newer than the latest expiry is needed.
func (l CodexAccountModelList) Due() bool {
	return !l.ExpiredAt.IsZero() && !l.FetchedAt.After(l.ExpiredAt)
}

// codexAccountModelStore holds the model list chatgpt.com returns for each Codex login.
// Codex shows this list, so routing registers it too.
var codexAccountModelStore = struct {
	mu            sync.RWMutex
	byAuth        map[string]CodexAccountModelList
	clientVersion string
	hook          CodexAccountModelsChangeHook
	lookup        CodexAccountLookup
	// lastExpiry and lastExpiryExcept record the newest expiry, so a credential's first lookup
	// that started before it is stored as due too.
	lastExpiry       time.Time
	lastExpiryExcept string
}{byAuth: map[string]CodexAccountModelList{}}

// codexAccountModelPublishMu serializes publications through their hook, so a caller that
// returns after publishing knows the list is registered, even when another caller stored it.
var codexAccountModelPublishMu sync.Mutex

type codexAccountModelsDocument struct {
	Models []struct {
		Slug                     string   `json:"slug"`
		DisplayName              string   `json:"display_name"`
		Description              string   `json:"description"`
		ContextWindow            int      `json:"context_window"`
		InputModalities          []string `json:"input_modalities"`
		SupportedReasoningLevels []struct {
			Effort string `json:"effort"`
		} `json:"supported_reasoning_levels"`
	} `json:"models"`
}

// ParseCodexAccountModels converts chatgpt.com's GET /backend-api/codex/models body into routable models.
func ParseCodexAccountModels(raw []byte) ([]*ModelInfo, error) {
	var doc codexAccountModelsDocument
	if errDecode := json.Unmarshal(raw, &doc); errDecode != nil {
		return nil, errDecode
	}
	models := make([]*ModelInfo, 0, len(doc.Models))
	seen := make(map[string]struct{}, len(doc.Models))
	for _, entry := range doc.Models {
		slug := strings.TrimSpace(entry.Slug)
		if slug == "" {
			continue
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		model := &ModelInfo{
			ID:                        slug,
			Object:                    "model",
			OwnedBy:                   codexAccountModelOwner,
			Type:                      codexAccountModelOwner,
			DisplayName:               strings.TrimSpace(entry.DisplayName),
			Description:               strings.TrimSpace(entry.Description),
			ContextLength:             entry.ContextWindow,
			SupportedParameters:       []string{"tools"},
			SupportedOutputModalities: []string{"text"},
		}
		for _, modality := range entry.InputModalities {
			if modality = strings.ToLower(strings.TrimSpace(modality)); modality != "" {
				model.SupportedInputModalities = append(model.SupportedInputModalities, modality)
			}
		}
		var levels []string
		for _, level := range entry.SupportedReasoningLevels {
			if effort := strings.ToLower(strings.TrimSpace(level.Effort)); effort != "" {
				levels = append(levels, effort)
			}
		}
		if len(levels) > 0 {
			model.Thinking = &ThinkingSupport{Levels: levels}
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, errors.New("codex model list has no models")
	}
	return models, nil
}

// SetCodexAccountModelsHooks installs the change hook and the account lookup; a later call replaces both.
// With a lookup set, a list is stored only for the login its credential currently signs in as.
func SetCodexAccountModelsHooks(hook CodexAccountModelsChangeHook, lookup CodexAccountLookup) {
	codexAccountModelStore.mu.Lock()
	codexAccountModelStore.hook = hook
	codexAccountModelStore.lookup = lookup
	codexAccountModelStore.mu.Unlock()
}

// PublishCodexAccountModels stores authID's list unless its credential no longer signs in as list.AccountID,
// or the stored list is newer: requested at a newer client_version, or started later at the same version.
// A changed list runs the change hook before this returns. It reports whether the list was stored.
func PublishCodexAccountModels(authID string, list CodexAccountModelList, fromClient bool) bool {
	authID = strings.TrimSpace(authID)
	if authID == "" || len(list.Models) == 0 {
		return false
	}
	// Compare clones with clones so copy-normalized fields never read as a change.
	list.Models = cloneModelInfos(list.Models)
	codexAccountModelPublishMu.Lock()
	defer codexAccountModelPublishMu.Unlock()
	store := &codexAccountModelStore
	store.mu.RLock()
	lookup := store.lookup
	store.mu.RUnlock()
	if lookup != nil {
		if current, ok := lookup(authID); !ok || current != list.AccountID {
			return false
		}
	}
	store.mu.Lock()
	previous, existed := store.byAuth[authID]
	if existed && previous.AccountID == list.AccountID && codexAccountModelListIsNewer(previous, list) {
		store.mu.Unlock()
		return false
	}
	changed := !existed || previous.AccountID != list.AccountID || !reflect.DeepEqual(previous.Models, list.Models)
	list.ExpiredAt = time.Time{}
	switch {
	case existed && previous.AccountID == list.AccountID:
		list.ExpiredAt = previous.ExpiredAt
	case authID != store.lastExpiryExcept:
		list.ExpiredAt = store.lastExpiry // a first lookup may have started before the newest expiry
	}
	store.byAuth[authID] = list
	hook := store.hook
	store.mu.Unlock()
	if changed && hook != nil {
		hook(authID, fromClient)
	}
	return true
}

// codexAccountModelListIsNewer reports whether stored supersedes incoming for the same account.
func codexAccountModelListIsNewer(stored, incoming CodexAccountModelList) bool {
	storedVersion, incomingVersion := parseCodexClientVersion(stored.ClientVersion), parseCodexClientVersion(incoming.ClientVersion)
	switch {
	case storedVersion == nil && incomingVersion == nil:
	case incomingVersion == nil:
		return true
	case storedVersion == nil:
		return false
	default:
		if order := compareCodexClientVersions(stored.ClientVersion, incoming.ClientVersion); order != 0 {
			return order > 0
		}
	}
	return stored.FetchedAt.After(incoming.FetchedAt)
}

// CodexAccountModels returns a copy of authID's stored list.
func CodexAccountModels(authID string) (CodexAccountModelList, bool) {
	codexAccountModelStore.mu.RLock()
	list, ok := codexAccountModelStore.byAuth[strings.TrimSpace(authID)]
	codexAccountModelStore.mu.RUnlock()
	if !ok {
		return CodexAccountModelList{}, false
	}
	list.Models = cloneModelInfos(list.Models)
	return list, true
}

// ExpireCodexAccountModels marks every list except exceptAuthID's as due for a new lookup; the lists stay routable.
func ExpireCodexAccountModels(exceptAuthID string) {
	exceptAuthID = strings.TrimSpace(exceptAuthID)
	now := time.Now()
	codexAccountModelStore.mu.Lock()
	defer codexAccountModelStore.mu.Unlock()
	codexAccountModelStore.lastExpiry, codexAccountModelStore.lastExpiryExcept = now, exceptAuthID
	for id, entry := range codexAccountModelStore.byAuth {
		if id != exceptAuthID {
			entry.ExpiredAt = now
			codexAccountModelStore.byAuth[id] = entry
		}
	}
}

// ForgetCodexAccountModels drops a removed credential's model list. Call it after the credential leaves
// the account lookup: it waits for an in-flight publication, and later ones find the credential gone.
func ForgetCodexAccountModels(authID string) {
	codexAccountModelPublishMu.Lock()
	defer codexAccountModelPublishMu.Unlock()
	codexAccountModelStore.mu.Lock()
	delete(codexAccountModelStore.byAuth, strings.TrimSpace(authID))
	codexAccountModelStore.mu.Unlock()
}

// NoteCodexClientVersion records version when it is the newest Codex client_version seen,
// so background lookups ask for every model a Codex client can show.
func NoteCodexClientVersion(version string) {
	version = strings.TrimSpace(version)
	if parseCodexClientVersion(version) == nil {
		return
	}
	codexAccountModelStore.mu.Lock()
	defer codexAccountModelStore.mu.Unlock()
	newest := codexAccountModelStore.clientVersion
	if newest == "" || compareCodexClientVersions(version, newest) > 0 {
		codexAccountModelStore.clientVersion = version
	}
}

// CodexClientVersion returns the newest client_version a Codex client sent, never older than floor.
func CodexClientVersion(floor string) string {
	codexAccountModelStore.mu.RLock()
	defer codexAccountModelStore.mu.RUnlock()
	newest := codexAccountModelStore.clientVersion
	if newest == "" || (parseCodexClientVersion(floor) != nil && compareCodexClientVersions(newest, floor) < 0) {
		return floor
	}
	return newest
}

// parseCodexClientVersion reads a dotted numeric version such as 0.177.1; nil means unparseable.
func parseCodexClientVersion(version string) []int64 {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if cut := strings.IndexAny(version, "-+"); cut != -1 {
		version = version[:cut]
	}
	if version == "" {
		return nil
	}
	parts := strings.Split(version, ".")
	nums := make([]int64, 0, len(parts))
	for _, part := range parts {
		num, errParse := strconv.ParseInt(part, 10, 64)
		if errParse != nil || num < 0 {
			return nil
		}
		nums = append(nums, num)
	}
	return nums
}

// compareCodexClientVersions orders two parseable versions; missing trailing parts count as zero.
func compareCodexClientVersions(a, b string) int {
	numsA, numsB := parseCodexClientVersion(a), parseCodexClientVersion(b)
	for i := 0; i < max(len(numsA), len(numsB)); i++ {
		var valA, valB int64
		if i < len(numsA) {
			valA = numsA[i]
		}
		if i < len(numsB) {
			valB = numsB[i]
		}
		if valA != valB {
			if valA < valB {
				return -1
			}
			return 1
		}
	}
	return 0
}
