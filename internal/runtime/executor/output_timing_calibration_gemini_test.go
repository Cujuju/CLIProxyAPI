package executor

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/wsrelay"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const geminiCalibrationTimeout = 5 * time.Second

type geminiCalibrationCase struct {
	name, status   string
	chunks         int
	preamble, tail time.Duration
	omitTerminal   bool
	reject         bool
	batchChunks    bool
	httpResponse   bool
	// Delay before stream_end after an undelimited final frame.
	undelimitedEnd time.Duration
	// Cancel the caller after its first chunk.
	cancelAfterFirst bool
	// End with a relay error message instead of the terminal frame.
	relayError bool
}

func TestOutputTimingCalibrationGeminiFamily(t *testing.T) {
	for _, transport := range []struct {
		name     string
		upstream calibrationUpstream
	}{
		{"vertex_api_key", vertexGeminiTimingUpstream(false)},
		{"vertex_service_account", vertexGeminiTimingUpstream(true)},
		{"gemini_interactions", geminiInteractionsTimingUpstream(false)},
		{"vertex_interactions", geminiInteractionsTimingUpstream(true)},
		{"antigravity", antigravityGeminiTimingUpstream()},
		{"aistudio", geminiTimingUpstream()},
	} {
		t.Run(transport.name, func(t *testing.T) {
			for _, tc := range []geminiCalibrationCase{
				{name: "short", status: usage.OutputTimingMeasured, chunks: calibrationChunkCount},
				{name: "metadata_preamble", status: usage.OutputTimingMeasured, chunks: calibrationChunkCount, preamble: calibrationDelay},
				{name: "usage_tail", status: usage.OutputTimingMeasured, chunks: calibrationChunkCount, tail: calibrationDelay},
				{name: "incomplete", status: usage.OutputTimingIncomplete, chunks: calibrationChunkCount, omitTerminal: true},
				{name: "single_chunk", status: usage.OutputTimingSingleChunk, chunks: 1},
				{name: "metadata_only", status: usage.OutputTimingNoOutput, omitTerminal: true},
				{name: "rejected_before_body", status: usage.OutputTimingNoOutput, reject: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					upstream := transport.upstream
					if tc.omitTerminal {
						upstream.terminal = nil
					}
					var record usage.Record
					var written time.Duration
					switch {
					case transport.name == "aistudio":
						record, written = runAIStudioTimingCalibration(t, upstream, tc)
					case tc.reject:
						record = runRejectedGeminiTimingCalibration(t, upstream)
					default:
						wantFailure := tc.chunks == 0 && upstream.format == sdktranslator.FormatGemini
						record, written = upstream.run(t, tc.chunks, tc.preamble, tc.tail, wantFailure)
					}
					timing := requireCalibrationTiming(t, record, tc.status, tc.chunks)
					if tc.status == usage.OutputTimingMeasured {
						requireGeminiCalibrationSpan(t, timing, written, tc)
						if upstream.format == sdktranslator.FormatGemini {
							requireGeminiCalibrationTokens(t, timing, tc.chunks)
						}
					}
				})
			}
		})
	}
}

func TestOutputTimingCalibrationGeminiAIStudioBackpressure(t *testing.T) {
	upstream := geminiTimingUpstream()
	upstream.metadata = nil
	upstream.drainPause = calibrationDelay
	// Four frames exceed the executor's one buffered send after one chunk is drained.
	tc := geminiCalibrationCase{chunks: 4, batchChunks: true}
	record, written := runAIStudioTimingCalibration(t, upstream, tc)
	timing := requireCalibrationTiming(t, record, usage.OutputTimingMeasured, tc.chunks)
	requireGeminiCalibrationSpan(t, timing, written, tc)
	requireGeminiCalibrationTokens(t, timing, tc.chunks)
}

func TestOutputTimingCalibrationGeminiAIStudioHTTPResponse(t *testing.T) {
	tc := geminiCalibrationCase{chunks: 1, httpResponse: true}
	record, _ := runAIStudioTimingCalibration(t, geminiTimingUpstream(), tc)
	requireCalibrationTiming(t, record, usage.OutputTimingSingleChunk, tc.chunks)
}

