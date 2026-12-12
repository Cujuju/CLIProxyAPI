package codexcatalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const trackerTestBody = `{"models":[{"slug":"gpt-9-tracker","supported_reasoning_levels":[{"effort":"high"}]}]}`

func trackerTestAuth(id string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"runtime_only": "true"},
		Metadata:   map[string]any{"access_token": "token-" + id, "account_id": "acct-" + id}}
}

func newTestTracker(t *testing.T, fetch FetchFunc, auths ...*coreauth.Auth) *Tracker {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	for _, auth := range auths {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
		authID := auth.ID
		t.Cleanup(func() { registry.ForgetCodexAccountModels(authID) })
	}
	tracker := NewTracker(manager, func() *config.Config { return &config.Config{} })
	tracker.fetch = fetch
	tracker.spacing = 0
	return tracker
}

func TestRefreshStalePublishesEachAccountsList(t *testing.T) {
	fetched := map[string]int{}
	tracker := newTestTracker(t, func(_ context.Context, _ *config.Config, auth *coreauth.Auth, _ string) ([]byte, error) {
		fetched[auth.ID]++
		return []byte(trackerTestBody), nil
	}, trackerTestAuth("tracker-a"), trackerTestAuth("tracker-b"))

	tracker.RefreshStale(context.Background())
	tracker.RefreshStale(context.Background())
	for _, id := range []string{"tracker-a", "tracker-b"} {
		if fetched[id] != 1 {
			t.Fatalf("%s fetched %d times, want once while its list is fresh", id, fetched[id])
		}
		if list, ok := registry.CodexAccountModels(id); !ok || len(list.Models) != 1 || list.Models[0].ID != "gpt-9-tracker" || list.AccountID != "acct-"+id {
			t.Fatalf("%s list = %+v, want the fetched model for the account", id, list)
		}
	}

	tracker.ExpireAllExcept("tracker-a")
	tracker.RefreshStale(context.Background())
	if fetched["tracker-a"] != 1 || fetched["tracker-b"] != 2 {
		t.Fatalf("fetches after expiry = %v, want only tracker-b looked up again", fetched)
	}
}

func TestRefreshFailureBacksOffAndKeepsTheLastList(t *testing.T) {
	fail := false
	tracker := newTestTracker(t, func(context.Context, *config.Config, *coreauth.Auth, string) ([]byte, error) {
		if fail {
			return nil, errors.New("chatgpt.com unavailable")
		}
		return []byte(trackerTestBody), nil
	}, trackerTestAuth("tracker-fail"))
	auth := trackerTestAuth("tracker-fail")
	if errRefresh := tracker.Refresh(context.Background(), auth); errRefresh != nil {
		t.Fatal(errRefresh)
	}
	fail = true
	if errRefresh := tracker.Refresh(context.Background(), auth); errRefresh == nil {
		t.Fatal("Refresh succeeded, want the fetch error")
	}
	if !tracker.inBackoff(auth) {
		t.Fatal("a failed lookup must back off")
	}
	if list, ok := registry.CodexAccountModels(auth.ID); !ok || len(list.Models) != 1 {
		t.Fatalf("a failed lookup dropped the last list: %+v", list)
	}
}

// A credential registered under a backed-off ID is looked up on the next check.
func TestRefreshStaleLooksUpAReplacementDespiteTheOldBackoff(t *testing.T) {
	fail := true
	calls := 0
	tracker := newTestTracker(t, func(context.Context, *config.Config, *coreauth.Auth, string) ([]byte, error) {
		calls++
		if fail {
			return nil, errors.New("chatgpt.com unavailable")
		}
		return []byte(trackerTestBody), nil
	}, trackerTestAuth("tracker-replaced"))
	tracker.RefreshStale(context.Background())
	fail = false
	tracker.manager.Remove(context.Background(), "tracker-replaced")
	if _, errRegister := tracker.manager.Register(context.Background(), trackerTestAuth("tracker-replaced")); errRegister != nil {
		t.Fatal(errRegister)
	}
	tracker.RefreshStale(context.Background())
	if calls != 2 {
		t.Fatalf("lookups = %d, want the replacement looked up despite the old credential's backoff", calls)
	}
}

func TestFetchModelsSendsTheAccountsLogin(t *testing.T) {
	var got *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		_, _ = w.Write([]byte(trackerTestBody))
	}))
	defer server.Close()
	previous := modelsURL
	modelsURL = server.URL + "/backend-api/codex/models"
	t.Cleanup(func() { modelsURL = previous })

	body, errFetch := fetchModels(context.Background(), &config.Config{}, trackerTestAuth("fetch"), "0.177.1")
	if errFetch != nil || string(body) != trackerTestBody {
		t.Fatalf("fetchModels = %q, %v", body, errFetch)
	}
	if got.Header.Get("Authorization") != "Bearer token-fetch" || got.Header.Get(accountIDHeader) != "acct-fetch" {
		t.Fatalf("headers = %v, want the account's token and account ID", got.Header)
	}
	if got.URL.Query().Get("client_version") != "0.177.1" {
		t.Fatalf("client_version = %q; chatgpt.com filters the list by it", got.URL.Query().Get("client_version"))
	}
}

func TestFetchModelsRejectsErrorStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	previous := modelsURL
	modelsURL = server.URL
	t.Cleanup(func() { modelsURL = previous })
	if _, errFetch := fetchModels(context.Background(), &config.Config{}, trackerTestAuth("fetch-403"), "0.177.1"); errFetch == nil {
		t.Fatal("fetchModels accepted a 403")
	}
}

// A lookup for a credential removed while it ran must not store a list for it.
func TestRefreshSkipsARemovedCredential(t *testing.T) {
	var tracker *Tracker
	registry.SetCodexAccountModelsHooks(nil, func(authID string) (string, bool) {
		auth, ok := tracker.manager.GetByID(authID)
		if !ok {
			return "", false
		}
		return AccountID(auth), true
	})
	t.Cleanup(func() { registry.SetCodexAccountModelsHooks(nil, nil) })
	tracker = newTestTracker(t, func(ctx context.Context, _ *config.Config, auth *coreauth.Auth, _ string) ([]byte, error) {
		tracker.manager.Remove(ctx, auth.ID)
		return []byte(trackerTestBody), nil
	}, trackerTestAuth("tracker-removed"))
	if errRefresh := tracker.Refresh(context.Background(), trackerTestAuth("tracker-removed")); errRefresh != nil {
		t.Fatal(errRefresh)
	}
	if _, ok := registry.CodexAccountModels("tracker-removed"); ok {
		t.Fatal("a removed credential's lookup stored a list")
	}
}
