package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServeResponsesRejectsPreviousResponseID(t *testing.T) {
	no := false
	s, err := New(Options{Logf: func(string, ...any) {}, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"model":"gpt","input":[{"role":"user","content":"hello"}],"previous_response_id":"resp_123"}`,
		`{"model":"gpt","input":[{"role":"user","content":"hello"}],"previous_response_id":123}`,
		`{"model":"gpt","input":[{"role":"user","content":"hello"}],"previous_response_id":null}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		recorder := httptest.NewRecorder()
		s.ServeResponses(recorder, req)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status = %d for %s, body = %s", recorder.Code, body, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), "previous_response_id") {
			t.Fatalf("error body for %s = %s", body, recorder.Body.String())
		}
	}
}
