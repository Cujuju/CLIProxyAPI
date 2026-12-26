package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// antigravityDirectAPI turns on Antigravity's direct Cloud Code API for tests of that mode.
func antigravityDirectAPI(cfg *config.Config) *config.Config {
	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.Antigravity.DirectAPI = true
	return cfg
}

// quotaOnlyTestSetup isolates the CLI schedule and replaces the CLI with fetch.
func quotaOnlyTestSetup(t *testing.T, fetch func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error)) {
	t.Helper()
	resetAntigravityCapabilityCache()
	oldFetcher := antigravityCLIQuotaFetcher
	antigravityCLIQuotaFetcher = fetch
	antigravityCLIQuota = antigravityCLIQuotaSchedule{}
	t.Cleanup(func() {
		antigravityCLIQuotaFetcher = oldFetcher
		antigravityCLIQuota = antigravityCLIQuotaSchedule{}
		resetAntigravityCapabilityCache()
	})
}

// googleTrap fails the test on any request: quota-only mode must never reach Cloud Code.
func googleTrap(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("quota-only mode called the Cloud Code API: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func cliBuckets() []sdkauth.AntigravityQuotaBucket {
	return []sdkauth.AntigravityQuotaBucket{
		{ID: "gemini-5h", Window: sdkauth.AntigravityQuotaWindowFiveHour, RemainingFraction: 0.75, ResetTime: time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC), Description: "used"},
		{ID: "3p-weekly", Window: sdkauth.AntigravityQuotaWindowWeekly, RemainingFraction: 0.5, ResetTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	}
}

func TestAntigravityQuotaOnlyIsTheDefault(t *testing.T) {
	if (&config.Config{}).AntigravityDirectAPIEnabled() || (*config.Config)(nil).AntigravityDirectAPIEnabled() {
		t.Fatal("direct API must default to off")
	}
}

func TestAntigravityQuotaOnlyRegistersNoModelsAndNeverProbes(t *testing.T) {
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		return nil, errors.New("not called")
	})
	server, hits := googleTrap(t)
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	t.Cleanup(svc.WaitAntigravityProbes)
	auth, err := svc.coreManager.Register(t.Context(), antigravityTestAuth("quota-only-models", server.URL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	if models := GlobalModelRegistry().GetModelsForClient(auth.ID); len(models) != 0 {
		t.Fatalf("quota-only credential serves %d models, want 0", len(models))
	}
	if hits.Load() != 0 {
		t.Fatalf("Cloud Code requests = %d, want 0", hits.Load())
	}
}

func TestAntigravityQuotaOnlyRetiresExecutor(t *testing.T) {
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth := &coreauth.Auth{ID: "executor", Provider: "antigravity"}

	svc.registerExecutorForAuth(auth, true)
	if _, ok := svc.coreManager.Executor("antigravity"); ok {
		t.Fatal("quota-only mode registered the Antigravity executor")
	}

	svc.cfg = antigravityDirectAPI(nil)
	svc.registerExecutorForAuth(auth, true)
	if _, ok := svc.coreManager.Executor("antigravity"); !ok {
		t.Fatal("direct mode must register the Antigravity executor")
	}

	svc.cfg = &config.Config{}
	svc.registerExecutorForAuth(auth, true)
	if _, ok := svc.coreManager.Executor("antigravity"); ok {
		t.Fatal("switching direct API off must retire the Antigravity executor")
	}
	if _, owned := svc.ownedExecutors["antigravity"]; owned {
		t.Fatal("retired executor still tracked as owned")
	}

	// A reload whose only Antigravity credential is disabled never reaches the per-auth switch.
	svc.cfg = antigravityDirectAPI(nil)
	svc.registerExecutorForAuth(auth, true)
	svc.cfg = &config.Config{}
	disabled := &coreauth.Auth{ID: "executor", Provider: "antigravity", Disabled: true}
	svc.registerAvailableExecutors(t.Context(), executorRegistrationOptions{forceReplaceAuths: true, auths: []*coreauth.Auth{disabled}})
	if _, ok := svc.coreManager.Executor("antigravity"); ok {
		t.Fatal("a reload with only disabled credentials kept the Antigravity executor")
	}
}

func TestAntigravityQuotaOnlyUsageLookupReadsCLI(t *testing.T) {
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		return cliBuckets(), nil
	})
	server, hits := googleTrap(t)
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth := antigravityTestAuth("quota-only-usage", server.URL)
	// An expired login keeps its refresh token; quota-only mode never refreshes it.
	delete(auth.Metadata, "access_token")
	auth.Metadata["refresh_token"] = "refresh-quota-only-usage"
	auth, err := svc.coreManager.Register(t.Context(), auth)
	if err != nil {
		t.Fatal(err)
	}
	lookup := svc.NewAntigravityUsageLookup()
	if !lookup.Eligible(auth) {
		t.Fatal("quota-only mode must not require the credential's access token")
	}
	if lookup.NeedsAccessToken(auth) {
		t.Fatal("quota-only mode must not renew the credential's access token before a lookup")
	}

	if err := lookup.Refresh(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	current, _ := svc.coreManager.GetByID(auth.ID)
	keys := map[string]float64{}
	for _, window := range current.Quota.LookupWindows {
		keys[window.Key] = *window.UsedPercent
	}
	if len(keys) != 2 || keys["ag_summary:gemini-5h"] != 25 || keys["ag_summary:3p-weekly"] != 50 {
		t.Fatalf("recorded windows = %v, want CLI buckets", keys)
	}
	if cliCalls.Load() != 1 || hits.Load() != 0 {
		t.Fatalf("cli calls = %d, Cloud Code requests = %d; want 1 and 0", cliCalls.Load(), hits.Load())
	}
}

