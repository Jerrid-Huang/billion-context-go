package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	newopenai "billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/rawjson"
	"billioncontext/internal/pipeline/session"
)

const emergencyFullOverflowBody = `{"error":{"message":"context_length_exceeded: maximum context length is 128000 tokens"}}`

const emergencyFullFinalOpenAI = `{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`

type emergencyFullRecord struct {
	path   string
	header http.Header
	body   string
}

type emergencyFullTransport struct {
	mu      sync.Mutex
	records []emergencyFullRecord
	handler func(index int, req *http.Request, body string) (int, string)
}

func (f *emergencyFullTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	f.mu.Lock()
	index := len(f.records)
	f.records = append(f.records, emergencyFullRecord{path: req.URL.Path, header: req.Header.Clone(), body: string(body)})
	f.mu.Unlock()
	status, respBody := http.StatusOK, ""
	if f.handler != nil {
		status, respBody = f.handler(index, req, string(body))
	}
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

func (f *emergencyFullTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.records)
}

func (f *emergencyFullTransport) snapshot() []emergencyFullRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]emergencyFullRecord, len(f.records))
	copy(out, f.records)
	return out
}

func emergencyFullAnswer(content string) string {
	encoded, _ := json.Marshal(content)
	return fmt.Sprintf(`{"id":"chatcmpl-probe","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}]}`, encoded)
}

