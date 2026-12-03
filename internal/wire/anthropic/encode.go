package anthropic

// Encoding: an outbound body is the client's raw top-level map with the system
// prompt, tools and messages re-encoded by jsonkit, serialized in one
// jsonkit.MarshalNoEscapeHTML pass.

import "billioncontext/internal/jsonkit"

// Outbound bodies are large and short-lived. A tiny free list keeps a couple
// of buffers out of the GC on the common single-request path; callers that do
// not Release simply leave the buffer to the collector.
var requestBodyPool = make(chan []byte, 2)

const maxPooledRequestBody = 128 << 20

func acquireRequestBody(size int) []byte {
	select {
	case buf := <-requestBodyPool:
		if cap(buf) >= size {
			return buf[:0]
		}
	default:
	}
	return make([]byte, 0, size)
}

// ReleaseRequestBody returns a buffer obtained from EncodeRequestBody.
func ReleaseRequestBody(buf []byte) {
	if cap(buf) == 0 || cap(buf) > maxPooledRequestBody {
		return
	}
	select {
	case requestBodyPool <- buf[:0]:
	default:
	}
}

// EncodeRequestBody builds an Anthropic /v1/messages request body.
//
// raw is the client's top-level document as DecodeRequest returned it; system,
// tools and messages always replace the client's values for those keys and
// stream is written explicitly. Top-level keys end up sorted, raw fragments are
// compacted, and HTML characters stay literal because MarshalNoEscapeHTML folds
// the escapes jsonkit.Marshal writes back into bytes.
func EncodeRequestBody(raw map[string]jsonkit.RawMessage, system jsonkit.RawMessage, tools []jsonkit.RawMessage, messages []AnthropicWireMessage, stream bool) ([]byte, error) {
	body := make(map[string]jsonkit.RawMessage, len(raw)+4)
	for key, value := range raw {
		body[key] = value
	}
	encodedSystem, err := jsonkit.Marshal(system)
	if err != nil {
		return nil, err
	}
	body["system"] = encodedSystem
	encodedTools, err := jsonkit.Marshal(tools)
	if err != nil {
		return nil, err
	}
	body["tools"] = encodedTools
	encodedMessages, err := jsonkit.Marshal(messages)
	if err != nil {
		return nil, err
	}
	body["messages"] = encodedMessages
	if stream {
		body["stream"] = jsonkit.RawMessage("true")
	} else {
		body["stream"] = jsonkit.RawMessage("false")
	}
	encoded, err := jsonkit.MarshalNoEscapeHTML(body)
	if err != nil {
		return nil, err
	}
	out := acquireRequestBody(len(encoded))
	return append(out, encoded...), nil
}
