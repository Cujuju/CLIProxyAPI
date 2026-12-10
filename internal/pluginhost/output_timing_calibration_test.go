package pluginhost

import (
	"context"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	pluginTimingPackets   = 4
	pluginTimingSpacing   = 70 * time.Millisecond
	pluginTimingDelay     = 250 * time.Millisecond
	pluginTimingTolerance = 100 * time.Millisecond
)

type pluginTimingProtocol struct {
	format           sdktranslator.Format
	metadata, output string
	usage, terminal  string
}

func TestPluginExecutorOutputTiming(t *testing.T) {
	protocols := []pluginTimingProtocol{
		{sdktranslator.FormatOpenAI,
			`{"choices":[{"delta":{"role":"assistant"}}]}`,
			`{"choices":[{"delta":{"content":"text"}}]}`,
			`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`, `[DONE]`},
		{sdktranslator.FormatClaude,
			`{"type":"message_start","message":{"id":"message"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"text"}}`,
			`{"type":"message_delta","usage":{"output_tokens":3}}`, `{"type":"message_stop"}`},
		{sdktranslator.FormatGemini,
			`{"responseId":"message"}`,
			`{"candidates":[{"content":{"parts":[{"text":"text"}]}}]}`, "",
			`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}`},
		{sdktranslator.FormatInteractions,
			`{"event_type":"interaction.created","interaction":{"id":"message"}}`,
			`{"event_type":"step.delta","delta":{"type":"text","text":"text"}}`, "",
			`{"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":3,"total_tokens":8}}}`},
		{sdktranslator.FormatOpenAIResponse,
			`{"type":"response.created","response":{"id":"message"}}`,
			`{"type":"response.output_text.delta","output_index":0,"delta":"text"}`, "",
			`{"type":"response.completed","response":{"id":"message","status":"completed","usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}`},
	}
	for _, protocol := range protocols {
		t.Run(protocol.format.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name           string
				outputs        int
				preamble, tail time.Duration
				split, merge   bool
				incomplete     bool
				rejected       bool
				status         string
			}{
				{name: "short", outputs: pluginTimingPackets, split: true, status: usage.OutputTimingMeasured},
				{name: "metadata_preamble", outputs: pluginTimingPackets, preamble: pluginTimingDelay, merge: true, status: usage.OutputTimingMeasured},
				{name: "usage_tail", outputs: pluginTimingPackets, tail: pluginTimingDelay, status: usage.OutputTimingMeasured},
				{name: "incomplete", outputs: 2, incomplete: true, status: usage.OutputTimingIncomplete},
				{name: "single_chunk", outputs: 1, status: usage.OutputTimingSingleChunk},
				{name: "metadata_only", status: usage.OutputTimingNoOutput},
				{name: "rejected_before_body", rejected: true, status: usage.OutputTimingNoOutput},
			} {
				t.Run(tc.name, func(t *testing.T) {
					written := make(chan time.Duration, 1)
					executor := &fakeExecutor{identifier: "timing", executeStream: func(ctx context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
						if tc.rejected {
							return pluginapi.ExecutorStreamResponse{}, rpcError{message: "rate limited", statusCode: http.StatusTooManyRequests}
						}
						chunks := make(chan pluginapi.ExecutorStreamChunk)
						go func() {
							defer close(chunks)
							send := func(payload string) {
								select {
								case chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(payload)}:
								case <-ctx.Done():
								}
							}
							send(pluginTimingSSE(protocol.metadata))
							time.Sleep(tc.preamble)
							var first, last time.Time
							payload := pluginTimingSSE(protocol.output)
							sent := 0
							switch {
							case tc.split:
								split := len(payload) / 2
								send(payload[:split])
								time.Sleep(pluginTimingDelay)
								first = time.Now()
								send(payload[split:])
								sent = 1
							case tc.merge:
								first = time.Now()
								send(payload + payload)
								sent = 2
							}
							for i := sent; i < tc.outputs; i++ {
								if i > 0 {
									time.Sleep(pluginTimingSpacing)
								}
								last = time.Now()
								if i == 0 {
									first = last
								}
								send(payload)
							}
							written <- last.Sub(first)
							if !tc.incomplete {
								time.Sleep(tc.tail)
								if protocol.usage != "" {
									send(pluginTimingSSE(protocol.usage))
								}
								send(pluginTimingSSE(protocol.terminal))
							}
						}()
						return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
					}}

					record := runPluginTimingStream(t, protocol.format, executor, tc.rejected)
					timing := record.OutputTiming
					if timing == nil || timing.Status != tc.status || timing.OutputEvents != tc.outputs {
						t.Fatalf("timing = %+v, want %s with %d output events", timing, tc.status, tc.outputs)
					}
					if tc.status != usage.OutputTimingMeasured {
						return
					}
					if timing.FirstEventMs == nil || timing.FirstOutputMs == nil || timing.LastOutputMs == nil || timing.UsageMs == nil || timing.TerminalMs == nil {
						t.Fatalf("missing timing offsets: %+v", timing)
					}
					ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
					span := *timing.LastOutputMs - *timing.FirstOutputMs
					if want := ms(<-written); math.Abs(span-want) > ms(pluginTimingTolerance) {
						t.Errorf("output span = %.3fms, want %.3fms", span, want)
					}
					if tc.preamble > 0 && *timing.FirstOutputMs-*timing.FirstEventMs < ms(tc.preamble-pluginTimingTolerance) {
						t.Errorf("missing metadata preamble: %+v", timing)
					}
					if tc.tail > 0 && *timing.UsageMs-*timing.LastOutputMs < ms(tc.tail-pluginTimingTolerance) {
						t.Errorf("missing delayed usage: %+v", timing)
					}
				})
			}
		})
	}
}

