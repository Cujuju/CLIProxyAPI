package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type fakeAntigravityCLIRunner struct {
	url       string
	state     string
	submitted chan string
	waitErr   error

	mu        sync.Mutex
	cancelled bool
	done      chan struct{}
}

func newFakeAntigravityCLIRunner(url, state string) *fakeAntigravityCLIRunner {
	return &fakeAntigravityCLIRunner{
		url:       url,
		state:     state,
		submitted: make(chan string, 1),
		done:      make(chan struct{}),
	}
}

func (f *fakeAntigravityCLIRunner) URL() string   { return f.url }
func (f *fakeAntigravityCLIRunner) State() string { return f.state }

func (f *fakeAntigravityCLIRunner) Submit(codeOrURL string) error {
	select {
	case f.submitted <- codeOrURL:
		close(f.done)
		return nil
	default:
		return errors.New("already submitted")
	}
}

func (f *fakeAntigravityCLIRunner) Wait() error {
	<-f.done
	f.mu.Lock()
	cancelled := f.cancelled
	f.mu.Unlock()
	if cancelled {
		return context.Canceled
	}
	return f.waitErr
}

func (f *fakeAntigravityCLIRunner) Cancel() {
	f.mu.Lock()
	if !f.cancelled {
		f.cancelled = true
		select {
		case <-f.done:
		default:
			close(f.done)
		}
	}
	f.mu.Unlock()
}

func newAntigravityCLITestHandler(t *testing.T) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	authDir := t.TempDir()
	cfg := &config.Config{AuthDir: authDir}
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	mgr := coreauth.NewManager(store, nil, nil)
	h := NewHandler(cfg, "", mgr)
	h.tokenStore = store

	r := gin.New()
	r.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
	r.POST("/v8/management/oauth/callback", h.PostOAuthCallbackV8)
	r.GET("/v8/management/oauth/status", h.GetAuthStatus)
	r.DELETE("/v8/management/oauth/session", h.CancelAuthSession)
	return h, r
}

func stubAntigravityCLIHooks(
	t *testing.T,
	statusFn func(context.Context) (bool, string, error),
	loginFn func(context.Context) (antigravityCLILoginRunner, error),
) {
	t.Helper()
	oldStatus := checkAntigravityCLIStatus
	oldLogin := startAntigravityCLILogin
	checkAntigravityCLIStatus = statusFn
	startAntigravityCLILogin = loginFn
	t.Cleanup(func() {
		checkAntigravityCLIStatus = oldStatus
		startAntigravityCLILogin = oldLogin
	})
}

func TestStartOAuthV8AntigravityCLIMissingBinary(t *testing.T) {
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) { return false, "", sdkAuth.ErrAntigravityCLINotFound },
		func(context.Context) (antigravityCLILoginRunner, error) { return nil, sdkAuth.ErrAntigravityCLINotFound },
	)
	_, r := newAntigravityCLITestHandler(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusConflict, w.Body.String())
	}
}

func TestStartOAuthV8AntigravityCLIAlreadySignedIn(t *testing.T) {
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) { return true, "cli-user@example.com", nil },
		func(context.Context) (antigravityCLILoginRunner, error) {
			t.Fatal("should not spawn agy login when already signed in")
			return nil, nil
		},
	)
	h, r := newAntigravityCLITestHandler(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["flow"] != oauthModeComplete || resp["completed"] != true {
		t.Fatalf("resp = %v, want flow=complete completed=true", resp)
	}
	auth, ok := h.authManager.GetByID(antigravityCLICredentialFileName)
	if !ok || auth == nil {
		t.Fatalf("expected %s to be registered in authManager", antigravityCLICredentialFileName)
	}
	if !coreauth.IsAntigravityCLIAuth(auth) {
		t.Fatalf("registered auth is not recognized as Antigravity CLI auth: %+v", auth.Metadata)
	}
	if email, _ := auth.Metadata["email"].(string); email != "cli-user@example.com" {
		t.Fatalf("email = %q, want cli-user@example.com", email)
	}

	// Polling status for the returned state should immediately report ok.
	wStatus := httptest.NewRecorder()
	reqStatus := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/status?state="+resp["state"].(string), nil)
	r.ServeHTTP(wStatus, reqStatus)
	var statusResp map[string]any
	_ = json.Unmarshal(wStatus.Body.Bytes(), &statusResp)
	if statusResp["status"] != "ok" {
		t.Fatalf("statusResp = %v, want status=ok", statusResp)
	}
}