// A relay error message after output sets terminal_ms at its receipt.
func TestOutputTimingCalibrationGeminiAIStudioRelayError(t *testing.T) {
	tc := geminiCalibrationCase{chunks: 1, relayError: true}
	record, _ := runAIStudioTimingCalibration(t, geminiTimingUpstream(), tc)
	if timing := requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, tc.chunks); timing.TerminalMs == nil {
		t.Errorf("relay error did not set terminal_ms: %s", calibrationTimingSummary(timing))
	}
}

// An undelimited final frame flushed at stream_end keeps its chunk's receipt time.
func TestOutputTimingCalibrationGeminiAIStudioUndelimitedFinalFrame(t *testing.T) {
	tc := geminiCalibrationCase{chunks: calibrationChunkCount, undelimitedEnd: calibrationDelay}
	record, written := runAIStudioTimingCalibration(t, geminiTimingUpstream(), tc)
	timing := requireCalibrationTiming(t, record, usage.OutputTimingMeasured, tc.chunks)
	requireGeminiCalibrationSpan(t, timing, written, tc)
	if gap := *timing.TerminalMs - *timing.LastOutputMs; gap > calibrationMilliseconds(calibrationTolerance) {
		t.Errorf("terminal frame stamped at stream_end: %s", calibrationTimingSummary(timing))
	}
}

// Frames parsed from one relay read are timed even if the caller cancels mid-delivery.
func TestOutputTimingCalibrationGeminiAIStudioCancelledBatch(t *testing.T) {
	upstream := geminiTimingUpstream()
	upstream.metadata = nil
	tc := geminiCalibrationCase{chunks: 4, batchChunks: true, cancelAfterFirst: true}
	record, _ := runAIStudioTimingCalibration(t, upstream, tc)
	requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, tc.chunks)
}

func requireGeminiCalibrationSpan(t *testing.T, timing *usage.OutputTiming, written time.Duration, tc geminiCalibrationCase) {
	t.Helper()
	if timing.FirstOutputMs == nil || timing.LastOutputMs == nil || timing.UsageMs == nil || timing.TerminalMs == nil {
		t.Fatalf("missing output, usage, or terminal timestamp: %s", calibrationTimingSummary(timing))
	}
	measured := *timing.LastOutputMs - *timing.FirstOutputMs
	if diff := math.Abs(measured - calibrationMilliseconds(written)); diff > calibrationMilliseconds(calibrationTolerance) {
		t.Errorf("output span %.3f ms, upstream span %v, difference %.3f ms", measured, written, diff)
	}
	if tc.preamble > 0 && (timing.FirstEventMs == nil ||
		*timing.FirstOutputMs-*timing.FirstEventMs < calibrationMilliseconds(tc.preamble-calibrationTolerance)) {
		t.Errorf("metadata preamble missing: %s", calibrationTimingSummary(timing))
	}
	if tc.tail > 0 && *timing.UsageMs-*timing.LastOutputMs < calibrationMilliseconds(tc.tail-calibrationTolerance) {
		t.Errorf("usage tail missing: %s", calibrationTimingSummary(timing))
	}
}

func requireGeminiCalibrationTokens(t *testing.T, timing *usage.OutputTiming, chunks int) {
	t.Helper()
	want := int64((chunks - 1) * calibrationTokensPerChunk)
	if timing.FirstOutputTokens == nil || *timing.FirstOutputTokens != calibrationTokensPerChunk ||
		timing.IntervalTokens == nil || *timing.IntervalTokens != want ||
		timing.IntervalTokenBasis != usage.OutputTimingBasisCumulativeUsageDelta {
		t.Errorf("want first output tokens %d and interval tokens %d (%s), got %s",
			calibrationTokensPerChunk, want, usage.OutputTimingBasisCumulativeUsageDelta, calibrationTimingSummary(timing))
	}
}

func vertexGeminiTimingUpstream(serviceAccount bool) calibrationUpstream {
	upstream := geminiTimingUpstream()
	upstream.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewGeminiVertexExecutor(cfg) }
	upstream.prepareAuth = vertexTimingAPIKeyAuth
	if serviceAccount {
		upstream.prepareAuth = vertexTimingServiceAccountAuth
	}
	return upstream
}

func vertexTimingAPIKeyAuth(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
	return ctx, &cliproxyauth.Auth{ID: t.Name(), Provider: "vertex", Attributes: map[string]string{"base_url": baseURL, "api_key": "test-key"}}
}

