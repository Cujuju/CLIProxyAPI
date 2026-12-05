package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestOutputTimingCalibrationOpenAIStreams(t *testing.T) {
	const kimiModel = "kimi-k2.6"
	const xaiModel = "grok-4.6"

	xaiHTTP := openAIResponsesTimingUpstream(xaiModel, false, func(cfg *config.Config) calibrationExecutor { return NewXAIExecutor(cfg) })
	xaiWebsocket := openAIResponsesTimingUpstream(xaiModel, true, func(cfg *config.Config) calibrationExecutor { return NewXAIWebsocketsExecutor(cfg) })
	chat := chatTimingUpstream()
	kimiChat := chat
	kimiChat.model = kimiModel
	kimiChat.payload = strings.ReplaceAll(chat.payload, chat.model, kimiModel)
	kimiChat.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewKimiExecutor(cfg) }
	kimiResponses := openAIResponsesTimingUpstream(kimiModel, false, kimiChat.newExecutor)
	meta := openAIResponsesTimingUpstream("muse-ember-1.0", false, func(cfg *config.Config) calibrationExecutor { return NewMetaExecutor(cfg) })
	meta.prepareAuth = func(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
		return ctx, &cliproxyauth.Auth{ID: t.Name(), Provider: "meta", Attributes: map[string]string{"base_url": baseURL, "api_key": "test-key"}}
	}

	copilotResponses := codexTimingUpstream(false)
	// Use a Chat client for the Responses route to exercise wire protocol selection.
	copilotResponses.format = chat.format
	copilotResponses.payload = chat.payload

	for _, transport := range []struct {
		name     string
		upstream calibrationUpstream
	}{
		{"xai_http", xaiHTTP},
		{"xai_websocket", xaiWebsocket},
		{"kimi_chat", kimiChat},
		{"kimi_responses", kimiResponses},
		{"meta", meta},
		{"copilot_chat", copilotTimingUpstream(chat, "gemini-4-neon", copilot.Chat)},
		{"copilot_responses", copilotTimingUpstream(copilotResponses, copilotResponses.model, copilot.Responses)},
		{"copilot_messages", copilotTimingUpstream(claudeTimingUpstream(), "claude-opus-5", copilot.Messages)},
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
					case tc.reject:
						record = runRejectedGeminiTimingCalibration(t, upstream)
					case tc.omitTerminal && transport.name == "kimi_responses":
						record = runInterruptedKimiResponsesTimingCalibration(t, upstream, tc.chunks)
					default:
						if upstream.websocket && tc.preamble > 0 {
							upstream.drainPause = 2 * calibrationDelay
						}
						record, written = upstream.run(t, tc.chunks, tc.preamble, tc.tail, tc.omitTerminal)
					}
					timing := requireCalibrationTiming(t, record, tc.status, tc.chunks)
					if tc.status == usage.OutputTimingMeasured {
						requireGeminiCalibrationSpan(t, timing, written, tc)
					}
				})
			}
		})
	}
}

// Errors recognized from in-band frames set terminal_ms before the failure is published.
func TestOutputTimingCalibrationInBandErrors(t *testing.T) {
	kimiChat := chatTimingUpstream()
	kimiChat.payload = strings.ReplaceAll(kimiChat.payload, kimiChat.model, "kimi-k2.6")
	kimiChat.model = "kimi-k2.6"
	kimiChat.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewKimiExecutor(cfg) }
	for name, tc := range map[string]struct {
		upstream calibrationUpstream
		body     string
	}{
		"xai_http":             {openAIResponsesTimingUpstream("grok-4.6", false, func(cfg *config.Config) calibrationExecutor { return NewXAIExecutor(cfg) }), "event: error\ndata: upstream overloaded\n\n"},
		"kimi_chat_multi_data": {kimiChat, "event: error\ndata: upstream overloaded\ndata: [DONE]\n\n"},
		"copilot_messages":     {copilotTimingUpstream(claudeTimingUpstream(), "claude-opus-5", copilot.Messages), `data: {"error":{"type":"rate_limit_error","message":"slow down"}}` + "\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if _, errWrite := io.WriteString(w, tc.body); errWrite != nil {
					t.Errorf("SSE upstream: %v", errWrite)
				}
			}))
			t.Cleanup(server.Close)
			ctx, capture := captureGeminiCalibration(t)
			ctx, auth := tc.upstream.authFor(t, ctx, server.URL)
			if errStream := executeGeminiCalibration(ctx, tc.upstream, tc.upstream.newExecutor(&config.Config{}), auth); errStream == nil {
				t.Fatal("in-band error returned no stream error")
			}
			timing := requireCalibrationTiming(t, capture.await(t), usage.OutputTimingNoOutput, 0)
			if timing.TerminalMs == nil || timing.FirstEventMs == nil {
				t.Errorf("in-band error frame missing from timing: %s", calibrationTimingSummary(timing))
			}
		})
	}
	t.Run("xai_websocket", func(t *testing.T) {
		upstream := openAIResponsesTimingUpstream("grok-4.6", true, func(cfg *config.Config) calibrationExecutor { return NewXAIWebsocketsExecutor(cfg) })
		upstream.terminal = []string{`{"type":"response.error","status":429,"error":{"message":"slow down"}}`}
		record, _ := upstream.run(t, 1, 0, 0, true)
		if timing := requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, 1); timing.TerminalMs == nil {
			t.Error("in-band error did not set terminal_ms")
		}
	})
}

