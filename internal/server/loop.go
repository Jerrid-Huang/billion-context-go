package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"time"

	"billioncontext/internal/wire/anthropic"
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

type toolResult struct {
	id      string
	text    string
	isError bool
	image   *toolImage
}

type usageInfo struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func remapCacheControls(turn *preparedTurn, cacheControls map[string]jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	if turn == nil || len(cacheControls) == 0 {
		return cacheControls
	}
	out := make(map[string]jsonkit.RawMessage, len(cacheControls)+len(turn.Messages))
	for id, mark := range cacheControls {
		out[id] = mark
	}
	for _, message := range turn.Messages {
		hash := strings.LastIndexByte(message.ID, '#')
		if hash < 0 {
			continue
		}
		index, ok := indexFromInstanceID(message.ID[hash+1:])
		if !ok || index >= len(turn.Source) {
			continue
		}
		if mark, ok := cacheControls[turn.Source[index].ID]; ok {
			out[message.ID] = mark
		}
	}
	return out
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

func buildOutboundBody(raw map[string]jsonkit.RawMessage, system jsonkit.RawMessage, tools []jsonkit.RawMessage, messages []anthropic.AnthropicWireMessage) ([]byte, error) {
	return anthropic.EncodeRequestBody(raw, system, tools, messages, false)
}

func buildOutboundBodyStream(raw map[string]jsonkit.RawMessage, system jsonkit.RawMessage, tools []jsonkit.RawMessage, messages []anthropic.AnthropicWireMessage) ([]byte, error) {
	return anthropic.EncodeRequestBody(raw, system, tools, messages, true)
}

func assistantWireMessage(message upstreamMessage) anthropic.AnthropicWireMessage {
	blocks := make([]jsonkit.RawMessage, 0, len(message.Content))
	for _, raw := range message.Content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err != nil {
			continue
		}
		blocks = append(blocks, raw)
	}
	return rawWireMessage("assistant", blocks)
}

func toolResultWireMessage(results []toolResult) anthropic.AnthropicWireMessage {
	blocks := make([]jsonkit.RawMessage, 0, len(results))
	for _, result := range results {
		content := make([]any, 0, 2)
		content = append(content, map[string]any{"type": "text", "text": result.text})
		if result.image != nil {
			content = append(content, map[string]any{
				"type": "image",
				"source": map[string]string{
					"type":       "base64",
					"media_type": result.image.MediaType,
					"data":       result.image.Base64,
				},
			})
		}
		block := map[string]any{
			"type":        "tool_result",
			"tool_use_id": result.id,
			"content":     content,
		}
		if result.isError {
			block["is_error"] = true
		}
		raw, err := jsonkit.Marshal(block)
		if err != nil {
			continue
		}
		blocks = append(blocks, raw)
	}
	return rawWireMessage("user", blocks)
}

func userTextWireMessage(text string) anthropic.AnthropicWireMessage {
	raw, err := jsonkit.Marshal(map[string]any{
		"role":    "user",
		"content": []any{map[string]string{"type": "text", "text": text}},
	})
	if err != nil {
		return anthropic.AnthropicWireMessage{Role: "user"}
	}
	var message anthropic.AnthropicWireMessage
	if err := jsonkit.Unmarshal(raw, &message); err != nil {
		return anthropic.AnthropicWireMessage{Role: "user"}
	}
	return message
}

func rawWireMessage(role string, blocks []jsonkit.RawMessage) anthropic.AnthropicWireMessage {
	content, err := jsonkit.Marshal(blocks)
	if err != nil {
		return anthropic.AnthropicWireMessage{Role: role}
	}
	payload := append([]byte(`{"role":`), []byte(strconvQuote(role))...)
	payload = append(payload, []byte(`,"content":`)...)
	payload = append(payload, content...)
	payload = append(payload, '}')
	var message anthropic.AnthropicWireMessage
	if err := jsonkit.Unmarshal(payload, &message); err != nil {
		return anthropic.AnthropicWireMessage{Role: role}
	}
	return message
}