func vertexTimingServiceAccountAuth(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
	t.Helper()
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(tokenServer.Close)
	var account map[string]any
	if errJSON := json.Unmarshal(testVertexServiceAccountJSON(t, tokenServer.URL+"/token"), &account); errJSON != nil {
		t.Fatal(errJSON)
	}
	target, errParse := parseTestURL(t, baseURL)
	if errParse != nil {
		t.Fatal(errParse)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	redirectModel := issue6258RedirectTransport{target: target, base: transport}
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/token" {
			return transport.RoundTrip(req)
		}
		return redirectModel.RoundTrip(req)
	}))
	return ctx, &cliproxyauth.Auth{ID: t.Name(), Provider: "vertex", Metadata: map[string]any{
		"project_id": "proxy-test", "location": "global", "service_account": account,
	}}
}

func geminiInteractionsTimingUpstream(vertex bool) calibrationUpstream {
	upstream := calibrationUpstream{
		newExecutor: func(cfg *config.Config) calibrationExecutor { return NewGeminiExecutor(cfg) },
		prepareAuth: func(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
			return ctx, &cliproxyauth.Auth{ID: t.Name(), Provider: "gemini-interactions", Attributes: map[string]string{"base_url": baseURL}}
		},
		model:    "gemini-3.8-flash",
		format:   sdktranslator.FormatInteractions,
		payload:  `{"model":"gemini-3.8-flash","input":"hi","stream":true}`,
		metadata: []string{`{"event_type":"interaction.created","interaction":{"id":"interaction_timing","status":"in_progress"}}`},
		content: func(int) string {
			return `{"event_type":"step.delta",` + "\ndata: " + `"delta":{"type":"text","text":"hello"}}`
		},
		terminal: []string{
			`{"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":100}}}`,
			"[DONE]",
		},
	}
	if vertex {
		upstream.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewGeminiVertexExecutor(cfg) }
		upstream.prepareAuth = func(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
			ctx, auth := vertexTimingAPIKeyAuth(t, ctx, baseURL)
			auth.Attributes["interactions"] = "true"
			return ctx, auth
		}
	}
	return upstream
}

func antigravityGeminiTimingUpstream() calibrationUpstream {
	upstream := geminiTimingUpstream()
	upstream.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewAntigravityExecutor(cfg) }
	upstream.prepareAuth = func(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
		auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Attributes: map[string]string{"base_url": baseURL}}
		auth.Metadata = map[string]any{
			"access_token": "local-token", "project_id": "proxy-test",
			"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
		}
		return ctx, auth
	}
	upstream.model = "gemini-3.7-flash"
	wrap := func(frame string) string { return `{"response":` + frame + `}` }
	upstream.metadata[0] = wrap(upstream.metadata[0])
	upstream.terminal[0] = wrap(upstream.terminal[0])
	content := upstream.content
	upstream.content = func(i int) string { return wrap(content(i)) }
	return upstream
}

func captureGeminiCalibration(t *testing.T) (context.Context, *multiProviderUsageCapture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), geminiCalibrationTimeout)
	t.Cleanup(cancel)
	capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 1)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
	return usage.WithRequestedModelAlias(usage.WithStream(ctx, true), capture.alias), capture
}

func runRejectedGeminiTimingCalibration(t *testing.T, upstream calibrationUpstream) usage.Record {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	ctx, capture := captureGeminiCalibration(t)
	ctx, auth := upstream.authFor(t, ctx, server.URL)
	errStream := executeGeminiCalibration(ctx, upstream, upstream.newExecutor(&config.Config{}), auth)
	requireGeminiCalibrationRejection(t, errStream)
	return capture.await(t)
}

func executeGeminiCalibration(ctx context.Context, upstream calibrationUpstream, executor calibrationExecutor, auth *cliproxyauth.Auth) error {
	return executeGeminiCalibrationWith(ctx, upstream, executor, auth, nil)
}

func executeGeminiCalibrationWith(ctx context.Context, upstream calibrationUpstream, executor calibrationExecutor, auth *cliproxyauth.Auth, afterChunk func()) error {
	result, errStream := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model: upstream.model, Payload: []byte(upstream.payload),
	}, cliproxyexecutor.Options{SourceFormat: upstream.format, Stream: true})
	if result != nil {
		pause := upstream.drainPause
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				errStream = chunk.Err
			}
			time.Sleep(pause)
			pause = 0
			if afterChunk != nil {
				afterChunk()
			}
		}
	}
	return errStream
}

