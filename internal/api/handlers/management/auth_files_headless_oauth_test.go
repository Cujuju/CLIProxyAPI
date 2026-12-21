package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type fakeCodexDeviceService struct {
	email     string
	release   chan struct{}
	cancelled chan struct{}
}

func (f *fakeCodexDeviceService) StartDeviceFlow(context.Context) (*codex.DeviceCode, error) {
	return &codex.DeviceCode{
		DeviceAuthID:    "dev-1",
		UserCode:        "ABCD-EFGH",
		VerificationURI: codex.DeviceVerificationURL,
		Interval:        5 * time.Second,
		ExpiresAt:       time.Now().Add(codex.DeviceTimeout),
	}, nil
}

func (f *fakeCodexDeviceService) WaitForDeviceAuthorization(ctx context.Context, _ *codex.DeviceCode) (*codex.CodexAuthBundle, error) {
	select {
	case <-ctx.Done():
		close(f.cancelled)
		return nil, ctx.Err()
	case <-f.release:
	}
	return &codex.CodexAuthBundle{TokenData: codex.CodexTokenData{
		AccessToken:  "device-access",
		RefreshToken: "device-refresh",
		Email:        f.email,
		PlanType:     "plus",
	}}, nil
}

func (f *fakeCodexDeviceService) CreateTokenStorage(bundle *codex.CodexAuthBundle) *codex.CodexTokenStorage {
	return codex.NewCodexAuth(nil).CreateTokenStorage(bundle)
}

func installFakeCodexDevice(t *testing.T, email string) *fakeCodexDeviceService {
	t.Helper()
	fake := &fakeCodexDeviceService{email: email, release: make(chan struct{}), cancelled: make(chan struct{})}
	orig := newCodexDeviceOAuthService
	newCodexDeviceOAuthService = func(*config.Config) codexDeviceOAuthService { return fake }
	t.Cleanup(func() { newCodexDeviceOAuthService = orig })
	return fake
}

func headlessOAuthRouter(h *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/callback", h.PostOAuthCallbackV8)
	router.GET("/v8/management/oauth/status", h.GetAuthStatus)
	router.DELETE("/v8/management/oauth/session", h.CancelAuthSession)
	return router
}

func startOAuthForTest(t *testing.T, router http.Handler, req *http.Request) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("auth-url status = %d: %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode auth-url: %v", err)
	}
	return out
}

func callbackForwarderRunning(port int) bool {
	callbackForwardersMu.Lock()
	defer callbackForwardersMu.Unlock()
	_, ok := callbackForwarders[port]
	return ok
}

func TestCodexDeviceModeReturnsUserCodeAndSavesOnApproval(t *testing.T) {
	authDir := t.TempDir()
	fake := installFakeCodexDevice(t, "device@example.com")
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil))

	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=codex&mode=device&is_webui=true", nil))
	if start["flow"] != "device" || start["user_code"] != "ABCD-EFGH" {
		t.Fatalf("start = %#v, want device flow with user_code", start)
	}
	if start["verification_uri"] != codex.DeviceVerificationURL || start["url"] != codex.DeviceVerificationURL {
		t.Fatalf("start = %#v, want url and verification_uri at %s", start, codex.DeviceVerificationURL)
	}
	if start["interval"] != float64(5) {
		t.Fatalf("interval = %v, want 5", start["interval"])
	}
	if expires, _ := start["expires_in"].(float64); expires <= 0 || expires > codex.DeviceTimeout.Seconds() {
		t.Fatalf("expires_in = %v, want within device timeout", start["expires_in"])
	}
	if callbackForwarderRunning(codexCallbackPort) {
		t.Fatal("device mode started the localhost:1455 callback forwarder")
	}
	state, _ := start["state"].(string)
	if !IsOAuthSessionPending(state, "codex") {
		t.Fatal("device session is not pending")
	}

	close(fake.release)
	if st := pollOAuthStatusUntilDone(t, router, state); st["status"] != "ok" {
		t.Fatalf("status = %#v, want ok", st)
	}
	matches, _ := filepath.Glob(filepath.Join(authDir, "codex-*.json"))
	if len(matches) != 1 {
		t.Fatalf("saved codex files = %v, want one", matches)
	}
	raw, _ := os.ReadFile(matches[0])
	if !strings.Contains(string(raw), "device-access") || !strings.Contains(string(raw), `"plan_type":"plus"`) {
		t.Fatalf("saved credential = %s", raw)
	}
}

