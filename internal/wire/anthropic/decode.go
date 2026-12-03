package anthropic

// Decoding: silentjson parses the body through jsonkit, which binds the typed
// request and hands back every top-level field as a raw fragment.

import "billioncontext/internal/jsonkit"

// DecodeRequest parses an Anthropic Messages request body. The returned raw map
// holds every top-level field as a slice of body, so body must stay alive while
// either result is in use. Duplicate keys follow encoding/json's last-wins rule.
func DecodeRequest(body []byte) (*AnthropicRequestBody, map[string]jsonkit.RawMessage, error) {
	request := &AnthropicRequestBody{}
	raw, err := jsonkit.UnmarshalRequest(body, request)
	if err != nil {
		return nil, nil, err
	}
	return request, raw, nil
}
