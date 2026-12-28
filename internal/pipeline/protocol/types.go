// Package protocol defines the shared render contract for the four wire lanes.
package protocol

import (
	"errors"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/rawjson"
)

// MaxRenderBytes is the hard cap on one rendered outbound body. A renderer that
// would cross this limit stops early and reports ErrOutboundTooLarge so the
// caller can enter emergency compression without encoding the full body.
const MaxRenderBytes = 8 << 20

// ErrOutboundTooLarge reports that a rendered body would exceed MaxRenderBytes.
var ErrOutboundTooLarge = errors.New("protocol: rendered body exceeds outbound limit")

// RenderPart is either an original raw protocol fragment (with its minimal
// ContentKind slot metadata) or a synthetic text payload that the lane renderer
// wraps in its native text-block shape. Renderers select shells from Kind and
// never inspect Raw bytes themselves.
type RenderPart struct {
	Raw  []byte
	Kind pipeline.ContentKind
	Text string
}

// RenderMessage is one message to emit. ToolCall carries the protocol call
// fragment plus parser-extracted metadata; renderers copy Raw and never parse
// it. ToolCall parts hold complete result raw fragments for the lane; synthetic
// text parts are wrapped by the renderer when present.
type RenderMessage struct {
	Role     string
	Type     pipeline.MessageType
	Parts    []RenderPart
	ToolCall *pipeline.ToolCall
	Tag      string // ACP tag line (including trailing newline), already formatted
}

// Request is the parsed conversation plus the lane renderer/replacer.
type Request interface {
	Hunits() []pipeline.Hunit
	Tail() []pipeline.CoreMessage
	SystemParts() []pipeline.ContentPart
	SystemRole() string
	// Fields returns the parsed top-level request fields in wire order. They
	// are the single generic metadata bundle: render preserves the fields it
	// does not own, and callers can inspect stream/model/tools without scanning
	// the original body again.
	Fields() []rawjson.Field
	Render(messages []RenderMessage, appendix []RenderMessage, systemText string) ([]byte, error)
}

// ToolSetter is implemented by lane requests whose renderer can replace the
// top-level tool declaration field with server-merged outbound tools.
type ToolSetter interface {
	SetTools(raw []byte)
}