func pluginTimingSSE(data string) string {
	return "data: " + data + "\n\n"
}

func runPluginTimingStream(t *testing.T, format sdktranslator.Format, executor *fakeExecutor, rejected bool) usage.Record {
	t.Helper()
	const model = "test-model"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	capture := newTestUsageCapturePlugin(executor.identifier)
	registerTestUsagePlugin(t, t.Name(), capture)
	record := normalizeTestCapabilityRecord(capabilityRecord{id: executor.identifier})
	record.plugin.Capabilities.Executor = executor
	record.plugin.Capabilities.ExecutorInputFormats = []string{format.String()}
	record.plugin.Capabilities.ExecutorOutputFormats = []string{format.String()}
	host := newHostWithRecords(record)
	payload := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if format == sdktranslator.FormatOpenAI {
		// Exercise the handler-owned reporter through the real routing adapter.
		record.plugin.Capabilities.ModelRouter = modelRouterFunc(func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
			return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetSelf}, nil
		})
		setHostSnapshotForTest(host, true, record)
		handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
		handler.SetModelRouterHost(host)
		data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, format.String(), model, payload, "")
		if data != nil {
			for range data {
			}
		}
		errMsg := <-errs
		if rejected {
			if errMsg == nil || errMsg.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("routed stream rejection = %v, want HTTP 429", errMsg)
			}
		} else if errMsg != nil {
			t.Fatalf("routed stream: %v", errMsg.Error)
		}
	} else {
		adapter := newExecutorAdapterForRecordForTest(host, record, executor, []sdktranslator.Format{format}, []sdktranslator.Format{format})
		adapter.provider = executor.identifier
		auth := &coreauth.Auth{ID: t.Name(), Provider: executor.identifier}
		result, errStream := adapter.ExecuteStream(usage.WithStream(ctx, true), auth,
			coreexecutor.Request{Model: model, Payload: payload},
			coreexecutor.Options{Stream: true, SourceFormat: format, ResponseFormat: format})
		if rejected {
			var upstreamErr rpcError
			if !errors.As(errStream, &upstreamErr) || upstreamErr.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("stream rejection = %v, want HTTP 429", errStream)
			}
		} else {
			if errStream != nil {
				t.Fatal(errStream)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
		}
	}
	return capture.waitRecord(t, 5*time.Second)
}