func emergencyFullNewServer(t *testing.T, transport http.RoundTripper) *Server {
	t.Helper()
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func emergencyFullPost(t *testing.T, s *Server, path, body string, headers map[string]string) *httptest.ResponseRecorder {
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

func emergencyFullWaitJobs(t *testing.T, s *Server, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.pipelineEmergencyJobs.snapshot()) == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("emergency jobs=%d want %d", len(s.pipelineEmergencyJobs.snapshot()), want)
}

func emergencyFullHashes(t *testing.T, body string) [][32]byte {
	t.Helper()
	req, err := newopenai.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	hunits := req.Hunits()
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	return hashes
}

func emergencyFullIsProbe(body string) bool {
	return strings.Contains(body, "Compression-only pass")
}

func TestEmergencyFullAdaptiveTriggerCommitAndRetry(t *testing.T) {
	const conv = "conv-emergency-full"
	const lastUser = "last-user-marker-XYZ"
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"` + lastUser + `"}]}`
	transport := &emergencyFullTransport{}
	transport.handler = func(index int, req *http.Request, body string) (int, string) {
		if emergencyFullIsProbe(body) {
			if strings.Contains(body, lastUser) {
				// Full-context probe: the whole compressed view is accepted.
				return http.StatusOK, emergencyFullAnswer("NONE")
			}
			if strings.Contains(body, "[Compressed conversation section]") {
				// The first range is already folded; do not fold it again.
				return http.StatusOK, emergencyFullAnswer("NONE")
			}
			return http.StatusOK, emergencyFullAnswer("m0\u2013m1 topic\nsummary text")
		}
		if index == 0 {
			return http.StatusBadRequest, emergencyFullOverflowBody
		}
		return http.StatusOK, emergencyFullFinalOpenAI
	}
	s := emergencyFullNewServer(t, transport)
	headers := map[string]string{"Authorization": "Bearer emergency-token", "x-bili-plugin-conversation": conv}
	w := emergencyFullPost(t, s, "/v1/chat/completions", requestBody, headers)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("trigger status=%d body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After=%q want 30", got)
	}
	if got := w.Header().Get("X-Bili-Emergency"); got != "compression" {
		t.Fatalf("X-Bili-Emergency=%q want compression", got)
	}
	emergencyFullWaitJobs(t, s, 0)
	blocks := s.pipelineStore.Snapshot()
	if len(blocks) != 1 || blocks[0].Summary != "summary text" {
		t.Fatalf("emergency blocks=%+v want one summary block", blocks)
	}
	if len(blocks[0].Units) != 1 {
		t.Fatalf("block units=%d want 1 (range m0\u2013m1)", len(blocks[0].Units))
	}
	hashes := emergencyFullHashes(t, requestBody)
	if s.pipelineEmergency.Check(hashes) {
		t.Fatal("emergency markers were not cleared after job completion")
	}
	if len(s.emergencyJobs()) != 0 {
		t.Fatalf("emergencyJobs=%v want empty", s.emergencyJobs())
	}
	records := transport.snapshot()
	if len(records) < 3 {
		t.Fatalf("upstream requests=%d want trigger plus window and full probes", len(records))
	}
	var sawWindow, sawFull bool
	for i := 1; i < len(records); i++ {
		if !emergencyFullIsProbe(records[i].body) {
			t.Fatalf("request %d before retry is not a probe: %s", i, records[i].body)
		}
		if records[i].path != "/v1/chat/completions" {
			t.Fatalf("probe %d path=%q want original path", i, records[i].path)
		}
		if got := records[i].header.Get("Authorization"); got != "Bearer emergency-token" {
			t.Fatalf("probe %d Authorization=%q want original header", i, got)
		}
		if got := records[i].header.Get("x-bili-plugin-conversation"); got != conv {
			t.Fatalf("probe %d conversation=%q want %q", i, got, conv)
		}
		var parsed map[string]json.RawMessage
		if err := json.Unmarshal([]byte(records[i].body), &parsed); err != nil {
			t.Fatalf("probe %d body invalid JSON: %v", i, err)
		}
		for _, removed := range []string{"tools", "tool_choice", "parallel_tool_calls", "stream_options"} {
			if _, ok := parsed[removed]; ok {
				t.Fatalf("probe %d kept field %s: %s", i, removed, records[i].body)
			}
		}
		if string(parsed["stream"]) != "false" {
			t.Fatalf("probe %d stream=%s want false", i, parsed["stream"])
		}
		if string(parsed["n"]) != "1" {
			t.Fatalf("probe %d n=%s want 1", i, parsed["n"])
		}
		if _, ok := parsed["max_completion_tokens"]; ok {
			t.Fatalf("probe %d added max_completion_tokens: %s", i, records[i].body)
		}
		if _, ok := parsed["max_tokens"]; ok {
			t.Fatalf("probe %d added max_tokens: %s", i, records[i].body)
		}
		if strings.Contains(records[i].body, lastUser) {
			sawFull = true
		} else {
			sawWindow = true
		}
	}
	if !sawWindow || !sawFull {
		t.Fatalf("sawWindow=%v sawFull=%v want both window and full probes", sawWindow, sawFull)
	}
	beforeRetry := len(records)
	w = emergencyFullPost(t, s, "/v1/chat/completions", requestBody, headers)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", w.Code, w.Body.String())
	}
	records = transport.snapshot()
	if len(records) != beforeRetry+1 {
		t.Fatalf("upstream requests=%d want %d after retry", len(records), beforeRetry+1)
	}
	retryRecord := records[len(records)-1]
	if emergencyFullIsProbe(retryRecord.body) {
		t.Fatalf("retry was sent as a probe: %s", retryRecord.body)
	}
	if !strings.Contains(retryRecord.body, "[Compressed conversation section]") || !strings.Contains(retryRecord.body, "summary text") {
		t.Fatalf("retry outbound body lacks committed summary: %s", retryRecord.body)
	}
}

func TestEmergencyFullBlockedJobBusyRetryAndAdminJobs(t *testing.T) {
	const conv = "conv-emergency-busy"
	const lastUser = "last-user-marker-BUSY"
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"` + lastUser + `"}]}`
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseJob()
	var triggered atomic.Bool
	transport := &emergencyFullTransport{}
	transport.handler = func(index int, req *http.Request, body string) (int, string) {
		if emergencyFullIsProbe(body) {
			if index == 1 {
				close(started)
				<-release
			}
			return http.StatusOK, emergencyFullAnswer("NONE")
		}
		if !triggered.Swap(true) {
			return http.StatusBadRequest, emergencyFullOverflowBody
		}
		return http.StatusOK, emergencyFullFinalOpenAI
	}
	s := emergencyFullNewServer(t, transport)
	headers := map[string]string{"x-bili-plugin-conversation": conv}
	w := emergencyFullPost(t, s, "/v1/chat/completions", requestBody, headers)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("trigger status=%d body=%s", w.Code, w.Body.String())
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("emergency probe never started")
	}
	jobs := s.emergencyJobs()
	if len(jobs) != 1 || jobs[0]["scope"] != conv {
		t.Fatalf("emergencyJobs=%v want one job for %s", jobs, conv)
	}
	if _, ok := jobs[0]["key"]; !ok {
		t.Fatalf("emergency job lacks key: %v", jobs[0])
	}
	if age, ok := jobs[0]["ageSeconds"].(int); !ok || age < 0 {
		t.Fatalf("emergency job lacks ageSeconds: %v", jobs[0])
	}
	if inflight, ok := jobs[0]["inflight"].(int); !ok || inflight < 1 {
		t.Fatalf("emergency job lacks inflight probe: %v", jobs[0])
	}
	statsReq := httptest.NewRequest(http.MethodGet, "http://example.com/__bili/stats", nil)
	statsRec := httptest.NewRecorder()
	s.ServeManagement(statsRec, statsReq)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("stats status=%d body=%s", statsRec.Code, statsRec.Body.String())
	}
	var statsPayload struct {
		Emergency []map[string]any `json:"emergency"`
	}
	if err := json.Unmarshal(statsRec.Body.Bytes(), &statsPayload); err != nil {
		t.Fatal(err)
	}
	if len(statsPayload.Emergency) != 1 || statsPayload.Emergency[0]["scope"] != conv {
		t.Fatalf("stats emergency=%v want one job for %s", statsPayload.Emergency, conv)
	}
	if _, ok := statsPayload.Emergency[0]["ageSeconds"]; !ok {
		t.Fatalf("stats emergency job lacks ageSeconds: %v", statsPayload.Emergency[0])
	}
	if _, ok := statsPayload.Emergency[0]["inflight"]; !ok {
		t.Fatalf("stats emergency job lacks inflight: %v", statsPayload.Emergency[0])
	}
	hashes := emergencyFullHashes(t, requestBody)
	if !s.pipelineEmergency.Check(hashes) {
		t.Fatal("markers not set while job is running")
	}
	before := transport.count()
	retry := emergencyFullPost(t, s, "/v1/chat/completions", requestBody, headers)
	if retry.Code != http.StatusServiceUnavailable || !strings.Contains(retry.Body.String(), "beingCompressed") {
		t.Fatalf("busy retry status=%d body=%s", retry.Code, retry.Body.String())
	}
	if got := retry.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("busy Retry-After=%q want 30", got)
	}
	if got := retry.Header().Get("X-Bili-Emergency"); got != "compression" {
		t.Fatalf("busy X-Bili-Emergency=%q want compression", got)
	}
	if after := transport.count(); after != before {
		t.Fatalf("busy retry reached upstream: requests %d -> %d", before, after)
	}
	if len(s.pipelineEmergencyJobs.snapshot()) != 1 {
		t.Fatalf("busy retry started a duplicate job: %d", len(s.pipelineEmergencyJobs.snapshot()))
	}
	releaseJob()
	emergencyFullWaitJobs(t, s, 0)
	if s.pipelineEmergency.Check(hashes) {
		t.Fatal("markers not cleared after blocked job finished")
	}
	if len(s.emergencyJobs()) != 0 {
		t.Fatalf("emergencyJobs=%v want empty after finish", s.emergencyJobs())
	}
}

