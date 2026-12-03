package server

import (
	"context"
	"net/url"
)

// upstreamBaseKey carries the origin of an absolute-form forward-proxy request.
// The proxy dispatches the request to a compression lane, and the lane must
// send its rebuilt requests to the embedded origin rather than the configured
// upstream.
type upstreamBaseKey struct{}

// WithUpstreamBase marks ctx with the request's embedded upstream origin.
func WithUpstreamBase(ctx context.Context, base *url.URL) context.Context {
	if base == nil {
		return ctx
	}
	copy := *base
	return context.WithValue(ctx, upstreamBaseKey{}, &copy)
}

func upstreamBaseFromContext(ctx context.Context) *url.URL {
	if base, ok := ctx.Value(upstreamBaseKey{}).(*url.URL); ok {
		return base
	}
	return nil
}

// UpstreamBaseFromContext exposes the embedded origin carried by a normalized
// zero-config request. It is primarily useful to callers and tests that need
// to observe the routing decision.
func UpstreamBaseFromContext(ctx context.Context) *url.URL {
	return upstreamBaseFromContext(ctx)
}
