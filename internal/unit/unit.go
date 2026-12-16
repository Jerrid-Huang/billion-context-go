package unit

// Unit is the compression identity boundary: one ordinary message, or one
// tool call paired with its result.
import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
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
	// Reasoning rides along with its neighbouring unit (leading reasoning joins
	// the next unit, trailing reasoning joins the last one). Keeping it out of
	// the unit sequence preserves the identity of every block already stored in
	// the ledger; wire encoders add an empty thinking placeholder to a tool unit
	// that does not own a reasoning message.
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
	// Loose is parallel to IDs: the render-tolerant identity of the same unit.
	// The matcher falls back to it when the strict sequence fails, so a turn
	// that arrived in another rendering (another wire protocol, another client)
	// still matches the block built from it.
	Loose []string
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
		Loose:   make([]string, len(units)),
		UnitOf:  make([]int, len(messages)),
		sources: sources,
	}
	for i := range table.UnitOf {
		table.UnitOf[i] = -1
	}
	for unit := range units {
		table.IDs[unit] = units[unit].Hash()
		table.Loose[unit] = units[unit].LooseHash()
		for _, at := range sources[unit] {
			table.UnitOf[at] = unit
		}
	}
	return table, nil
}

// Hash is the protocol-neutral unit identity. There are deliberately no type
// tags or length prefixes: fields are concatenated in fixed order, and tool
// arguments are canonicalized before hashing. The identity is the loose one: a
// wire switch must never change it, so render-only differences (tool-call
// markup, every whitespace rune) are removed before hashing.
func (u Unit) Hash() string { return u.hash(looseText) }

// LooseHash is Hash under its old name. The two identities were merged when the
// strict one proved unable to survive a protocol switch; the method and the
// stored loose columns stay so existing rows keep their shape.
func (u Unit) LooseHash() string { return u.Hash() }

func (u Unit) hash(normalize func(string) string) string {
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
			io.WriteString(h, normalize(u.Result.TextBody()))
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
		io.WriteString(h, normalize(u.Message.TextBody()))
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

// looseText drops what a wire protocol may add to the same turn without
// changing it: tool-call markup a lane left in the text, and every whitespace
// rune. Markup goes first because an unterminated marker runs to the end of its
// line, which only newline removal would hide.
func looseText(text string) string {
	text = normalizeText(text)
	text = stripToolMarkup(text)
	text = canonicalImageText(text)
	return stripWhitespace(text)
}

// imageHandleRE matches the durable part of a model-facing image handle:
// "name" (sha256:...). The client renders the same attachment either as an
// Image line or, when a request exceeds its image budget, as the
// [image omitted to fit request image limits; ...] wrapper, and it rewrites
// one into the other between requests. The handle is identity, not content, so
// the unit identity keeps only the name and digest and drops the framing.
var imageHandleRE = regexp.MustCompile(`"([^"\n]{1,200})" \((sha256:[0-9a-f]{8,})\)`)

// canonicalImageText collapses the two renderings of an image handle to one
// stable form. The handle may sit anywhere in the text: a tool result that
// echoed an image description carries it mid-text, and the client rewrites it
// there too. A text without a handle is returned as is.
func canonicalImageText(text string) string {
	if !strings.Contains(text, "sha256:") {
		return text
	}
	refs := imageHandleRE.FindAllStringSubmatch(text, -1)
	if len(refs) == 0 {
		return text
	}
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		parts = append(parts, ref[1]+"@"+ref[2])
	}
	return "[image] " + strings.Join(parts, " ")
}

// asciiSpace is the ASCII half of the whitespace table, so the common case never
// decodes a rune.
var asciiSpace = func() [256]bool {
	var table [256]bool
	for r := rune(0); r < 128; r++ {
		table[r] = unicode.IsSpace(r)
	}
	return table
}()

// stripWhitespace removes every whitespace rune, ASCII and Unicode alike. The
// text is decoded as UTF-8 rather than scanned per byte so the multi-byte
// spaces (U+00A0, U+3000, U+2028, ...) that different encoders emit for the same
// layout all hash alike; zero-width formatting characters that render as
// nothing are dropped with them. A byte that is not valid UTF-8 is kept as it
// is, so a non-UTF-8 payload still hashes deterministically.
func stripWhitespace(text string) string {
	if text == "" {
		return text
	}
	clean := true
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf || asciiSpace[text[i]] {
			clean = false
			break
		}
	}
	if clean {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteByte(text[i])
			i++
			continue
		}
		if !isSpaceRune(r) {
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return b.String()
}

// isSpaceRune reports whether a rune is layout, not content.
func isSpaceRune(r rune) bool {
	switch r {
	case '\uFEFF', '\u200B':
		// Zero-width no-break space and zero-width space: invisible, emitted
		// by some encoders, never content.
		return true
	}
	return unicode.IsSpace(r)
}

// markupFences open a tool-call marker: the protocol name between two bars,
// ASCII or full width, in the DSML framing some models emit as plain text.
var markupFences = []string{"|DSML|", "\uff5cDSML\uff5c"}

// stripToolMarkup removes the tool-call markers a lane leaves in the text when
// it cannot parse them into a tool call. A marker opens with '<' and ends at the
// first '>' on the same line; a marker that never closes is dropped to the end
// of its line, which is exactly what a truncated stream leaves behind.
func stripToolMarkup(text string) string {
	if !strings.Contains(text, "DSML") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for i := 0; i < len(text); i++ {
		if text[i] != '<' {
			continue
		}
		end := markupEnd(text, i)
		if end <= i {
			continue
		}
		b.WriteString(text[last:i])
		last = end
		i = end - 1
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// markupEnd reports the byte after the marker that starts at i, or 0 when the
// text there is not one.
func markupEnd(text string, i int) int {
	rest := text[i:]
	found := false
	for _, fence := range markupFences {
		if strings.HasPrefix(rest, "<"+fence) {
			found = true
			break
		}
	}
	if !found {
		return 0
	}
	if end := strings.IndexByte(rest, '>'); end >= 0 {
		return i + end + 1
	}
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		return i + end
	}
	return len(text)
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
