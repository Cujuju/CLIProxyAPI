package auth

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
)

// knownOAuthErrorCodes are the RFC 6749 §5.2 and RFC 8628 §3.5 error codes, plus OpenAI's token_expired.
// Only these are echoed: any other `error` value may be free text carrying codes, tokens or account details.
var knownOAuthErrorCodes = map[string]struct{}{
	"invalid_request":           {},
	"invalid_client":            {},
	"invalid_grant":             {},
	"unauthorized_client":       {},
	"unsupported_grant_type":    {},
	"unsupported_response_type": {},
	"invalid_scope":             {},
	"access_denied":             {},
	"server_error":              {},
	"temporarily_unavailable":   {},
	"authorization_pending":     {},
	"slow_down":                 {},
	"expired_token":             {},
	"token_expired":             {},
}

// OAuthErrorSummary describes a failed OAuth response by HTTP status and a recognised error code.
// The body is never echoed, so the error is safe for logs and management status.
func OAuthErrorSummary(status int, body []byte) error {
	if code := oauthErrorCode(body); code != "" {
		return fmt.Errorf("status %d (%s)", status, code)
	}
	return fmt.Errorf("status %d", status)
}

// oauthErrorCode reads `error` as a string or as `{code|type}`, and keeps it only when recognised.
func oauthErrorCode(body []byte) string {
	var parsed struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil || len(parsed.Error) == 0 {
		return ""
	}
	var candidates []string
	var asString string
	var asObject struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	if json.Unmarshal(parsed.Error, &asString) == nil {
		candidates = append(candidates, asString)
	} else if json.Unmarshal(parsed.Error, &asObject) == nil {
		candidates = append(candidates, asObject.Code, asObject.Type)
	}
	for _, candidate := range candidates {
		code := strings.ToLower(strings.TrimSpace(candidate))
		if _, known := knownOAuthErrorCodes[code]; known {
			return code
		}
	}
	return ""
}
