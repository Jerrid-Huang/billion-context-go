package unit

// Unit is the compression identity boundary: one ordinary message, or one
// tool call paired with its result.
import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"

	"golang.org/x/text/unicode/norm"
)

// Kind is the unit kind.
type Kind uint8

const (
	KindMessage Kind = iota
	KindTool
)

// Unit is one compression unit. KindMessage uses Message; KindTool uses Call
// and Result (Result may be nil until the receipt arrives).
type Unit struct {
	Kind    Kind
	Message core.CoreMessage
	Call    core.CoreMessage
	Result  *core.CoreMessage
}

// Messages returns the wire messages this unit renders to.
func (u Unit) Messages() []core.CoreMessage {
	switch u.Kind {
	case KindTool:
		msgs := []core.CoreMessage{u.Call}
		if u.Result != nil {
			msgs = append(msgs, *u.Result)
		}
		return msgs
	default:
		return []core.CoreMessage{u.Message}
	}
}

// Build groups a decoded message stream into units. Tool calls and their
// results are paired by ToolCallID; an orphan result or a duplicated result
// is a request error.
func Build(messages []core.CoreMessage) ([]Unit, error) {
	units, _, err := buildUnits(messages)
	return units, err
}

// buildUnits is Build plus the source message indexes of every unit. The
// indexes are kept next to the unit because a tool unit's halves need not be
// adjacent: parallel calls in one assistant message are separate units, so the
// stream can be call A, call B, result A, result B while unit A owns {0,2} and
// unit B owns {1,3}.
func buildUnits(messages []core.CoreMessage) ([]Unit, [][]int, error) {
	units := make([]Unit, 0, len(messages))
	sources := make([][]int, 0, len(messages))
	pending := make(map[string]int)
	// Reasoning never forms a unit of its own: a lane that carries it and one that
	// drops it must produce the same sequence, so the message rides along with its
	// neighbour (leading reasoning joins the next unit, trailing reasoning joins
	// the last one).
	var carried []int
	for at, m := range messages {
		if m.ContentType == core.ContentReasoning {
			carried = append(carried, at)
			continue
		}
		switch m.ContentType {
		case core.ContentToolCall:
			id := deref(m.ToolCallID)
			if id != "" {
				if _, dup := pending[id]; dup {
					return nil, nil, fmt.Errorf("duplicate tool call id %q", id)
				}
			}
			units = append(units, Unit{Kind: KindTool, Call: m})
			sources = append(sources, append(carried, at))
			carried = nil
			if id != "" {
				pending[id] = len(units) - 1
			}
		case core.ContentToolResult:
			id := deref(m.ToolCallID)
			idx, ok := pending[id]
			if !ok {
				return nil, nil, fmt.Errorf("orphan tool result %q", id)
			}
			if units[idx].Result != nil {
				return nil, nil, fmt.Errorf("duplicate tool result %q", id)
			}
			copy := m
			units[idx].Result = &copy
			sources[idx] = append(sources[idx], append(carried, at)...)
			carried = nil
			delete(pending, id)
		default:
			units = append(units, Unit{Kind: KindMessage, Message: m})
			sources = append(sources, append(carried, at))
			carried = nil
		}
	}
	if len(carried) > 0 {
		if len(units) == 0 {
			units = append(units, Unit{Kind: KindMessage, Message: messages[carried[0]]})
			sources = append(sources, nil)
		}
		sources[len(sources)-1] = append(sources[len(sources)-1], carried...)
	}
	for id := range pending {
		return nil, nil, fmt.Errorf("tool call %q has no result", id)
	}
	return units, sources, nil
}

// hashContentType folds the content types that differ only by transport: a
// reasoning message and a text message with the same body must hash alike, or a
// lane that carries reasoning would break every block a lane that drops it built.
func hashContentType(ct core.MessageContentType) core.MessageContentType {
	if ct == core.ContentReasoning {
		return core.ContentText
	}
	return ct
}

// Table is the request described in unit space: one identity per unit, the
// unit every source message belongs to, and the source indexes each unit
// renders to. The indexes are in source order but need not be contiguous:
// parallel tool calls are separate units, so a unit's call and result can be
// separated by another unit's messages. Rendering emits one unit at a time and
// keeps its indexes together, so a visible call is never split from its result.
type Table struct {
	// IDs is one unit.Hash per unit, in source order of the unit heads.
	IDs []string
	// UnitOf is parallel to the source messages: the unit each one belongs to.
	UnitOf []int
	// sources is parallel to IDs: the source message indexes, in order.
	sources [][]int
}

// Len returns the number of units.
func (t Table) Len() int { return len(t.IDs) }

// Messages returns the source message indexes of one unit, in occurrence
// order. The caller must not modify the returned slice.
func (t Table) Messages(unit int) []int { return t.sources[unit] }

// BuildTable groups a request into units and hashes each one. Every identity,
// coverage and fold decision in the flat engine uses this table, so the unit is
// the smallest addressable thing everywhere.
func BuildTable(messages []core.CoreMessage) (Table, error) {
	units, sources, err := buildUnits(messages)
	if err != nil {
		return Table{}, err
	}
	table := Table{
		IDs:     make([]string, len(units)),
		UnitOf:  make([]int, len(messages)),
		sources: sources,
	}
	for i := range table.UnitOf {
		table.UnitOf[i] = -1
	}
	for unit := range units {
		table.IDs[unit] = units[unit].Hash()
		for _, at := range sources[unit] {
			table.UnitOf[at] = unit
		}
	}
	return table, nil
}

// Hash is the protocol-neutral unit identity. There are deliberately no type
// tags or length prefixes: fields are concatenated in fixed order, and tool
// arguments are canonicalized before hashing.
func (u Unit) Hash() string {
	h := sha256.New()
	switch u.Kind {
	case KindTool:
		io.WriteString(h, string(u.Call.Role))
		io.WriteString(h, deref(u.Call.ToolName))
		io.WriteString(h, canonicalArgsOf(u.Call))
		// The error flags are protocol metadata, not content: an Anthropic
		// tool_result carries is_error while an OpenAI tool message has no such
		// field, so hashing them would make the same turn change identity when
		// the client switches wire protocols.
		if u.Result != nil {
			h.Write([]byte{1})
			io.WriteString(h, normalizeText(u.Result.TextBody()))
			for _, seed := range mediaSeeds(*u.Result) {
				io.WriteString(h, seed)
			}
		} else {
			h.Write([]byte{0})
		}
		for _, seed := range mediaSeeds(u.Call) {
			io.WriteString(h, seed)
		}
	default:
		io.WriteString(h, string(u.Message.Role))
		io.WriteString(h, string(hashContentType(u.Message.ContentType)))
		io.WriteString(h, normalizeText(u.Message.TextBody()))
		for _, seed := range mediaSeeds(u.Message) {
			io.WriteString(h, seed)
		}
	}
	return "u_" + hex.EncodeToString(h.Sum(nil))
}

func canonicalArgsOf(m core.CoreMessage) string {
	if m.CanonicalArgs != "" {
		return m.CanonicalArgs
	}
	return wire.CanonicalToolArgs(m.TextBody())
}

func mediaSeeds(m core.CoreMessage) []string {
	if len(m.MediaSeeds) > 0 {
		return m.MediaSeeds
	}
	if m.ImageBase64 != "" {
		return []string{m.ImageBase64}
	}
	return m.MediaRefs
}

func normalizeText(text string) string {
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	if isASCII(text) {
		return text
	}
	return norm.NFC.String(text)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func writeFlag(h io.Writer, v bool) {
	if v {
		h.Write([]byte{1})
		return
	}
	h.Write([]byte{0})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