func TestEmergencyFull429AndNonOverflowDoNotTrigger(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "429 long keyword", status: http.StatusTooManyRequests, body: `{"error":{"message":"prompt is too long: 200000 tokens"}}`},
		{name: "400 plain failure", status: http.StatusBadRequest, body: `{"error":{"message":"upstream unavailable"}}`},
		{name: "400 rate limit", status: http.StatusBadRequest, body: `{"error":{"message":"rate limit exceeded: too many tokens per minute"}}`},
	}
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &emergencyFullTransport{}
			transport.handler = func(index int, req *http.Request, body string) (int, string) {
				return tc.status, tc.body
			}
			s := emergencyFullNewServer(t, transport)
			w := emergencyFullPost(t, s, "/v1/chat/completions", requestBody, nil)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.status, w.Body.String())
			}
			if transport.count() != 1 {
				t.Fatalf("upstream requests=%d want 1", transport.count())
			}
			if len(s.pipelineEmergencyJobs.snapshot()) != 0 {
				t.Fatalf("non-overflow started emergency jobs: %v", s.emergencyJobs())
			}
			if len(s.pipelineStore.Snapshot()) != 0 {
				t.Fatalf("non-overflow created blocks: %d", len(s.pipelineStore.Snapshot()))
			}
			hashes := emergencyFullHashes(t, requestBody)
			if s.pipelineEmergency.Check(hashes) {
				t.Fatal("non-overflow set emergency markers")
			}
		})
	}
}

