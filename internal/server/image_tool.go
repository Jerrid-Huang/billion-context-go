package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/summary"
)

// toolImage is an image returned by a proxy-local tool result. The lane that
// executed the tool attaches it to the wire request as an ephemeral carrier;
// it never becomes a stored conversation message.
type toolImage struct {
	Base64    string
	MediaType string
}

var readOriginalImageDescription = "Read the ORIGINAL full-resolution image of a message whose picture was downscaled before reaching you. Beside each shrunken image there is a [bili] note quoting its mNNNNN ref and both sizes \u2014 pass that ref here. The original bytes are returned as an image attached to this result. The original can be much larger than the downscaled copy, so call this only when you actually need full-resolution detail (small text, colors, pixel alignment); the downscaled version is enough for most work."

var readOriginalImageSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"ref": map[string]any{
			"type":        "string",
			"description": "The mNNNNN message ref quoted in the [bili] downsample note beside the shrunken image.",
		},
	},
	"required": []string{"ref"},
}

var readOriginalImageAnthropic = map[string]any{
	"name":         readOriginalImageToolName,
	"description":  readOriginalImageDescription,
	"input_schema": readOriginalImageSchema,
}

var readOriginalImageOpenAI = map[string]any{
	"type": "function",
	"function": map[string]any{
		"name":        readOriginalImageToolName,
		"description": readOriginalImageDescription,
		"parameters":  readOriginalImageSchema,
	},
}

var readOriginalImageResponses = map[string]any{
	"type":        "function",
	"name":        readOriginalImageToolName,
	"description": readOriginalImageDescription,
	"parameters":  readOriginalImageSchema,
}

var readOriginalImageGoogle = map[string]any{
	"name":        readOriginalImageToolName,
	"description": readOriginalImageDescription,
	"parameters":  readOriginalImageSchema,
}

func isImageProxyTool(name string) bool {
	return name == readOriginalImageToolName
}

// executeToolWithImage runs the image escape hatch against one request view.
func (s *Server) executeToolWithImage(call acpCall, messages, source []core.CoreMessage) (string, bool, *toolImage) {
	if isImageProxyTool(call.Name) {
		text, isError, img := s.readOriginalImage(call, source, messages, "")
		return text, isError, img
	}
	return "unknown ACP tool: " + call.Name, true, nil
}

// executeTurnTool runs a proxy tool against the turn that requested it: the
// compression surface resolves against the flat session, the image escape
// hatch against the turn's source view.
func (s *Server) executeTurnTool(call acpCall, turn *preparedTurn) (string, bool, *toolImage) {
	if turn == nil {
		return s.executeToolWithImage(call, nil, nil)
	}
	if turn.Flat != nil {
		if text, failed, handled := s.executeFlatTool(turn.Flat, turn.ContextLimit, turn.Lane, call); handled {
			return text, failed, nil
		}
	}
	if isImageProxyTool(call.Name) {
		text, isError, img := s.readOriginalImage(call, turn.Source, turn.Messages, turn.Lane)
		return text, isError, img
	}
	return "unknown ACP tool: " + call.Name, true, nil
}

func (s *Server) readOriginalImage(call acpCall, source, messages []core.CoreMessage, lane string) (string, bool, *toolImage) {
	var input struct {
		Ref string `json:"ref"`
	}
	if len(call.Input) > 0 {
		if err := jsonkit.Unmarshal(call.Input, &input); err != nil {
			return "invalid " + readOriginalImageToolName + " input: " + err.Error(), true, nil
		}
	}
	ref := strings.TrimSpace(input.Ref)
	if ref == "" {
		return "invalid " + readOriginalImageToolName + " input: ref is required", true, nil
	}
	index, ok := summary.BuildRefMap(source, lane).Lookup(ref)
	if !ok || index >= len(source) {
		return "No original image found for " + ref + ".", true, nil
	}
	message, found := mediaMember(summary.BuildRefMap(source, lane), source, index)
	if !found {
		return "Message " + ref + " has no original image.", true, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(message.ImageBase64)
	if err != nil {
		return "Original image for " + ref + " could not be decoded.", true, nil
	}
	digest := sha256.Sum256(decoded)
	width, height := imageDimensions(decoded)
	text := fmt.Sprintf("Original image for %s restored (%dx%d, %dKB, %s). Billion original image receipt v1 sha256=%s. The original bytes are attached to this tool result; the conversation still keeps the downscaled copy in place.",
		ref, width, height, kbImage(len(decoded)), message.ImageMediaType, hex.EncodeToString(digest[:]))
	return text, false, &toolImage{Base64: message.ImageBase64, MediaType: message.ImageMediaType}
}

func imageDimensions(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

func kbImage(n int) int {
	return (n + 512) / 1024
}
