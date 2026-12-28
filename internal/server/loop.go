package server

import (
	"billioncontext/internal/jsonkit"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strings"
)

type upstreamMessage struct {
	ID           string               `json:"id"`
	Type         string               `json:"type"`
	Model        string               `json:"model"`
	Role         string               `json:"role"`
	Content      []jsonkit.RawMessage `json:"content"`
	StopReason   string               `json:"stop_reason"`
	StopSequence jsonkit.RawMessage   `json:"stop_sequence"`
	Usage        jsonkit.RawMessage   `json:"usage"`
}

type contentBlock struct {
	Type      string             `json:"type"`
	ID        string             `json:"id"`
	Name      string             `json:"name"`
	Input     jsonkit.RawMessage `json:"input"`
	Text      string             `json:"text"`
	Thinking  string             `json:"thinking"`
	Signature string             `json:"signature"`
}

type acpCall struct {
	ID    string
	Name  string
	Input jsonkit.RawMessage
}

func findACPCalls(content []jsonkit.RawMessage, isACP func(string) bool) []acpCall {
	calls := make([]acpCall, 0)
	for _, raw := range content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err != nil {
			continue
		}
		if block.Type != "tool_use" || !isACP(block.Name) {
			continue
		}
		calls = append(calls, acpCall{ID: block.ID, Name: block.Name, Input: block.Input})
	}
	return calls
}

func limitResponse(message upstreamMessage, rounds int) upstreamMessage {
	text := fmt.Sprintf("The compression loop reached its %d-round limit before the model stopped requesting ACP tools. No further tool calls were executed; the conversation state has been saved. Continue with your current task.", rounds)
	content, err := jsonkit.Marshal(map[string]string{"type": "text", "text": text})
	if err != nil {
		content = []byte(`{"type":"text","text":"Compression loop round limit reached."}`)
	}
	id := message.ID
	if id == "" {
		id = "msg_loop_limit"
	}
	return upstreamMessage{
		ID:           id,
		Type:         "message",
		Model:        message.Model,
		Role:         "assistant",
		Content:      []jsonkit.RawMessage{content},
		StopReason:   "end_turn",
		StopSequence: message.StopSequence,
		Usage:        message.Usage,
	}
}

func hasNonACPToolUse(content []jsonkit.RawMessage, isACP func(string) bool) bool {
	for _, raw := range content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err != nil {
			continue
		}
		if block.Type == "tool_use" && !isACP(block.Name) {
			return true
		}
	}
	return false
}

func (s *Server) postUpstream(r *http.Request, body []byte) (*http.Response, error) {
	return s.postUpstreamPath(r, body, wirePath(r, messagesPath))
}

// wirePath is the wire path the client itself asked for. bili answers in the
// protocol shape it received (a client that posts /anthropic/v1/messages gets
// that path upstream; bili does not rewrite it to /v1/messages). The fallback
// covers synthetic requests that never carried a client path.
func wirePath(r *http.Request, fallback string) string {
	if path := r.URL.Path; path != "" && path != "/" {
		return path
	}
	return fallback
}

// postUpstreamPath posts body to the request's own upstream origin at path,
// preserving the client query string (Google encodes stream and model options
// there).
func (s *Server) postUpstreamPath(r *http.Request, body []byte, path string) (*http.Response, error) {
	return s.postUpstreamPathQuery(r, body, path, r.URL.RawQuery)
}