func TestOutputTimingCalibrationKimiChatIgnoresBareDelta(t *testing.T) {
	const kimiModel = "kimi-k2.6"
	upstream := chatTimingUpstream()
	upstream.payload = strings.ReplaceAll(upstream.payload, upstream.model, kimiModel)
	upstream.model = kimiModel
	upstream.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewKimiExecutor(cfg) }
	delta := upstream.content(1)
	upstream.content = func(int) string {
		return delta + "\n\n" + delta
	}
	record, _ := upstream.run(t, 1, 0, 0, false)
	requireCalibrationTiming(t, record, usage.OutputTimingSingleChunk, 1)
}

func TestOutputTimingCalibrationXAINativeReasoning(t *testing.T) {
	upstream := openAIResponsesTimingUpstream("grok-4.6", false, func(cfg *config.Config) calibrationExecutor { return NewXAIExecutor(cfg) })
	upstream.content = func(int) string {
		return `{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"delta":"thinking"}`
	}
	record, _ := upstream.run(t, 1, 0, 0, false)
	timing := requireCalibrationTiming(t, record, usage.OutputTimingSingleChunk, 1)
	if !record.Detail.ReasoningTokensReported || record.Detail.ReasoningTokens <= 0 {
		t.Fatal("xAI fixture did not report positive reasoning tokens")
	}
	if timing.HiddenReasoning != usage.OutputTimingHiddenReasoningAbsent {
		t.Errorf("xAI native reasoning hidden_reasoning = %q, want absent", timing.HiddenReasoning)
	}
}

func openAIResponsesTimingUpstream(model string, ws bool, newExecutor func(*config.Config) calibrationExecutor) calibrationUpstream {
	upstream := codexTimingUpstream(ws)
	upstream.newExecutor = newExecutor
	upstream.payload = strings.ReplaceAll(upstream.payload, upstream.model, model)
	upstream.metadata[0] = strings.ReplaceAll(upstream.metadata[0], upstream.model, model)
	upstream.terminal[0] = strings.ReplaceAll(upstream.terminal[0], upstream.model, model)
	upstream.model = model
	return upstream
}

func copilotTimingUpstream(upstream calibrationUpstream, model, endpoint string) calibrationUpstream {
	upstream.model = copilot.ModelPrefix + model
	upstream.newExecutor = func(cfg *config.Config) calibrationExecutor { return NewCopilotExecutor(cfg) }
	upstream.prepareAuth = func(t *testing.T, ctx context.Context, baseURL string) (context.Context, *cliproxyauth.Auth) {
		t.Helper()
		target, errParse := parseTestURL(t, baseURL)
		if errParse != nil {
			t.Fatal(errParse)
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		t.Cleanup(transport.CloseIdleConnections)
		local := issue6258RedirectTransport{target: target, base: transport}
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != endpoint {
				t.Errorf("Copilot request path = %q, want %q", req.URL.Path, endpoint)
			}
			return local.RoundTrip(req)
		}))
		return ctx, copilotTestAuth(t, t.Name(), model, endpoint)
	}
	return upstream
}

func runInterruptedKimiResponsesTimingCalibration(t *testing.T, upstream calibrationUpstream, chunks int) usage.Record {
	t.Helper()
	// Clean EOF without usage produces no Kimi Responses usage record. Exercise HTTP truncation.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeFrame := func(frame string) {
			if _, errWrite := io.WriteString(w, "data: "+frame+"\n\n"); errWrite != nil {
				t.Errorf("SSE upstream: %v", errWrite)
			}
			w.(http.Flusher).Flush()
		}
		for _, frame := range upstream.metadata {
			writeFrame(frame)
		}
		for i := range chunks {
			if i > 0 {
				time.Sleep(calibrationChunkSpacing)
			}
			writeFrame(upstream.content(i))
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)
	ctx, capture := captureGeminiCalibration(t)
	ctx, auth := upstream.authFor(t, ctx, server.URL)
	errStream := executeGeminiCalibration(ctx, upstream, upstream.newExecutor(&config.Config{}), auth)
	if !errors.Is(errStream, io.ErrUnexpectedEOF) {
		t.Fatalf("stream error = %v, want unexpected EOF", errStream)
	}
	return capture.await(t)
}
