package registry

import (
	"reflect"
	"testing"
	"time"
)

const codexAccountModelsTestBody = `{"models":[
	{"slug":"gpt-9-test","display_name":"GPT 9 Test","description":"d","context_window":400000,
	 "input_modalities":["text","Image"],"supported_reasoning_levels":[{"effort":"low"},{"effort":"High"}]},
	{"slug":"gpt-9-test"},
	{"slug":"  "},
	{"slug":"gpt-9-mini"}
]}`

func TestParseCodexAccountModels(t *testing.T) {
	models, errParse := ParseCodexAccountModels([]byte(codexAccountModelsTestBody))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if len(models) != 2 || models[0].ID != "gpt-9-test" || models[1].ID != "gpt-9-mini" {
		t.Fatalf("models = %+v, want gpt-9-test then gpt-9-mini once each", models)
	}
	first := models[0]
	if first.OwnedBy != "openai" || first.Type != "openai" || first.DisplayName != "GPT 9 Test" || first.ContextLength != 400000 {
		t.Fatalf("metadata = %+v", first)
	}
	if first.Thinking == nil || !reflect.DeepEqual(first.Thinking.Levels, []string{"low", "high"}) {
		t.Fatalf("thinking = %+v, want levels low, high", first.Thinking)
	}
	if !reflect.DeepEqual(first.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("input modalities = %v", first.SupportedInputModalities)
	}
	if models[1].Thinking != nil {
		t.Fatalf("a model without reasoning levels must not claim thinking support")
	}
}

func TestParseCodexAccountModelsRejectsEmptyLists(t *testing.T) {
	for _, body := range []string{`{"models":[]}`, `{"plan_type":"plus"}`, `not json`} {
		if _, errParse := ParseCodexAccountModels([]byte(body)); errParse == nil {
			t.Fatalf("ParseCodexAccountModels(%s) succeeded, want an error", body)
		}
	}
}

func codexTestList(t *testing.T, accountID, version string, at time.Time) CodexAccountModelList {
	t.Helper()
	models, errParse := ParseCodexAccountModels([]byte(codexAccountModelsTestBody))
	if errParse != nil {
		t.Fatal(errParse)
	}
	return CodexAccountModelList{Models: models, AccountID: accountID, ClientVersion: version, FetchedAt: at}
}

func TestPublishCodexAccountModelsRunsTheHookOnlyOnChange(t *testing.T) {
	const authID = "codex-account-models-hook"
	type call struct {
		authID     string
		fromClient bool
	}
	var calls []call
	SetCodexAccountModelsHooks(func(id string, fromClient bool) { calls = append(calls, call{id, fromClient}) }, nil)
	t.Cleanup(func() {
		SetCodexAccountModelsHooks(nil, nil)
		ForgetCodexAccountModels(authID)
	})
	now := time.Now()
	list := codexTestList(t, "acct-1", "0.177.1", now)

	PublishCodexAccountModels(authID, list, true)
	list.FetchedAt = now.Add(time.Minute)
	PublishCodexAccountModels(authID, list, false)
	if len(calls) != 1 || calls[0] != (call{authID, true}) {
		t.Fatalf("hook calls = %+v, want one call for the first publication", calls)
	}
	if stored, ok := CodexAccountModels(authID); !ok || !stored.FetchedAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("an unchanged list must still refresh its fetch time")
	}
	list.Models = list.Models[:1]
	list.FetchedAt = now.Add(2 * time.Minute)
	PublishCodexAccountModels(authID, list, false)
	list.AccountID = "acct-2" // another login under the same credential ID
	list.FetchedAt = now.Add(3 * time.Minute)
	PublishCodexAccountModels(authID, list, false)
	if len(calls) != 3 {
		t.Fatalf("hook calls = %+v, want calls for the changed list and the changed account", calls)
	}
}

