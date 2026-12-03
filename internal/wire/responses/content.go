package responses

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"strings"
	"unicode/utf8"
)

// contentPartInfo is the projection's view of one content-part object. Fields
// are decoded once so the hot path never re-parses the same bytes for every
// helper (message text, image detection, fingerprint, splitting).
type contentPartInfo struct {
	object      bool
	kind        string
	hasText     bool
	text        string
	hasImageURL bool
	imageURL    string
}

// contentInfo is a single-pass decode of a message's content field.
type contentInfo struct {
	isString   bool
	stringText string
	isArray    bool
	parts      []contentPartInfo
}

// analyzeContent decodes a message content value once through silentjson.
// Values alias the input; only strings are copied.
func analyzeContent(content jsonkit.RawMessage) contentInfo {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return contentInfo{}
	}
	doc, err := jsonkit.ParseBytes(trimmed)
	if err != nil {
		return contentInfo{}
	}
	switch doc.Kind {
	case jsonkit.KindString:
		text, ok := docString(trimmed, doc)
		if !ok {
			return contentInfo{}
		}
		return contentInfo{isString: true, stringText: text}
	case jsonkit.KindArray:
		info := contentInfo{isArray: true}
		for _, part := range doc.Array {
			info.parts = append(info.parts, describeContentPart(part, trimmed))
		}
		return info
	default:
		return contentInfo{}
	}
}

// describeContentPart keeps only the fields the projection reads. Duplicate
// keys follow JSON decoding: the last value wins.
func describeContentPart(doc jsonkit.Value, object []byte) contentPartInfo {
	part := contentPartInfo{}
	if doc.Kind != jsonkit.KindObject {
		return part
	}
	part.object = true
	for _, field := range doc.Object {
		switch field.Key {
		case "type":
			part.kind, _ = docString(object, field.Value)
		case "text":
			text, ok := docString(object, field.Value)
			part.hasText, part.text = ok, text
		case "image_url":
			url, ok := docString(object, field.Value)
			part.hasImageURL, part.imageURL = ok, url
		}
	}
	return part
}

// partTextValue matches partText: only input_text/output_text parts with a
// string text contribute, everything else contributes an empty string.
func (p contentPartInfo) partTextValue() string {
	if !p.object || (p.kind != "input_text" && p.kind != "output_text") || !p.hasText {
		return ""
	}
	return p.text
}

// messageText matches messageContent for both string and array content.
func (ci contentInfo) messageText() string {
	if ci.isString {
		return ci.stringText
	}
	if !ci.isArray || len(ci.parts) == 0 {
		return ""
	}
	if len(ci.parts) == 1 {
		return ci.parts[0].partTextValue()
	}
	texts := make([]string, len(ci.parts))
	for index := range ci.parts {
		texts[index] = ci.parts[index].partTextValue()
	}
	return strings.Join(texts, "\n")
}

// splittable matches splittableContent: more than one part, every part an
// object of a known kind.
func (ci contentInfo) splittable() bool {
	if !ci.isArray || len(ci.parts) <= 1 {
		return false
	}
	for _, part := range ci.parts {
		if !part.object {
			return false
		}
		switch part.kind {
		case "input_text", "output_text", "input_image":
		default:
			return false
		}
	}
	return true
}

// hasImage matches contentHasImage.
func (ci contentInfo) hasImage() bool {
	for _, part := range ci.parts {
		if part.object && part.kind == "input_image" {
			return true
		}
	}
	return false
}

// displayText matches userDisplayText.
func (ci contentInfo) displayText(text string) string {
	if ci.isString {
		return text
	}
	hasImage := false
	hasTextPart := false
	for _, part := range ci.parts {
		if !part.object {
			continue
		}
		if part.kind == "input_image" {
			hasImage = true
		}
		if part.kind == "input_text" || part.kind == "output_text" {
			hasTextPart = true
		}
	}
	if text == "" || (hasImage && !hasTextPart) {
		return "[image]"
	}
	return text
}

// mediaFingerprint matches contentMediaFingerprint.
func (ci contentInfo) mediaFingerprint() *string {
	fingerprints := make([]string, 0)
	for _, part := range ci.parts {
		if !part.object || part.kind != "input_image" || !part.hasImageURL {
			continue
		}
		if _, base64Data, ok := decodeDataURL(part.imageURL); ok {
			fingerprints = append(fingerprints, imageMediaFingerprint(base64Data))
		} else {
			fingerprints = append(fingerprints, imageMediaFingerprint(part.imageURL))
		}
	}
	if len(fingerprints) == 0 {
		return nil
	}
	joined := strings.Join(fingerprints, ",")
	return &joined
}

// firstImageURL matches firstImageURL.
func (ci contentInfo) firstImageURL() (string, bool) {
	for _, part := range ci.parts {
		if part.object && part.kind == "input_image" && part.hasImageURL {
			return part.imageURL, true
		}
	}
	return "", false
}

// docString decodes one string value from its document. A value that is not
// valid UTF-8 goes through jsonkit.Unmarshal so invalid bytes become U+FFFD
// exactly as encoding/json writes them; valid strings are returned as parsed.
func docString(src []byte, value jsonkit.Value) (string, bool) {
	if value.Kind != jsonkit.KindString {
		return "", false
	}
	if utf8.ValidString(value.String) {
		return value.String, true
	}
	var text string
	if err := jsonkit.Unmarshal(src[value.Start:value.End], &text); err != nil {
		return "", false
	}
	return text, true
}
