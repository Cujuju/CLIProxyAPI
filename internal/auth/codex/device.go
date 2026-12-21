package codex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

// Device-code login endpoints, as used by `codex login --device-auth`.
const (
	deviceUserCodeURL     = "https://auth.openai.com/api/accounts/deviceauth/usercode"
	deviceTokenURL        = "https://auth.openai.com/api/accounts/deviceauth/token"
	DeviceVerificationURL = "https://auth.openai.com/codex/device"
	// DeviceTokenExchangeRedirectURI is the redirect_uri OpenAI binds to device-issued authorization codes.
	DeviceTokenExchangeRedirectURI = "https://auth.openai.com/deviceauth/callback"
	// DeviceTimeout matches the lifetime OpenAI gives a device code.
	DeviceTimeout = 15 * time.Minute
	// deviceDefaultPollInterval applies when OpenAI omits or garbles the interval.
	deviceDefaultPollInterval = 5 * time.Second
)

// deviceRequestTimeout bounds each device-login HTTP request so a stalled one fails instead of hanging.
// Credential acquisition only (AGENTS.md timeout rule). A variable so tests can shorten it.
var deviceRequestTimeout = 30 * time.Second

// ErrDeviceCodeExpired reports a device code the user did not approve before it expired.
var ErrDeviceCodeExpired = errors.New("codex device code expired before it was approved")

// DeviceCode is a started device login: show UserCode at VerificationURI, then poll.
type DeviceCode struct {
	DeviceAuthID    string
	UserCode        string
	VerificationURI string
	Interval        time.Duration
	ExpiresAt       time.Time
}

type deviceUserCodeResponse struct {
	DeviceAuthID string          `json:"device_auth_id"`
	UserCode     string          `json:"user_code"`
	UserCodeAlt  string          `json:"usercode"`
	Interval     json.RawMessage `json:"interval"`
}

type deviceTokenResponse struct {
	AuthorizationCode string `json:"authorization_code"`
	CodeVerifier      string `json:"code_verifier"`
	CodeChallenge     string `json:"code_challenge"`
}

// StartDeviceFlow requests a user code for a device login.
func (o *CodexAuth) StartDeviceFlow(ctx context.Context) (*DeviceCode, error) {
	respBody, status, err := o.postDeviceJSON(ctx, deviceUserCodeURL, map[string]string{"client_id": ClientID})
	if err != nil {
		return nil, fmt.Errorf("failed to request codex device code: %w", err)
	}
	if !isSuccessStatus(status) {
		if status == http.StatusNotFound {
			return nil, fmt.Errorf("codex device endpoint is unavailable (status %d)", status)
		}
		return nil, fmt.Errorf("codex device code request failed: %w", upstreamOAuthError(status, respBody))
	}
	var parsed deviceUserCodeResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode codex device code response: %w", err)
	}
	userCode := strings.TrimSpace(parsed.UserCode)
	if userCode == "" {
		userCode = strings.TrimSpace(parsed.UserCodeAlt)
	}
	deviceAuthID := strings.TrimSpace(parsed.DeviceAuthID)
	if userCode == "" || deviceAuthID == "" {
		return nil, fmt.Errorf("codex device flow did not return required fields")
	}
	return &DeviceCode{
		DeviceAuthID:    deviceAuthID,
		UserCode:        userCode,
		VerificationURI: DeviceVerificationURL,
		Interval:        parseDevicePollInterval(parsed.Interval),
		ExpiresAt:       time.Now().Add(DeviceTimeout),
	}, nil
}

// WaitForDeviceAuthorization polls until the user approves the code, then exchanges it for tokens.
// It returns ErrDeviceCodeExpired after dc.ExpiresAt, and ctx.Err() when ctx is cancelled.
func (o *CodexAuth) WaitForDeviceAuthorization(ctx context.Context, dc *DeviceCode) (*CodexAuthBundle, error) {
	if dc == nil {
		return nil, fmt.Errorf("codex device code is required")
	}
	grant, err := o.pollDeviceToken(ctx, dc)
	if err != nil {
		return nil, err
	}
	authCode := strings.TrimSpace(grant.AuthorizationCode)
	codeVerifier := strings.TrimSpace(grant.CodeVerifier)
	codeChallenge := strings.TrimSpace(grant.CodeChallenge)
	if authCode == "" || codeVerifier == "" || codeChallenge == "" {
		return nil, fmt.Errorf("codex device flow token response missing required fields")
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, deviceRequestTimeout)
	defer cancel()
	bundle, err := o.ExchangeCodeForTokensWithRedirect(exchangeCtx, authCode, DeviceTokenExchangeRedirectURI, &PKCECodes{
		CodeVerifier:  codeVerifier,
		CodeChallenge: codeChallenge,
	})
	if err != nil {
		return nil, NewAuthenticationError(ErrCodeExchangeFailed, err)
	}
	return bundle, nil
}

