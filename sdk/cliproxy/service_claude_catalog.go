package cliproxy

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/claudeusage"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

// Also limits repeated misses (including typos) to one lookup per login per check.
const claudeModelCheckInterval = time.Minute

type claudeLogin struct {
	epoch                 uint64
	account, organization string
}

func claudeLoginFor(a *coreauth.Auth) claudeLogin {
	account, _ := a.Metadata["account_uuid"].(string)
	org, _ := a.Metadata["organization_uuid"].(string)
	return claudeLogin{a.RegistrationEpoch, account, org}
}

type claudeModelEntry struct {
	login                 claudeLogin
	list                  registry.ClaudeAccountModels
	nextRefresh, nextMiss time.Time
	pending               chan struct{}
}

type claudeAccountCatalog struct {
	mu      sync.Mutex
	entries map[string]*claudeModelEntry
	fetch   func(context.Context, *config.Config, *coreauth.Auth) (registry.ClaudeAccountModels, error)
}

func (c *claudeAccountCatalog) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, id)
}

func (c *claudeAccountCatalog) forAuth(a *coreauth.Auth) []*ModelInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.entries[a.ID]; entry != nil && entry.login == claudeLoginFor(a) && claudeusage.Eligible(a) {
		return entry.list.Models()
	}
	return nil
}

func fetchClaudeModels(ctx context.Context, cfg *config.Config, a *coreauth.Auth) (registry.ClaudeAccountModels, error) {
	client := claudeauth.NewClaudeAuthWithProxyURL(cfg, a.ProxyURL)
	token, _ := a.Metadata["access_token"].(string)
	return registry.ReadClaudeAccountModels(func(after string) ([]byte, error) {
		return client.FetchOAuthModels(ctx, token, after)
	})
}

func (s *Service) runClaudeModelRefresh(ctx context.Context) {
	if s.coreManager == nil {
		return
	}
	ticker := time.NewTicker(claudeModelCheckInterval)
	defer ticker.Stop()
	for {
		s.refreshClaudeModels(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) discoverClaudeModel(ctx context.Context, model string) {
	// A prefix only triggers discovery. Only IDs listed by Anthropic can become new routes.
	name := model[strings.LastIndex(model, "/")+1:]
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "claude-") {
		return
	}
	ctx, cancel := registry.WithCatalogFetchTimeout(ctx)
	defer cancel()
	s.refreshClaudeModels(ctx, true)
}

func (s *Service) refreshClaudeModels(ctx context.Context, miss bool) {
	for _, a := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if !claudeusage.Eligible(a) || !a.HasValidAccessToken(time.Now()) {
			continue
		}
		s.refreshClaudeLogin(ctx, a, miss)
	}
}

// Join an in-flight lookup through registration, so a racing request can use its result.
func (s *Service) refreshClaudeLogin(ctx context.Context, a *coreauth.Auth, miss bool) {
	c := &s.claudeModels
	login := claudeLoginFor(a)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*claudeModelEntry)
	}
	entry := c.entries[a.ID]
	if entry == nil || entry.login != login {
		// An old manager snapshot must not evict a replacement login's list.
		current, ok := s.coreManager.GetByID(a.ID)
		if !ok || !claudeusage.Eligible(current) || claudeLoginFor(current) != login {
			c.mu.Unlock()
			return
		}
		entry = &claudeModelEntry{login: login}
		c.entries[a.ID] = entry
	}
	if pending := entry.pending; pending != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-pending:
		}
		return
	}
	due := entry.nextRefresh
	if miss {
		due = entry.nextMiss
	}
	if time.Now().Before(due) {
		c.mu.Unlock()
		return
	}
	entry.pending = make(chan struct{})
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		close(entry.pending)
		entry.pending = nil
		c.mu.Unlock()
	}()

	fetch := c.fetch
	if fetch == nil {
		fetch = fetchClaudeModels
	}
	lookup, cancel := registry.WithCatalogFetchTimeout(ctx)
	defer cancel()
	list, err := fetch(lookup, s.currentConfig(), a)
	if ctx.Err() == context.Canceled {
		return
	}
	latest, ok := s.coreManager.GetByID(a.ID)
	if !ok || !claudeusage.Eligible(latest) || claudeLoginFor(latest) != login {
		return
	}

	c.mu.Lock()
	if c.entries[a.ID] != entry {
		c.mu.Unlock()
		return
	}
	if miss || err != nil {
		entry.nextMiss = time.Now().Add(claudeModelCheckInterval)
	}
	if err != nil {
		entry.nextRefresh = entry.nextMiss
		c.mu.Unlock()
		log.Warnf("Claude model discovery failed; keeping existing routes: %v", err)
		return
	}
	changed := !reflect.DeepEqual(entry.list, list)
	entry.list = list
	entry.nextRefresh = time.Now().Add(registry.ModelsRefreshInterval)
	c.mu.Unlock()
	if changed {
		s.refreshModelRegistrationForAuth(latest)
	}
}
