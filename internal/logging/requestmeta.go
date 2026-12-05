package logging

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type endpointKey struct{}
type responseStatusKey struct{}
type responseHeadersKey struct{}
type responseHeadersObserverKey struct{}
type clientRequestMetadataKey struct{}

// ClientRequestMetadata stores immutable downstream request metadata for asynchronous consumers.
type ClientRequestMetadata struct {
	ClientIP         string
	ResolvedClientIP string
	XForwardedFor    string
	UserAgent        string
	Purpose          string
	SessionID        string
	ParentSessionID  string
	SessionKind      string
	NodeKind         string
	IsFork           bool
	IsCompaction     bool
}

type responseStatusHolder struct {
	status atomic.Int32
}

type responseHeadersHolder struct {
	mu          sync.RWMutex
	headers     http.Header
	headerTimes map[string]time.Time
	// receivedAt is when headers last arrived; a stream reports its result long after.
	receivedAt time.Time
}

var responseHeadersSequence atomic.Uint64

// ResponseHeaderStamp orders wire receipts even when the clock returns the same time.
type ResponseHeaderStamp struct {
	At       time.Time
	Sequence uint64
}

func StampResponseHeaders() ResponseHeaderStamp {
	return ResponseHeaderStamp{At: time.Now(), Sequence: responseHeadersSequence.Add(1)}
}

// ResponseHeadersReceipt pairs an incoming batch with the complete headers for its attempt.
type ResponseHeadersReceipt struct {
	Batch, Headers http.Header
	HeaderTimes    map[string]time.Time // Receipt time of each entry in Headers.
	ReceivedAt     time.Time
	Sequence       uint64 // Orders receipts when the clock returns the same time.
}

func WithEndpoint(ctx context.Context, endpoint string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, endpointKey{}, endpoint)
}

func GetEndpoint(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if endpoint, ok := ctx.Value(endpointKey{}).(string); ok {
		return endpoint
	}
	return ""
}

// WithClientRequestMetadata stores a snapshot of downstream request metadata in ctx.
func WithClientRequestMetadata(ctx context.Context, metadata ClientRequestMetadata) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, clientRequestMetadataKey{}, metadata)
}

// GetClientRequestMetadata returns downstream request metadata stored in ctx.
func GetClientRequestMetadata(ctx context.Context) ClientRequestMetadata {
	if ctx == nil {
		return ClientRequestMetadata{}
	}
	if metadata, ok := ctx.Value(clientRequestMetadataKey{}).(ClientRequestMetadata); ok {
		return metadata
	}
	return ClientRequestMetadata{}
}

func WithResponseStatusHolder(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if holder, ok := ctx.Value(responseStatusKey{}).(*responseStatusHolder); ok && holder != nil {
		return ctx
	}
	return context.WithValue(ctx, responseStatusKey{}, &responseStatusHolder{})
}

func WithResponseHeadersHolder(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if holder, ok := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder); ok && holder != nil {
		return ctx
	}
	return context.WithValue(ctx, responseHeadersKey{}, &responseHeadersHolder{})
}

// WithFreshResponseHeadersHolder starts an isolated upstream response attempt.
// Unlike WithResponseHeadersHolder, it always shadows any holder inherited from
// the parent request so a later retry cannot observe headers from an earlier
// credential or model attempt.
func WithFreshResponseHeadersHolder(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, responseHeadersKey{}, &responseHeadersHolder{})
}

func SetResponseStatus(ctx context.Context, status int) {
	if ctx == nil || status <= 0 {
		return
	}
	holder, ok := ctx.Value(responseStatusKey{}).(*responseStatusHolder)
	if !ok || holder == nil {
		return
	}
	holder.status.Store(int32(status))
}

func SetResponseHeaders(ctx context.Context, headers http.Header) {
	recordResponseHeaders(ctx, headers, headers, false, ResponseHeaderStamp{})
}

// MergeResponseHeaders adds headers observed after the initial HTTP response,
// such as quota metadata delivered in a websocket event.
func MergeResponseHeaders(ctx context.Context, headers http.Header) {
	if len(headers) != 0 {
		recordResponseHeaders(ctx, headers, headers, true, ResponseHeaderStamp{})
	}
}

func recordResponseHeaders(ctx context.Context, headers, batch http.Header, merge bool, stamp ResponseHeaderStamp) {
	if ctx == nil {
		return
	}
	holder, ok := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	if !ok || holder == nil {
		return
	}
	observer, _ := ctx.Value(responseHeadersObserverKey{}).(func(ResponseHeadersReceipt))
	holder.mu.Lock()
	if stamp.At.IsZero() {
		stamp = StampResponseHeaders()
	}
	holder.receivedAt = stamp.At
	if !merge {
		holder.headers = nil
		holder.headerTimes = nil
	}
	for key, values := range headers {
		// Replacement keeps keys as received; merging canonicalizes so frames overwrite each other.
		name := key
		if merge {
			if name = http.CanonicalHeaderKey(key); name == "" {
				continue
			}
		}
		if holder.headers == nil {
			holder.headers = make(http.Header, len(headers))
			holder.headerTimes = make(map[string]time.Time, len(headers))
		}
		holder.headers[name] = append([]string(nil), values...)
		holder.headerTimes[name] = stamp.At
	}
	if observer == nil {
		holder.mu.Unlock()
		return
	}
	receipt := ResponseHeadersReceipt{
		Batch:       cloneHTTPHeader(batch),
		Headers:     cloneHTTPHeader(holder.headers),
		HeaderTimes: maps.Clone(holder.headerTimes),
		ReceivedAt:  stamp.At,
		Sequence:    stamp.Sequence,
	}
	holder.mu.Unlock()
	observer(receipt)
}

func GetResponseStatus(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	holder, ok := ctx.Value(responseStatusKey{}).(*responseStatusHolder)
	if !ok || holder == nil {
		return 0
	}
	return int(holder.status.Load())
}

func GetResponseHeaders(ctx context.Context) http.Header {
	if ctx == nil {
		return nil
	}
	holder, ok := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	if !ok || holder == nil {
		return nil
	}
	holder.mu.RLock()
	defer holder.mu.RUnlock()
	return cloneHTTPHeader(holder.headers)
}

// GetResponseHeadersWithTime returns the headers, their individual receipt times, and the latest receipt time atomically.
func GetResponseHeadersWithTime(ctx context.Context) (http.Header, map[string]time.Time, time.Time) {
	if ctx == nil {
		return nil, nil, time.Time{}
	}
	holder, ok := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	if !ok || holder == nil {
		return nil, nil, time.Time{}
	}
	holder.mu.RLock()
	defer holder.mu.RUnlock()
	return cloneHTTPHeader(holder.headers), maps.Clone(holder.headerTimes), holder.receivedAt
}

// GetResponseHeadersReceivedAt returns when the response headers last arrived; zero when none did.
func GetResponseHeadersReceivedAt(ctx context.Context) time.Time {
	if ctx == nil {
		return time.Time{}
	}
	holder, ok := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	if !ok || holder == nil {
		return time.Time{}
	}
	holder.mu.RLock()
	defer holder.mu.RUnlock()
	return holder.receivedAt
}

func cloneHTTPHeader(src http.Header) http.Header {
	if len(src) == 0 {
		return nil
	}
	dst := make(http.Header, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}
