package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func claudeCatalogService(t *testing.T, baseURL string) (*Service, *coreauth.Auth) {
	t.Helper()
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	a, err := s.coreManager.Register(t.Context(), &coreauth.Auth{
		ID: t.Name(), Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"runtime_only": "true", "base_url": baseURL, "excluded_models": "claude-excluded"},
		Metadata:   map[string]any{"access_token": "test", "account_uuid": "original"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	s.coreManager.SetModelMissResolver(s.discoverClaudeModel)
	s.registerModelsForAuth(t.Context(), a)
	return s, a
}

func TestClaudeModelMissRoutesFirstRequestThroughRegistry(t *testing.T) {
	const novel = "claude-future-unlisted"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/v1/messages" || ojson.GetBytesNoCopy(body, "model").String() != novel {
			t.Errorf("unexpected upstream request: %s %v", r.URL.Path, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"routed"}],"stop_reason":"end_turn"}`)
	}))
	defer upstream.Close()
	s, a := claudeCatalogService(t, upstream.URL)
	static := registry.GetClaudeModels()[0]
	calls := 0
	s.claudeModels.fetch = func(context.Context, *config.Config, *coreauth.Auth) (registry.ClaudeAccountModels, error) {
		calls++
		return registry.ReadClaudeAccountModels(func(string) ([]byte, error) {
			data := `{"id":"` + static.ID + `","max_input_tokens":1}`
			if calls > 1 {
				data += `,{"id":"` + novel + `"},{"id":"claude-excluded"}`
			}
			return []byte(`{"data":[` + data + `]}`), nil
		})
	}
	s.refreshClaudeModels(t.Context(), false)
	s.refreshClaudeModels(t.Context(), false)
	reg := registry.GetGlobalRegistry()
	if calls != 1 || reg.ClientSupportsModel(a.ID, novel) {
		t.Fatal("expected one background lookup before launch")
	}
	h := handlers.NewBaseAPIHandlers(&s.cfg.SDKConfig, s.coreManager)
	raw := []byte(`{"model":"` + novel + `","max_tokens":10,"messages":[{"role":"user","content":"test"}]}`)
	body, _, failure := h.ExecuteWithAuthManager(t.Context(), "claude", novel, raw, "")
	if failure != nil {
		t.Fatal(failure.Error)
	}
	if !strings.Contains(string(body), "routed") || !reg.ClientSupportsModel(a.ID, novel) {
		t.Fatal("first request did not reach upstream")
	}
	for _, name := range []string{"claude-excluded", "claude-typo", "other-unknown"} {
		_, _, failure = h.ExecuteWithAuthManager(t.Context(), "claude", name, raw, "")
		if failure == nil || failure.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s must remain unroutable", name)
		}
	}
	if calls != 2 {
		t.Fatalf("got %d catalog calls, want startup and first miss only", calls)
	}
	if !reg.ClientSupportsModel(a.ID, static.ID) {
		t.Fatal("lost static route")
	}
	for _, m := range reg.GetModelsForClient(a.ID) {
		if m.ID == static.ID && m.ContextLength != static.ContextLength {
			t.Fatal("overwrote static metadata")
		}
	}
}

func TestClaudeCatalogRejectsLookupCompletedAfterReplacement(t *testing.T) {
	s, a := claudeCatalogService(t, "")
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.claudeModels.fetch = func(context.Context, *config.Config, *coreauth.Auth) (registry.ClaudeAccountModels, error) {
		close(started)
		<-release
		return registry.ReadClaudeAccountModels(func(string) ([]byte, error) {
			return []byte(`{"data":[{"id":"claude-superseded"}]}`), nil
		})
	}
	go func() {
		defer close(done)
		s.refreshClaudeModels(t.Context(), false)
	}()
	<-started
	replacement := a.Clone()
	replacement.Metadata["account_uuid"] = "replacement"
	_, err := s.coreManager.Register(t.Context(), replacement)
	close(release)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if len(s.claudeModels.forAuth(a)) != 0 || registry.GetGlobalRegistry().ClientSupportsModel(a.ID, "claude-superseded") {
		t.Fatal("published an old login's delayed catalog")
	}
}

func TestClaudeCatalogRefreshRetainsOnlySameLogin(t *testing.T) {
	s, a := claudeCatalogService(t, "")
	calls := 0
	s.claudeModels.fetch = func(context.Context, *config.Config, *coreauth.Auth) (registry.ClaudeAccountModels, error) {
		calls++
		if calls > 1 {
			return registry.ClaudeAccountModels{}, errors.New("offline")
		}
		return registry.ReadClaudeAccountModels(func(string) ([]byte, error) { return []byte(`{"data":[{"id":"claude-account-private"}]}`), nil })
	}
	s.refreshClaudeModels(t.Context(), false)
	s.claudeModels.entries[a.ID].nextRefresh = time.Time{}
	s.refreshClaudeModels(t.Context(), false)
	s.registerModelsForAuth(t.Context(), a)
	if calls != 2 || !registry.GetGlobalRegistry().ClientSupportsModel(a.ID, "claude-account-private") {
		t.Fatal("failed refresh removed last good list")
	}
	replacement := a.Clone()
	replacement.Metadata["account_uuid"] = "replacement"
	if len(s.claudeModels.forAuth(replacement)) != 0 {
		t.Fatal("new account inherited old list")
	}
	replacement = a.Clone()
	replacement.RegistrationEpoch++
	if len(s.claudeModels.forAuth(replacement)) != 0 {
		t.Fatal("new registration inherited old list")
	}
	replacement = a.Clone()
	replacement.Attributes["api_key"] = "test"
	if len(s.claudeModels.forAuth(replacement)) != 0 {
		t.Fatal("API key inherited OAuth routes")
	}
}
