package server

import (
	"billioncontext/internal/core"
	"billioncontext/internal/tokenize"
)

// turnNormalization is the protocol-independent metering pass over an inbound
// turn. Every wire lane produces core messages, then calls normalizeMessages
// once; nothing downstream needs to walk the messages again to meter them.
type turnNormalization struct {
	MessageTokens int
	HasImages     bool
}

func normalizeMessages(messages []core.CoreMessage) turnNormalization {
	var normalized turnNormalization
	for _, message := range messages {
		normalized.MessageTokens += countMessageTokens(message)
		if message.ImagePart || message.HasImage || message.ImageBase64 != "" {
			normalized.HasImages = true
		}
	}
	return normalized
}

// countMessageTokens counts the rendered text plus any thinking tokens.
func countMessageTokens(message core.CoreMessage) int {
	text := message.ACPPrefix + message.TextBody()
	tokens := tokenize.CachedCountTokens(text)
	if message.ThinkingTokens != nil {
		tokens += *message.ThinkingTokens
	}
	return tokens
}
