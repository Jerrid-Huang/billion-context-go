package responses

import (
	"billioncontext/internal/jsonkit"
)

// DecodeRequest parses a Responses /v1/responses request body exactly once
// through jsonkit: UnmarshalRequest parses the tree, binds the typed request
// from that same tree, and fills the input projection while it is there.
//
// The returned map holds every top-level key and its values alias body;
// ResponsesRequestBody.UnmarshalJSONValue keeps the same aliasing for input
// items, tools, metadata and extra fields. Only strings the projection needs
// are copied. The caller must keep body alive while the result is in use.
func DecodeRequest(body []byte) (*ResponsesRequestBody, map[string]jsonkit.RawMessage, error) {
	request := &ResponsesRequestBody{}
	raw, err := jsonkit.UnmarshalRequest(body, request)
	if err != nil {
		return nil, nil, err
	}
	return request, raw, nil
}
