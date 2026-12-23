package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/wire/responses"
)

func TestIsContextOverflowDistinguishesQuotaFromContext(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{name: "budget 422", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"ustc: ExceededBudget: Key over 3h budget. Spend=$30.04, Limit=$30.00 (HTTP 422)","type":"budget_exceeded"}}`, want: false},
		{name: "quota message with token word", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"Token quota exceeded for this account","type":"quota_exceeded"}}`, want: false},
		{name: "rate limit 422", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"Rate limit exceeded: too many tokens per minute"}}`, want: false},
		{name: "auth 422", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"refresh token revoked","type":"authentication_error"}}`, want: false},
		{name: "context 400", status: http.StatusBadRequest, body: `{"error":{"code":"context_length_exceeded","message":"maximum context length is 128000 tokens"}}`, want: true},
		{name: "prompt too long 422", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"prompt is too long: 200000 tokens"}}`, want: true},
		{name: "chinese too long 422", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"上下文长度超出限制"}}`, want: true},
		{name: "magpie image items 400", status: http.StatusBadRequest, body: `{"error":{"message":"the request carries 48 image items, above the model's limit of 10"}}`, want: true},
		{name: "413 empty body", status: http.StatusRequestEntityTooLarge, body: `{}`, want: false},
		{name: "413 context body", status: http.StatusRequestEntityTooLarge, body: `{"error":{"message":"prompt is too long"}}`, want: true},
		{name: "502 wrapped context", status: http.StatusBadGateway, body: `{"error":{"message":"Qoder CN: Error in upstream response: This model's maximum context length is 1048576 tokens. However, you requested 1255000 tokens"}}`, want: true},
		{name: "500 wrapped context", status: http.StatusInternalServerError, body: `{"error":{"message":"maximum context length is 128000 tokens"}}`, want: true},
		{name: "generic 502", status: http.StatusBadGateway, body: `{"error":{"message":"upstream unavailable"}}`, want: false},
		{name: "401 invalid token", status: http.StatusUnauthorized, body: `{"error":{"message":"invalid token"}}`, want: false},
		{name: "generic 422", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"unprocessable entity"}}`, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContextOverflow(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("isContextOverflow(%d, %s) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestOpenAIProbeOmitsTools(t *testing.T) {
	s := &Server{}
	raw := map[string]jsonkit.RawMessage{"model": jsonkit.RawMessage(`"test"`)}
	body, err := s.buildOpenAIProbe(raw, &preparedTurn{}, 0, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if tools, ok := parsed["tools"]; ok {
		t.Fatalf("probe must omit tools, got %s", tools)
	}
}

func TestResponsesProbeOmitsToolsAndToolFields(t *testing.T) {
	s := &Server{}
	raw := map[string]jsonkit.RawMessage{
		"model":               jsonkit.RawMessage(`"test"`),
		"tools":               jsonkit.RawMessage(`[{"type":"function","name":"x"}]`),
		"tool_choice":         jsonkit.RawMessage(`"required"`),
		"parallel_tool_calls": jsonkit.RawMessage(`false`),
		"max_tool_calls":      jsonkit.RawMessage(`5`),
	}
	body, err := s.buildResponsesProbe(raw, &preparedTurn{}, responses.ResponsesProjection{}, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tools", "tool_choice", "parallel_tool_calls", "max_tool_calls"} {
		if value, ok := parsed[key]; ok {
			t.Fatalf("probe must omit %s, got %s", key, value)
		}
	}
}

func TestEmergencyResultUsesRetryableBeingCompressed(t *testing.T) {
	rec := httptest.NewRecorder()
	s := &Server{}
	s.writeEmergencyResult(rec, http.StatusBadRequest, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error.Type != "being_compressed" || !strings.Contains(payload.Error.Message, "beingCompressed") {
		t.Fatalf("unexpected emergency error payload: %s", rec.Body.String())
	}
}
