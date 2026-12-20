package server

import (
	"net/http"
	"testing"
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
		{name: "413 always overflow", status: http.StatusRequestEntityTooLarge, body: `{}`, want: true},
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