func TestAntigravityQuotaOnlyRefusesAmbiguousAccount(t *testing.T) {
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		return cliBuckets(), nil
	})
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	first, _ := svc.coreManager.Register(t.Context(), antigravityTestAuth("account-a", "https://unused.invalid"))
	second, _ := svc.coreManager.Register(t.Context(), antigravityTestAuth("account-b", "https://unused.invalid"))

	if err := svc.NewAntigravityUsageLookup().Refresh(t.Context(), first); !errors.Is(err, errAntigravityCLIQuotaAmbiguous) {
		t.Fatalf("Refresh error = %v, want ambiguous account", err)
	}
	failures := svc.NewAntigravityUsageLookup().RefreshAll(t.Context())
	if len(failures) != 2 || failures[first.ID] == nil || failures[second.ID] == nil {
		t.Fatalf("RefreshAll failures = %v, want both credentials", failures)
	}
	if cliCalls.Load() != 0 {
		t.Fatalf("cli calls = %d, want 0 when the account is ambiguous", cliCalls.Load())
	}
}

func TestAntigravityQuotaOnlyRefreshesAtStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cliCalls atomic.Int32
		quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
			cliCalls.Add(1)
			return cliBuckets(), nil
		})
		svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
		auth, err := svc.coreManager.Register(t.Context(), antigravityTestAuth("quota-only-startup", "https://unused.invalid"))
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go svc.runAntigravityModelRefresh(ctx)
		synctest.Wait()

		if calls := cliCalls.Load(); calls != 1 {
			t.Fatalf("CLI quota fetches at startup = %d, want 1", calls)
		}
		current, ok := svc.coreManager.GetByID(auth.ID)
		if !ok {
			t.Fatalf("credential %q missing after startup", auth.ID)
		}
		keys := map[string]float64{}
		for _, window := range current.Quota.LookupWindows {
			if window.UsedPercent != nil {
				keys[window.Key] = *window.UsedPercent
			}
		}
		if len(keys) != 2 || keys["ag_summary:gemini-5h"] != 25 || keys["ag_summary:3p-weekly"] != 50 {
			t.Fatalf("recorded startup windows = %v, want CLI buckets", keys)
		}
	})
}

