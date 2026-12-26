package auth

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	// AntigravityCLIDefaultPath is the official Antigravity CLI, looked up on PATH.
	AntigravityCLIDefaultPath = "agy"
	// antigravityCLIQuotaTimeout bounds one /usage run, which takes about 3s.
	// The run starts no model turn, so a hung CLI must not hold the quota loop.
	antigravityCLIQuotaTimeout = 30 * time.Second
	// antigravityCLIStatusTimeout bounds `agy login --status`, which exits in ~0.1s.
	antigravityCLIStatusTimeout = 10 * time.Second
	// antigravityCLILoginURLTimeout bounds waiting for `agy login --no-browser` to print its auth URL.
	antigravityCLILoginURLTimeout = 15 * time.Second
	// antigravityCLILoginSessionTimeout bounds the lifetime of a headless `agy login --no-browser` process.
	antigravityCLILoginSessionTimeout = 30 * time.Minute
	// antigravityCLILoginMaxOutput caps buffered stdout/stderr from `agy login --no-browser`.
	antigravityCLILoginMaxOutput = 16 * 1024
	antigravityCLIStatusOK       = "SUCCESS"
	antigravityCLIUsageCommand   = "usage"
)

var (
	// ErrAntigravityCLINotFound is returned when `agy` is not on PATH.
	ErrAntigravityCLINotFound = errors.New("antigravity cli (agy) not found on PATH")
	// ErrAntigravityCLINotSignedIn is returned when `agy` is installed but not signed in.
	ErrAntigravityCLINotSignedIn = errors.New("antigravity cli is not signed in; run 'agy login' or add Antigravity (CLI)")
	// ErrAntigravityCLIAccountMismatch is returned when `agy` is signed into a different account than the bound credential.
	ErrAntigravityCLIAccountMismatch = errors.New("antigravity cli is signed in as a different account")
	// ErrAntigravityCLICredentialConflict is returned when saving a CLI credential would overwrite a non-CLI file.
	ErrAntigravityCLICredentialConflict = errors.New("antigravity-cli credential path already belongs to a non-CLI credential")
	// errAntigravityCLIStatusUnsupported marks older `agy` binaries that lack `login --status`.
	errAntigravityCLIStatusUnsupported = errors.New("antigravity cli login --status unsupported")
)

// antigravityCLIQuotaArgs asks the CLI for its slash-command usage report as JSON.
var antigravityCLIQuotaArgs = []string{"-p", "/usage", "--output-format", "json"}

// antigravityCLIStatusArgs checks whether the official CLI is currently signed in.
var antigravityCLIStatusArgs = []string{"login", "--status"}

// antigravityCLILoginArgs starts the CLI's headless copy-code Google OAuth flow.
var antigravityCLILoginArgs = []string{"login", "--no-browser"}

// antigravityCLINoAutoUpdate stops a quota run from starting the CLI's
// background updater. The updater runs detached, so on Windows it opens a
// console window, and a quota probe must not replace the user's CLI.
const antigravityCLINoAutoUpdate = "AGY_CLI_DISABLE_AUTO_UPDATE=true"

// antigravityCLIEnv is the proxy's environment with auto-update disabled.
func antigravityCLIEnv(environ []string) []string {
	return append(environ[:len(environ):len(environ)], antigravityCLINoAutoUpdate)
}

func lookPathAntigravityCLI() (string, error) {
	resolved, err := exec.LookPath(AntigravityCLIDefaultPath)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrAntigravityCLINotFound, err)
	}
	return resolved, nil
}

// CheckAntigravityCLIStatus checks whether the official `agy` CLI on PATH is
// signed in without blocking on interactive OAuth. When signed in, it returns
// the account email if available.
func CheckAntigravityCLIStatus(ctx context.Context) (signedIn bool, email string, err error) {
	resolved, err := lookPathAntigravityCLI()
	if err != nil {
		return false, "", err
	}
	return checkAntigravityCLIStatusWithBinary(ctx, resolved)
}

func checkAntigravityCLIStatusWithBinary(ctx context.Context, resolved string) (signedIn bool, email string, err error) {
	statusCtx, cancel := context.WithTimeout(ctx, antigravityCLIStatusTimeout)
	defer cancel()
	cmd := exec.CommandContext(statusCtx, resolved, antigravityCLIStatusArgs...)
	cmd.Env = antigravityCLIEnv(os.Environ())
	backgroundAntigravityCLI(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err = cmd.Start(); err != nil {
		return false, "", fmt.Errorf("antigravity cli status failed: %w", err)
	}
	lowerAntigravityCLIPriority(cmd.Process)
	err = cmd.Wait()
	text := out.String()
	if err == nil {
		return true, resolveAntigravityCLIEmail(text), nil
	}
	if isAntigravityCLINotSignedInOutput(text) {
		return false, "", nil
	}
	if isAntigravityCLIUnsupportedStatusOutput(text) {
		return false, "", errAntigravityCLIStatusUnsupported
	}
	return false, "", fmt.Errorf("antigravity cli status failed: %w", err)
}

func isAntigravityCLINotSignedInOutput(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "not signed in") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "not logged in")
}

