package management

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityCLIProvider           = "antigravity-cli"
	antigravityCLICredentialFileName = "antigravity-cli.json"
	antigravityCLIDefaultLabel       = "Antigravity CLI"
	oauthModeComplete                = "complete"
	antigravityCLIBindRefreshTimeout = 35 * time.Second
)

type antigravityCLILoginRunner interface {
	URL() string
	State() string
	Submit(codeOrURL string) error
	Wait() error
	Cancel()
}

var (
	checkAntigravityCLIStatus = sdkAuth.CheckAntigravityCLIStatus
	startAntigravityCLILogin  = func(ctx context.Context) (antigravityCLILoginRunner, error) {
		return sdkAuth.StartAntigravityCLILogin(ctx)
	}
)

type antigravityCLILoginState struct {
	owner  *Handler
	runner antigravityCLILoginRunner

	mu        sync.Mutex
	submitted bool
	cancelled bool
}

func (s *antigravityCLILoginState) submit(input string) error {
	s.mu.Lock()
	if s.cancelled || s.submitted {
		s.mu.Unlock()
		return errors.New("antigravity cli login session is no longer accepting callbacks")
	}
	s.submitted = true
	s.mu.Unlock()
	if err := s.runner.Submit(input); err != nil {
		s.mu.Lock()
		s.submitted = false
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *antigravityCLILoginState) cancel() {
	s.mu.Lock()
	if s.cancelled {
		s.mu.Unlock()
		return
	}
	s.cancelled = true
	s.mu.Unlock()
	if s.runner != nil {
		s.runner.Cancel()
	}
}

func (s *oauthSessionStore) RegisterAntigravityCLI(state string, cliState *antigravityCLILoginState) error {
	state = strings.TrimSpace(state)
	if state == "" || cliState == nil {
		return errInvalidOAuthState
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	if _, exists := s.sessions[state]; exists {
		return errOAuthSessionExists
	}
	s.sessions[state] = oauthSession{
		Provider:       antigravityCLIProvider,
		Source:         oauthSessionSourceBuiltin,
		AntigravityCLI: cliState,
		CreatedAt:      now,
		ExpiresAt:      now.Add(s.ttl),
	}
	return nil
}

func (h *Handler) existingAntigravityCLICredential() *coreauth.Auth {
	if h == nil || h.authManager == nil {
		return nil
	}
	for _, auth := range h.authManager.List() {
		if coreauth.IsAntigravityCLIAuth(auth) {
			return auth
		}
	}
	return nil
}

func buildAntigravityCLIRecord(email string, existing *coreauth.Auth) *coreauth.Auth {
	fileName := antigravityCLICredentialFileName
	id := antigravityCLICredentialFileName
	meta := map[string]any{}
	attrs := map[string]string{}
	if existing != nil {
		if strings.TrimSpace(existing.ID) != "" {
			id = existing.ID
		}
		if strings.TrimSpace(existing.FileName) != "" {
			fileName = existing.FileName
		}
		for k, v := range existing.Metadata {
			meta[k] = v
		}
		for k, v := range existing.Attributes {
			attrs[k] = v
		}
	}
	email = strings.TrimSpace(email)
	label := antigravityCLIDefaultLabel
	if email != "" {
		meta["email"] = email
		attrs["email"] = email
	} else if prevEmail, _ := meta["email"].(string); strings.TrimSpace(prevEmail) != "" {
		email = strings.TrimSpace(prevEmail)
	}
	meta["type"] = "antigravity"
	meta[coreauth.AttributeAntigravityAuthMode] = coreauth.AntigravityAuthModeCLI
	meta["label"] = label
	meta["disabled"] = false
	return &coreauth.Auth{
		ID:         id,
		Provider:   "antigravity",
		FileName:   fileName,
		Label:      label,
		Status:     coreauth.StatusActive,
		Disabled:   false,
		Metadata:   meta,
		Attributes: attrs,
	}
}

func (h *Handler) refreshAntigravityCLIAfterBind(authID string) {
	manager, lookups := h.usageLookupsSnapshot()
	if manager == nil || len(lookups) == 0 {
		return
	}
	auth, ok := manager.GetByID(authID)
	if !ok || auth == nil {
		return
	}
	idx := firstEligibleUsageLookupIndex(lookups, auth)
	if idx == noEligibleUsageLookup {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), antigravityCLIBindRefreshTimeout)
	defer cancel()
	if err := lookups[idx].Refresh(ctx, auth); err != nil {
		log.WithError(err).Debug("antigravity cli initial quota refresh after bind failed")
	}
}

func (h *Handler) requestAntigravityCLIToken(c *gin.Context) {
	ctx := PopulateAuthContext(context.Background(), c)
	_, hasTarget := oauthSessionTargetFromContext(c)

	// For a new Add Account flow, if `agy` is already signed in, bind the CLI
	// quota credential immediately without forcing a redundant login.
	if !hasTarget {
		signedIn, email, errStatus := checkAntigravityCLIStatus(c.Request.Context())
		if errors.Is(errStatus, sdkAuth.ErrAntigravityCLINotFound) {
			c.JSON(http.StatusConflict, gin.H{"error": "Antigravity CLI (agy) was not found on PATH. Install the official Antigravity CLI, then try again."})
			return
		}
		if errStatus == nil && signedIn {
			record := buildAntigravityCLIRecord(email, h.existingAntigravityCLICredential())
			savedPath, errSave := h.saveTokenRecord(ctx, record)
			if errSave != nil && strings.TrimSpace(savedPath) == "" {
				log.WithError(errSave).Error("failed to save Antigravity CLI credential")
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save Antigravity CLI credential"})
				return
			}
			state, errState := misc.GenerateRandomState()
			if errState != nil {
				log.WithError(errState).Error("failed to generate state parameter")
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
				return
			}
			RegisterOAuthSession(state, antigravityCLIProvider)
			oauthSessions.CompleteWithAuth(state, record.ID)
			go h.refreshAntigravityCLIAfterBind(record.ID)
			c.JSON(http.StatusOK, gin.H{
				"status":    "ok",
				"state":     state,
				"flow":      oauthModeComplete,
				"completed": true,
				"auth_id":   record.ID,
			})
			return
		}
	}

	runner, errStart := startAntigravityCLILogin(c.Request.Context())
	if errStart != nil {
		if errors.Is(errStart, sdkAuth.ErrAntigravityCLINotFound) {
			c.JSON(http.StatusConflict, gin.H{"error": "Antigravity CLI (agy) was not found on PATH. Install the official Antigravity CLI, then try again."})
			return
		}
		log.WithError(errStart).Error("failed to start Antigravity CLI login")
		c.JSON(http.StatusInternalServerError, gin.H{"error": errStart.Error()})
		return
	}

	state := strings.TrimSpace(runner.State())
	if state == "" || ValidateOAuthState(state) != nil {
		var errState error
		state, errState = misc.GenerateRandomState()
		if errState != nil {
			runner.Cancel()
			log.WithError(errState).Error("failed to generate state parameter")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
			return
		}
	}

	cliState := &antigravityCLILoginState{owner: h, runner: runner}
	if errReg := oauthSessions.RegisterAntigravityCLI(state, cliState); errReg != nil {
		var errState error
		state, errState = misc.GenerateRandomState()
		if errState != nil || oauthSessions.RegisterAntigravityCLI(state, cliState) != nil {
			runner.Cancel()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to register Antigravity CLI login session"})
			return
		}
	}

	response := gin.H{
		"status": "ok",
		"url":    runner.URL(),
		"state":  state,
		"flow":   oauthModeCode,
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		errWait := runner.Wait()
		if !IsOAuthSessionPending(state, antigravityCLIProvider) {
			return
		}
		if errWait != nil {
			SetOAuthSessionError(state, errWait.Error())
			return
		}
		_, email, _ := checkAntigravityCLIStatus(context.Background())
		record := buildAntigravityCLIRecord(email, h.existingAntigravityCLICredential())
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, antigravityCLIProvider, "", record, "Failed to save Antigravity CLI credential", true)
		if okSaved {
			fmt.Printf("Antigravity CLI authentication successful! Credential saved to %s\n", savedPath)
			go h.refreshAntigravityCLIAfterBind(record.ID)
		}
	}()

	c.JSON(http.StatusOK, response)
}

func (h *Handler) handleAntigravityCLICallback(c *gin.Context, state string, cliState *antigravityCLILoginState, req siwcCallbackRequest) {
	if cliState.owner != h {
		c.JSON(http.StatusNotFound, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if provider := strings.TrimSpace(req.Provider); provider != "" {
		canonical, errProvider := NormalizeOAuthProvider(provider)
		if errProvider != nil || (canonical != antigravityCLIProvider && canonical != "antigravity") {
			c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "provider does not match state"})
			return
		}
	}
	if errMsg := strings.TrimSpace(req.Error); errMsg != "" {
		cliState.cancel()
		SetOAuthSessionError(state, errMsg)
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	input := firstNonEmpty(strings.TrimSpace(req.RedirectURL), strings.TrimSpace(req.Code))
	if input == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "code or redirect_url is required"})
		return
	}
	if !IsOAuthSessionPending(state, antigravityCLIProvider) {
		c.JSON(http.StatusConflict, gin.H{"status": "error", "error": "antigravity cli login session is no longer accepting callbacks"})
		return
	}
	if errSubmit := cliState.submit(input); errSubmit != nil {
		c.JSON(http.StatusConflict, gin.H{"status": "error", "error": errSubmit.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
