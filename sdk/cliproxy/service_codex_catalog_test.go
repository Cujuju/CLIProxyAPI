package cliproxy

import (
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// A model chatgpt.com lists for a Codex login routes to Codex as soon as the list is published,
// with no catalog update. Static models keep routing and keep their curated metadata.
func TestCodexListedModelRoutesWithoutACatalogUpdate(t *testing.T) {
	const novel = "gpt-9-never-seen-route"
	static := registry.GetCodexProModels()[0]
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth, errRegister := svc.coreManager.Register(t.Context(), &coreauth.Auth{
		ID: "codex-listed-route", Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"plan_type": "pro", "runtime_only": "true"},
		Metadata:   map[string]any{"access_token": "token", "account_id": "acct-route"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() {
		registry.SetCodexAccountModelsHooks(nil, nil)
		registry.ForgetCodexAccountModels(auth.ID)
		reg.UnregisterClient(auth.ID)
	})
	svc.registerModelsForAuth(t.Context(), auth)
	if slices.Contains(util.GetProviderName(novel), "codex") {
		t.Fatalf("%s routed before chatgpt.com listed it", novel)
	}

	if svc.newCodexModelTracker() == nil {
		t.Fatal("no tracker")
	}
	listed, errParse := registry.ParseCodexAccountModels([]byte(`{"models":[
		{"slug":"` + novel + `","context_window":1000,"supported_reasoning_levels":[{"effort":"high"}]},
		{"slug":"` + static.ID + `","context_window":1}
	]}`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	// A list stored for another login under this credential ID must not route.
	registry.PublishCodexAccountModels(auth.ID, registry.CodexAccountModelList{Models: listed, AccountID: "acct-other", ClientVersion: "0.177.1", FetchedAt: time.Now()}, false)
	if slices.Contains(util.GetProviderName(novel), "codex") {
		t.Fatalf("%s routed from another account's list", novel)
	}
	registry.PublishCodexAccountModels(auth.ID, registry.CodexAccountModelList{Models: listed, AccountID: "acct-route", ClientVersion: "0.177.1", FetchedAt: time.Now()}, true)

	if !slices.Contains(util.GetProviderName(novel), "codex") {
		t.Fatalf("%s providers = %v, want codex once chatgpt.com lists it", novel, util.GetProviderName(novel))
	}
	if !reg.ClientSupportsModel(auth.ID, novel) || !reg.ClientSupportsModel(auth.ID, static.ID) {
		t.Fatal("the account must serve both the listed and the static models")
	}
	for _, model := range reg.GetModelsForClient(auth.ID) {
		if model.ID == static.ID && model.ContextLength != static.ContextLength {
			t.Fatalf("%s context = %d, want the static catalog's %d", static.ID, model.ContextLength, static.ContextLength)
		}
	}
}
