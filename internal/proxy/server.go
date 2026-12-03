// Package proxy serves the bili HTTP surface: an upstream-transparent model
// proxy and the loopback management surface under /__bili/.
package proxy

import (
	"billioncontext/internal/jsonkit"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	bcserver "billioncontext/internal/server"
	"billioncontext/internal/storage"
)

// Version is reported by the CLI and the health endpoint.
const Version = "0.1.0-go"

// Options configures the proxy server.
type Options struct {
	Host         string
	Port         int
	Store        *storage.Store
	Logf         func(format string, args ...any)
	RoundTripper http.RoundTripper
	// Messages, when set, handles model requests that need compression. Paths
	// outside its surface still fall through to the transparent proxy.
	Messages http.Handler
	// MessagesPath is the suffix that routes to Messages (default /v1/messages).
	MessagesPath string
	// CompressionMatch, when set, selects every request that belongs to the
	// compression surface (all supported wire lanes). It overrides
	// MessagesPath.
	CompressionMatch func(*http.Request) bool
	// Management handles /__bili/* endpoints not owned by the proxy itself
	// (stats, memory, logs, upstreams, and the console).
	Management http.Handler
}

// Server is the bili proxy.
type Server struct {
	opts     Options
	client   *http.Client
	mu       sync.RWMutex
	listener net.Listener
}

// New builds a proxy server.
func New(opts Options) *Server {
	transport := opts.RoundTripper
	if transport == nil {
		transport = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: time.Second,
			ForceAttemptHTTP2:     true,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		}
	}
	return &Server{opts: opts, client: &http.Client{Transport: transport}}
}