// A lookup that started earlier, or asked as an older client, must not replace a newer list:
// chatgpt.com shows newer clients more models, and those are already routed.
func TestPublishCodexAccountModelsKeepsTheNewerList(t *testing.T) {
	const authID = "codex-account-models-newer"
	t.Cleanup(func() { ForgetCodexAccountModels(authID) })
	now := time.Now()
	newer := codexTestList(t, "acct-1", "0.177.1", now)
	if !PublishCodexAccountModels(authID, newer, true) {
		t.Fatal("first publication rejected")
	}
	for _, stale := range []CodexAccountModelList{
		{Models: newer.Models[:1], AccountID: "acct-1", ClientVersion: "0.170.0", FetchedAt: now.Add(time.Hour)},
		{Models: newer.Models[:1], AccountID: "acct-1", ClientVersion: "0.177.1", FetchedAt: now.Add(-time.Second)},
		{Models: newer.Models[:1], AccountID: "acct-1", ClientVersion: "", FetchedAt: now.Add(time.Hour)},
	} {
		if PublishCodexAccountModels(authID, stale, false) {
			t.Fatalf("publication %+v replaced the newer list", stale)
		}
	}
	if stored, _ := CodexAccountModels(authID); len(stored.Models) != len(newer.Models) {
		t.Fatalf("stored %d models, want the newer list's %d", len(stored.Models), len(newer.Models))
	}
	replacement := CodexAccountModelList{Models: newer.Models[:1], AccountID: "acct-2", ClientVersion: "0.100.0", FetchedAt: now.Add(-time.Hour)}
	if !PublishCodexAccountModels(authID, replacement, false) {
		t.Fatal("a list for a different account must replace the old account's list")
	}
}

