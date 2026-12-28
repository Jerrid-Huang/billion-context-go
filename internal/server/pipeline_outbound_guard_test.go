package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/session"
)

type guardLane struct {
	s          *Server
	mu         sync.Mutex
	postCalls  int
	postBodies []string
}

func (l *guardLane) name() string  { return "openai" }
func (l *guardLane) Streams() bool { return false }
func (l *guardLane) Stream(http.ResponseWriter, *http.Request, *preparedTurn) {
}
func (l *guardLane) Render(turn *preparedTurn) (*preparedTurn, error) {
	return l.s.pipelineRender(turn)
}
func (l *guardLane) Body(turn *preparedTurn) ([]byte, error) {
	if turn != nil && turn.Pipeline != nil && len(turn.Pipeline.View.Blocks) > 0 {
		return []byte(`{"small":true}`), nil
	}
	return bytes.Repeat([]byte("x"), pipelineMaxOutboundBytes+1), nil
}
func (l *guardLane) Release([]byte) {}
func (l *guardLane) Post(_ *http.Request, body []byte) (*http.Response, error) {
	l.mu.Lock()
	l.postCalls++
	l.postBodies = append(l.postBodies, string(body))
	l.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
	}, nil
}
func (l *guardLane) Decode([]byte, func(string) bool) (laneRound, error) {
	return laneRound{}, nil
}
func (l *guardLane) Strip(body []byte, _ func(string) bool) []byte { return body }
func (l *guardLane) Limit(*preparedTurn) ([]byte, error) {
	return []byte(`{}`), nil
}
func (l *guardLane) Relay(w http.ResponseWriter, status int, _ http.Header, body []byte) {
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func guardTestTransport(probes *atomic.Int32) *emergencyFullTransport {
	transport := &emergencyFullTransport{}
	transport.handler = func(_ int, _ *http.Request, body string) (int, string) {
		if !emergencyFullIsProbe(body) {
			return http.StatusInternalServerError, `{"error":{"message":"unexpected normal upstream request"}}`
		}
		n := probes.Add(1)
		if strings.Contains(body, "last-user-five") {
			return http.StatusOK, emergencyFullAnswer("NONE")
		}
		if n == 1 {
			return http.StatusOK, emergencyFullAnswer("m0\u2013m1 topic\nsummary text")
		}
		return http.StatusOK, emergencyFullAnswer("NONE")
	}
	return transport
}

func guardTestTurn(t *testing.T, s *Server) *preparedTurn {
	t.Helper()
	body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"middle"},{"role":"assistant","content":"answer"},{"role":"user","content":"last-user-five"}]}`)
	req, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	sess := session.New(req, s.pipelineStore, s.pipelineRematch, s.staticSystem)
	if err := sess.Match(); err != nil {
		t.Fatal(err)
	}
	turn := &preparedTurn{Scope: "conv-outbound-guard", Lane: "openai", Protocol: "openai", Pipeline: sess}
	if _, err := s.pipelineRender(turn); err != nil {
		t.Fatal(err)
	}
	return turn
}

func guardTestRequest(t *testing.T) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader(`{"model":"test-model","messages":[]}`))
	return req.WithContext(WithUpstreamBase(req.Context(), &url.URL{Scheme: "https", Host: "upstream.test"}))
}

func TestPipelineOutboundLimitSyncFoldBeforePost(t *testing.T) {
	var probes atomic.Int32
	transport := guardTestTransport(&probes)
	no := false
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turn := guardTestTurn(t, s)
	lane := &guardLane{s: s}
	w := httptest.NewRecorder()
	s.serveTurnLoop(w, guardTestRequest(t), lane, turn)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if lane.postCalls != 1 {
		t.Fatalf("post calls=%d want 1; bodies=%d", lane.postCalls, len(lane.postBodies))
	}
	if len(lane.postBodies[0]) > 1<<20 {
		t.Fatalf("oversized body was posted (%d bytes)", len(lane.postBodies[0]))
	}
	if len(s.pipelineStore.Snapshot()) == 0 {
		t.Fatal("sync guard did not commit a compression block")
	}
	if transport.count() == 0 {
		t.Fatal("sync emergency compression never probed upstream")
	}
	turn.Pipeline.Cleanup()
}

func TestPipelineOutboundLimitAsyncReturnsBeingCompressed(t *testing.T) {
	var probes atomic.Int32
	transport := guardTestTransport(&probes)
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turn := guardTestTurn(t, s)
	lane := &guardLane{s: s}
	w := httptest.NewRecorder()
	s.serveTurnLoop(w, guardTestRequest(t), lane, turn)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if lane.postCalls != 0 {
		t.Fatalf("oversized body reached lane.Post %d times", lane.postCalls)
	}
	emergencyFullWaitJobs(t, s, 0)
	if len(s.pipelineStore.Snapshot()) == 0 {
		t.Fatal("async guard job did not commit a compression block")
	}
	turn.Pipeline.Cleanup()
}

func TestPipelineOutboundLimitBoundaryAndBudget(t *testing.T) {
	if pipelineOutboundTooLarge(pipelineMaxOutboundBytes) {
		t.Fatal("exactly 8 MiB must still be allowed")
	}
	if !pipelineOutboundTooLarge(pipelineMaxOutboundBytes + 1) {
		t.Fatal("8 MiB + 1 must enter emergency compression")
	}
	if got := pipelineEmergencyCapChars(100 << 20); got != pipelineMaxOutboundBytes {
		t.Fatalf("capped failed chars=%d want %d", got, pipelineMaxOutboundBytes)
	}
	if got := pipelineEmergencyInitialBudget(100 << 20); got != 4<<20 {
		t.Fatalf("initial budget=%d want %d", got, 4<<20)
	}
}