func TestAntigravityQuotaOnlyBackgroundSchedule(t *testing.T) {
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	oldClock := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = oldClock })
	var cliCalls atomic.Int32
	fail := true
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		if fail {
			return nil, errors.New("cli failed")
		}
		return cliBuckets(), nil
	})
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}

	// No credential: nothing runs, and the loop waits a full scan instead of spinning.
	svc.refreshAntigravityModels(t.Context())
	if cliCalls.Load() != 0 || svc.nextAntigravityModelRefreshDelay() != antigravityRefreshScanInterval {
		t.Fatalf("cli calls = %d, delay = %s", cliCalls.Load(), svc.nextAntigravityModelRefreshDelay())
	}

	if _, err := svc.coreManager.Register(t.Context(), antigravityTestAuth("background", "https://unused.invalid")); err != nil {
		t.Fatal(err)
	}
	svc.refreshAntigravityModels(t.Context())
	retry := antigravityCLIQuota.next()
	if cliCalls.Load() != 1 || !retry.After(now) || retry.After(now.Add(antigravityCapabilityRetryMax)) {
		t.Fatalf("after failure: cli calls = %d, retry at %s", cliCalls.Load(), retry)
	}
	svc.refreshAntigravityModels(t.Context())
	if cliCalls.Load() != 1 {
		t.Fatal("a failed run must back off before retrying")
	}

	now = retry
	fail = false
	svc.refreshAntigravityModels(t.Context())
	if cliCalls.Load() != 2 || !antigravityCLIQuota.next().Equal(now.Add(antigravityCLIQuotaInterval)) {
		t.Fatalf("after success: cli calls = %d, next at %s", cliCalls.Load(), antigravityCLIQuota.next())
	}
}

func TestAntigravityQuotaOnlyPollsFasterWhileInUse(t *testing.T) {
	now := time.Date(2026, 12, 26, 19, 0, 0, 0, time.UTC)
	oldClock := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = oldClock })
	remaining := 1.0
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		return []sdkauth.AntigravityQuotaBucket{{ID: "3p-5h", Window: sdkauth.AntigravityQuotaWindowFiveHour, RemainingFraction: remaining}}, nil
	})
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	if _, err := svc.coreManager.Register(t.Context(), antigravityTestAuth("in-use", "https://unused.invalid")); err != nil {
		t.Fatal(err)
	}
	poll := func(step string, fraction float64, want time.Duration) {
		t.Helper()
		remaining = fraction
		svc.refreshAntigravityModels(t.Context())
		next := antigravityCLIQuota.next()
		if got := next.Sub(now); got != want {
			t.Fatalf("%s: next run in %s, want %s", step, got, want)
		}
		now = next
	}

	poll("first reading", 1, antigravityCLIQuotaInterval)
	poll("unused", 1, antigravityCLIQuotaInterval)
	poll("use seen", 0.4, antigravityCLIQuotaActiveInterval)
	// Usage can hold still between model turns, so one quiet reading keeps the fast pace.
	for quiet := antigravityCLIQuotaActiveInterval; quiet < antigravityCLIQuotaActiveHold; quiet += antigravityCLIQuotaActiveInterval {
		poll("quiet "+quiet.String(), 0.4, antigravityCLIQuotaActiveInterval)
	}
	poll("hold over", 0.4, antigravityCLIQuotaInterval)
	poll("reset", 1, antigravityCLIQuotaInterval)
}

func TestAntigravityQuotaOnlyLookupErrorNamesCLI(t *testing.T) {
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		return nil, errors.New("antigravity cli not found")
	})
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth, _ := svc.coreManager.Register(t.Context(), antigravityTestAuth("missing-cli", "https://unused.invalid"))
	err := svc.NewAntigravityUsageLookup().Refresh(t.Context(), auth)
	if err == nil || !strings.Contains(err.Error(), "antigravity cli") {
		t.Fatalf("Refresh error = %v, want the CLI failure", err)
	}
}