// A publication returns only after its list is registered, even when another caller stored it first.
func TestPublishCodexAccountModelsWaitsForTheInFlightHook(t *testing.T) {
	const authID = "codex-account-models-in-flight"
	entered, release := make(chan struct{}), make(chan struct{})
	SetCodexAccountModelsHooks(func(string, bool) {
		close(entered)
		<-release
	}, nil)
	t.Cleanup(func() {
		SetCodexAccountModelsHooks(nil, nil)
		ForgetCodexAccountModels(authID)
	})
	list := codexTestList(t, "acct-1", "0.177.1", time.Now())
	go PublishCodexAccountModels(authID, list, true)
	<-entered
	second := make(chan struct{})
	go func() {
		PublishCodexAccountModels(authID, list, true)
		close(second)
	}()
	select {
	case <-second:
		t.Fatal("the identical publication returned before the first one's registration finished")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-second
}

func TestExpireCodexAccountModelsKeepsListsRoutable(t *testing.T) {
	const kept, expired = "codex-account-models-kept", "codex-account-models-expired"
	t.Cleanup(func() {
		ForgetCodexAccountModels(kept)
		ForgetCodexAccountModels(expired)
	})
	now := time.Now()
	PublishCodexAccountModels(kept, codexTestList(t, "a", "0.177.1", now), false)
	PublishCodexAccountModels(expired, codexTestList(t, "b", "0.177.1", now), false)

	ExpireCodexAccountModels(kept)
	if stored, _ := CodexAccountModels(kept); !stored.FetchedAt.Equal(now) {
		t.Fatalf("the excepted account's list expired")
	}
	stored, ok := CodexAccountModels(expired)
	if !ok || !stored.Due() || len(stored.Models) == 0 {
		t.Fatalf("expired list = %+v (ok=%v), want its models kept and marked expired", stored, ok)
	}
	// Expiry must not let a lookup that started before the stored one replace it.
	older := codexTestList(t, "b", "0.177.1", now.Add(-time.Second))
	older.Models = older.Models[:1]
	if PublishCodexAccountModels(expired, older, false) {
		t.Fatal("an older lookup replaced an expired list")
	}
	// A lookup that started before the expiry keeps the list due; one started after clears it.
	inFlight := codexTestList(t, "b", "0.177.1", stored.ExpiredAt)
	if !PublishCodexAccountModels(expired, inFlight, false) {
		t.Fatal("same-version lookup rejected")
	}
	if again, _ := CodexAccountModels(expired); !again.Due() {
		t.Fatal("a lookup started before the expiry cleared it")
	}
	if !PublishCodexAccountModels(expired, codexTestList(t, "b", "0.177.1", stored.ExpiredAt.Add(time.Second)), false) {
		t.Fatal("a fresh lookup was rejected")
	}
	if fresh, _ := CodexAccountModels(expired); fresh.Due() {
		t.Fatal("a lookup started after the expiry left the list due")
	}
	// A delayed lookup at a newer client version replaces the fresh list, but started before the
	// expiry, so the list is due again.
	delayed := codexTestList(t, "b", "0.180.0", stored.ExpiredAt.Add(-time.Minute))
	if !PublishCodexAccountModels(expired, delayed, false) {
		t.Fatal("newer-version lookup rejected")
	}
	if replaced, _ := CodexAccountModels(expired); !replaced.Due() {
		t.Fatal("a delayed pre-expiry lookup left the list fresh")
	}
	// A credential's first lookup that started before the expiry is stored as due.
	const first = "codex-account-models-first"
	t.Cleanup(func() { ForgetCodexAccountModels(first) })
	PublishCodexAccountModels(first, codexTestList(t, "c", "0.154.0", stored.ExpiredAt.Add(-time.Second)), false)
	if late, _ := CodexAccountModels(first); !late.Due() {
		t.Fatal("a first lookup that started before the expiry was stored as fresh")
	}
}

// A credential replaced by another login, or removed, keeps no list from the old login's lookups.
func TestPublishCodexAccountModelsChecksTheCurrentLogin(t *testing.T) {
	const authID = "codex-account-models-login"
	current := map[string]string{authID: "acct-new"}
	SetCodexAccountModelsHooks(nil, func(id string) (string, bool) {
		accountID, ok := current[id]
		return accountID, ok
	})
	t.Cleanup(func() {
		SetCodexAccountModelsHooks(nil, nil)
		ForgetCodexAccountModels(authID)
	})
	now := time.Now()
	if !PublishCodexAccountModels(authID, codexTestList(t, "acct-new", "0.177.1", now), true) {
		t.Fatal("the current login's list was rejected")
	}
	if PublishCodexAccountModels(authID, codexTestList(t, "acct-old", "0.180.0", now.Add(time.Hour)), true) {
		t.Fatal("a late list for the replaced login was stored")
	}
	delete(current, authID)
	if PublishCodexAccountModels(authID, codexTestList(t, "acct-new", "0.180.0", now.Add(time.Hour)), false) {
		t.Fatal("a list for a removed credential was stored")
	}
	if stored, _ := CodexAccountModels(authID); stored.AccountID != "acct-new" || stored.ClientVersion != "0.177.1" {
		t.Fatalf("stored = %+v, want the current login's list", stored)
	}
}

func TestNoteCodexClientVersionKeepsTheNewest(t *testing.T) {
	codexAccountModelStore.mu.Lock()
	saved := codexAccountModelStore.clientVersion
	codexAccountModelStore.clientVersion = ""
	codexAccountModelStore.mu.Unlock()
	t.Cleanup(func() {
		codexAccountModelStore.mu.Lock()
		codexAccountModelStore.clientVersion = saved
		codexAccountModelStore.mu.Unlock()
	})

	for _, step := range []struct{ version, newest string }{
		{"", "fallback"},
		{"not-a-version", "fallback"},
		{"0.177.1", "0.177.1"},
		{"0.170.0", "0.177.1"},
		{"v0.180.0-beta", "v0.180.0-beta"},
		{"0.180", "v0.180.0-beta"}, // equal to 0.180.0
		{"0.181", "0.181"},
	} {
		NoteCodexClientVersion(step.version)
		if got := CodexClientVersion("fallback"); got != step.newest {
			t.Fatalf("after %q newest = %q, want %q", step.version, got, step.newest)
		}
	}
	// The floor wins over an older client's version, so background lookups never ask for less.
	if got := CodexClientVersion("0.200.0"); got != "0.200.0" {
		t.Fatalf("CodexClientVersion(floor 0.200.0) = %q, want the floor", got)
	}
}
