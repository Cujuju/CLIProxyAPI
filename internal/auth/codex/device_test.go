package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func codexDeviceTestResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestStartDeviceFlowReturnsUserCodeAndInterval(t *testing.T) {
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != deviceUserCodeURL {
			t.Fatalf("unexpected request %s", req.URL)
		}
		body, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(body), `"client_id":"`+ClientID+`"`) {
			t.Fatalf("user code request body = %s, want client_id", body)
		}
		return codexDeviceTestResponse(req, http.StatusOK, `{"device_auth_id":"dev-1","user_code":"ABCD-EFGH","interval":"7"}`), nil
	})}}

	dc, err := auth.StartDeviceFlow(t.Context())
	if err != nil {
		t.Fatalf("StartDeviceFlow() error = %v", err)
	}
	if dc.UserCode != "ABCD-EFGH" || dc.DeviceAuthID != "dev-1" {
		t.Fatalf("device code = %#v", dc)
	}
	if dc.VerificationURI != DeviceVerificationURL {
		t.Fatalf("verification URI = %q, want %q", dc.VerificationURI, DeviceVerificationURL)
	}
	if dc.Interval != 7*time.Second {
		t.Fatalf("interval = %s, want 7s", dc.Interval)
	}
	if remaining := time.Until(dc.ExpiresAt); remaining <= 0 || remaining > DeviceTimeout {
		t.Fatalf("expires in %s, want within %s", remaining, DeviceTimeout)
	}
}

func TestWaitForDeviceAuthorizationPollsThenExchangesWithDeviceRedirect(t *testing.T) {
	polls := 0
	var exchangeForm url.Values
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case deviceTokenURL:
			polls++
			if polls == 1 {
				return codexDeviceTestResponse(req, http.StatusForbidden, `{"error":"authorization_pending"}`), nil
			}
			return codexDeviceTestResponse(req, http.StatusOK, `{"authorization_code":"auth-code","code_verifier":"verifier","code_challenge":"challenge"}`), nil
		case TokenURL:
			body, _ := io.ReadAll(req.Body)
			exchangeForm, _ = url.ParseQuery(string(body))
			return codexDeviceTestResponse(req, http.StatusOK, `{"access_token":"access","refresh_token":"refresh","expires_in":3600}`), nil
		default:
			t.Fatalf("unexpected request %s", req.URL)
			return nil, nil
		}
	})}}

	dc := &DeviceCode{DeviceAuthID: "dev-1", UserCode: "ABCD-EFGH", Interval: time.Millisecond, ExpiresAt: time.Now().Add(time.Minute)}
	bundle, err := auth.WaitForDeviceAuthorization(t.Context(), dc)
	if err != nil {
		t.Fatalf("WaitForDeviceAuthorization() error = %v", err)
	}
	if polls != 2 {
		t.Fatalf("polls = %d, want 2 (pending, then granted)", polls)
	}
	if got := exchangeForm.Get("redirect_uri"); got != DeviceTokenExchangeRedirectURI {
		t.Fatalf("exchange redirect_uri = %q, want %q", got, DeviceTokenExchangeRedirectURI)
	}
	if exchangeForm.Get("code") != "auth-code" || exchangeForm.Get("code_verifier") != "verifier" {
		t.Fatalf("exchange form = %v", exchangeForm)
	}
	if bundle.TokenData.AccessToken != "access" || bundle.TokenData.RefreshToken != "refresh" {
		t.Fatalf("bundle tokens = %#v", bundle.TokenData)
	}
}

func TestWaitForDeviceAuthorizationStopsOnCancel(t *testing.T) {
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return codexDeviceTestResponse(req, http.StatusForbidden, `{}`), nil
	})}}
	ctx, cancel := context.WithCancel(t.Context())
	dc := &DeviceCode{DeviceAuthID: "dev-1", UserCode: "ABCD-EFGH", Interval: time.Hour, ExpiresAt: time.Now().Add(time.Minute)}
	done := make(chan error, 1)
	go func() {
		_, err := auth.WaitForDeviceAuthorization(ctx, dc)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitForDeviceAuthorization did not return after cancel")
	}
}

func TestWaitForDeviceAuthorizationRejectsDeniedCode(t *testing.T) {
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return codexDeviceTestResponse(req, http.StatusBadRequest, `{"error":"access_denied"}`), nil
	})}}
	dc := &DeviceCode{DeviceAuthID: "dev-1", UserCode: "ABCD-EFGH", Interval: time.Millisecond, ExpiresAt: time.Now().Add(time.Minute)}
	if _, err := auth.WaitForDeviceAuthorization(t.Context(), dc); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("error = %v, want the denial surfaced", err)
	}
}

func TestStartDeviceFlowBoundsAStalledRequest(t *testing.T) {
	orig := deviceRequestTimeout
	deviceRequestTimeout = 20 * time.Millisecond
	t.Cleanup(func() { deviceRequestTimeout = orig })
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}}
	if _, err := auth.StartDeviceFlow(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the request deadline", err)
	}
}

func TestWaitForDeviceAuthorizationReportsExpiry(t *testing.T) {
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return codexDeviceTestResponse(req, http.StatusForbidden, `{}`), nil
	})}}
	dc := &DeviceCode{DeviceAuthID: "dev-1", UserCode: "ABCD-EFGH", Interval: time.Hour, ExpiresAt: time.Now().Add(-time.Second)}
	if _, err := auth.WaitForDeviceAuthorization(t.Context(), dc); !errors.Is(err, ErrDeviceCodeExpired) {
		t.Fatalf("error = %v, want ErrDeviceCodeExpired", err)
	}
}

func TestDeviceErrorsNeverEchoUpstreamBodies(t *testing.T) {
	const secret = "sk-SENTINEL-do-not-log"
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return codexDeviceTestResponse(req, http.StatusBadRequest, `{"error":"access_denied","detail":"`+secret+`"}`), nil
	})}}
	dc := &DeviceCode{DeviceAuthID: "dev-1", UserCode: "ABCD-EFGH", Interval: time.Millisecond, ExpiresAt: time.Now().Add(time.Minute)}
	_, err := auth.WaitForDeviceAuthorization(t.Context(), dc)
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("error = %v, want the OAuth code without the body", err)
	}
	if got := upstreamOAuthError(http.StatusBadRequest, []byte(`{"error":"`+secret+` with spaces"}`)).Error(); strings.Contains(got, secret) {
		t.Fatalf("free-form error leaked: %s", got)
	}
	if got := upstreamOAuthError(http.StatusUnauthorized, []byte(`{"error":{"code":"token_expired","message":"`+secret+`"}}`)).Error(); got != "status 401 (token_expired)" {
		t.Fatalf("object error = %q", got)
	}
}

func TestExchangeRejectsSuccessWithoutTokens(t *testing.T) {
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return codexDeviceTestResponse(req, http.StatusOK, `{}`), nil
	})}}
	if _, err := auth.ExchangeCodeForTokensWithRedirect(t.Context(), "code", DeviceTokenExchangeRedirectURI, &PKCECodes{CodeVerifier: "v"}); err == nil {
		t.Fatal("a 200 without tokens was accepted as a login")
	}
}
