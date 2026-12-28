package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"billioncontext/internal/pipeline/protocol"
)

type renderLimitLane struct{ *guardLane }

func (l *renderLimitLane) Body(*preparedTurn) ([]byte, error) {
	return nil, protocol.ErrOutboundTooLarge
}

func TestPipelineRenderLimitSentinelEntersEmergency(t *testing.T) {
	var probes atomic.Int32
	transport := guardTestTransport(&probes)
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	turn := guardTestTurn(t, s)
	lane := &renderLimitLane{guardLane: &guardLane{s: s}}
	w := httptest.NewRecorder()
	s.serveTurnLoop(w, guardTestRequest(t), lane, turn)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if lane.postCalls != 0 {
		t.Fatalf("over-limit render reached lane.Post %d times", lane.postCalls)
	}
	emergencyFullWaitJobs(t, s, 0)
	if len(s.pipelineStore.Snapshot()) == 0 {
		t.Fatal("over-limit render did not start emergency compression")
	}
	turn.Pipeline.Cleanup()
}
