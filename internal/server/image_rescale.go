package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"strconv"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/media"
	"billioncontext/internal/summary"
)

// readOriginalImageToolName is the escape hatch that returns the untouched
// original bytes on demand. Images carried by that tool are never rescaled, so
// the request cannot shrink its own escape hatch.
const readOriginalImageToolName = "acp_read_original_image"

// rescaleOutbound returns a copy of messages with oversized image parts
// re-encoded for egress. Stored bytes are untouched. A short note carrying the
// original dimensions is inserted right after each rescaled image.
func (s *Server) rescaleOutbound(messages []core.CoreMessage, source []core.CoreMessage) []core.CoreMessage {
	return s.rescaleOutboundLane(messages, source, "")
}

// rescaleOutboundLane is rescaleOutbound under one lane's ref ledger: the note
// it appends quotes the same ref the model saw for that image.
func (s *Server) rescaleOutboundLane(messages []core.CoreMessage, source []core.CoreMessage, lane string) []core.CoreMessage {
	if s.images == nil || len(messages) == 0 {
		return messages
	}
	refs := summary.BuildRefMap(source, lane)
	out := make([]core.CoreMessage, 0, len(messages)+4)
	for _, message := range messages {
		if message.ToolName != nil && *message.ToolName == readOriginalImageToolName {
			out = append(out, message)
			continue
		}
		if !message.ImagePart || message.ImageBase64 == "" || message.ImageMediaType == "" {
			out = append(out, message)
			continue
		}
		resized := s.images.Resize(message.ImageMediaType, message.ImageBase64)
		if resized == nil {
			out = append(out, message)
			continue
		}
		next := message
		old := message.ImageBase64
		b64 := resized.Base64
		next.RawAnthropicBlock = rewriteImagePayload(next.RawAnthropicBlock, old, b64)
		next.RawOpenaiContent = rewriteImagePayload(next.RawOpenaiContent, old, b64)
		next.RawResponsesItem = rewriteImagePayload(next.RawResponsesItem, old, b64)
		next.RawOpenaiContentParts = rewriteImagePayloadList(next.RawOpenaiContentParts, old, b64)
		next.RawGoogleParts = rewriteImagePayloadList(next.RawGoogleParts, old, b64)
		next.ImageBase64 = b64
		out = append(out, next)

		ref := originalImageRef(message, source, refs)
		// acp_read_original_image is no longer part of the model surface, so the
		// note reports the downscale without advertising a tool call.
		note := media.BuildNote(resized, ref, false)
		if note != "" {
			text := note
			out = append(out, core.CoreMessage{
				ID:          "acp_imgnote_" + message.ID,
				Role:        message.Role,
				ContentType: core.ContentText,
				Text:        &text,
			})
		}
	}
	return out
}

// originalImageRef maps a planned message ID (base#index) back to the mNNNNN
// ref the model saw for that message.
func originalImageRef(message core.CoreMessage, source []core.CoreMessage, refs summary.RefMap) string {
	hash := strings.LastIndexByte(message.ID, '#')
	if hash < 0 {
		return ""
	}
	index, ok := indexFromInstanceID(message.ID[hash+1:])
	if !ok || index >= len(source) {
		return ""
	}
	return refs.At(index)
}

// indexFromInstanceID reads the message-array index out of an instance id
// suffix. The suffix is a position in the request, never a ref.
func indexFromInstanceID(suffix string) (int, bool) {
	index, err := strconv.Atoi(suffix)
	if err != nil || index < 0 {
		return 0, false
	}
	return index, true
}

// rewriteImagePayload rewrites every string in a raw sidecar that carries the
// old base64 (either bare or inside a data: URL). Codecs keep sidecars verbatim,
// so this is the one place that has to reach into every wire shape.
func rewriteImagePayloadList(raws []jsonkit.RawMessage, oldB64, newB64 string) []jsonkit.RawMessage {
	if len(raws) == 0 {
		return raws
	}
	out := make([]jsonkit.RawMessage, len(raws))
	for index, raw := range raws {
		out[index] = rewriteImagePayload(raw, oldB64, newB64)
	}
	return out
}

func rewriteImagePayload(raw jsonkit.RawMessage, oldB64, newB64 string) jsonkit.RawMessage {
	if len(raw) == 0 || oldB64 == "" || oldB64 == newB64 {
		return raw
	}
	decoder := jsonkit.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return raw
	}
	changed := rewriteStrings(value, oldB64, newB64)
	if !changed {
		return raw
	}
	encoded, err := jsonkit.Marshal(value)
	if err != nil {
		return raw
	}
	return encoded
}

func rewriteStrings(value any, oldB64, newB64 string) bool {
	changed := false
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if text, ok := child.(string); ok {
				if replaced, did := replaceImageString(text, oldB64, newB64); did {
					typed[key] = replaced
					changed = true
				}
				continue
			}
			if rewriteStrings(child, oldB64, newB64) {
				changed = true
			}
		}
	case []any:
		for index, child := range typed {
			if text, ok := child.(string); ok {
				if replaced, did := replaceImageString(text, oldB64, newB64); did {
					typed[index] = replaced
					changed = true
				}
				continue
			}
			if rewriteStrings(child, oldB64, newB64) {
				changed = true
			}
		}
	}
	return changed
}

func replaceImageString(text, oldB64, newB64 string) (string, bool) {
	if text == oldB64 {
		return newB64, true
	}
	if strings.HasSuffix(text, oldB64) {
		return strings.TrimSuffix(text, oldB64) + newB64, true
	}
	return "", false
}