func strconvQuote(value string) string {
	encoded, err := jsonkit.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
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
	clock := &uploadClock{reader: bytes.NewReader(body)}
	upstreamReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), clock)
	if err != nil {
		return nil, err
	}
	upstreamReq.ContentLength = int64(len(body))
	copyRequestHeaders(upstreamReq.Header, r.Header)
	if upstreamReq.Header.Get("Content-Type") == "" {
		upstreamReq.Header.Set("Content-Type", "application/json")
	}
	s.dumpUpstream(r, upstreamReq, body)
	handoff := time.Now()
	resp, err := s.client.Do(upstreamReq)
	if timing := requestTimingOf(r); timing != nil {
		first := timing.round == 0
		timing.round++
		if first {
			timing.handoff = handoff.Sub(timing.start)
			timing.upload = time.Since(handoff)
			if finished := clock.finishedAt(); !finished.IsZero() {
				timing.upload = finished.Sub(handoff)
			}
			timing.headers = time.Since(timing.start)
			timing.bodyBytes = len(body)
		}
	}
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

func (s *Server) upstreamURL(r *http.Request) (*url.URL, error) {
	return s.upstreamURLForPath(r, wirePath(r, messagesPath))
}

func (s *Server) upstreamURLForPath(r *http.Request, path string) (*url.URL, error) {
	return s.upstreamURLForPathQuery(r, path, r.URL.RawQuery)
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

func (s *Server) forwardOriginal(w http.ResponseWriter, r *http.Request, body []byte) {
	s.forwardOriginalPath(w, r, body, wirePath(r, messagesPath))
}

// forwardOriginalPath is forwardOriginal for a specific upstream wire path.
func (s *Server) forwardOriginalPath(w http.ResponseWriter, r *http.Request, body []byte, path string) {
	resp, err := s.postUpstreamPath(r, body, path)
	if err != nil {
		s.logf("[server] forward original request: %v", err)
		s.writeUpstreamFailure(w, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr == io.EOF {
			return
		}
		if readErr != nil {
			return
		}
	}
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

func writeSSE(w http.ResponseWriter, message upstreamMessage) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Del("Content-Length")
	flusher, _ := w.(http.Flusher)
	w.WriteHeader(http.StatusOK)
	send := func(event string, payload any) {
		data, err := jsonkit.MarshalNoEscapeHTML(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		if flusher != nil {
			flusher.Flush()
		}
	}

	usage := parseUsage(message.Usage)
	send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            message.ID,
			"type":          "message",
			"role":          "assistant",
			"model":         message.Model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  usage.InputTokens,
				"output_tokens": 0,
			},
		},
	})

	for index, raw := range message.Content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err != nil {
			continue
		}
		switch block.Type {
		case "text":
			send("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         index,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			if block.Text != "" {
				send("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": index,
					"delta": map[string]any{"type": "text_delta", "text": block.Text},
				})
			}
		case "thinking":
			send("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         index,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			})
			if block.Thinking != "" {
				send("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": index,
					"delta": map[string]any{"type": "thinking_delta", "thinking": block.Thinking},
				})
			}
			if block.Signature != "" {
				send("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": index,
					"delta": map[string]any{"type": "signature_delta", "signature": block.Signature},
				})
			}
		case "tool_use":
			send("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": index,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    block.ID,
					"name":  block.Name,
					"input": map[string]any{},
				},
			})
			input := "{}"
			if len(block.Input) > 0 {
				input = string(block.Input)
			}
			send("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": input},
			})
		default:
			send("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         index,
				"content_block": jsonkit.RawMessage(raw),
			})
		}
		send("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": index,
		})
	}

	stopReason := message.StopReason
	if stopReason == "" {
		stopReason = "end_turn"
	}
	var stopSequence any
	if len(message.StopSequence) > 0 {
		_ = jsonkit.Unmarshal(message.StopSequence, &stopSequence)
	}
	send("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": stopSequence,
		},
		"usage": map[string]any{"output_tokens": usage.OutputTokens},
	})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func parseUsage(raw jsonkit.RawMessage) usageInfo {
	var usage usageInfo
	if len(raw) > 0 {
		_ = jsonkit.Unmarshal(raw, &usage)
	}
	return usage
}
