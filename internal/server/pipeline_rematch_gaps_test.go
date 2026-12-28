package server

import (
	"net/http"
	"strings"
	"testing"
)

func TestPipelineSearchContextLeavesRematchFalseAndLedgerUnchanged(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolResponse(t, "compress", map[string]any{"content": "m0\u2013m1 topic\nsummary text"}),
		openAIFinalResponse,
	}}
	s := newAgentPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", body, pluginTestHeaders)
	if w.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	result, outcome := pluginToolResult(t, s, `{"conversationId":"conv-1","tool":"compress","args":{"content":"m0\u2013m1 topic\nsummary text"}}`)
	if outcome != "committed" || !strings.Contains(result, "Compressed") {
		t.Fatalf("plugin compress outcome=%q result=%q", outcome, result)
	}
	if w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", body, pluginTestHeaders); w.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", w.Code, w.Body.String())
	}
	p := retainedPipeline(t, s, "conv-1")
	if p.Rematch() {
		t.Fatal("retained pipeline unexpectedly has rematch set before search_context")
	}
	if len(p.View.Blocks) != 1 || p.View.Blocks[0].Number != 0 {
		t.Fatalf("retained view blocks=%#v, want b0", p.View.Blocks)
	}
	before := s.pipelineStore.Snapshot()
	if len(before) != 1 {
		t.Fatalf("ledger before search_context has %d blocks, want 1", len(before))
	}
	result, outcome = pluginToolResult(t, s, `{"conversationId":"conv-1","tool":"search_context","args":{"query":"summary"}}`)
	if outcome != "committed" {
		t.Fatalf("plugin search_context outcome=%q result=%q", outcome, result)
	}
	if !strings.Contains(result, "b0") || !strings.Contains(result, "summary text") {
		t.Fatalf("search_context result missing b0 summary hit: %q", result)
	}
	if p.Rematch() {
		t.Fatal("search_context set Rematch() true")
	}
	after := s.pipelineStore.Snapshot()
	if len(after) != len(before) {
		t.Fatalf("search_context changed ledger block count: %d -> %d", len(before), len(after))
	}
	for i := range before {
		beforeID, afterID := before[i].ID(), after[i].ID()
		if beforeID != afterID || before[i].Summary != after[i].Summary {
			t.Fatalf("search_context changed ledger block %d: %x/%q -> %x/%q", i, beforeID[:4], before[i].Summary, afterID[:4], after[i].Summary)
		}
	}
}
