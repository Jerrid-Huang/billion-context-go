package server

import "testing"

func TestIsContextOverflow(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "transfer encoding error from litellm",
			body: `{"error":{"message":"litellm.APIConnectionError: APIConnectionError: OpenAIException - Response payload is not completed: <TransferEncodingError: 400, message='Not enough data to satisfy transfer length header.'>"}}`,
			want: false,
		},
		{
			name: "openai context length",
			body: `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 130000 tokens."}}`,
			want: true,
		},
		{
			name: "anthropic prompt too long",
			body: `{"error":{"message":"prompt is too long: 206191 tokens > 200000 maximum"}}`,
			want: true,
		},
		{
			name: "google token count",
			body: `{"error":{"message":"The input token count (1196265) exceeds the maximum number of tokens allowed (1048576)."}}`,
			want: true,
		},
		{
			name: "chinese context length",
			body: `{"error":{"message":"上下文长度超过限制"}}`,
			want: true,
		},
		{
			name: "chinese input too long",
			body: `{"error":{"message":"输入内容过长，请缩短后重试"}}`,
			want: true,
		},
		{
			name: "chinese invalid token",
			body: `{"error":{"message":"无效令牌"}}`,
			want: false,
		},
		{
			name: "rate limit",
			body: `{"error":{"message":"rate limit exceeded: too many tokens per minute"}}`,
			want: false,
		},
		{
			name: "request timeout",
			body: `{"error":{"message":"upstream request timeout"}}`,
			want: false,
		},
		{
			name: "header length failure",
			body: `{"error":{"message":"header line length exceeded"}}`,
			want: false,
		},
		{
			name: "image limit",
			body: `{"error":{"message":"too many images: image limit is 20"}}`,
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContextOverflow(200, []byte(tc.body)); got != tc.want {
				t.Fatalf("isContextOverflow(%q)=%v want %v", tc.body, got, tc.want)
			}
		})
	}
}
