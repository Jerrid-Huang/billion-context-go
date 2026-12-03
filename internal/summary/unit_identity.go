package summary

import (
	"crypto/sha256"
	"encoding/hex"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"
)

// UnitIdentity is the content identity of one compression unit: a normal
// message keeps its own identity, and a tool call together with the result(s)
// that answer it hashes their identities into ONE id. The ledger stores and
// matches one entry per unit, so a fold can never address half a pair.
func UnitIdentity(parts []core.CoreMessage) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return partIdentity(parts[0])
	}
	hash := sha256.New()
	for i := range parts {
		hash.Write([]byte(partIdentity(parts[i])))
		hash.Write([]byte{0})
	}
	return "u_" + hex.EncodeToString(hash.Sum(nil))
}

// canonicalBaseID reports the suffix-free canonical identity already attached to
// a message: "h_" plus 64 lowercase hex digits, optionally followed by the
// "_<occurrence>" cluster suffix. Anything else (ACP summary ids, injected
// messages, empty ids) is not reused.
func canonicalBaseID(id string) (string, bool) {
	if len(id) < 66 || id[0] != 'h' || id[1] != '_' {
		return "", false
	}
	for i := 2; i < 66; i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	if len(id) > 66 {
		if id[66] != '_' || len(id) == 67 {
			return "", false
		}
		for i := 67; i < len(id); i++ {
			if id[i] < '0' || id[i] > '9' {
				return "", false
			}
		}
	}
	return id[:66], true
}

// partIdentity returns the canonical identity of one message. Wire codecs
// already store exactly wire.MessageIdentity(msg) in msg.ID (wire/openai,
// anthropic, google and responses all assign clusters.next(MessageIdentity)),
// so the stored value is reused instead of re-hashing the text, the tool
// arguments and the media payload on every request.
func partIdentity(part core.CoreMessage) string {
	if base, ok := canonicalBaseID(part.ID); ok {
		return base
	}
	return wire.MessageIdentity(part)
}

// UnitTable describes the request in unit space: one identity per unit, the
// occurrence of that identity, the unit of every message, and the unit heads.
type UnitTable struct {
	IDs         []string
	Occurrences []int
	UnitOf      []int
	Spans       []unitSpan
}

// Span returns the half-open message range of one unit.
func (t UnitTable) Span(unit int) (start, end int) {
	return t.Spans[unit].start, t.Spans[unit].end
}

// BuildUnitTable groups the request into units and hashes each one. Every
// downstream identity, coverage and fold decision uses this table, so the unit
// is the smallest addressable thing everywhere.
func BuildUnitTable(messages []core.CoreMessage) UnitTable {
	spans := unitSpans(messages)
	table := UnitTable{
		IDs:         make([]string, len(spans)),
		Occurrences: make([]int, len(spans)),
		UnitOf:      make([]int, len(messages)),
		Spans:       spans,
	}
	seen := make(map[string]int, len(spans))
	for unit, span := range spans {
		table.IDs[unit] = UnitIdentity(messages[span.start:span.end])
		table.Occurrences[unit] = seen[table.IDs[unit]]
		seen[table.IDs[unit]]++
		for i := span.start; i < span.end; i++ {
			table.UnitOf[i] = unit
		}
	}
	return table
}