func isAntigravityCLIUnsupportedStatusOutput(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "unknown flag") ||
		strings.Contains(lower, "flag provided but not defined") ||
		strings.Contains(lower, "unknown command")
}

func resolveAntigravityCLIEmail(statusOutput string) string {
	if email := extractEmailFromText(statusOutput); email != "" {
		return email
	}
	return readAntigravityCLITokenEmail()
}

func extractEmailFromText(text string) string {
	for _, field := range strings.Fields(text) {
		cleaned := strings.Trim(field, "()[]<>,;:\"'")
		at := strings.IndexByte(cleaned, '@')
		if at <= 0 || at >= len(cleaned)-1 {
			continue
		}
		domain := cleaned[at+1:]
		if strings.ContainsRune(domain, '.') && !strings.ContainsAny(cleaned, "/\\") {
			return cleaned
		}
	}
	return ""
}

func readAntigravityCLITokenEmail() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"))
	if err != nil || !ojson.ValidBytes(raw) {
		return ""
	}
	return strings.TrimSpace(ojson.ParseBytes(raw).Get("id_token_email").Str)
}

func checkAntigravityCLIFileConflict(path string) error {
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		if errors.Is(errRead, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to inspect %s: %w", filepath.Base(path), errRead)
	}
	if !ojson.ValidBytes(raw) {
		return fmt.Errorf("%w: %s", ErrAntigravityCLICredentialConflict, filepath.Base(path))
	}
	top := ojson.ParseBytes(raw)
	provider := strings.TrimSpace(top.Get("type").Str)
	mode := strings.TrimSpace(top.Get("auth_mode").Str)
	if !strings.EqualFold(provider, "antigravity") || !strings.EqualFold(mode, "cli") {
		return fmt.Errorf("%w: %s", ErrAntigravityCLICredentialConflict, filepath.Base(path))
	}
	return nil
}

// FetchAntigravityCLIQuota runs the official CLI's /usage command for the
// account the CLI is signed into. It sends no model request. The CLI comes only
// from PATH, so the management config API cannot choose what the proxy runs.
func FetchAntigravityCLIQuota(ctx context.Context) ([]AntigravityQuotaBucket, error) {
	return FetchAntigravityCLIQuotaForAccount(ctx, "")
}

// FetchAntigravityCLIQuotaForAccount runs the official CLI's /usage command and,
// when expectedEmail is non-empty, requires the CLI account email to match both
// before and after the fetch.
func FetchAntigravityCLIQuotaForAccount(ctx context.Context, expectedEmail string) ([]AntigravityQuotaBucket, error) {
	resolved, err := lookPathAntigravityCLI()
	if err != nil {
		return nil, err
	}
	expectedEmail = strings.TrimSpace(expectedEmail)
	// Check sign-in status first so an unsigned-in CLI or status failure fails
	// immediately instead of blocking 30s waiting for interactive OAuth on `/usage`.
	signedIn, email, errStatus := checkAntigravityCLIStatusWithBinary(ctx, resolved)
	if errStatus == nil && !signedIn {
		return nil, ErrAntigravityCLINotSignedIn
	}
	if errStatus != nil && !errors.Is(errStatus, errAntigravityCLIStatusUnsupported) {
		return nil, errStatus
	}
	if expectedEmail != "" {
		if errStatus != nil || email == "" {
			return nil, fmt.Errorf("%w: bound to %s, but CLI account identity could not be verified", ErrAntigravityCLIAccountMismatch, expectedEmail)
		}
		if !strings.EqualFold(expectedEmail, email) {
			return nil, fmt.Errorf("%w: bound to %s, CLI signed in as %s", ErrAntigravityCLIAccountMismatch, expectedEmail, email)
		}
	}

	usageCtx, cancel := context.WithTimeout(ctx, antigravityCLIQuotaTimeout)
	defer cancel()
	cmd := exec.CommandContext(usageCtx, resolved, antigravityCLIQuotaArgs...)
	cmd.Env = antigravityCLIEnv(os.Environ())
	backgroundAntigravityCLI(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("antigravity cli usage failed: %w", err)
	}
	lowerAntigravityCLIPriority(cmd.Process)
	if err = cmd.Wait(); err != nil {
		return nil, fmt.Errorf("antigravity cli usage failed: %w", err)
	}
	buckets, err := ParseAntigravityCLIQuota(out.Bytes())
	if err != nil {
		return nil, err
	}
	if expectedEmail != "" {
		postSignedIn, postEmail, errPost := checkAntigravityCLIStatusWithBinary(ctx, resolved)
		if errPost != nil || !postSignedIn || postEmail == "" {
			return nil, fmt.Errorf("%w: bound to %s, but CLI account identity changed or could not be verified after fetch", ErrAntigravityCLIAccountMismatch, expectedEmail)
		}
		if !strings.EqualFold(expectedEmail, postEmail) {
			return nil, fmt.Errorf("%w: bound to %s, CLI signed in as %s after fetch", ErrAntigravityCLIAccountMismatch, expectedEmail, postEmail)
		}
	}
	return buckets, nil
}

