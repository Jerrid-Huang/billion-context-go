package core

import (
	"billioncontext/internal/jsonkit"

	"billioncontext/internal/marker"
)

// MessageRole is the role of one normalized message.
type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleSystem    MessageRole = "system"
	RoleTool      MessageRole = "tool"
)

// ContextUsageMessageID marks the synthetic trailing system message that
// carries the live context estimate to the model.
const ContextUsageMessageID = "bili_context_usage"

// MessageContentType classifies a normalized message body.
type MessageContentType string

const (
	ContentText       MessageContentType = "text"
	ContentToolCall   MessageContentType = "tool-call"
	ContentToolResult MessageContentType = "tool-result"
	ContentReasoning  MessageContentType = "reasoning"
)

// ContentPartKind classifies one ordered content segment inside a message.
type ContentPartKind string

const (
	ContentPartText  ContentPartKind = "text"
	ContentPartImage ContentPartKind = "image"
)

// ContentPart is one ordered text or image segment. Tool results and user
// messages both normalize to this inner shape; protocol wrappers differ only
// outside it.
type ContentPart struct {
	Kind ContentPartKind
	// Text is the segment body for a text part.
	Text string
	// ImageSeed is the canonical identity (pixel hash for inline images or a
	// durable ref/opaque seed). Width/Height/EncodedLen feed image token billing.
	ImageSeed       string
	ImageWidth      int
	ImageHeight     int
	ImageEncodedLen int
	ImageMediaType  string
}

// CoreMessage is one protocol-independent message.
type CoreMessage struct {
	ID          string             `json:"id"`
	Role        MessageRole        `json:"role"`
	ContentType MessageContentType `json:"contentType"`
	Text        *string            `json:"text,omitempty"`
	ToolName    *string            `json:"toolName,omitempty"`
	ToolCallID  *string            `json:"toolCallId,omitempty"`
	// CanonicalArgs caches the canonical JSON rendering of a tool call's
	// arguments; wire decoders fill it so identity hashing never parses the
	// arguments a second time.
	CanonicalArgs  string `json:"-"`
	ThinkingTokens *int   `json:"thinkingTokens,omitempty"`
	Ts             *int64 `json:"ts,omitempty"`

	ImagePart      bool   `json:"imagePart,omitempty"`
	HasImage       bool   `json:"-"`
	ToolIsError    bool   `json:"toolIsError,omitempty"`
	ImageMediaType string `json:"imageMediaType,omitempty"`
	ImageBase64    string `json:"imageBase64,omitempty"`
	// ImageWidth/ImageHeight are filled from the same decoded pixels used for
	// the media identity hash, so image token estimation needs no second image
	// header parse.
	ImageWidth  int `json:"-"`
	ImageHeight int `json:"-"`
	// ContentParts, when non-empty, is the ordered text/image sequence that
	// identity hashing and token accounting must walk part by part.
	ContentParts []ContentPart `json:"-"`

	MediaRefs          []string `json:"-"`
	MediaSeeds         []string `json:"-"`
	MediaPayload       bool     `json:"-"`
	MediaUnrecoverable bool     `json:"-"`

	RenderHints
}

// RenderHints is the protocol-shaped sidecar consumed by a wire encoder.
type RenderHints struct {
	RawUnchangedBlock      jsonkit.RawMessage   `json:"-"`
	RawUnchangedText       *string              `json:"-"`
	ACPPrefix              string               `json:"-"`
	RawAnthropicBlock      jsonkit.RawMessage   `json:"rawAnthropicBlock,omitempty"`
	RawAnthropicMessage    jsonkit.RawMessage   `json:"rawAnthropicMessage,omitempty"`
	RawOpenaiContent       jsonkit.RawMessage   `json:"rawOpenaiContent,omitempty"`
	RawOpenaiContentParts  []jsonkit.RawMessage `json:"rawOpenaiContentParts,omitempty"`
	RawResponsesItem       jsonkit.RawMessage   `json:"rawResponsesItem,omitempty"`
	RawGoogleParts         []jsonkit.RawMessage `json:"rawGoogleParts,omitempty"`
	WireIndex              *int                 `json:"wireIndex,omitempty"`
	ThinkingSignature      string               `json:"thinkingSignature,omitempty"`
	GoogleThoughtSignature string               `json:"googleThoughtSignature,omitempty"`
	ReasoningContent       string               `json:"reasoningContent,omitempty"`
	ReasoningPresent       bool                 `json:"reasoningPresent,omitempty"`
	OriginalRole           string               `json:"originalRole,omitempty"`
}

// TextBody returns the message text without the rendered ACP tag.
func (m CoreMessage) TextBody() string {
	if m.Text == nil {
		return ""
	}
	return *m.Text
}

// BodyWithoutOwnTag returns the message text with a leading ACP tag removed
// when that tag carries this message's own ref. The kernel strips the own tag
// (and only the own tag) before re-rendering, so replayed history that still
// holds an earlier tag does not stack a second one.
func (m CoreMessage) BodyWithoutOwnTag() string {
	body := m.TextBody()
	if m.ACPPrefix == "" {
		return body
	}
	ref := marker.RefInTag(m.ACPPrefix)
	if ref == "" {
		return body
	}
	return marker.StripOwnTag(body, ref)
}

// TaggedText returns the text exactly as the wire should carry it: the
// rendered ACP tag prefix followed by the body with any stale own tag
// stripped. It equals TextBody when no tag was planned for this message.
func (m CoreMessage) TaggedText() string {
	if m.ACPPrefix == "" {
		return m.TextBody()
	}
	return m.ACPPrefix + m.BodyWithoutOwnTag()
}

// TextOrEmpty returns the message text including the rendered ACP tag.
func (m CoreMessage) TextOrEmpty() string {
	return m.TaggedText()
}

// Config is the subset of compression settings the summary engine needs.
// CompressRangeSpec is one range the model asked to fold.
type CompressRangeSpec struct {
	StartRef string  `json:"startRef"`
	EndRef   string  `json:"endRef"`
	Summary  string  `json:"summary"`
	Topic    *string `json:"topic,omitempty"`
	// SummaryMaxChars raises (or lowers) this range's length cap; nil uses the
	// configured maximum.
	SummaryMaxChars *int `json:"summaryMaxChars,omitempty"`
}

// CompressCall is one parsed compress tool call.
type CompressCall struct {
	Ranges []CompressRangeSpec `json:"ranges"`
}
