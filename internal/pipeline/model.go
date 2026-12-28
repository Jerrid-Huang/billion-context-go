package pipeline

import "billioncontext/internal/identity"

// ContentKind describes the outer shape of one raw protocol fragment so
// renderers can pick a fixed shell without inspecting Raw. Kind is minimal
// render metadata produced by parse; it is not a parsed field value.
type ContentKind string

const (
	// ContentKindString is a complete JSON string token that stands as a value
	// (or as a part value) at its slot.
	ContentKindString ContentKind = "string"
	// ContentKindField is a complete `"key":value` object-member fragment
	// without the surrounding braces.
	ContentKindField ContentKind = "field"
	// ContentKindObject is a complete JSON object (content block, part, item,
	// message, tool result, etc.) that can be appended verbatim.
	ContentKindObject ContentKind = "object"
	// ContentKindThoughtSignature is a Google `"thoughtSignature":value` field
	// fragment that render must merge into the adjacent body part.
	ContentKindThoughtSignature ContentKind = "thought_signature"
)

// ContentPart is one raw protocol fragment referencing the original request body.
// Kind tells renderers which fixed shell to wrap it in; Raw itself is never
// inspected or modified outside parse. ContentPart never stores parsed text,
// hashes, or copies of Raw.
type ContentPart struct {
	Raw  []byte
	Kind ContentKind
}

// ToolCall is one protocol tool-call fragment plus the metadata renderers
// need. Parsers extract Raw, Kind, ID and Name once; renderers never re-parse
// Raw.
type ToolCall struct {
	Raw  []byte
	Kind string
	ID   string
	Name string
}

// MessageType is the CoreMessage kind shared with the identity layer.
type MessageType = identity.MessageType

const (
	MessageTypeMessage   = identity.MessageTypeMessage
	MessageTypeReasoning = identity.MessageTypeReasoning
	MessageTypeToolCall  = identity.MessageTypeToolCall
)

// CoreMessage is the protocol-independent message envelope. It has no ID,
// cluster, parsed fields, or hash field; hashes live only inside parse/build.
type CoreMessage struct {
	Role     string
	Type     MessageType
	Parts    []ContentPart
	ToolCall *ToolCall
}

// Unit is one compression unit: reasoning references attached before the body.
type Unit struct {
	Reasonings []CoreMessage
	Body       *CoreMessage
	// Images is the number of image attachments carried by this unit, counted
	// during parse. Emergency compression uses it to split probe windows
	// without inspecting raw fragments again.
	Images int
}

// Hunit pairs a Unit with its raw 32-byte SHA-256 identity.
type Hunit struct {
	Unit *Unit
	Hash [32]byte
}