func TestCodexDeviceModeFromPostBody(t *testing.T) {
	installFakeCodexDevice(t, "body@example.com")
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil))
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"codex","mode":"device"}`))
	req.Header.Set("Content-Type", "application/json")
	start := startOAuthForTest(t, router, req)
	if start["flow"] != "device" {
		t.Fatalf("start = %#v, want device flow from body mode", start)
	}
	_ = CancelOAuthSession(start["state"].(string))
}

func TestCodexDeviceModeCancelStopsPolling(t *testing.T) {
	authDir := t.TempDir()
	fake := installFakeCodexDevice(t, "cancel@example.com")
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil))

	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=codex&mode=device", nil))
	state, _ := start["state"].(string)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v8/management/oauth/session?state="+state, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cancel status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case <-fake.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("device polling did not stop after DELETE /oauth/session")
	}
	if matches, _ := filepath.Glob(filepath.Join(authDir, "*.json")); len(matches) != 0 {
		t.Fatalf("cancelled session saved %v", matches)
	}
}

func TestCodexDeviceModeTargetedReloginKeepsFile(t *testing.T) {
	authDir := t.TempDir()
	fake := installFakeCodexDevice(t, "target@example.com")
	manager := coreauth.NewManager(nil, nil, nil)
	const fileName = "codex-custom.json"
	meta := map[string]any{"type": "codex", "email": "target@example.com", "access_token": "old", "refresh_token": "old"}
	raw, _ := json.Marshal(meta)
	path := filepath.Join(authDir, fileName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	target := &coreauth.Auth{ID: fileName, FileName: fileName, Provider: "codex", Metadata: meta, Attributes: map[string]string{coreauth.AttributePath: path}}
	if _, err := manager.Register(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager))

	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?name="+fileName+"&mode=device", nil))
	if start["flow"] != "device" || start["target_auth_id"] != fileName {
		t.Fatalf("start = %#v, want device flow bound to %s", start, fileName)
	}
	close(fake.release)
	if st := pollOAuthStatusUntilDone(t, router, start["state"].(string)); st["status"] != "ok" || st["auth_id"] != fileName {
		t.Fatalf("status = %#v, want ok for %s", st, fileName)
	}
	saved, _ := os.ReadFile(path)
	if !strings.Contains(string(saved), "device-access") {
		t.Fatalf("target file not refreshed: %s", saved)
	}
}

type recordingClaudeOAuthService struct {
	*targetedTestClaudeOAuthService
	mu       sync.Mutex
	redirect string
	codes    []string
}

func (s *recordingClaudeOAuthService) SetRedirectURI(uri string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirect = uri
}

func (s *recordingClaudeOAuthService) ExchangeCodeForTokens(ctx context.Context, code, state string, pkce *claude.PKCECodes) (*claude.ClaudeAuthBundle, error) {
	s.mu.Lock()
	s.codes = append(s.codes, code)
	s.mu.Unlock()
	return s.targetedTestClaudeOAuthService.ExchangeCodeForTokens(ctx, code, state, pkce)
}

func installRecordingClaude(t *testing.T) *recordingClaudeOAuthService {
	t.Helper()
	svc := &recordingClaudeOAuthService{targetedTestClaudeOAuthService: &targetedTestClaudeOAuthService{email: "claude@example.com", accountUUID: "uuid-1", orgUUID: "org-1"}}
	orig := newClaudeOAuthService
	newClaudeOAuthService = func(*config.Config, string) claudeOAuthService { return svc }
	t.Cleanup(func() { newClaudeOAuthService = orig })
	return svc
}

func TestClaudeCodeModeUsesHostedRedirectAndAcceptsPastedCode(t *testing.T) {
	svc := installRecordingClaude(t)
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil))

	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=claude&mode=code&is_webui=true", nil))
	if start["flow"] != "code" {
		t.Fatalf("start = %#v, want flow code", start)
	}
	svc.mu.Lock()
	redirect := svc.redirect
	svc.mu.Unlock()
	if redirect != claude.ManualRedirectURI {
		t.Fatalf("redirect = %q, want %q", redirect, claude.ManualRedirectURI)
	}
	if callbackForwarderRunning(anthropicCallbackPort) {
		t.Fatal("code mode started the localhost:54545 callback forwarder")
	}

	state, _ := start["state"].(string)
	body := `{"provider":"claude","state":"` + state + `","code":"pasted-code#` + state + `"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("callback status = %d: %s", w.Code, w.Body.String())
	}
	if st := pollOAuthStatusUntilDone(t, router, state); st["status"] != "ok" {
		t.Fatalf("status = %#v, want ok", st)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.codes) != 1 || svc.codes[0] != "pasted-code" {
		t.Fatalf("exchanged codes = %v, want [pasted-code]", svc.codes)
	}
}

func TestClaudeWithoutModeKeepsLoopbackRedirect(t *testing.T) {
	svc := installRecordingClaude(t)
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil))
	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=claude", nil))
	if _, has := start["flow"]; has {
		t.Fatalf("start = %#v, want no flow for the default loopback login", start)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.redirect != "" {
		t.Fatalf("redirect = %q, want unset", svc.redirect)
	}
	_ = CancelOAuthSession(start["state"].(string))
}

func TestClaudeCodeModeRejectsFragmentFromAnotherSignIn(t *testing.T) {
	installRecordingClaude(t)
	router := headlessOAuthRouter(NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil))
	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=claude&mode=code", nil))
	state, _ := start["state"].(string)
	t.Cleanup(func() { CancelOAuthSession(state) })

	body := `{"provider":"claude","state":"` + state + `","code":"other-code#other-state"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("callback status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !IsOAuthSessionPending(state, "anthropic") {
		t.Fatal("a mismatched paste consumed the session")
	}
}

func TestDeprecatedV0CodexRouteIgnoresMode(t *testing.T) {
	installFakeCodexDevice(t, "v0@example.com")
	gin.SetMode(gin.TestMode)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	router := gin.New()
	router.GET("/v0/management/codex-auth-url", h.RequestCodexToken)
	start := startOAuthForTest(t, router, httptest.NewRequest(http.MethodGet, "/v0/management/codex-auth-url?mode=device", nil))
	t.Cleanup(func() { CancelOAuthSession(start["state"].(string)) })
	if _, has := start["flow"]; has {
		t.Fatalf("v0 start = %#v, want the unchanged browser login", start)
	}
}