func (o *CodexAuth) pollDeviceToken(ctx context.Context, dc *DeviceCode) (*deviceTokenResponse, error) {
	expiresAt := dc.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(DeviceTimeout)
	}
	pollCtx, cancel := context.WithDeadline(ctx, expiresAt)
	defer cancel()
	// expired maps the code's own deadline to ErrDeviceCodeExpired; a caller cancel keeps ctx.Err().
	expired := func(err error) error {
		if ctx.Err() == nil && errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
			return ErrDeviceCodeExpired
		}
		return err
	}

	payload := map[string]string{"device_auth_id": dc.DeviceAuthID, "user_code": dc.UserCode}
	for {
		respBody, status, err := o.postDeviceJSON(pollCtx, deviceTokenURL, payload)
		if err != nil {
			if pollCtx.Err() != nil {
				return nil, expired(pollCtx.Err())
			}
			return nil, fmt.Errorf("failed to poll codex device token: %w", err)
		}
		switch {
		case isSuccessStatus(status):
			var parsed deviceTokenResponse
			if err := json.Unmarshal(respBody, &parsed); err != nil {
				return nil, fmt.Errorf("failed to decode codex device token response: %w", err)
			}
			return &parsed, nil
		// OpenAI answers 403/404 while the code is still awaiting approval.
		case status == http.StatusForbidden || status == http.StatusNotFound:
			select {
			case <-pollCtx.Done():
				return nil, expired(pollCtx.Err())
			case <-time.After(dc.Interval):
			}
		default:
			return nil, fmt.Errorf("codex device token polling failed: %w", upstreamOAuthError(status, respBody))
		}
	}
}

// postDeviceJSON posts payload, bounded by deviceRequestTimeout.
func (o *CodexAuth) postDeviceJSON(ctx context.Context, endpoint string, payload any) ([]byte, int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, deviceRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := o.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return respBody, resp.StatusCode, nil
}

func parseDevicePollInterval(raw json.RawMessage) time.Duration {
	if len(raw) == 0 {
		return deviceDefaultPollInterval
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if seconds, convErr := strconv.Atoi(strings.TrimSpace(asString)); convErr == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
	}
	var asInt int
	if err := json.Unmarshal(raw, &asInt); err == nil && asInt > 0 {
		return time.Duration(asInt) * time.Second
	}
	return deviceDefaultPollInterval
}

func isSuccessStatus(code int) bool { return code >= 200 && code < 300 }

// oauthErrorCodePattern admits OAuth error codes (`access_denied`, `invalid_grant`) and nothing free-form.
var oauthErrorCodePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// upstreamOAuthError describes a failed OpenAI auth response by status and OAuth error code only.
// The body is never echoed: it may carry codes, tokens or account details that reach logs and /oauth/status.
func upstreamOAuthError(status int, body []byte) error {
	var parsed struct {
		Error json.RawMessage `json:"error"`
	}
	code := ""
	if json.Unmarshal(body, &parsed) == nil && len(parsed.Error) > 0 {
		var asString string
		var asObject struct {
			Code string `json:"code"`
			Type string `json:"type"`
		}
		switch {
		case json.Unmarshal(parsed.Error, &asString) == nil:
			code = asString
		case json.Unmarshal(parsed.Error, &asObject) == nil:
			code = firstNonEmptyString(asObject.Code, asObject.Type)
		}
	}
	if code = strings.TrimSpace(code); oauthErrorCodePattern.MatchString(code) {
		return fmt.Errorf("status %d (%s)", status, code)
	}
	return fmt.Errorf("status %d", status)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