func TestEmergencyFullFailurePathClearsMarkersAndJob(t *testing.T) {
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	var triggered atomic.Bool
	transport := &emergencyFullTransport{}
	transport.handler = func(index int, req *http.Request, body string) (int, string) {
		if emergencyFullIsProbe(body) {
			// A range header without a summary is a parse error and counts as an
			// ordinary probe failure.
			return http.StatusOK, emergencyFullAnswer("m0")
		}
		if !triggered.Swap(true) {
			return http.StatusBadRequest, emergencyFullOverflowBody
		}
		return http.StatusOK, emergencyFullFinalOpenAI
	}
	s := emergencyFullNewServer(t, transport)
	w := emergencyFullPost(t, s, "/v1/chat/completions", requestBody, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("trigger status=%d body=%s", w.Code, w.Body.String())
	}
	emergencyFullWaitJobs(t, s, 0)
	hashes := emergencyFullHashes(t, requestBody)
	if s.pipelineEmergency.Check(hashes) {
		t.Fatal("markers not cleared after failed job")
	}
	if len(s.pipelineStore.Snapshot()) != 0 {
		t.Fatalf("failed job committed blocks: %d", len(s.pipelineStore.Snapshot()))
	}
	transport.mu.Lock()
	records := append([]emergencyFullRecord(nil), transport.records...)
	transport.mu.Unlock()
	probes := 0
	for _, record := range records {
		if emergencyFullIsProbe(record.body) {
			probes++
		}
	}
	if probes < overflowFailureLimit {
		t.Fatalf("failed job probes=%d want at least %d", probes, overflowFailureLimit)
	}
}

type emergencyFullPanicProtocol struct{}

func (emergencyFullPanicProtocol) Hunits() []pipeline.Hunit            { panic("boom panic protocol") }
func (emergencyFullPanicProtocol) Tail() []pipeline.CoreMessage        { return nil }
func (emergencyFullPanicProtocol) SystemParts() []pipeline.ContentPart { return nil }
func (emergencyFullPanicProtocol) SystemRole() string                  { return "" }
func (emergencyFullPanicProtocol) Fields() []rawjson.Field             { return nil }
func (emergencyFullPanicProtocol) Render([]protocol.RenderMessage, []protocol.RenderMessage, string) ([]byte, error) {
	panic("boom panic protocol")
}

