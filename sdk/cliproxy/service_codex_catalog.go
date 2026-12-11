package cliproxy

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexcatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// newCodexModelTracker installs the change hook. Run calls it before HTTP starts, so a picker
// call never publishes a list nothing registers.
func (s *Service) newCodexModelTracker() *codexcatalog.Tracker {
	if s == nil || s.coreManager == nil {
		return nil
	}
	tracker := codexcatalog.NewTracker(s.coreManager, func() *config.Config { return s.currentConfig() })
	s.installCodexModelsHook(tracker)
	return tracker
}

// runCodexModelRefresh keeps each Codex login's chatgpt.com model list current until ctx ends.
func (s *Service) runCodexModelRefresh(ctx context.Context, tracker *codexcatalog.Tracker) {
	if tracker == nil {
		return
	}
	defer registry.SetCodexAccountModelsHooks(nil, nil)
	tracker.Run(ctx)
}

// installCodexModelsHook re-registers an account whose list changed. A change Codex saw expires the
// other accounts' lists, so they pick up the same models on the tracker's next check.
func (s *Service) installCodexModelsHook(tracker *codexcatalog.Tracker) {
	registry.SetCodexAccountModelsHooks(func(authID string, fromClient bool) {
		s.reregisterCodexAccountModels(authID)
		if fromClient && tracker != nil {
			tracker.ExpireAllExcept(authID)
		}
	}, func(authID string) (string, bool) {
		auth, ok := s.coreManager.GetByID(authID)
		if !ok || auth == nil {
			return "", false
		}
		return codexcatalog.AccountID(auth), true
	})
}

// reregisterCodexAccountModels republishes authID's routes after its chatgpt.com model list changed.
func (s *Service) reregisterCodexAccountModels(authID string) {
	if s == nil || s.coreManager == nil {
		return
	}
	if auth, ok := s.coreManager.GetByID(authID); ok && auth != nil {
		s.refreshModelRegistrationForAuth(auth)
	}
}

// codexAccountRouteModels adds the models chatgpt.com lists for a Codex login to its static plan models.
// Static entries keep their curated metadata; listed models the catalog lacks still route.
// A list stored for another ChatGPT account under the same credential ID is ignored.
func codexAccountRouteModels(auth *coreauth.Auth, static []*ModelInfo) []*ModelInfo {
	list, ok := registry.CodexAccountModels(auth.ID)
	if !ok || list.AccountID != codexcatalog.AccountID(auth) {
		return static
	}
	return appendDistinctModels(static, list.Models)
}
