package openai

// Decoding: silentjson parses the body through jsonkit, which binds the typed
// request and hands back every top-level field as a raw fragment.

import (
	"billioncontext/internal/jsonkit"
	"bytes"
)

// DecodeRequest parses a Chat Completions request body. A top-level null is an
// empty request with no raw fields; every other body must be an object. The raw
// map slices body, so body must stay alive while either result is in use.
func DecodeRequest(body []byte) (*OpenAIRequestBody, map[string]jsonkit.RawMessage, error) {
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return &OpenAIRequestBody{}, nil, nil
	}
	request := &OpenAIRequestBody{}
	raw, err := jsonkit.UnmarshalRequest(body, request)
	if err != nil {
		return nil, nil, err
	}
	return request, raw, nil
}