func TestEmergencyFullPanicPathClearsMarkersAndJob(t *testing.T) {
	var logMu sync.Mutex
	var logs []string
	s, err := New(Options{Logf: func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	hashes := [][32]byte{{1}}
	token := s.pipelineEmergency.Mark(hashes)
	job := &pipelineEmergencyJob{scope: "conv-emergency-panic", key: "conv-emergency-panic", started: time.Now(), token: token}
	s.pipelineEmergencyJobs.add(job)
	turn := &preparedTurn{
		Scope:    "conv-emergency-panic",
		Lane:     "openai",
		Protocol: "openai",
		Pipeline: session.New(emergencyFullPanicProtocol{}, s.pipelineStore, s.pipelineRematch, s.staticSystem),
	}
	req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader("{}"))
	s.runPipelineEmergency(context.Background(), req, turn, job, 4096)
	if s.pipelineEmergency.Check(hashes) {
		t.Fatal("markers not cleared after panic")
	}
	if len(s.pipelineEmergencyJobs.snapshot()) != 0 {
		t.Fatalf("panic left emergency jobs: %v", s.emergencyJobs())
	}
	logMu.Lock()
	defer logMu.Unlock()
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "panic: boom panic protocol") {
		t.Fatalf("panic was not logged: %s", joined)
	}
}

func TestEmergencyFullCancelPathClearsMarkersAndJob(t *testing.T) {
	const requestBody = `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	started := make(chan struct{})
	var startedOnce sync.Once
	transport := &emergencyFullTransport{}
	transport.handler = func(index int, req *http.Request, body string) (int, string) {
		return http.StatusOK, emergencyFullFinalOpenAI
	}
	blocking := &emergencyFullBlockingTransport{base: transport, started: started, startedOnce: &startedOnce}
	s := emergencyFullNewServer(t, blocking)
	parsed, err := newopenai.Parse([]byte(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	hashReq, err := newopenai.Parse([]byte(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	hunits := hashReq.Hunits()
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	token := s.pipelineEmergency.Mark(hashes)
	job := &pipelineEmergencyJob{scope: "conv-emergency-cancel", key: "conv-emergency-cancel", started: time.Now(), token: token}
	s.pipelineEmergencyJobs.add(job)
	turn := &preparedTurn{
		Scope:    "conv-emergency-cancel",
		Lane:     "openai",
		Protocol: "openai",
		Pipeline: session.New(parsed, s.pipelineStore, s.pipelineRematch, s.staticSystem),
	}
	base := WithUpstreamBase(context.Background(), &url.URL{Scheme: "https", Host: "upstream.test"})
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader(requestBody)).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		s.runPipelineEmergency(ctx, req, turn, job, 4096)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("cancel test probe never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled emergency job did not return")
	}
	if s.pipelineEmergency.Check(hashes) {
		t.Fatal("markers not cleared after cancel")
	}
	if len(s.pipelineEmergencyJobs.snapshot()) != 0 {
		t.Fatalf("cancel left emergency jobs: %v", s.emergencyJobs())
	}
}

type emergencyFullBlockingTransport struct {
	base        *emergencyFullTransport
	started     chan struct{}
	startedOnce *sync.Once
}

func (b *emergencyFullBlockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _ = io.ReadAll(req.Body)
	b.startedOnce.Do(func() { close(b.started) })
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestEmergencyFullRewriteProbeBodyPerProtocol(t *testing.T) {
	cases := []struct {
		name       string
		protocol   string
		body       string
		removed    []string
		checkValue map[string]string
	}{
		{
			name:       "openai",
			protocol:   "openai",
			body:       `{"model":"m","messages":[],"stream":true,"tools":[{"type":"function"}],"tool_choice":"auto","reasoning_effort":"max","max_tokens":123}`,
			removed:    []string{"tools", "tool_choice", "stream_options", "parallel_tool_calls", "max_tokens"},
			checkValue: map[string]string{"stream": "false", "n": "1", "reasoning_effort": "max"},
		},
		{
			name:       "anthropic",
			protocol:   "anthropic",
			body:       `{"model":"m","messages":[],"stream":true,"tools":[],"tool_choice":{"type":"auto"},"thinking":{"type":"enabled"},"max_tokens":12}`,
			removed:    []string{"tools", "tool_choice"},
			checkValue: map[string]string{"stream": "false", "max_tokens": "12", "thinking": `{"type":"enabled"}`},
		},
		{
			name:       "google",
			protocol:   "google",
			body:       `{"contents":[],"generationConfig":{"temperature":0.2,"maxOutputTokens":10,"thinkingConfig":{"thinkingBudget":100}},"tools":[],"cachedContent":"cached","stream":true}`,
			removed:    []string{"tools", "cachedContent", "stream", "streamOptions", "toolConfig"},
			checkValue: map[string]string{"generationConfig": ""},
		},
		{
			name:       "responses",
			protocol:   "responses",
			body:       `{"model":"m","input":[],"stream":true,"tools":[],"instructions":"x","reasoning":{"effort":"max"},"max_tokens":1,"max_output_tokens":5,"tool_choice":"auto","max_tool_calls":3}`,
			removed:    []string{"tools", "instructions", "tool_choice", "max_tool_calls", "parallel_tool_calls", "stream_options", "max_tokens", "max_output_tokens"},
			checkValue: map[string]string{"stream": "false", "reasoning": `{"effort":"max"}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := rewritePipelineProbeBody([]byte(tc.body), tc.protocol)
			if err != nil {
				t.Fatal(err)
			}
			var parsed map[string]json.RawMessage
			if err := json.Unmarshal(out, &parsed); err != nil {
				t.Fatalf("probe body invalid JSON: %v: %s", err, out)
			}
			for _, key := range tc.removed {
				if _, ok := parsed[key]; ok {
					t.Fatalf("probe kept %s: %s", key, out)
				}
			}
			for key, want := range tc.checkValue {
				if want == "" {
					continue
				}
				if got := strings.TrimSpace(string(parsed[key])); got != want && got != "\""+want+"\"" {
					t.Fatalf("%s=%s want %s: %s", key, got, want, out)
				}
			}
			if tc.protocol == "google" {
				var generation map[string]json.RawMessage
				if err := json.Unmarshal(parsed["generationConfig"], &generation); err != nil {
					t.Fatalf("generationConfig invalid: %v: %s", err, out)
				}
				if _, ok := generation["maxOutputTokens"]; ok {
					t.Fatalf("generationConfig kept maxOutputTokens: %s", out)
				}
				if strings.TrimSpace(string(generation["candidateCount"])) != "1" {
					t.Fatalf("generationConfig candidateCount missing: %s", out)
				}
				if strings.TrimSpace(string(generation["thinkingConfig"])) != `{"thinkingBudget":100}` {
					t.Fatalf("generationConfig lost thinkingConfig: %s", out)
				}
				if strings.TrimSpace(string(generation["temperature"])) != "0.2" {
					t.Fatalf("generationConfig lost temperature: %s", out)
				}
			}
		})
	}
}

