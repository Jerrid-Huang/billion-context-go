package server

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"regexp"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/marker"
	"billioncontext/internal/summary"
)

// overflowCursor is the start S of the next probe window. It carries the ref
// the model sees plus its source position, so it survives a rerender after
// blocks are folded. atFirst means S is still the first rendered message; that
// is the sweep that ends the probe loop.
type overflowCursor struct {
	atFirst bool
	ref     string
	source  int
	index   int
}

func newOverflowCursor() overflowCursor {
	return overflowCursor{atFirst: true, source: 0}
}

// nextCompressible returns the first rendered index at or after from whose
// message is an original, never-compressed message. Summaries, folded messages,
// decompressed views, system messages and pinned carriers are skipped.
func compressibleAt(compressible []bool, index int) bool {
	if len(compressible) == 0 {
		return true
	}
	return index >= 0 && index < len(compressible) && compressible[index]
}

func nextCompressible(compressible []bool, from int) int {
	if len(compressible) == 0 {
		return from
	}
	for from < len(compressible) && !compressible[from] {
		from++
	}
	return from
}

// resolve returns the current rendered index of S. If S was folded or was
// never a legal start, it advances to the first still-compressible source
// message at or after it.
func (c *overflowCursor) resolve(messages []core.CoreMessage, compressible []bool) int {
	if c.atFirst {
		index := nextCompressible(compressible, 0)
		c.index = index
		c.ref = ""
		c.source = 0
		if index < len(messages) {
			c.ref = overflowMessageRef(messages[index])
			if source, ok := overflowMessageSource(messages[index]); ok {
				c.source = source
			}
		}
		return index
	}
	if c.ref != "" {
		if index := overflowRefIndex(messages, c.ref); index >= 0 && compressibleAt(compressible, index) {
			c.index = index
			if source, ok := overflowMessageSource(messages[index]); ok {
				c.source = source
			}
			return index
		}
	}
	if c.source >= 0 {
		for index := 0; index < len(messages); index++ {
			if !compressibleAt(compressible, index) {
				continue
			}
			source, ok := overflowMessageSource(messages[index])
			if !ok || source < c.source {
				continue
			}
			c.index = index
			c.source = source
			c.ref = overflowMessageRef(messages[index])
			return index
		}
	}
	c.index = len(messages)
	return c.index
}

func (c *overflowCursor) wrap() {
	*c = newOverflowCursor()
}

// advance validates a NEXT ref after any blocks have been committed. It requires
// the ref to have been visible in the probe and to still resolve to a later
// message after folding.
func (c *overflowCursor) advance(messages []core.CoreMessage, compressible []bool, visible map[string]bool, ref string) bool {
	if ref == "" || !visible[ref] {
		return false
	}
	index := overflowRefIndex(messages, ref)
	if index < 0 {
		return false
	}
	if !compressibleAt(compressible, index) {
		// A NEXT that names a summary resumes at the first unit after its row.
		index = nextCompressible(compressible, index+1)
		if index >= len(messages) {
			return false
		}
	}
	source, hasSource := overflowMessageSource(messages[index])
	if c.atFirst {
		if index <= 0 {
			return false
		}
	} else if c.source >= 0 && hasSource {
		if source <= c.source {
			return false
		}
	} else if index <= c.index {
		return false
	}
	c.atFirst = false
	c.ref = ref
	c.index = index
	c.source = source
	if !hasSource {
		c.source = -1
	}
	return true
}

func overflowMessageRef(message core.CoreMessage) string {
	return marker.RefInTag(message.ACPPrefix)
}

// overflowSummaryRef returns the bN carried by a rendered summary row. A summary
// is a legal compression endpoint even though the row itself is not
// compressible: folding a range that starts or ends on it nests the block.
func overflowSummaryRef(message core.CoreMessage) (string, bool) {
	if !strings.HasPrefix(message.ID, "flat_summary_") {
		return "", false
	}
	ref := strings.ToLower(strings.TrimSpace(marker.RefInTag(message.ACPPrefix)))
	if !strings.HasPrefix(ref, "b") {
		return "", false
	}
	return ref, true
}

func overflowMessageSource(message core.CoreMessage) (int, bool) {
	hash := strings.LastIndexByte(message.ID, '#')
	if hash < 0 {
		return 0, false
	}
	return indexFromInstanceID(message.ID[hash+1:])
}

func overflowRefIndex(messages []core.CoreMessage, ref string) int {
	for index, message := range messages {
		if overflowMessageRef(message) == ref {
			return index
		}
	}
	return -1
}