func TestAntigravityQuotaOnlyRefreshSharesRunInFlight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		if cliCalls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return cliBuckets(), nil
	})
	// A strictly advancing clock that signals each read, so the test knows the
	// second caller has arrived (Windows' clock can repeat within a tick).
	clockReads := make(chan struct{}, 16)
	var ticks atomic.Int64
	start := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	oldClock := antigravityNowFunc
	antigravityNowFunc = func() time.Time {
		clockReads <- struct{}{}
		return start.Add(time.Duration(ticks.Add(1)) * time.Millisecond)
	}
	t.Cleanup(func() { antigravityNowFunc = oldClock })
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth, err := svc.coreManager.Register(t.Context(), antigravityTestAuth("in-flight", "https://unused.invalid"))
	if err != nil {
		t.Fatal(err)
	}

	background := make(chan error, 1)
	go func() { _, errRun := svc.refreshAntigravityCLIQuota(t.Context()); background <- errRun }()
	<-entered
	for len(clockReads) > 0 {
		<-clockReads
	}
	manual := make(chan error, 1)
	go func() { manual <- svc.NewAntigravityUsageLookup().Refresh(t.Context(), auth) }()
	<-clockReads
	close(release)

	if errRun := <-background; errRun != nil {
		t.Fatal(errRun)
	}
	if errRun := <-manual; errRun != nil {
		t.Fatal(errRun)
	}
	if cliCalls.Load() != 1 {
		t.Fatalf("cli runs = %d, want 1: a refresh during a run must share it", cliCalls.Load())
	}
}

func antigravityCLITestAuth(id string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:       id,
		Provider: "antigravity",
		FileName: id,
		Label:    "Antigravity CLI",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":                                "antigravity",
			coreauth.AttributeAntigravityAuthMode: coreauth.AntigravityAuthModeCLI,
			"label":                               "Antigravity CLI",
		},
	}
}

func TestAntigravityQuotaOnlyCLICredentialWorksWithoutOAuth(t *testing.T) {
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		return cliBuckets(), nil
	})
	_, hits := googleTrap(t)
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	t.Cleanup(svc.WaitAntigravityProbes)
	cliAuth, err := svc.coreManager.Register(t.Context(), antigravityCLITestAuth("antigravity-cli.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(cliAuth.ID) })

	lookup := svc.NewAntigravityUsageLookup()
	if !lookup.Eligible(cliAuth) {
		t.Fatal("CLI credential must be eligible for usage lookup")
	}
	if lookup.NeedsAccessToken(cliAuth) {
		t.Fatal("CLI credential must not require an OAuth access token")
	}
	if err := lookup.Refresh(t.Context(), cliAuth); err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}
	current, _ := svc.coreManager.GetByID(cliAuth.ID)
	if len(current.Quota.LookupWindows) != 2 {
		t.Fatalf("LookupWindows = %d, want 2", len(current.Quota.LookupWindows))
	}
	if cliCalls.Load() != 1 || hits.Load() != 0 {
		t.Fatalf("cliCalls = %d, hits = %d; want 1 and 0", cliCalls.Load(), hits.Load())
	}
}

func TestAntigravityCLICredentialNeverRegistersModelsInDirectMode(t *testing.T) {
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		return cliBuckets(), nil
	})
	_, hits := googleTrap(t)
	svc := &Service{cfg: antigravityDirectAPI(&config.Config{}), coreManager: coreauth.NewManager(nil, nil, nil)}
	t.Cleanup(svc.WaitAntigravityProbes)
	cliAuth, err := svc.coreManager.Register(t.Context(), antigravityCLITestAuth("antigravity-cli.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(cliAuth.ID) })

	svc.registerModelsForAuth(t.Context(), cliAuth)
	if models := GlobalModelRegistry().GetModelsForClient(cliAuth.ID); len(models) != 0 {
		t.Fatalf("CLI credential registered %d models in direct mode, want 0", len(models))
	}
	lookup := svc.NewAntigravityUsageLookup()
	if !lookup.Eligible(cliAuth) || lookup.NeedsAccessToken(cliAuth) {
		t.Fatal("CLI credential must stay CLI-backed even when direct-api is enabled")
	}
	if err := lookup.Refresh(t.Context(), cliAuth); err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}
	if cliCalls.Load() != 1 || hits.Load() != 0 {
		t.Fatalf("cliCalls = %d, hits = %d; want 1 and 0", cliCalls.Load(), hits.Load())
	}
}