func TestEmergencyFullParseAnswer(t *testing.T) {
	answer, err := parsePipelineOverflowAnswer("m0\u2013m1 topic\nsummary text")
	if err != nil {
		t.Fatal(err)
	}
	if len(answer.ranges) != 1 || answer.ranges[0].StartRef != "m0" || answer.ranges[0].EndRef != "m1" {
		t.Fatalf("ranges=%+v want m0\u2013m1", answer.ranges)
	}
	if answer.ranges[0].Summary != "summary text" {
		t.Fatalf("summary=%q want summary text", answer.ranges[0].Summary)
	}
	answer, err = parsePipelineOverflowAnswer("NONE")
	if err != nil || len(answer.ranges) != 0 {
		t.Fatalf("NONE parsed ranges=%+v err=%v", answer.ranges, err)
	}
	answer, err = parsePipelineOverflowAnswer("prose without refs")
	if err != nil || len(answer.ranges) != 0 {
		t.Fatalf("prose parsed ranges=%+v err=%v", answer.ranges, err)
	}
	if _, err := parsePipelineOverflowAnswer("m0"); err == nil {
		t.Fatal("range without summary must be a parse error")
	}
	if strings.Contains(pipelineOverflowInstruction, "NEXT") {
		t.Fatal("compression instruction still advertises the removed NEXT cursor")
	}
}
