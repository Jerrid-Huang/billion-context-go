package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/session"
	"billioncontext/internal/storage"
)

type statusScriptTransport struct {
	mu       sync.Mutex
	rounds   int
	statuses []int
	bodies   []string
}

func (f *statusScriptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _ = io.ReadAll(req.Body)
	f.mu.Lock()
	index := f.rounds
	if index >= len(f.statuses) {
		index = len(f.statuses) - 1
	}
	status := f.statuses[index]
	respBody := f.bodies[index]
	f.rounds++
	f.mu.Unlock()
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

func TestPipelineEmergencyAsyncTriggerAndRetry(t *testing.T) {
	transport := &statusScriptTransport{
		statuses: []int{http.StatusBadRequest, http.StatusOK, http.StatusOK, http.StatusOK},
		bodies: []string{
			`{"error":{"message":"context_length_exceeded: maximum context length"}}`,
			`{"id":"chatcmpl-probe","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"m0\u2013m1 topic\nsummary text"},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-probe","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"NONE"},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`,
		},
	}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("trigger status=%d body=%s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.pipelineStore.Snapshot()) == 1 && len(s.pipelineEmergencyJobs.snapshot()) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(s.pipelineStore.Snapshot()) != 1 {
		t.Fatalf("emergency job did not persist a block: %d", len(s.pipelineStore.Snapshot()))
	}
	w = pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", w.Code, w.Body.String())
	}
	transport.mu.Lock()
	rounds := transport.rounds
	transport.mu.Unlock()
	if rounds != 4 {
		t.Fatalf("upstream rounds=%d want 4 (trigger + 2 probes + retry)", rounds)
	}
}

func TestPipelineRateLimitDoesNotTriggerEmergency(t *testing.T) {
	transport := &statusScriptTransport{
		statuses: []int{http.StatusTooManyRequests},
		bodies:   []string{`{"error":{"message":"rate limit exceeded"}}`},
	}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(s.pipelineStore.Snapshot()) != 0 {
		t.Fatal("rate limit created an emergency block")
	}
}

func TestPipelineSyncEmergencyFallbackWhenAsyncDisabled(t *testing.T) {
	no := false
	transport := &statusScriptTransport{
		statuses: []int{http.StatusBadRequest, http.StatusOK, http.StatusOK, http.StatusOK},
		bodies: []string{
			`{"error":{"message":"context_length_exceeded: maximum context length"}}`,
			`{"id":"chatcmpl-probe","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"m0\u2013m1 topic\nsummary text"},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-probe","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"NONE"},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`,
		},
	}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(s.pipelineStore.Snapshot()) != 1 {
		t.Fatalf("sync fallback blocks=%d want 1", len(s.pipelineStore.Snapshot()))
	}
	transport.mu.Lock()
	rounds := transport.rounds
	transport.mu.Unlock()
	if rounds != 4 {
		t.Fatalf("upstream rounds=%d want 4", rounds)
	}
}

func TestPipelineMixedACPAndClientToolDoesNotExecuteACP(t *testing.T) {
	resp := `{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"compress","arguments":"{\"content\":\"m0–m1 topic\\nsummary text\"}"}},{"id":"call2","type":"function","function":{"name":"client_tool","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	transport := &scriptTransport{responses: []string{resp}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(s.pipelineStore.Snapshot()) != 0 {
		t.Fatal("mixed tool round executed the ACP compress call")
	}
	if transport.rounds != 1 {
		t.Fatalf("rounds=%d want 1", transport.rounds)
	}
	if strings.Contains(w.Body.String(), `"compress"`) {
		t.Fatalf("proxy ACP tool leaked to the client: %s", w.Body.String())
	}
}

type flakyStatsStore struct {
	mu    sync.Mutex
	saves int

	failures int
}

func (f *flakyStatsStore) LoadStats(context.Context) (storage.Stats, error) {
	return storage.Stats{}, nil
}

func (f *flakyStatsStore) SaveStats(context.Context, storage.Stats) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	if f.saves <= f.failures {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestStatsShutdownDrainsDirtyAndRetries(t *testing.T) {
	store := &flakyStatsStore{failures: 1}
	s, err := New(Options{Logf: t.Logf, StatsStore: store})
	if err != nil {
		t.Fatal(err)
	}
	s.markStatsDirty()
	s.Close()
	store.mu.Lock()
	saves := store.saves
	store.mu.Unlock()
	if saves < 2 {
		t.Fatalf("stats saves=%d want at least 2 (initial failure + retry)", saves)
	}
}

func TestPipelineAppendixTextPreservesImages(t *testing.T) {
	sess := &session.Session{Appendix: []protocol.RenderMessage{{
		Role: "user",
		Type: pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{
			{Raw: []byte(`{"type":"text","text":"before"}`)},
			{Raw: []byte(`{"type":"image_url","image_url":{"url":"https://example.test/a.png"}}`)},
			{Raw: []byte(`{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}`)},
		},
	}}}
	text := pipelineAppendixText(sess, 0, 1000)
	if !strings.Contains(text, "before") {
		t.Fatalf("text part lost: %q", text)
	}
	if !strings.Contains(text, "https://example.test/a.png") || !strings.Contains(text, "data:image/png;base64") {
		t.Fatalf("image references silently dropped: %q", text)
	}
}