// AntigravityCLILoginSession drives `agy login --no-browser` so callers can show
// the Google OAuth URL, accept the pasted authorization code or callback URL,
// and wait for `agy` to persist its own CLI login.
type AntigravityCLILoginSession struct {
	authURL  string
	state    string
	cancel   context.CancelFunc
	waitDone chan struct{}
	readDone chan struct{}
	waitErr  error

	mu        sync.Mutex
	stdin     io.WriteCloser
	submitted bool
	output    bytes.Buffer
}

// StartAntigravityCLILogin spawns `agy login --no-browser` and waits until it
// prints the Google sign-in URL. Callers must call Cancel or Wait to release it.
func StartAntigravityCLILogin(ctx context.Context) (*AntigravityCLILoginSession, error) {
	resolved, err := lookPathAntigravityCLI()
	if err != nil {
		return nil, err
	}
	return startAntigravityCLILoginWithBinary(ctx, resolved, antigravityCLILoginArgs)
}

func startAntigravityCLILoginWithBinary(ctx context.Context, resolved string, args []string) (*AntigravityCLILoginSession, error) {
	// Decouple child lifetime from the HTTP request context so returning the
	// auth URL does not kill `agy login --no-browser` before the user pastes the code.
	procCtx, cancel := context.WithTimeout(context.Background(), antigravityCLILoginSessionTimeout)
	cmd := exec.CommandContext(procCtx, resolved, args...)
	cmd.Env = antigravityCLIEnv(os.Environ())
	backgroundAntigravityCLI(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("antigravity cli login stdin failed: %w", err)
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err = cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = pr.Close()
		_ = pw.Close()
		cancel()
		return nil, fmt.Errorf("antigravity cli login failed to start: %w", err)
	}
	lowerAntigravityCLIPriority(cmd.Process)

	s := &AntigravityCLILoginSession{
		cancel:   cancel,
		stdin:    stdin,
		waitDone: make(chan struct{}),
		readDone: make(chan struct{}),
	}
	urlCh := make(chan string, 1)

	go func() {
		defer close(s.readDone)
		defer func() { _ = pr.Close() }()
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 4096), 64*1024)
		sentURL := false
		for scanner.Scan() {
			line := scanner.Text()
			s.appendOutput(line)
			if !sentURL {
				if parsedURL := extractAntigravityCLILoginURL(line); parsedURL != "" {
					sentURL = true
					urlCh <- parsedURL
				}
			}
		}
	}()

	go func() {
		defer close(s.waitDone)
		s.waitErr = cmd.Wait()
		_ = pw.Close()
	}()

	timer := time.NewTimer(antigravityCLILoginURLTimeout)
	defer timer.Stop()

	select {
	case authURL := <-urlCh:
		s.authURL = authURL
		if parsed, errParse := url.Parse(authURL); errParse == nil {
			s.state = strings.TrimSpace(parsed.Query().Get("state"))
		}
		return s, nil
	case <-s.waitDone:
		<-s.readDone
		s.Cancel()
		if msg := extractAntigravityCLIError(s.outputString()); msg != "" {
			return nil, fmt.Errorf("antigravity cli login failed: %s", msg)
		}
		if s.waitErr != nil {
			return nil, fmt.Errorf("antigravity cli login exited before printing a sign-in URL: %w", s.waitErr)
		}
		return nil, errors.New("antigravity cli login exited before printing a sign-in URL")
	case <-timer.C:
		s.Cancel()
		return nil, errors.New("timed out waiting for antigravity cli sign-in URL")
	case <-ctx.Done():
		s.Cancel()
		return nil, ctx.Err()
	}
}

