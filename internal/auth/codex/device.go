package codex

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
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
		return nil, fmt.Errorf("codex device code request failed with status %d: %s", status, bodyOrPlaceholder(respBody))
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
// It returns ctx.Err() when ctx is cancelled.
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
	bundle, err := o.ExchangeCodeForTokensWithRedirect(ctx, authCode, DeviceTokenExchangeRedirectURI, &PKCECodes{
		CodeVerifier:  codeVerifier,
		CodeChallenge: codeChallenge,
	})
	if err != nil {
		return nil, NewAuthenticationError(ErrCodeExchangeFailed, err)
	}
	return bundle, nil
}

func (o *CodexAuth) pollDeviceToken(ctx context.Context, dc *DeviceCode) (*deviceTokenResponse, error) {
	payload := map[string]string{"device_auth_id": dc.DeviceAuthID, "user_code": dc.UserCode}
	for {
		if !dc.ExpiresAt.IsZero() && time.Now().After(dc.ExpiresAt) {
			return nil, fmt.Errorf("codex device authentication timed out after %s", DeviceTimeout)
		}
		respBody, status, err := o.postDeviceJSON(ctx, deviceTokenURL, payload)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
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
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(dc.Interval):
			}
		default:
			return nil, fmt.Errorf("codex device token polling failed with status %d: %s", status, bodyOrPlaceholder(respBody))
		}
	}
}

func (o *CodexAuth) postDeviceJSON(ctx context.Context, endpoint string, payload any) ([]byte, int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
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

func bodyOrPlaceholder(body []byte) string {
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		return trimmed
	}
	return "empty response body"
}
