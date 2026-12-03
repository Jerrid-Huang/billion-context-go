package google

// Decoding: silentjson parses the body through jsonkit, which binds the typed
// request and hands back every top-level field as a raw fragment.

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"errors"
)

// DecodeRequest parses a Gemini generateContent request body. A top-level null
// is an empty request with no raw fields; every other body must be an object.
// The raw map slices body, so body must stay alive while either result is in use.
func DecodeRequest(body []byte) (*GoogleRequestBody, map[string]jsonkit.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if bytes.Equal(trimmed, []byte("null")) {
		return &GoogleRequestBody{}, nil, nil
	}
	// GoogleRequestBody.UnmarshalJSON tolerates non-objects, so the lane checks
	// the shape itself instead of decoding an array or scalar into a zero request.
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil, errors.New("google: request body must be a JSON object")
	}
	request := &GoogleRequestBody{}
	raw, err := jsonkit.UnmarshalRequest(body, request)
	if err != nil {
		return nil, nil, err
	}
	return request, raw, nil
}