func (s *AntigravityCLILoginSession) appendOutput(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.output.Len() >= antigravityCLILoginMaxOutput {
		return
	}
	if s.output.Len() > 0 {
		s.output.WriteByte('\n')
	}
	remaining := antigravityCLILoginMaxOutput - s.output.Len()
	if len(line) > remaining {
		line = line[:remaining]
	}
	s.output.WriteString(line)
}

func (s *AntigravityCLILoginSession) outputString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.output.String()
}

// URL returns the Google sign-in URL printed by `agy login --no-browser`.
func (s *AntigravityCLILoginSession) URL() string {
	return s.authURL
}

// State returns the OAuth state query parameter from the printed sign-in URL, if any.
func (s *AntigravityCLILoginSession) State() string {
	return s.state
}

// Submit feeds the pasted authorization code or callback URL to `agy login --no-browser`.
func (s *AntigravityCLILoginSession) Submit(codeOrURL string) error {
	trimmed := strings.TrimSpace(codeOrURL)
	if trimmed == "" {
		return errors.New("authorization code is required")
	}
	s.mu.Lock()
	if s.submitted || s.stdin == nil {
		s.mu.Unlock()
		return errors.New("antigravity cli login session is no longer accepting input")
	}
	stdin := s.stdin
	s.stdin = nil
	s.submitted = true
	s.mu.Unlock()

	_, errWrite := io.WriteString(stdin, trimmed+"\n")
	errClose := stdin.Close()
	if errWrite != nil {
		return fmt.Errorf("failed to send authorization code to antigravity cli: %w", errWrite)
	}
	return errClose
}

// Wait blocks until `agy login --no-browser` exits.
func (s *AntigravityCLILoginSession) Wait() error {
	<-s.waitDone
	<-s.readDone
	if s.waitErr == nil {
		return nil
	}
	if msg := extractAntigravityCLIError(s.outputString()); msg != "" {
		return errors.New(msg)
	}
	return fmt.Errorf("antigravity cli login failed: %w", s.waitErr)
}

// Cancel terminates the running `agy login --no-browser` process.
func (s *AntigravityCLILoginSession) Cancel() {
	s.mu.Lock()
	stdin := s.stdin
	s.stdin = nil
	s.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if s.cancel != nil {
		s.cancel()
	}
}

func extractAntigravityCLILoginURL(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "https://") && !strings.HasPrefix(trimmed, "http://") {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return trimmed
}

func extractAntigravityCLIError(output string) string {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "error:") {
			return strings.TrimSpace(line[len("error:"):])
		}
	}
	return ""
}

// ParseAntigravityCLIQuota reads `agy -p /usage --output-format json` output.
func ParseAntigravityCLIQuota(data []byte) ([]AntigravityQuotaBucket, error) {
	data = bytes.TrimSpace(data)
	if !ojson.ValidBytes(data) {
		return nil, errors.New("antigravity cli usage returned invalid JSON")
	}
	top := ojson.ParseBytes(data)
	if status := top.Get("status").Str; status != antigravityCLIStatusOK {
		return nil, fmt.Errorf("antigravity cli usage status %q", status)
	}
	if name := top.Get("command.name").Str; name != antigravityCLIUsageCommand {
		return nil, fmt.Errorf("antigravity cli returned command %q, want %q", name, antigravityCLIUsageCommand)
	}
	var buckets []AntigravityQuotaBucket
	seen := make(map[string]struct{})
	for _, group := range top.Get("command.data.groups").Array() {
		groupName := strings.Clone(strings.TrimSpace(group.Get("name").Str))
		for _, item := range group.Get("buckets").Array() {
			id := NormalizeAntigravityModelID(item.Get("id").Str)
			window := item.Get("window").Str
			// A disabled limit does not apply now, though the CLI still sends its last fraction.
			if id == "" || item.Get("disabled").Type == ojson.True ||
				(window != AntigravityQuotaWindowFiveHour && window != AntigravityQuotaWindowWeekly) {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			fraction, reset, ok := parseAntigravityQuotaFields(item, "remaining_fraction", "reset_time")
			if !ok {
				continue
			}
			buckets = append(buckets, AntigravityQuotaBucket{
				ID: id, Window: strings.Clone(window), GroupDisplayName: groupName,
				Description: strings.Clone(item.Get("description").Str), RemainingFraction: fraction, ResetTime: reset,
			})
			seen[id] = struct{}{}
		}
	}
	if len(buckets) == 0 {
		return nil, errors.New("antigravity cli usage reported no quota buckets")
	}
	return buckets, nil
}
