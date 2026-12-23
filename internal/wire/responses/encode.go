package responses

import (
	"billioncontext/internal/jsonkit"
)

// EncodeRequestBody builds the outbound /v1/responses body from the request's
// raw top-level fields plus the rebuilt input and tools.
//
// The body is a copy of raw with the lane-owned keys input/stream always
// replaced and tools replaced when non-nil, while instructions/stream_options/
// previous_response_id/prompt_cache_retention are dropped. A nil tools omits
// the field entirely (a probe sends no tools rather than an empty array, which
// upstream rejects). jsonkit.MarshalNoEscapeHTML then writes the same bytes
// the previous encoder produced: sorted keys, literal '<', '>' and '&', and
// U+2028/U+2029 kept escaped.
//
// Raw values are trusted to be valid JSON. They come from DecodeRequest or
// jsonkit.Unmarshal, both of which reject malformed input first.
func EncodeRequestBody(raw map[string]jsonkit.RawMessage, input jsonkit.RawMessage, tools []jsonkit.RawMessage, stream bool) ([]byte, error) {
	body := make(map[string]jsonkit.RawMessage, len(raw)+3)
	for key, value := range raw {
		body[key] = value
	}
	body["input"] = input
	if tools == nil {
		delete(body, "tools")
	} else {
		toolsJSON, err := jsonkit.Marshal(tools)
		if err != nil {
			return nil, err
		}
		body["tools"] = toolsJSON
	}
	if stream {
		body["stream"] = jsonkit.RawMessage("true")
	} else {
		body["stream"] = jsonkit.RawMessage("false")
	}
	delete(body, "instructions")
	delete(body, "stream_options")
	delete(body, "previous_response_id")
	delete(body, "prompt_cache_retention")
	return jsonkit.MarshalNoEscapeHTML(body)
}
