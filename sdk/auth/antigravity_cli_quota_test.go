package auth

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// agyUsageOutput is `agy -p /usage --output-format json` output captured 2026-11-27, trimmed.
const agyUsageOutput = `{"conversation_id":"","status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t91%\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 4 Neon","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit, it will fully refresh in 5 days, 11 hours.","window":"weekly","remaining_fraction":0.9063769578933716,"reset_time":"2026-12-03T07:01:58Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","description":"You have used some of your 5-hour limit, it will fully refresh in 19 minutes.","window":"5h","remaining_fraction":0.6870487332344055,"reset_time":"2026-11-27T19:44:57Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit, it will fully refresh in 4 days, 1 hour.","window":"weekly","remaining_fraction":0.6695356965065002,"reset_time":"2026-12-01T21:22:46Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`

func TestAntigravityCLIEnvDisablesAutoUpdate(t *testing.T) {
	base := []string{"PATH=/bin", "AGY_CLI_DISABLE_AUTO_UPDATE=false"}
	env := antigravityCLIEnv(base)
	if got := env[len(env)-1]; got != "AGY_CLI_DISABLE_AUTO_UPDATE=true" {
		t.Fatalf("last env entry = %q, want auto-update disabled (exec uses the last duplicate)", got)
	}
	if len(base) != 2 || base[1] != "AGY_CLI_DISABLE_AUTO_UPDATE=false" {
		t.Fatalf("antigravityCLIEnv modified its input: %v", base)
	}
}

func TestParseAntigravityCLIQuota(t *testing.T) {
	buckets, err := ParseAntigravityCLIQuota([]byte(agyUsageOutput))
	if err != nil {
		t.Fatal(err)
	}
	want := []AntigravityQuotaBucket{
		{ID: "gemini-weekly", Window: "weekly", GroupDisplayName: "Gemini Models", RemainingFraction: 0.9063769578933716, ResetTime: time.Date(2026, 12, 3, 7, 1, 58, 0, time.UTC)},
		{ID: "gemini-5h", Window: "5h", GroupDisplayName: "Gemini Models", RemainingFraction: 0.6870487332344055, ResetTime: time.Date(2026, 11, 27, 19, 44, 57, 0, time.UTC)},
		{ID: "3p-weekly", Window: "weekly", GroupDisplayName: "Claude and GPT models", RemainingFraction: 0.6695356965065002, ResetTime: time.Date(2026, 12, 1, 21, 22, 46, 0, time.UTC)},
		// The CLI's epoch reset marks an unstarted window.
		{ID: "3p-5h", Window: "5h", GroupDisplayName: "Claude and GPT models", RemainingFraction: 1},
	}
	if len(buckets) != len(want) {
		t.Fatalf("buckets = %d, want %d", len(buckets), len(want))
	}
	for i := range want {
		got := buckets[i]
		got.Description = ""
		if got != want[i] {
			t.Errorf("bucket %d = %+v, want %+v", i, got, want[i])
		}
	}
	if !strings.Contains(buckets[0].Description, "weekly limit") {
		t.Errorf("description dropped: %q", buckets[0].Description)
	}
}

func TestParseAntigravityCLIQuotaFractions(t *testing.T) {
	const output = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"G","buckets":[
		{"id":"gemini-5h","window":"5h","reset_time":"2026-11-27T19:44:57Z"},
		{"id":"gemini-weekly","window":"weekly","reset_time":"1970-01-01T00:00:00Z"},
		{"id":"gemini-daily","window":"daily","remaining_fraction":0.5,"reset_time":"2026-11-27T19:44:57Z"}]}]}}}`
	buckets, err := ParseAntigravityCLIQuota([]byte(output))
	if err != nil {
		t.Fatal(err)
	}
	// A missing fraction with a real reset is exhausted; with no reset it is unknown; unknown windows are skipped.
	if len(buckets) != 1 || buckets[0].ID != "gemini-5h" || buckets[0].RemainingFraction != 0 {
		t.Fatalf("buckets = %+v, want only exhausted gemini-5h", buckets)
	}
}

func TestParseAntigravityCLIQuotaSkipsDisabledBuckets(t *testing.T) {
	// Captured 2026-12-26, trimmed: a spent weekly limit disables the 5-hour one, which keeps a stale fraction.
	const output = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[
		{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"reset_time":"2026-12-26T22:43:55Z"},
		{"id":"gemini-5h","window":"5h","disabled":true,"remaining_fraction":0.7623056769371033}]}]}}}`
	buckets, err := ParseAntigravityCLIQuota([]byte(output))
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 1 || buckets[0].ID != "gemini-weekly" || buckets[0].RemainingFraction != 0 {
		t.Fatalf("buckets = %+v, want only exhausted gemini-weekly", buckets)
	}
}

