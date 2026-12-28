package server

import "billioncontext/internal/jsonkit"

// acpFailureLimit is how many consecutive rounds may ask only for ACP work and
// apply none of it before the turn is failed. Three gives the model room to
// correct a bad range once or twice instead of spinning forever.
const acpFailureLimit = 3

// acpGiveUpMessage is the failure a turn reports after acpFailureLimit rounds
// that committed no ACP call.
const acpGiveUpMessage = "the compression loop could not apply any tool call in three consecutive rounds; retry the request"

// stripProxyToolUse removes proxy-named tool_use blocks from a final assistant
// message so a host never sees a call it cannot execute. It reports whether
// anything was removed.
func stripProxyToolUse(message upstreamMessage, isACP func(string) bool) ([]byte, bool) {
	kept := make([]jsonkit.RawMessage, 0, len(message.Content))
	removed := false
	for _, raw := range message.Content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err == nil && block.Type == "tool_use" && isACP(block.Name) {
			removed = true
			continue
		}
		kept = append(kept, raw)
	}
	if !removed {
		return nil, false
	}
	message.Content = kept
	encoded, err := jsonkit.Marshal(message)
	if err != nil {
		return nil, false
	}
	return encoded, true
}