func requireGeminiCalibrationRejection(t *testing.T, err error) {
	t.Helper()
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("stream error = %v, want HTTP 429", err)
	}
}

func runAIStudioTimingCalibration(t *testing.T, upstream calibrationUpstream, tc geminiCalibrationCase) (usage.Record, time.Duration) {
	t.Helper()
	ctx, capture := captureGeminiCalibration(t)
	connected := make(chan struct{})
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "aistudio"}
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return auth.ID, nil },
		OnConnected:     func(string) { close(connected) },
	})
	server := httptest.NewServer(relay.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("stop relay: %v", errStop)
		}
	})
	conn, _, errDial := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("close relay peer: %v", errClose)
		}
	})
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var written time.Duration
	peerDone := make(chan error, 1)
	go func() {
		var errPeer error
		written, errPeer = serveAIStudioTimingPeer(conn, upstream, tc)
		peerDone <- errPeer
	}()
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	var afterChunk func()
	if tc.cancelAfterFirst {
		afterChunk = cancelExec
	}
	errStream := executeGeminiCalibrationWith(execCtx, upstream, NewAIStudioExecutor(&config.Config{}, "aistudio", relay), auth, afterChunk)
	select {
	case errPeer := <-peerDone:
		if errPeer != nil {
			t.Fatal(errPeer)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if tc.cancelAfterFirst {
		return capture.await(t), written
	}
	if tc.reject {
		requireGeminiCalibrationRejection(t, errStream)
	} else if wantFailure := tc.chunks == 0 || tc.relayError; (errStream != nil) != wantFailure {
		t.Fatalf("stream error = %v, want failure = %v", errStream, wantFailure)
	}
	return capture.await(t), written
}

func serveAIStudioTimingPeer(conn *websocket.Conn, upstream calibrationUpstream, tc geminiCalibrationCase) (time.Duration, error) {
	var req wsrelay.Message
	if errRead := conn.ReadJSON(&req); errRead != nil {
		return 0, errRead
	}
	write := func(kind string, payload map[string]any) error {
		return conn.WriteJSON(wsrelay.Message{ID: req.ID, Type: kind, Payload: payload})
	}
	if tc.reject {
		return 0, write(wsrelay.MessageTypeHTTPResp, map[string]any{"status": http.StatusTooManyRequests})
	}
	if tc.httpResponse {
		const body = `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}]}`
		return 0, write(wsrelay.MessageTypeHTTPResp, map[string]any{"status": http.StatusOK, "body": body})
	}
	if errStart := write(wsrelay.MessageTypeStreamStart, map[string]any{"status": http.StatusOK}); errStart != nil {
		return 0, errStart
	}
	writeFrame := func(frame string) error {
		return write(wsrelay.MessageTypeStreamChunk, map[string]any{"data": "data: " + frame + "\n\n"})
	}
	for _, frame := range upstream.metadata {
		if errWrite := writeFrame(frame); errWrite != nil {
			return 0, errWrite
		}
	}
	time.Sleep(tc.preamble)
	var batch strings.Builder
	var first, last time.Time
	for i := range tc.chunks {
		frame := upstream.content(i)
		if tc.batchChunks {
			batch.WriteString("data: " + frame + "\n\n")
			continue
		}
		if i > 0 {
			time.Sleep(calibrationChunkSpacing)
		}
		last = time.Now()
		if i == 0 {
			first = last
		}
		if errWrite := writeFrame(frame); errWrite != nil {
			return 0, errWrite
		}
	}
	if tc.batchChunks {
		if errWrite := write(wsrelay.MessageTypeStreamChunk, map[string]any{"data": batch.String()}); errWrite != nil {
			return 0, errWrite
		}
	}
	time.Sleep(tc.tail)
	if tc.relayError {
		return last.Sub(first), write(wsrelay.MessageTypeError, map[string]any{"error": "upstream overloaded", "status": http.StatusServiceUnavailable})
	}
	for _, frame := range upstream.terminal {
		if tc.undelimitedEnd > 0 {
			if errWrite := write(wsrelay.MessageTypeStreamChunk, map[string]any{"data": "data: " + frame}); errWrite != nil {
				return 0, errWrite
			}
			continue
		}
		if errWrite := writeFrame(frame); errWrite != nil {
			return 0, errWrite
		}
	}
	time.Sleep(tc.undelimitedEnd)
	return last.Sub(first), write(wsrelay.MessageTypeStreamEnd, nil)
}
