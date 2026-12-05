package executor

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestOutputTimingCalibrationDevin(t *testing.T) {
	const (
		model                 = "swe-2"
		connectContentField   = 3
		connectSignatureField = 10
		connectMessageIDField = 1
	)
	for _, tc := range []struct {
		name           string
		outputs        int
		preamble, tail time.Duration
		incomplete     bool
		rejected       bool
		status         string
	}{
		{name: "short", outputs: calibrationChunkCount, status: usage.OutputTimingMeasured},
		{name: "metadata_preamble", outputs: calibrationChunkCount, preamble: calibrationDelay, status: usage.OutputTimingMeasured},
		{name: "usage_tail", outputs: calibrationChunkCount, tail: calibrationDelay, status: usage.OutputTimingMeasured},
		{name: "incomplete", outputs: 2, incomplete: true, status: usage.OutputTimingIncomplete},
		{name: "single_chunk", outputs: 1, status: usage.OutputTimingSingleChunk},
		{name: "metadata_only", status: usage.OutputTimingNoOutput},
		{name: "rejected_before_body", rejected: true, status: usage.OutputTimingNoOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written := make(chan time.Duration, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _, _ = helps.ReadConnectFrame(r.Body)
				if tc.rejected {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/connect+proto")
				write := func(frame []byte) {
					if _, errWrite := w.Write(frame); errWrite != nil {
						t.Errorf("write Connect frame: %v", errWrite)
					}
					w.(http.Flusher).Flush()
				}
				write(devinContentTestFrame(connectMessageIDField, "message"))
				if tc.preamble > 0 {
					write(devinContentTestFrame(connectSignatureField, "test-signature"))
					time.Sleep(tc.preamble)
				}
				var first, last time.Time
				for i := range tc.outputs {
					if i > 0 {
						time.Sleep(calibrationChunkSpacing)
					}
					last = time.Now()
					if i == 0 {
						first = last
					}
					write(devinContentTestFrame(connectContentField, "text"))
				}
				written <- last.Sub(first)
				if !tc.incomplete {
					time.Sleep(tc.tail)
					if tc.outputs > 0 {
						write(buildIssue7442DevinUsageFrame(20, uint64(tc.outputs), 0, 0))
					}
					write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`)))
				}
			}))
			t.Cleanup(server.Close)

			capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 1)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = usage.WithRequestedModelAlias(usage.WithStream(ctx, true), capture.alias)
			auth := &cliproxyauth.Auth{
				ID: t.Name(), Provider: "devin",
				Attributes: map[string]string{"api_key": "test-token", "base_url": server.URL},
			}
			result, errStream := NewDevinExecutor(&config.Config{}).ExecuteStream(ctx, auth,
				cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":[{"role":"user","content":"hello"}]}`)},
				cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatInteractions})
			if tc.rejected {
				var rejected statusErr
				if !errors.As(errStream, &rejected) || rejected.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("stream rejection = %v, want HTTP 429", errStream)
				}
			} else {
				if errStream != nil {
					t.Fatal(errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						errStream = chunk.Err
					}
				}
				if wantError := tc.incomplete || tc.outputs == 0; (errStream != nil) != wantError {
					t.Fatalf("stream error = %v, want error = %v", errStream, wantError)
				}
			}
			timing := requireCalibrationTiming(t, capture.await(t), tc.status, tc.outputs)
			if tc.incomplete && timing.TerminalMs != nil {
				t.Errorf("terminal timing without Connect EOS: %s", calibrationTimingSummary(timing))
			}
			if tc.status != usage.OutputTimingMeasured {
				return
			}
			if timing.FirstOutputMs == nil || timing.LastOutputMs == nil || timing.TerminalMs == nil || timing.UsageMs == nil {
				t.Fatalf("missing timing offsets: %s", calibrationTimingSummary(timing))
			}
			span := *timing.LastOutputMs - *timing.FirstOutputMs
			if want := calibrationMilliseconds(<-written); math.Abs(span-want) > calibrationMilliseconds(calibrationTolerance) {
				t.Errorf("output span = %.3fms, want %.3fms", span, want)
			}
			if tc.preamble > 0 && (timing.FirstEventMs == nil || *timing.FirstOutputMs-*timing.FirstEventMs < calibrationMilliseconds(tc.preamble-calibrationTolerance)) {
				t.Errorf("missing metadata preamble: %s", calibrationTimingSummary(timing))
			}
			if tc.tail > 0 && *timing.UsageMs-*timing.LastOutputMs < calibrationMilliseconds(tc.tail-calibrationTolerance) {
				t.Errorf("missing delayed usage: %s", calibrationTimingSummary(timing))
			}
		})
	}
}