func TestStartOAuthV8AntigravityCLILoginCodeFlow(t *testing.T) {
	runner := newFakeAntigravityCLIRunner("https://accounts.google.com/o/oauth2/auth?state=agy-cli-state-1", "agy-cli-state-1")
	signedIn := false
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) {
			if signedIn {
				return true, "signedin@example.com", nil
			}
			return false, "", nil
		},
		func(context.Context) (antigravityCLILoginRunner, error) { return runner, nil },
	)
	h, r := newAntigravityCLITestHandler(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("start status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var startResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &startResp)
	if startResp["flow"] != oauthModeCode || startResp["state"] != "agy-cli-state-1" || startResp["url"] != runner.url {
		t.Fatalf("startResp = %v", startResp)
	}

	signedIn = true
	cbBody, _ := json.Marshal(map[string]string{"state": "agy-cli-state-1", "code": "4/0A-test-code"})
	wCB := httptest.NewRecorder()
	reqCB := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", bytes.NewReader(cbBody))
	reqCB.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wCB, reqCB)
	if wCB.Code != http.StatusOK {
		t.Fatalf("callback status = %d, want 200; body=%s", wCB.Code, wCB.Body.String())
	}
	if got := <-runner.submitted; got != "4/0A-test-code" {
		t.Fatalf("submitted = %q, want 4/0A-test-code", got)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		wStatus := httptest.NewRecorder()
		reqStatus := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/status?state=agy-cli-state-1", nil)
		r.ServeHTTP(wStatus, reqStatus)
		var statusResp map[string]any
		_ = json.Unmarshal(wStatus.Body.Bytes(), &statusResp)
		if statusResp["status"] == "ok" {
			break
		}
		if statusResp["status"] == "error" {
			t.Fatalf("oauth status errored: %v", statusResp)
		}
		time.Sleep(15 * time.Millisecond)
	}

	auth, ok := h.authManager.GetByID(antigravityCLICredentialFileName)
	if !ok || !coreauth.IsAntigravityCLIAuth(auth) {
		t.Fatalf("expected %s to be saved and registered", antigravityCLICredentialFileName)
	}
}

func TestStartOAuthV8AntigravityCLICancelAndDirectRefusal(t *testing.T) {
	runner := newFakeAntigravityCLIRunner("https://accounts.google.com/o/oauth2/auth?state=agy-cli-cancel-1", "agy-cli-cancel-1")
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) { return false, "", nil },
		func(context.Context) (antigravityCLILoginRunner, error) { return runner, nil },
	)
	_, r := newAntigravityCLITestHandler(t)

	// Direct OAuth provider=antigravity must still be refused when direct-api is false.
	wDirect := httptest.NewRecorder()
	r.ServeHTTP(wDirect, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity", nil))
	if wDirect.Code != http.StatusConflict {
		t.Fatalf("direct antigravity status = %d, want 409", wDirect.Code)
	}

	// Start CLI login, then cancel it.
	wStart := httptest.NewRecorder()
	r.ServeHTTP(wStart, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil))
	if wStart.Code != http.StatusOK {
		t.Fatalf("start status = %d, want 200", wStart.Code)
	}
	wCancel := httptest.NewRecorder()
	r.ServeHTTP(wCancel, httptest.NewRequest(http.MethodDelete, "/v8/management/oauth/session?state=agy-cli-cancel-1", nil))
	if wCancel.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200", wCancel.Code)
	}
	runner.mu.Lock()
	cancelled := runner.cancelled
	runner.mu.Unlock()
	if !cancelled {
		t.Fatal("expected CancelAuthSession to cancel the running CLI login process")
	}
}