func TestAntigravityQuotaOnlyCLICredentialPreferredOverMultipleOAuth(t *testing.T) {
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		return cliBuckets(), nil
	})
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	_, _ = svc.coreManager.Register(t.Context(), antigravityTestAuth("oauth-a", "https://unused.invalid"))
	_, _ = svc.coreManager.Register(t.Context(), antigravityTestAuth("oauth-b", "https://unused.invalid"))
	cliAuth, _ := svc.coreManager.Register(t.Context(), antigravityCLITestAuth("antigravity-cli.json"))

	if err := svc.NewAntigravityUsageLookup().Refresh(t.Context(), cliAuth); err != nil {
		t.Fatalf("Refresh(cliAuth) failed: %v", err)
	}
	if cliCalls.Load() != 1 {
		t.Fatalf("cliCalls = %d, want 1", cliCalls.Load())
	}
}

func TestAntigravityCLICredentialIsolatedFromDirectRefreshAndVerify(t *testing.T) {
	svc := &Service{cfg: antigravityDirectAPI(&config.Config{}), coreManager: coreauth.NewManager(nil, nil, nil)}
	cliAuth, err := svc.coreManager.Register(t.Context(), antigravityCLITestAuth("antigravity-cli.json"))
	if err != nil {
		t.Fatal(err)
	}
	if svc.isLazyAntigravityCatalogAuthEligible(t.Context(), cliAuth, "gemini-3-pro", time.Now()) {
		t.Fatal("CLI credential must not be eligible for lazy catalog discovery")
	}
	if _, errRefresh := svc.coreManager.ForceRefreshAuth(t.Context(), cliAuth.ID); errRefresh == nil {
		t.Fatal("ForceRefreshAuth must reject CLI credentials")
	}
	if _, errVerify := svc.coreManager.VerifyInference(t.Context(), cliAuth.ID, "gemini-3-pro"); errVerify == nil {
		t.Fatal("VerifyInference must reject CLI credentials")
	}
}

func TestAntigravityQuotaOnlyFencesInFlightRebind(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		close(entered)
		<-release
		return cliBuckets(), nil
	})
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	cliA := antigravityCLITestAuth("antigravity-cli.json")
	cliA.Metadata["email"] = "a@example.com"
	auth, err := svc.coreManager.Register(t.Context(), cliA)
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- svc.NewAntigravityUsageLookup().Refresh(t.Context(), auth) }()
	<-entered

	// Rebind the same ID to account B while account A's CLI fetch is in flight.
	cliB := antigravityCLITestAuth("antigravity-cli.json")
	cliB.Metadata["email"] = "b@example.com"
	if _, errUpdate := svc.coreManager.Update(t.Context(), cliB); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	close(release)

	if errRefresh := <-errCh; !errors.Is(errRefresh, coreauth.ErrQuotaLookupCredentialChanged) {
		t.Fatalf("Refresh error = %v, want ErrQuotaLookupCredentialChanged", errRefresh)
	}
	current, _ := svc.coreManager.GetByID("antigravity-cli.json")
	if len(current.Quota.LookupWindows) != 0 {
		t.Fatalf("account B received %d windows from account A's in-flight fetch", len(current.Quota.LookupWindows))
	}
}

func TestAntigravityDirectModeStillSchedulesCLIBackgroundRefresh(t *testing.T) {
	var cliCalls atomic.Int32
	quotaOnlyTestSetup(t, func(context.Context) ([]sdkauth.AntigravityQuotaBucket, error) {
		cliCalls.Add(1)
		return cliBuckets(), nil
	})
	svc := &Service{cfg: antigravityDirectAPI(&config.Config{}), coreManager: coreauth.NewManager(nil, nil, nil)}
	if _, err := svc.coreManager.Register(t.Context(), antigravityCLITestAuth("antigravity-cli.json")); err != nil {
		t.Fatal(err)
	}
	svc.refreshAntigravityModels(t.Context())
	if cliCalls.Load() != 1 {
		t.Fatalf("cliCalls in direct mode = %d, want 1", cliCalls.Load())
	}
}