func TestParseAntigravityCLIQuotaRejects(t *testing.T) {
	for name, output := range map[string]string{
		"invalid JSON":  `not json`,
		"failed status": `{"status":"ERROR","command":{"name":"usage","data":{"groups":[]}}}`,
		"other command": `{"status":"SUCCESS","command":{"name":"help","data":{}}}`,
		"no buckets":    `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if buckets, err := ParseAntigravityCLIQuota([]byte(output)); err == nil {
				t.Fatalf("parsed %+v, want error", buckets)
			}
		})
	}
}

func TestExtractAntigravityCLILoginHelpers(t *testing.T) {
	const authURL = "https://accounts.google.com/o/oauth2/auth?client_id=abc&state=Itjjv6gcy3F9Hsa93Q6F-g"
	if got := extractAntigravityCLILoginURL("  " + authURL + "  "); got != authURL {
		t.Fatalf("extractAntigravityCLILoginURL = %q, want %q", got, authURL)
	}
	if got := extractAntigravityCLILoginURL("Open this URL in a browser:"); got != "" {
		t.Fatalf("extractAntigravityCLILoginURL(text) = %q, want empty", got)
	}
	if got := extractAntigravityCLIError("line 1\nError: login cancelled: no authorization code\n"); got != "login cancelled: no authorization code" {
		t.Fatalf("extractAntigravityCLIError = %q", got)
	}
	if got := extractEmailFromText("Signed in as alice@example.com (Pro)"); got != "alice@example.com" {
		t.Fatalf("extractEmailFromText = %q, want alice@example.com", got)
	}
	if !isAntigravityCLINotSignedInOutput("Error: not signed in; run 'agy login' to sign in") {
		t.Fatal("expected not signed in output to match")
	}
}

func TestStartAntigravityCLILoginWithMockBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock is unix-only")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-agy")
	body := `#!/bin/sh
echo "Open this URL in a browser to sign in with Google:"
echo ""
echo "  https://accounts.google.com/o/oauth2/auth?redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&state=cli-state-123"
echo ""
echo "Paste the authorization code (or full callback URL) and press Enter:"
read code
if [ "$code" = "good-code" ]; then
  echo "Signed in!"
  exit 0
fi
echo "Error: invalid authorization code" >&2
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	session, err := startAntigravityCLILoginWithBinary(t.Context(), script, nil)
	if err != nil {
		t.Fatalf("startAntigravityCLILoginWithBinary failed: %v", err)
	}
	defer session.Cancel()
	if session.State() != "cli-state-123" {
		t.Fatalf("State() = %q, want cli-state-123", session.State())
	}
	if !strings.Contains(session.URL(), "accounts.google.com") {
		t.Fatalf("URL() = %q, want Google OAuth URL", session.URL())
	}
	if err := session.Submit("good-code"); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if err := session.Wait(); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}

	// Verify failure path surfaces the CLI error message.
	failSession, err := startAntigravityCLILoginWithBinary(t.Context(), script, nil)
	if err != nil {
		t.Fatalf("second start failed: %v", err)
	}
	defer failSession.Cancel()
	if err := failSession.Submit("bad-code"); err != nil {
		t.Fatalf("Submit bad-code failed: %v", err)
	}
	if err := failSession.Wait(); err == nil || !strings.Contains(err.Error(), "invalid authorization code") {
		t.Fatalf("Wait error = %v, want invalid authorization code", err)
	}

	// Verify Cancel terminates cleanly.
	cancelCtx, cancelFn := context.WithCancel(t.Context())
	defer cancelFn()
	cancelSession, err := startAntigravityCLILoginWithBinary(cancelCtx, script, nil)
	if err != nil {
		t.Fatalf("third start failed: %v", err)
	}
	cancelSession.Cancel()
	if err := cancelSession.Wait(); err == nil {
		t.Fatal("Wait after Cancel returned nil, want error")
	}

	// Regression test (Finding 1): cancelling the startup HTTP request context after
	// the URL is returned must NOT kill the running `agy login --no-browser` process.
	reqCtx, reqCancel := context.WithCancel(t.Context())
	surviving, err := startAntigravityCLILoginWithBinary(reqCtx, script, nil)
	if err != nil {
		t.Fatalf("fourth start failed: %v", err)
	}
	defer surviving.Cancel()
	reqCancel()
	if err := surviving.Submit("good-code"); err != nil {
		t.Fatalf("Submit after request ctx cancel failed: %v", err)
	}
	if err := surviving.Wait(); err != nil {
		t.Fatalf("Wait after request ctx cancel failed: %v", err)
	}
}
