package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func inbandEmergencyProbeBody(protocol, text string) string {
	quoted, _ := json.Marshal(text)
	switch protocol {
	case "openai":
		return `{"id":"chatcmpl-probe","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":` + string(quoted) + `},"finish_reason":"stop"}]}`
	case "anthropic":
		return `{"id":"msg_probe","type":"message","role":"assistant","content":[{"type":"text","text":` + string(quoted) + `}],"stop_reason":"end_turn"}`
	case "google":
		return `{"candidates":[{"content":{"role":"model","parts":[{"text":` + string(quoted) + `}]},"finishReason":"STOP"}]}`
	default:
		return `{"id":"resp_probe","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":` + string(quoted) + `}]}]}`
	}
}

func TestPipelineInBandStreamErrorsTriggerEmergencyAcrossProtocols(t *testing.T) {
	cases := []struct {
		name        string
		path        string
		body        string
		contentType string
		errBody     string
	}{
		{
			name:        "openai",
			path:        "/v1/chat/completions",
			body:        `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
			contentType: "text/event-stream",
			errBody:     "data: {\"error\":{\"message\":\"maximum context length exceeded\"}}\n\n",
		},
		{
			name:        "anthropic",
			path:        streamGapAnthropicPath,
			body:        streamGapAnthropicBody,
			contentType: "text/event-stream",
			errBody:     "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"request_too_large\",\"message\":\"prompt is too long: maximum context length exceeded\"}}\n\n",
		},
		{
			name:        "google",
			path:        streamGapGooglePath,
			body:        streamGapGoogleBody,
			contentType: "text/event-stream",
			errBody:     "data: {\"error\":{\"code\":400,\"message\":\"maximum context length exceeded\"}}\n\n",
		},
		{
			name:        "responses",
			path:        streamGapResponsesPath,
			body:        streamGapResponsesBody,
			contentType: "text/event-stream",
			errBody:     "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"maximum context length exceeded\"}}\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &streamGapTransport{steps: []streamGapStep{
				{status: http.StatusOK, contentType: tc.contentType, body: tc.errBody},
				{status: http.StatusOK, contentType: "application/json", body: inbandEmergencyProbeBody(tc.name, "m0–m1 topic\nsummary text")},
				{status: http.StatusOK, contentType: "application/json", body: inbandEmergencyProbeBody(tc.name, "NONE")},
			}}
			s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			w := pipelinePost(t, s, tc.path, tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "beingCompressed") {
				t.Fatalf("response missing beingCompressed: %s", w.Body.String())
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
		})
	}
}

func TestPipelineOpenAIInBandBufferedJSONError(t *testing.T) {
	transport := &streamGapTransport{steps: []streamGapStep{
		{status: http.StatusOK, contentType: "application/json", body: `{"error":{"message":"maximum context length exceeded"}}`},
		{status: http.StatusOK, contentType: "application/json", body: inbandEmergencyProbeBody("openai", "m0–m1 topic\nsummary text")},
		{status: http.StatusOK, contentType: "application/json", body: inbandEmergencyProbeBody("openai", "NONE")},
	}}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("buffered JSON error did not trigger compression: %s", w.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(s.pipelineStore.Snapshot()) != 1 {
		time.Sleep(5 * time.Millisecond)
	}
	if len(s.pipelineStore.Snapshot()) != 1 {
		t.Fatal("buffered JSON emergency job did not persist a block")
	}
}

func TestPipelineInBandStreamErrorPassesThroughNonOverflow(t *testing.T) {
	transport := &streamGapTransport{steps: []streamGapStep{{
		status:      http.StatusOK,
		contentType: "text/event-stream",
		body:        "data: {\"error\":{\"message\":\"invalid model foo\"}}\n\n",
	}}}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid model foo") {
		t.Fatalf("non-overflow error message missing: %s", w.Body.String())
	}
	if len(s.pipelineStore.Snapshot()) != 0 {
		t.Fatal("non-overflow in-band error created an emergency block")
	}
}

func TestPipelineInBandStreamErrorPassesThroughTransportFailure(t *testing.T) {
	message := "litellm.APIConnectionError: APIConnectionError: OpenAIException - Response payload is not completed: <TransferEncodingError: 400, message='Not enough data to satisfy transfer length header.'>"
	quoted, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	transport := &streamGapTransport{steps: []streamGapStep{{
		status:      http.StatusOK,
		contentType: "text/event-stream",
		body:        "data: {\"error\":{\"message\":" + string(quoted) + "}}\n\n",
	}}}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "TransferEncodingError") {
		t.Fatalf("transport error message missing: %s", w.Body.String())
	}
	if len(s.pipelineStore.Snapshot()) != 0 {
		t.Fatal("transport error created an emergency block")
	}
}
