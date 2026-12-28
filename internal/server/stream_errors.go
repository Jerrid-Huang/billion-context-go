package server

import (
	"bytes"

	"billioncontext/internal/jsonkit"
)

func truncateForLog(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	return text[:max] + "..."
}

// upstreamErrorPayload returns the raw JSON body when it carries a non-null
// top-level error member. It is used for HTTP 200 in-band error payloads.
func upstreamErrorPayload(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(trimmed, &obj) != nil {
		return nil, false
	}
	errRaw, ok := obj["error"]
	if !ok {
		return nil, false
	}
	errRaw = bytes.TrimSpace(errRaw)
	if len(errRaw) == 0 || bytes.Equal(errRaw, []byte("null")) || bytes.Equal(errRaw, []byte("false")) || bytes.Equal(errRaw, []byte(`""`)) {
		return nil, false
	}
	return append([]byte(nil), trimmed...), true
}

func upstreamErrorMessage(raw []byte) string {
	var obj map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(raw, &obj) == nil {
		if errRaw, ok := obj["error"]; ok {
			var errObj map[string]jsonkit.RawMessage
			if jsonkit.Unmarshal(errRaw, &errObj) == nil {
				var errType, errMsg string
				if value, ok := errObj["type"]; ok {
					_ = jsonkit.Unmarshal(value, &errType)
				}
				if value, ok := errObj["message"]; ok {
					_ = jsonkit.Unmarshal(value, &errMsg)
				}
				if errType != "" && errMsg != "" {
					return truncateForLog(errType+": "+errMsg, 300)
				}
				if errMsg != "" {
					return truncateForLog(errMsg, 300)
				}
				if errType != "" {
					return truncateForLog(errType, 300)
				}
			}
			var errText string
			if jsonkit.Unmarshal(errRaw, &errText) == nil && errText != "" {
				return truncateForLog(errText, 300)
			}
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	return truncateForLog(string(trimmed), 300)
}
