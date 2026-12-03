package openai

// Encoding: an outbound body is the client's raw top-level map with the
// rebuilt messages (and tools, when the lane synthesizes them) serialized by
// jsonkit.MarshalNoEscapeHTML.

import "billioncontext/internal/jsonkit"

// EncodeRequestBody builds a Chat Completions request body.
//
// raw is the client's top-level document as DecodeRequest returned it. messages
// always replaces the client value; tools replaces it only when non-nil, so a
// nil slice keeps the client's raw tools; stream is always written and
// stream_options defaults to include_usage for streaming requests that did not
// ask for it. HTML characters stay literal and top-level keys are sorted,
// matching the encoder this replaces.
func EncodeRequestBody(raw map[string]jsonkit.RawMessage, messages []OpenAIMessage, tools []jsonkit.RawMessage, stream bool) ([]byte, error) {
	body := make(map[string]jsonkit.RawMessage, len(raw)+3)
	for key, value := range raw {
		body[key] = value
	}
	encodedMessages, err := jsonkit.Marshal(messages)
	if err != nil {
		return nil, err
	}
	body["messages"] = encodedMessages
	if tools != nil {
		encodedTools, err := jsonkit.Marshal(tools)
		if err != nil {
			return nil, err
		}
		body["tools"] = encodedTools
	}
	if stream {
		body["stream"] = jsonkit.RawMessage("true")
	} else {
		body["stream"] = jsonkit.RawMessage("false")
	}
	if _, ok := body["stream_options"]; !ok && stream {
		body["stream_options"] = jsonkit.RawMessage(`{"include_usage":true}`)
	}
	return jsonkit.MarshalNoEscapeHTML(body)
}