// postUpstreamPathQuery is postUpstreamPath with an explicit query string, for
// lanes that must rewrite wire options (Gemini's alt=sse) upstream.
func (s *Server) postUpstreamPathQuery(r *http.Request, body []byte, path, rawQuery string) (*http.Response, error) {
	target, err := s.upstreamURLForPathQuery(r, path, rawQuery)
	if err != nil {
		return nil, err
	}
	if s.upstreamHealth != nil {
		if err := s.upstreamHealth.blockReason(target.Host); err != nil {
			return nil, err
		}
	}
	reader, outbound := beginOutbound(r, body)
	upstreamReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), reader)
	if err != nil {
		return nil, err
	}
	upstreamReq.ContentLength = int64(len(body))
	copyRequestHeaders(upstreamReq.Header, r.Header)
	if upstreamReq.Header.Get("Content-Type") == "" {
		upstreamReq.Header.Set("Content-Type", "application/json")
	}
	s.dumpUpstream(r, upstreamReq, body)
	outbound.BeforeSend()
	resp, err := s.client.Do(upstreamReq)
	outbound.AfterSend(len(body))
	if s.upstreamHealth != nil {
		if err != nil {
			s.upstreamHealth.recordFailure(target.Host, err, err.Error())
		} else {
			s.upstreamHealth.recordSuccess(target.Host)
		}
	}
	return resp, err
}

// dumpUpstream writes one outbound HTTP request (request line, headers and
// body) for the scope named by BILI_DUMP_SCOPE. It is off unless both
// BILI_DUMP_SCOPE and BILI_DUMP_FILE are set, and captures the first matching
// request only, so the file is one faithful packet.
func (s *Server) dumpUpstream(r *http.Request, outbound *http.Request, body []byte) {
	if s.dumpPath == "" || s.dumpScope == "" || r == nil || outbound == nil {
		return
	}
	if strings.TrimSpace(r.Header.Get("x-bili-plugin-conversation")) != s.dumpScope {
		return
	}
	s.dumpMu.Lock()
	defer s.dumpMu.Unlock()
	if s.dumped {
		return
	}
	file, err := os.OpenFile(s.dumpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		s.logf("[dump] open %s: %v", s.dumpPath, err)
		return
	}
	defer func() { _ = file.Close() }()
	fmt.Fprintf(file, "%s %s HTTP/1.1\n", outbound.Method, outbound.URL.RequestURI())
	fmt.Fprintf(file, "Host: %s\n", outbound.URL.Host)
	_ = outbound.Header.Write(file)
	fmt.Fprintf(file, "Content-Length: %d\n\n", len(body))
	_, _ = file.Write(body)
	s.dumped = true
	s.logf("[dump] wrote %s (%d body bytes)", s.dumpPath, len(body))
}

// upstreamURLForPathQuery needs the origin the client named in its /bili/
// envelope. There is no configured fallback: a request without an embedded
// origin is a bug in the caller, not a route to some default provider.
func (s *Server) upstreamURLForPathQuery(r *http.Request, path, rawQuery string) (*url.URL, error) {
	base := upstreamBaseFromContext(r.Context())
	if base == nil {
		return nil, errors.New("no upstream base: bili requires the /bili/<absolute-url> envelope")
	}
	target := *base
	target.Path = strings.TrimSuffix(target.Path, "/") + path
	target.RawQuery = rawQuery
	target.Fragment = ""
	return &target, nil
}

func relayBytes(w http.ResponseWriter, status int, header http.Header, body []byte) {
	copyResponseHeaders(w.Header(), header)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func copyRequestHeaders(dst, src http.Header) {
	hop := hopHeaderSet(src)
	for name, values := range src {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if hop[canonical] {
			continue
		}
		switch canonical {
		case "Host", "Content-Length", "Accept-Encoding":
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	hop := hopHeaderSet(src)
	for name, values := range src {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if hop[canonical] || canonical == "Content-Length" {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func hopHeaderSet(header http.Header) map[string]bool {
	set := map[string]bool{
		"Connection":          true,
		"Proxy-Connection":    true,
		"Keep-Alive":          true,
		"Proxy-Authenticate":  true,
		"Proxy-Authorization": true,
		"Te":                  true,
		"Trailer":             true,
		"Transfer-Encoding":   true,
		"Upgrade":             true,
	}
	for _, value := range header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" {
				set[textproto.CanonicalMIMEHeaderKey(token)] = true
			}
		}
	}
	return set
}
