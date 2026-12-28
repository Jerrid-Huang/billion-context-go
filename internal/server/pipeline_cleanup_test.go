package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	newopenai "billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/session"
)

var pluginTestHeaders = map[string]string{
	"x-bili-plugin":              "dsh",
	"x-bili-plugin-conversation": "conv-1",
}

func newAgentPipelineTestServer(t *testing.T, transport http.RoundTripper) *Server {
	t.Helper()
	no := false
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, AgentMode: true, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func pipelinePostWithHeaders(t *testing.T, s *Server, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://example.com"+path, strings.NewReader(body))
	req = req.WithContext(WithUpstreamBase(req.Context(), &url.URL{Scheme: "https", Host: "upstream.test"}))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func rematchMappingCounts(t *testing.T, manager *rematch.Manager) (int, int) {
	t.Helper()
	v := reflect.ValueOf(manager)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		t.Fatalf("rematch manager = %#v, want non-nil pointer", manager)
	}
	v = v.Elem()
	block := v.FieldByName("block")
	unit := v.FieldByName("unit")
	if !block.IsValid() || block.Kind() != reflect.Map || !unit.IsValid() || unit.Kind() != reflect.Map {
		t.Fatal("rematch manager internal maps changed shape; update test helper")
	}
	return block.Len(), unit.Len()
}

func assertNoRematchMappings(t *testing.T, s *Server) {
	t.Helper()
	blocks, units := rematchMappingCounts(t, s.pipelineRematch)
	if blocks != 0 || units != 0 {
		t.Fatalf("rematch mappings leaked: block keys=%d unit keys=%d", blocks, units)
	}
}

func assertHasRematchMappings(t *testing.T, s *Server) {
	t.Helper()
	blocks, units := rematchMappingCounts(t, s.pipelineRematch)
	if blocks == 0 && units == 0 {
		t.Fatal("expected rematch mappings after Match, got none")
	}
}

func retainedPipeline(t *testing.T, s *Server, scope string) *session.Session {
	t.Helper()
	s.retainedMu.Lock()
	defer s.retainedMu.Unlock()
	entry := s.retained[scope]
	if entry == nil || entry.pipeline == nil {
		t.Fatalf("no retained pipeline for scope %q", scope)
	}
	return entry.pipeline
}

func TestPipelineRetainedCleanupOnExpiryReplacementAndModeSwitch(t *testing.T) {
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	t.Run("expiry", func(t *testing.T) {
		transport := &scriptTransport{responses: []string{openAIToolResponse(t, "client_tool", map[string]any{})}}
		s := newAgentPipelineTestServer(t, transport)
		w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if s.retainedCount() != 1 {
			t.Fatalf("retained=%d want 1", s.retainedCount())
		}
		assertNoRematchMappings(t, s)
		p := retainedPipeline(t, s, "conv-1")
		if err := p.Match(); err != nil {
			t.Fatal(err)
		}
		assertHasRematchMappings(t, s)
		s.retainedMu.Lock()
		s.retained["conv-1"].expires = time.Now().Add(-time.Second)
		s.retainedMu.Unlock()
		if got := s.lookupRetained("conv-1"); got != nil {
			t.Fatal("expired retained turn was still returned")
		}
		if s.retainedCount() != 0 {
			t.Fatalf("retained=%d want 0 after expiry", s.retainedCount())
		}
		assertNoRematchMappings(t, s)
		s.pipelineRematch.Compress([][32]byte{p.Protocol.Hunits()[0].Hash}, nil)
		if p.Rematch() {
			t.Fatal("expired retained session still receives rematch notifications")
		}
	})
	t.Run("replacement", func(t *testing.T) {
		transport := &scriptTransport{responses: []string{
			openAIToolResponse(t, "client_tool", map[string]any{}),
			openAIToolResponse(t, "client_tool", map[string]any{}),
		}}
		s := newAgentPipelineTestServer(t, transport)
		if w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders); w.Code != http.StatusOK {
			t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
		}
		p1 := retainedPipeline(t, s, "conv-1")
		if err := p1.Match(); err != nil {
			t.Fatal(err)
		}
		assertHasRematchMappings(t, s)
		if w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders); w.Code != http.StatusOK {
			t.Fatalf("second status=%d body=%s", w.Code, w.Body.String())
		}
		p2 := retainedPipeline(t, s, "conv-1")
		if p2 == p1 {
			t.Fatal("replacement kept the previous retained session")
		}
		assertNoRematchMappings(t, s)
		s.pipelineRematch.Compress([][32]byte{p1.Protocol.Hunits()[0].Hash}, nil)
		if p1.Rematch() {
			t.Fatal("replaced retained session still receives rematch notifications")
		}
	})
	t.Run("mode switch", func(t *testing.T) {
		transport := &scriptTransport{responses: []string{openAIToolResponse(t, "client_tool", map[string]any{})}}
		s := newAgentPipelineTestServer(t, transport)
		if w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders); w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		p := retainedPipeline(t, s, "conv-1")
		if err := p.Match(); err != nil {
			t.Fatal(err)
		}
		assertHasRematchMappings(t, s)
		if err := s.setMode(modeProxy); err != nil {
			t.Fatal(err)
		}
		if s.retainedCount() != 0 {
			t.Fatalf("retained=%d want 0 after mode switch", s.retainedCount())
		}
		assertNoRematchMappings(t, s)
		s.pipelineRematch.Compress([][32]byte{p.Protocol.Hunits()[0].Hash}, nil)
		if p.Rematch() {
			t.Fatal("session retained across mode switch still receives rematch notifications")
		}
	})
}

