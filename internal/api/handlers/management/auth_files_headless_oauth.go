package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// OAuth start modes for sign-ins whose browser cannot reach this machine's loopback.
// Providers that lack a mode ignore it; the response's `flow` names what started.
const (
	// oauthModeDevice: Codex device code; the proxy polls, nothing is pasted back.
	oauthModeDevice = "device"
	// oauthModeCode: Claude hosted callback page shows `code#state` to post to /oauth/callback.
	oauthModeCode = "code"
)

// hashedAccountIDLength is the hex prefix of sha256(account_id) used in Codex file names.
const hashedAccountIDLength = 8

type codexDeviceOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*codex.DeviceCode, error)
	WaitForDeviceAuthorization(ctx context.Context, dc *codex.DeviceCode) (*codex.CodexAuthBundle, error)
	CreateTokenStorage(bundle *codex.CodexAuthBundle) *codex.CodexTokenStorage
}

var newCodexDeviceOAuthService = func(cfg *config.Config) codexDeviceOAuthService { return codex.NewCodexAuth(cfg) }

// oauthRequestedMode returns the lower-cased `mode` StartOAuthV8 resolved from the query or POST body.
func oauthRequestedMode(c *gin.Context) string {
	if c == nil {
		return ""
	}
	mode, _ := c.Get(oauthSessionModeContextKey)
	modeStr, _ := mode.(string)
	return modeStr
}

// buildCodexOAuthRecord names and labels a Codex login the same way for every flow.
func buildCodexOAuthRecord(tokenStorage *codex.CodexTokenStorage, bundle *codex.CodexAuthBundle) *coreauth.Auth {
	planType := ""
	hashAccountID := ""
	if bundle != nil {
		planType = strings.TrimSpace(bundle.TokenData.PlanType)
		if claims, _ := codex.ParseJWTToken(bundle.TokenData.IDToken); claims != nil {
			if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
				planType = pt
			}
			if accountID := claims.GetAccountID(); accountID != "" {
				digest := sha256.Sum256([]byte(accountID))
				hashAccountID = hex.EncodeToString(digest[:])[:hashedAccountIDLength]
			}
		}
	}
	if planType == "" {
		planType = codex.DefaultPlanType
	}
	tokenStorage.PlanType = planType
	fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
	return &coreauth.Auth{
		ID:       fileName,
		Provider: "codex",
		FileName: fileName,
		Storage:  tokenStorage,
		Metadata: map[string]any{
			"email":      tokenStorage.Email,
			"account_id": tokenStorage.AccountID,
			"plan_type":  planType,
		},
		Attributes: map[string]string{
			"plan_type": planType,
		},
	}
}

// requestCodexDeviceToken starts a Codex device-code login (RFC 8628 shape, as `codex login --device-auth`).
// The proxy polls OpenAI in the background; callers show user_code and poll /oauth/status.
func (h *Handler) requestCodexDeviceToken(c *gin.Context) {
	ctx := PopulateAuthContext(context.Background(), c)
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	authSvc := newCodexDeviceOAuthService(h.oauthConfigWithProxy(sessionProxyURL))

	// The user-code request belongs to this HTTP call: a caller that disconnects stops it.
	deviceCode, errStart := authSvc.StartDeviceFlow(PopulateAuthContext(c.Request.Context(), c))
	if errStart != nil {
		log.Errorf("Failed to start Codex device flow: %s", redactSessionProxyInString(errStart.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "codex", sessionProxyURL)
	response := gin.H{
		"status":           "ok",
		"url":              deviceCode.VerificationURI,
		"state":            state,
		"flow":             oauthModeDevice,
		"user_code":        deviceCode.UserCode,
		"verification_uri": deviceCode.VerificationURI,
		"interval":         int(deviceCode.Interval / time.Second),
		"expires_in":       int(time.Until(deviceCode.ExpiresAt) / time.Second),
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "codex")

		bundle, errWait := authSvc.WaitForDeviceAuthorization(pollCtx, deviceCode)
		if !IsOAuthSessionPending(state, "codex") {
			return
		}
		if errors.Is(errWait, codex.ErrDeviceCodeExpired) {
			SetOAuthSessionError(state, "Device code expired before it was approved")
			return
		}
		if errWait != nil {
			// codex errors carry status and OAuth error code only, never upstream bodies.
			log.Errorf("Codex device authentication failed: %s", redactSessionProxyInString(errWait.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWait), sessionProxyURL))
			return
		}
		record := buildCodexOAuthRecord(authSvc.CreateTokenStorage(bundle), bundle)
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "codex", sessionProxyURL, record, "Failed to save authentication tokens", true)
		if okSaved {
			fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		}
	}()

	c.JSON(http.StatusOK, response)
}
