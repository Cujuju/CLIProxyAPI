package logging

import (
	"context"
	"maps"
	"net/http"
	"testing"
	"time"
)

func TestWithFreshResponseHeadersHolderIsolatesAttempts(t *testing.T) {
	requestCtx := WithResponseHeadersHolder(context.Background())
	SetResponseHeaders(requestCtx, http.Header{"X-Upstream-Attempt": []string{"request"}})

	firstAttemptCtx := WithFreshResponseHeadersHolder(requestCtx)
	if headers := GetResponseHeaders(firstAttemptCtx); len(headers) != 0 {
		t.Fatalf("fresh attempt inherited request headers: %#v", headers)
	}
	SetResponseHeaders(firstAttemptCtx, http.Header{"X-Upstream-Attempt": []string{"first"}})

	secondAttemptCtx := WithFreshResponseHeadersHolder(firstAttemptCtx)
	if headers := GetResponseHeaders(secondAttemptCtx); len(headers) != 0 {
		t.Fatalf("second attempt inherited first attempt headers: %#v", headers)
	}
	SetResponseHeaders(secondAttemptCtx, http.Header{"X-Upstream-Attempt": []string{"second"}})

	if got := GetResponseHeaders(requestCtx).Get("X-Upstream-Attempt"); got != "request" {
		t.Fatalf("request holder = %q, want request", got)
	}
	if got := GetResponseHeaders(firstAttemptCtx).Get("X-Upstream-Attempt"); got != "first" {
		t.Fatalf("first attempt holder = %q, want first", got)
	}
	if got := GetResponseHeaders(secondAttemptCtx).Get("X-Upstream-Attempt"); got != "second" {
		t.Fatalf("second attempt holder = %q, want second", got)
	}
}

func TestResponseHeaderBatchKeepsPerHeaderReceiptTimes(t *testing.T) {
	const primary = "X-Codex-Primary-Used-Percent"
	const credits = "X-Codex-Credits-Balance"
	first := ResponseHeaderStamp{At: time.Unix(100, 0), Sequence: 1}
	second := ResponseHeaderStamp{At: first.At.Add(time.Second), Sequence: 2}
	var receipt ResponseHeadersReceipt
	ctx := WithResponseHeadersReceiptObserver(WithResponseHeadersHolder(context.Background()), func(next ResponseHeadersReceipt) {
		receipt = next
	})
	primaryBatch := http.Header{primary: {"42"}}
	creditsBatch := http.Header{credits: {"10"}}
	MergeResponseHeaderBatch(ctx, primaryBatch, primaryBatch, first)
	MergeResponseHeaderBatch(ctx, creditsBatch, creditsBatch, second)

	if got := receipt.Headers.Get(primary); got != "42" {
		t.Fatalf("receipt primary = %q, want 42", got)
	}
	wantTimes := map[string]time.Time{primary: first.At, credits: second.At}
	if !maps.Equal(receipt.HeaderTimes, wantTimes) {
		t.Fatalf("receipt header times = %v, want %v", receipt.HeaderTimes, wantTimes)
	}
	headers, headerTimes, receivedAt := GetResponseHeadersWithTime(ctx)
	if headers.Get(primary) != "42" || !maps.Equal(headerTimes, wantTimes) || !receivedAt.Equal(second.At) {
		t.Fatalf("snapshot = (%v, %v, %v), want primary 42, times %v, receipt at %v", headers, headerTimes, receivedAt, wantTimes, second.At)
	}

	SetResponseHeaders(ctx, primaryBatch)
	wantTimes = map[string]time.Time{primary: receipt.ReceivedAt}
	_, headerTimes, receivedAt = GetResponseHeadersWithTime(ctx)
	if !maps.Equal(receipt.HeaderTimes, wantTimes) || !maps.Equal(headerTimes, wantTimes) || !receivedAt.Equal(receipt.ReceivedAt) {
		t.Fatalf("replacement times = (receipt %v, snapshot %v at %v), want %v", receipt.HeaderTimes, headerTimes, receivedAt, wantTimes)
	}
}
