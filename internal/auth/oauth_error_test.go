package auth

import (
	"strings"
	"testing"
)

func TestOAuthErrorSummaryEchoesOnlyKnownCodes(t *testing.T) {
	const secret = "sk-SENTINEL-do-not-log"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"string code", `{"error":"access_denied","detail":"` + secret + `"}`, "status 400 (access_denied)"},
		{"object code", `{"error":{"code":"token_expired","message":"` + secret + `"}}`, "status 400 (token_expired)"},
		{"object type", `{"error":{"type":"invalid_grant","message":"` + secret + `"}}`, "status 400 (invalid_grant)"},
		{"unknown token-shaped code", `{"error":"` + secret + `"}`, "status 400"},
		{"free text", `{"error":"bad ` + secret + `"}`, "status 400"},
		{"not json", secret, "status 400"},
		{"empty", ``, "status 400"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := OAuthErrorSummary(400, []byte(tc.body)).Error()
			if got != tc.want || strings.Contains(got, secret) {
				t.Fatalf("OAuthErrorSummary = %q, want %q", got, tc.want)
			}
		})
	}
}
