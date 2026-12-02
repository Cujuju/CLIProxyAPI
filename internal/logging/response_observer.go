package logging

import (
	"context"
	"net/http"
	"time"
)

// WithResponseHeadersObserver observes HTTP headers and later websocket metadata.
// The callback runs outside the header holder lock.
func WithResponseHeadersObserver(ctx context.Context, fn func(http.Header, time.Time)) context.Context {
	return WithResponseHeadersReceiptObserver(ctx, func(receipt ResponseHeadersReceipt) {
		if fn != nil {
			fn(receipt.Headers, receipt.ReceivedAt)
		}
	})
}

// WithResponseHeadersReceiptObserver observes each incoming batch and the accumulated attempt headers.
func WithResponseHeadersReceiptObserver(ctx context.Context, fn func(ResponseHeadersReceipt)) context.Context {
	return context.WithValue(ctx, responseHeadersObserverKey{}, fn)
}