// Run serves until the context is cancelled.
func (s *Server) Run(ctx context.Context) error {
	addr := net.JoinHostPort(s.opts.Host, fmt.Sprintf("%d", s.opts.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.listener = listener
	s.mu.Unlock()
	server := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- server.Serve(listener) }()
	s.logf("bili %s listening on http://%s", Version, listener.Addr().String())
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// Addr reports the bound address (useful in tests after Run starts).
func (s *Server) Addr() string {
	s.mu.RLock()
	listener := s.listener
	s.mu.RUnlock()
	if listener == nil {
		return ""
	}
	return listener.Addr().String()
}

func (s *Server) logf(format string, args ...any) {
	if s.opts.Logf != nil {
		s.opts.Logf(format, args...)
	}
}

// ServeHTTP routes management endpoints, then the transparent proxy surface.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/__bili/health":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version})
		return
	}
	if s.opts.Management != nil && (r.URL.Path == "/__bili" || strings.HasPrefix(r.URL.Path, "/__bili/")) {
		s.opts.Management.ServeHTTP(w, r)
		return
	}
	r = unwrapEnvelope(r)
	if compressionReq, ok := s.compressionRequest(r); ok {
		s.opts.Messages.ServeHTTP(w, compressionReq)
		return
	}
	upstream, err := resolveUpstream(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.forward(w, r, upstream); err != nil {
		s.logf("forward %s %s: %v", r.Method, r.URL.Path, err)
	}
}

// compressionRequest recognizes a compression lane request that names its
// upstream. The origin travels in the context so the lane sends its rebuilt
// request back to that host. Requests without an envelope or absolute URL name
// no upstream and are rejected, because bili has no configured fallback.
func (s *Server) compressionRequest(r *http.Request) (*http.Request, bool) {
	if s.opts.Messages == nil || r.Method != http.MethodPost {
		return nil, false
	}
	candidate := r
	if r.URL.IsAbs() {
		override := &url.URL{Scheme: r.URL.Scheme, Host: r.URL.Host}
		candidate = candidate.WithContext(bcserver.WithUpstreamBase(candidate.Context(), override))
	}
	if bcserver.UpstreamBaseFromContext(candidate.Context()) == nil {
		return nil, false
	}
	if s.opts.CompressionMatch != nil {
		return candidate, s.opts.CompressionMatch(candidate)
	}
	suffix := s.opts.MessagesPath
	if suffix == "" {
		suffix = "/v1/messages"
	}
	path := candidate.URL.Path
	return candidate, path == suffix || strings.HasSuffix(path, suffix)
}

// envelopeProtocols are the wire protocol hints a client plugin may embed
// between the /bili/ prefix and the upstream URL.
var envelopeProtocols = []string{"responses/", "anthropic/", "openai/", "google/"}

// envelopeKey carries the absolute URL embedded in a /bili/ envelope.
type envelopeKey struct{}

// embeddedUpstream reports the absolute upstream URL an envelope embedded.
func embeddedUpstream(ctx context.Context) *url.URL {
	embedded, _ := ctx.Value(envelopeKey{}).(*url.URL)
	return embedded
}

// unwrapEnvelope resolves the client plugin's /bili/[protocol/]<absolute-url>
// envelope down to the request the client actually issued. The embedded wire
// path is kept verbatim (protocol prefix included), so the outbound request has
// exactly the shape the client asked for instead of bili's canonical one. The
// embedded origin is remembered for traffic outside the compression lanes,
// which is forwarded there as a transparent proxy.
func unwrapEnvelope(r *http.Request) *http.Request {
	const prefix = "/bili/"
	raw := r.URL.RequestURI()
	if !strings.HasPrefix(raw, prefix) {
		return r
	}
	rest := raw[len(prefix):]
	for _, protocol := range envelopeProtocols {
		if strings.HasPrefix(rest, protocol+"http://") || strings.HasPrefix(rest, protocol+"https://") {
			rest = rest[len(protocol):]
			break
		}
	}
	embedded, err := url.Parse(rest)
	if err != nil || embedded.Host == "" || (embedded.Scheme != "http" && embedded.Scheme != "https") {
		return r
	}
	ctx := context.WithValue(r.Context(), envelopeKey{}, embedded)
	// Compression lanes rebuild the outbound URL from the wire path, so they
	// need the envelope origin as the base. The path stays the embedded one, so
	// origin + wirePath reproduces the URL the client named exactly. There is no
	// configured fallback upstream, so an envelope is the only way a lane can
	// reach a provider.
	ctx = bcserver.WithUpstreamBase(ctx, &url.URL{Scheme: embedded.Scheme, Host: embedded.Host})
	unwrapped := r.Clone(ctx)
	unwrapped.URL = &url.URL{Path: embedded.Path, RawPath: embedded.RawPath, RawQuery: embedded.RawQuery}
	unwrapped.RequestURI = ""
	return unwrapped
}

// resolveUpstream accepts an absolute-form request (forward-proxy traffic) and
// requests unwrapped from a /bili/ envelope.
func resolveUpstream(r *http.Request) (*url.URL, error) {
	if embedded := embeddedUpstream(r.Context()); embedded != nil {
		return embedded, nil
	}
	if r.URL.IsAbs() {
		return r.URL, nil
	}
	return nil, fmt.Errorf("no route for %s", r.URL.Path)
}

func (s *Server) forward(w http.ResponseWriter, r *http.Request, upstream *url.URL) error {
	outbound := r.Clone(r.Context())
	outbound.URL = upstream
	outbound.RequestURI = ""
	outbound.Host = upstream.Host
	if outbound.Header == nil {
		outbound.Header = http.Header{}
	}
	for _, header := range hopHeaders {
		outbound.Header.Del(header)
	}
	if _, ok := outbound.Header["User-Agent"]; !ok {
		outbound.Header.Set("User-Agent", "bili/"+Version)
	}

	response, err := s.client.Do(outbound)
	if err != nil {
		http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
		return err
	}
	defer response.Body.Close()

	header := w.Header()
	for key, values := range response.Header {
		if isHopHeader(key) {
			continue
		}
		for _, value := range values {
			header.Add(key, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	_, err = copyStream(w, response.Body)
	return err
}

// copyStream relays the upstream body, flushing every chunk so server-sent
// events reach the client as they are produced.
func copyStream(w http.ResponseWriter, body io.Reader) (int64, error) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := body.Read(buf)
		if n > 0 {
			written, writeErr := w.Write(buf[:n])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
}

var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func isHopHeader(key string) bool {
	for _, hop := range hopHeaders {
		if strings.EqualFold(key, hop) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	payload, err := jsonkit.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(payload, '\n'))
}