func TestStartOAuthV8AntigravityCLIRefusesOverwritingNonCLICredential(t *testing.T) {
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) { return true, "cli@example.com", nil },
		func(context.Context) (antigravityCLILoginRunner, error) { return nil, errors.New("unexpected") },
	)
	h, r := newAntigravityCLITestHandler(t)
	_, err := h.authManager.Register(t.Context(), &coreauth.Auth{
		ID:       antigravityCLICredentialFileName,
		Provider: "antigravity",
		FileName: antigravityCLICredentialFileName,
		Metadata: map[string]any{"type": "antigravity", "refresh_token": "keep-me"},
	})
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	existing, _ := h.authManager.GetByID(antigravityCLICredentialFileName)
	if existing.Metadata["refresh_token"] != "keep-me" {
		t.Fatal("existing non-CLI credential was modified")
	}
}

func TestStartOAuthV8AntigravityCLIFailsWhenStillSignedOutAfterLogin(t *testing.T) {
	runner := newFakeAntigravityCLIRunner("https://accounts.google.com/o/oauth2/auth?state=agy-cli-unsigned-1", "agy-cli-unsigned-1")
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) { return false, "", nil },
		func(context.Context) (antigravityCLILoginRunner, error) { return runner, nil },
	)
	_, r := newAntigravityCLITestHandler(t)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("start status = %d, want 200", w.Code)
	}
	cbBody, _ := json.Marshal(map[string]string{"state": "agy-cli-unsigned-1", "code": "code-1"})
	wCB := httptest.NewRecorder()
	reqCB := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", bytes.NewReader(cbBody))
	reqCB.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wCB, reqCB)
	if wCB.Code != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", wCB.Code)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		wStatus := httptest.NewRecorder()
		r.ServeHTTP(wStatus, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/status?state=agy-cli-unsigned-1", nil))
		var statusResp map[string]any
		_ = json.Unmarshal(wStatus.Body.Bytes(), &statusResp)
		if statusResp["status"] == "error" {
			return
		}
		if statusResp["status"] == "ok" {
			t.Fatalf("oauth status reported ok while still signed out: %v", statusResp)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for error status")
}

func TestStartOAuthV8AntigravityCLIRebindUpdatesAdoptedGrantHash(t *testing.T) {
	email := "a@example.com"
	stubAntigravityCLIHooks(t,
		func(context.Context) (bool, string, error) { return true, email, nil },
		func(context.Context) (antigravityCLILoginRunner, error) { return nil, errors.New("unexpected") },
	)
	h, r := newAntigravityCLITestHandler(t)

	// Bind account A.
	wA := httptest.NewRecorder()
	r.ServeHTTP(wA, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil))
	if wA.Code != http.StatusOK {
		t.Fatalf("bind A status = %d, want 200; body=%s", wA.Code, wA.Body.String())
	}
	var respA map[string]any
	_ = json.Unmarshal(wA.Body.Bytes(), &respA)
	stateA := respA["state"].(string)
	authA, _ := h.authManager.GetByID(antigravityCLICredentialFileName)
	hashA := coreauth.AuthGrantFingerprint(authA)

	// Rebind same credential to account B.
	email = "b@example.com"
	wB := httptest.NewRecorder()
	r.ServeHTTP(wB, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=antigravity-cli", nil))
	if wB.Code != http.StatusOK {
		t.Fatalf("bind B status = %d, want 200; body=%s", wB.Code, wB.Body.String())
	}
	authB, _ := h.authManager.GetByID(antigravityCLICredentialFileName)
	hashB := coreauth.AuthGrantFingerprint(authB)
	if hashA == hashB {
		t.Fatalf("expected distinct CLI grant hashes for A and B, both=%q", hashA)
	}
	if authB.AdoptedGrantHash != hashB {
		t.Fatalf("AdoptedGrantHash = %q, want %q (not stale %q)", authB.AdoptedGrantHash, hashB, hashA)
	}

	// Polling A's prior completed session must not report adopted=true after B replaced it.
	wStatusA := httptest.NewRecorder()
	r.ServeHTTP(wStatusA, httptest.NewRequest(http.MethodGet, "/v8/management/oauth/status?state="+stateA, nil))
	var statusA map[string]any
	_ = json.Unmarshal(wStatusA.Body.Bytes(), &statusA)
	if adopted, _ := statusA["adopted"].(bool); adopted {
		t.Fatalf("prior session A still reported adopted=true after rebind to B: %v", statusA)
	}
}
