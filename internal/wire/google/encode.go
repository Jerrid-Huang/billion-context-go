package google

// Encoding: an outbound body is the client's raw top-level map with contents
// re-encoded by jsonkit and the streaming options removed, serialized in one
// jsonkit.MarshalNoEscapeHTML pass.

import "billioncontext/internal/jsonkit"

// droppedTopLevelKey reports the client fields the lane never forwards: it
// always targets the non-streaming upstream endpoint.
func droppedTopLevelKey(key string) bool {
	switch key {
	case "stream", "stream_options", "streamOptions":
		return true
	}
	return false
}

// EncodeRequestBody builds a Gemini generateContent request body.
//
// raw is the client's top-level document as DecodeRequest returned it: every
// key survives except the streaming options. contents is always re-encoded from
// the kernel's rebuilt conversation; systemInstruction and tools replace the
// client's values when the lane synthesizes them, and a nil value keeps the
// client's raw one. HTML characters stay literal and top-level keys are sorted,
// matching the encoder this replaces.
func EncodeRequestBody(raw map[string]jsonkit.RawMessage, contents []GoogleContent, systemInstruction, tools jsonkit.RawMessage) ([]byte, error) {
	body := make(map[string]jsonkit.RawMessage, len(raw)+3)
	for key, value := range raw {
		if droppedTopLevelKey(key) {
			continue
		}
		body[key] = value
	}
	encodedContents, err := jsonkit.Marshal(contents)
	if err != nil {
		return nil, err
	}
	body["contents"] = encodedContents
	if systemInstruction != nil {
		body["systemInstruction"] = systemInstruction
	}
	if tools != nil {
		body["tools"] = tools
	}
	return jsonkit.MarshalNoEscapeHTML(body)
}