func TestPipelinePluginToolCleansRetainedMappingsAfterEachCall(t *testing.T) {
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	transport := &scriptTransport{responses: []string{openAIToolResponse(t, "client_tool", map[string]any{})}}
	s := newAgentPipelineTestServer(t, transport)
	if w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders); w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	p := retainedPipeline(t, s, "conv-1")
	if err := p.Match(); err != nil {
		t.Fatal(err)
	}
	hash := p.Protocol.Hunits()[0].Hash
	s.pipelineRematch.Compress([][32]byte{hash}, nil)
	if !p.Rematch() {
		t.Fatal("sanity: mapped retained session did not receive rematch")
	}
	toolReq := httptest.NewRequest(http.MethodPost, "http://example.com/__bili/plugin/tool", strings.NewReader(`{"conversationId":"conv-1","tool":"delete","args":{"blockId":"b0"}}`))
	toolReq.Header.Set("Content-Type", "application/json")
	toolW := httptest.NewRecorder()
	s.ServeManagement(toolW, toolReq)
	if toolW.Code != http.StatusOK {
		t.Fatalf("plugin tool status=%d body=%s", toolW.Code, toolW.Body.String())
	}
	if p.Rematch() {
		t.Fatal("delete rematch check left the retained session flagged after Match")
	}
	assertNoRematchMappings(t, s)
	s.pipelineRematch.Compress([][32]byte{hash}, nil)
	if p.Rematch() {
		t.Fatal("plugin tool call left retained session mapped for rematch")
	}
}

func TestPipelineRematchCleanupOnEarlyExitAndStreamStop(t *testing.T) {
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	t.Run("early exit upstream error", func(t *testing.T) {
		transport := &pipelineStepTransport{steps: []pipelineStep{{err: errors.New("dial failed")}}}
		s := newAgentPipelineTestServer(t, transport)
		w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		assertNoRematchMappings(t, s)
		if s.retainedCount() != 0 {
			t.Fatalf("failed request retained %d views", s.retainedCount())
		}
	})
	t.Run("client disconnect", func(t *testing.T) {
		transport := &pipelineStepTransport{steps: []pipelineStep{{err: context.Canceled}}}
		s := newAgentPipelineTestServer(t, transport)
		req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader(requestBody))
		baseCtx := WithUpstreamBase(req.Context(), &url.URL{Scheme: "https", Host: "upstream.test"})
		ctx, cancel := context.WithCancel(baseCtx)
		cancel()
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		assertNoRematchMappings(t, s)
		if s.retainedCount() != 0 {
			t.Fatalf("disconnected request retained %d views", s.retainedCount())
		}
	})
	t.Run("stream stop", func(t *testing.T) {
		streamErr := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"boom\"}}\n\n"
		transport := &pipelineStepTransport{steps: []pipelineStep{{status: 200, contentType: "text/event-stream", body: streamErr}}}
		s := newAgentPipelineTestServer(t, transport)
		body := `{"model":"claude-test","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
		w := pipelinePostWithHeaders(t, s, "/v1/messages", body, pluginTestHeaders)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "overloaded_error") {
			t.Fatalf("upstream error event was not relayed: %s", w.Body.String())
		}
		assertNoRematchMappings(t, s)
		if s.retainedCount() != 0 {
			t.Fatalf("stopped stream retained %d views", s.retainedCount())
		}
	})
}

func TestPipelineEmergencyRejectSkipsMatchRetainAndMappings(t *testing.T) {
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	req, err := newopenai.Parse([]byte(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	hunits := req.Hunits()
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	transport := &scriptTransport{responses: []string{openAIFinalResponse}}
	s := newAgentPipelineTestServer(t, transport)
	marker := s.pipelineEmergency.Mark(hashes)
	defer s.pipelineEmergency.Clear(marker)
	w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", requestBody, pluginTestHeaders)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 0 {
		t.Fatalf("emergency-rejected request went upstream %d times", transport.rounds)
	}
	assertNoRematchMappings(t, s)
	if s.retainedCount() != 0 {
		t.Fatalf("emergency-rejected request retained %d views", s.retainedCount())
	}
}