func overflowVisibleRefs(messages []core.CoreMessage, compressible []bool, start, end int) map[string]bool {
	if start < 0 {
		start = 0
	}
	if end > len(messages) {
		end = len(messages)
	}
	refs := make(map[string]bool)
	for index := start; index < end; index++ {
		if compressibleAt(compressible, index) {
			if ref := overflowMessageRef(messages[index]); ref != "" {
				refs[ref] = true
			}
			continue
		}
		if ref, ok := overflowSummaryRef(messages[index]); ok {
			refs[ref] = true
		}
	}
	return refs
}

func overflowVisibleRefList(messages []core.CoreMessage, compressible []bool, start, end int) []string {
	if start < 0 {
		start = 0
	}
	if end > len(messages) {
		end = len(messages)
	}
	refs := make([]string, 0, 8)
	for index := start; index < end; index++ {
		if compressibleAt(compressible, index) {
			if ref := overflowMessageRef(messages[index]); ref != "" {
				refs = append(refs, ref)
			}
			continue
		}
		if ref, ok := overflowSummaryRef(messages[index]); ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func overflowUserRefCount(messages []core.CoreMessage, compressible []bool, start, end int) int {
	if start < 0 {
		start = 0
	}
	if end > len(messages) {
		end = len(messages)
	}
	n := 0
	for index := start; index < end; index++ {
		if !compressibleAt(compressible, index) || messages[index].Role != core.RoleUser {
			continue
		}
		if overflowMessageRef(messages[index]) != "" {
			n++
		}
	}
	return n
}

var (
	overflowNextLine   = regexp.MustCompile("(?im)^[ \t]*NEXT[ \t]*:?[ \t]*(m[0-9]{1,9})[ \t]*$")
	overflowNextAny    = regexp.MustCompile("(?im)^[ \t]*NEXT.*$")
	overflowRefPattern = regexp.MustCompile("m[0-9]{1,9}")
)

// overflowAnswer separates the two halves of a compression-only answer: the
// compress blocks and the optional NEXT cursor. A malformed or unusable NEXT
// line is kept in NextErr so the caller can still apply every parsable block
// first, exactly like an invalid-but-well-formed NEXT.
type overflowAnswer struct {
	Calls     core.CompressCall
	HasRanges bool
	NextRef   string
	HasNext   bool
	NextErr   error
}

// parseOverflowAnswer reads one compression-only answer. NEXT is extracted and
// removed before the remaining text is parsed as compress blocks, so a
// NEXT-only answer is valid and carries no ranges.
func parseOverflowAnswer(text string) (overflowAnswer, error) {
	var answer overflowAnswer
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return answer, fmt.Errorf("empty compression answer")
	}
	if strings.HasPrefix(trimmed, "{") {
		var object map[string]any
		if jsonkit.Unmarshal([]byte(trimmed), &object) == nil {
			if content, ok := object["content"].(string); ok {
				trimmed = strings.TrimSpace(content)
			}
		}
	}
	if strings.HasPrefix(trimmed, "```") {
		if end := strings.LastIndex(trimmed, "```"); end > 3 {
			trimmed = strings.TrimSpace(trimmed[3:end])
			trimmed = strings.TrimPrefix(trimmed, "text")
			trimmed = strings.TrimSpace(trimmed)
		}
	}
	nextLines := overflowNextAny.FindAllString(trimmed, -1)
	validNext := overflowNextLine.FindAllStringSubmatch(trimmed, -1)
	switch {
	case len(nextLines) == 0:
	case len(nextLines) > 1:
		answer.NextErr = fmt.Errorf("multiple NEXT lines")
	case len(validNext) != 1:
		answer.NextErr = fmt.Errorf("unusable NEXT line")
	default:
		answer.NextRef = strings.ToLower(validNext[0][1])
		answer.HasNext = true
	}
	trimmed = strings.TrimSpace(overflowNextAny.ReplaceAllString(trimmed, ""))
	if trimmed == "" || strings.EqualFold(trimmed, "NONE") {
		return answer, nil
	}
	calls, err := summary.ParseCompressArgs(map[string]any{"content": trimmed}, "")
	if err != nil {
		if overflowRefPattern.MatchString(trimmed) {
			return answer, err
		}
		// Prose without refs is a normal no-range answer, not a parse error.
		return answer, nil
	}
	answer.Calls = calls
	answer.HasRanges = len(calls.Ranges) > 0
	return answer, nil
}
