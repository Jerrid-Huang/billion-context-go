package inbound

// Inbound raw-stage marker stripping (src/marker/engine.ts, issue #2811).
//
// Clients that resend their whole transcript carry bili's own ephemeral
// artifacts back on every turn: the ACP status panel (issue #359), status
// marker lines and acp_status report bodies (issue #1029 / #2789), nudge
// echoes, and chain carriers. The reference implementation strips them at
// the raw-request stage, BEFORE the kernel derives message identities, so the
// identity sequence (and therefore fold matching, token counts and the
// outbound render) is computed over the clean text. This file mirrors that
// walk for the protocol-free message list: the summary engine calls it while
// it iterates the source, immediately before it hashes each message.
//
// Carriers (src/chain-checkpoint.ts::stripEmbeddedChainCarriers) are not
// implemented here because this implementation never embeds them in outbound
// messages, so an inbound request cannot carry one.

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/marker"
)

const (
	panelBoxTop      = "\u256d"
	panelBoxTitle    = "ACP Context Analysis"
	panelBoxFooter   = "Tag visibility: tags injected to LLM only (deep copy), not persisted in session, not shown in terminal."
	panelFallback    = "\U0001F4CA ACP status"
	cacheReportOpen  = "[acp-cache]"
	cacheReportClose = "[/acp-cache]"
	ruleReportOpen   = "[acp-rule]"
	ruleReportClose  = "[/acp-rule]"
)

// Stripped counts the inbound artifacts one raw-stage pass removed.
type Stripped struct {
	Panels          int
	StatusBodies    int
	StatusBodyLines int
	MarkerLines     int
	Nudges          int
}

// Total is the artifact count across every class.
func (s Stripped) Total() int {
	return s.Panels + s.StatusBodies + s.MarkerLines + s.Nudges
}

// Any reports whether the pass removed anything.
func (s Stripped) Any() bool { return s.Total() > 0 }

// StripInbound removes inbound marker artifacts from a parsed message list.
//
// Order mirrors stripRawStage: whole panel messages first (a user can copy a
// panel and append a question, so the match is anchored on BOTH ends), then
// per text slot the acp_status body and the marker lines, then whole-message
// nudge echoes. A text slot that collapses to whitespace degrades to a single
// space so an assistant message keeps its tool calls; the ONE exception is the
// latest user turn (#5812): that slot is live user input, so a marker-shaped
// paste is preserved byte-for-byte instead of blanked.
//
// The returned slice shares the elements it keeps; a changed text field is a
// fresh pointer and the caller's input is never mutated.
func StripInbound(messages []core.CoreMessage) ([]core.CoreMessage, Stripped) {
	out, _, counts := StripInboundIndexed(messages)
	return out, counts
}

// StripInboundIndexed is StripInbound plus a keep mask: keep[i] is the position
// of source message i in the returned slice, or -1 when the message was dropped.
// Migration needs it to map stored ranges onto the exact messages the proxy will
// compute identities from.
func StripInboundIndexed(messages []core.CoreMessage) ([]core.CoreMessage, []int, Stripped) {
	var counts Stripped
	kept := make([]core.CoreMessage, 0, len(messages))
	keptIndex := make([]int, 0, len(messages))
	for i, m := range messages {
		if m.Role == core.RoleUser && m.ContentType == core.ContentText && isAcpPanelText(m.TextBody()) {
			counts.Panels++
			continue
		}
		kept = append(kept, m)
		keptIndex = append(keptIndex, i)
	}
	lastUser := -1
	for i := range kept {
		if kept[i].Role == core.RoleUser {
			lastUser = i
		}
	}
	out := make([]core.CoreMessage, 0, len(kept))
	keep := make([]int, len(messages))
	for i := range keep {
		keep[i] = -1
	}
	for i := range kept {
		m := kept[i]
		if (m.Role != core.RoleUser && m.Role != core.RoleAssistant) || m.ContentType != core.ContentText {
			out = append(out, m)
			keep[keptIndex[i]] = len(out) - 1
			continue
		}
		text := m.TextBody()
		next, bodies, bodyLines, lines := stripTextSlot(text, i == lastUser)
		counts.StatusBodies += bodies
		counts.StatusBodyLines += bodyLines
		counts.MarkerLines += lines
		if isNudgeEchoText(next) {
			if m.Role == core.RoleUser {
				counts.Nudges++
				continue
			}
			next = " "
		}
		if next != text {
			body := next
			m.Text = &body
		}
		out = append(out, m)
		keep[keptIndex[i]] = len(out) - 1
	}
	return out, keep, counts
}

// stripTextSlot runs the per-text-slot pipeline: status body, then marker
// lines. It reports the acp_status bodies, their body lines, and the marker
// lines it consumed.
func stripTextSlot(text string, latestUser bool) (string, int, int, int) {
	t := text
	bodies, bodyLines := 0, 0
	if !latestUser {
		if out, n, lines := consumeAcpStatusBody(t); n > 0 {
			t = out
			bodies, bodyLines = n, lines
			if strings.TrimSpace(t) == "" {
				t = " "
			}
		}
	}
	markerLines := 0
	if strings.Contains(t, "[ACP]") {
		out, n := stripMarkerLinesText(t)
		if out != t {
			trimmed := strings.TrimSpace(out)
			if trimmed == "" && latestUser {
				return text, bodies, bodyLines, 0
			}
			markerLines = n
			if trimmed != "" {
				t = out
			} else {
				t = " "
			}
		}
	}
	return t, bodies, bodyLines, markerLines
}

// markerHeadRest reports whether a line starts with an icon (Unicode So), an
// optional single space/tab, and the literal "[ACP]", returning the remainder
// after "[ACP]". Mirrors /^\p{So}(?:[ \t])?\[ACP\]/u.
func markerHeadRest(line string) (string, bool) {
	r, size := utf8.DecodeRuneInString(line)
	if size == 0 || !unicode.Is(unicode.So, r) {
		return "", false
	}
	rest := line[size:]
	if len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
		rest = rest[1:]
	}
	if !strings.HasPrefix(rest, "[ACP]") {
		return "", false
	}
	return rest[len("[ACP]"):], true
}

// isMarkerHeadLine is MARKER_HEAD: an icon followed by "[ACP]".
func isMarkerHeadLine(line string) bool {
	_, ok := markerHeadRest(line)
	return ok
}

// isStatusHeadLine is STATUS_HEAD: an icon + "[ACP]" line that names
// acp_status.
func isStatusHeadLine(line string) bool {
	rest, ok := markerHeadRest(line)
	return ok && strings.Contains(rest, "acp_status")
}

// stripMarkerLinesText removes every marker line (with its trailing newline),
// mirroring MARKER_LINE.replace(text, "").
func stripMarkerLinesText(text string) (string, int) {
	if !strings.Contains(text, "[ACP]") {
		return text, 0
	}
	var b strings.Builder
	b.Grow(len(text))
	n := 0
	for i := 0; i < len(text); {
		lineEnd := strings.IndexByte(text[i:], '\n')
		line := text[i:]
		hasNewline := lineEnd >= 0
		if hasNewline {
			line = text[i : i+lineEnd]
		}
		if isMarkerHeadLine(line) {
			n++
			i += len(line)
			if i < len(text) && text[i] == '\n' {
				i++
			}
			continue
		}
		b.WriteString(line)
		i += len(line)
		if hasNewline {
			b.WriteByte('\n')
			i++
		}
	}
	return b.String(), n
}

// isAcpPanelText mirrors src/acp-panel.ts::isAcpPanelText.
func isAcpPanelText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	return isBoxPanel(t) || isFallbackPanel(t) || isWrappedReport(t, cacheReportOpen, cacheReportClose) || isWrappedReport(t, ruleReportOpen, ruleReportClose)
}

func isBoxPanel(t string) bool {
	return strings.HasPrefix(t, panelBoxTop) && strings.Contains(t, panelBoxTitle) && strings.HasSuffix(t, panelBoxFooter)
}

func isWrappedReport(t, open, close string) bool {
	return strings.HasPrefix(t, open) && strings.HasSuffix(t, close)
}

func isFallbackPanel(t string) bool {
	lines := strings.Split(t, "\n")
	if lines[0] != panelFallback {
		return false
	}
	for _, line := range lines[1:] {
		if line != "" && !strings.HasPrefix(line, "  ") {
			return false
		}
	}
	return true
}

// isNudgeEchoText mirrors src/marker/anchors.ts::isNudgeEchoText: a rendered
// nudge always ends with the integrity note (optionally followed by the
// silence clause), so the tail is the whole-message anchor.
func isNudgeEchoText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	return strings.HasSuffix(t, marker.MarkerIntegrityNote) || strings.HasSuffix(t, marker.MarkerSilenceClause)
}

// statusSectionHeads are the column-0 section starts of an acp_status report
// (kernel report + handler extras + conflict view), mirroring
// src/marker/status-body.ts::SECTION_HEADS.
var statusSectionHeads = []string{
	"ACTIVE SURFACE: ",
	"CONTEXT BREAKDOWN",
	"COMPRESSED BLOCKS",
	"COMPRESSED \u2014 ",
	"UNCOMPRESSED \u2014 ",
	"Sorted by size",
	"Sorted by time",
	"Sorted by tool",
	"Compressible ranges (",
	"BILLED INPUT ",
	"NOTE: the token figures",
	"FOLD BASE GENERATION MISMATCH \u2014 ",
	"FOLD SUBSTRATE INVALID \u2014 ",
	"STORE (CCR) \u2014 ",
	"RETRIEVAL QUALITY \u2014 ",
	"BLOCK SPANS \u2014 ",
	"STORAGE \u2014 ",
	"PRE-COMPACTION ARCHIVE \u2014 ",
	"COMPRESSION CONFLICTS \u2014 ",
	"CRITICAL ADVISORY (instance-level): ",
	"CRITICAL UPDATE READY (instance-level): ",
	"CRITICAL UPDATE AVAILABLE (instance-level): ",
	"UNDECRYPTED TRAFFIC (instance-level): ",
	"UNRECOGNIZED PATHS (instance-level): ",
	"PCK SELF-STAMPING OFF BY DEFAULT (instance-level, #5079): ",
	"Last failures were attributed to ",
	"The Compressible-ranges list above was re-derived",
	"Nudge: ",
	"Tip: ",
	"Breakdown: ",
	"Live state: GET /__bili/health",
	"Update with: npm install -g billion-context@",
}

// isStatusBodyLine reports whether a line belongs to (or continues) a report
// body: a section head, an indented continuation row, a block-detail row, a
// "N of M shown." footer, or a conflict "Fix(" line.
func isStatusBodyLine(line string) bool {
	for _, head := range statusSectionHeads {
		if strings.HasPrefix(line, head) {
			return true
		}
	}
	if strings.HasPrefix(line, "  ") && strings.TrimSpace(line) != "" {
		return true
	}
	if blockDetailRow(line) {
		return true
	}
	if shownFooter(line) {
		return true
	}
	return strings.HasPrefix(line, "Fix (") || strings.HasPrefix(line, "Fix: ")
}

// blockDetailRow matches /^b\d+ \| /: the kernel block-detail rows.
func blockDetailRow(line string) bool {
	if !strings.HasPrefix(line, "b") {
		return false
	}
	i := 1
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	return i > 1 && strings.HasPrefix(line[i:], " | ")
}

// shownFooter matches /^\d+ of \d+ shown\.$/.
func shownFooter(line string) bool {
	if !strings.HasSuffix(line, " shown.") {
		return false
	}
	rest := strings.TrimSuffix(line, " shown.")
	if rest == line {
		return false
	}
	seenOf := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c >= '0' && c <= '9':
		case c == ' ':
			if !seenOf {
				if !strings.HasPrefix(rest[i:], " of ") {
					return false
				}
				seenOf = true
				i += len(" of ") - 1
			} else {
				return false
			}
		default:
			return false
		}
	}
	return seenOf
}

// consumeAcpStatusBody mirrors src/marker/status-body.ts: consume every
// `<icon> [ACP] ... acp_status ...` head together with its contiguous report
// body. A matching [acp-status] / [/acp-status] pair is consumed exactly even
// when the head was already stripped; without the pair the legacy report
// grammar bounds the body. A head with no recognizable body line is left in
// place (stripMarkerLinesText owns plain marker lines).
func consumeAcpStatusBody(text string) (string, int, int) {
	if !strings.Contains(text, marker.StatusReportOpen) && (!strings.Contains(text, "[ACP]") || !strings.Contains(text, "acp_status")) {
		return text, 0, 0
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	bodies, removed := 0, 0
	for i := 0; i < len(lines); {
		hasHead := isStatusHeadLine(lines[i])
		bodyStart := i
		if hasHead {
			bodyStart = i + 1
		}
		if bodyStart < len(lines) && lines[bodyStart] == marker.StatusReportOpen {
			end := -1
			for k := bodyStart + 1; k < len(lines); k++ {
				if lines[k] == marker.StatusReportClose {
					end = k
					break
				}
			}
			if end != -1 {
				bodies++
				removed += end - bodyStart + 1
				i = end + 1
				continue
			}
		}
		if !hasHead {
			out = append(out, lines[i])
			i++
			continue
		}
		j := i + 1
		bodyLines := 0
		for j < len(lines) {
			line := lines[j]
			if line == "" {
				k := j + 1
				for k < len(lines) && lines[k] == "" {
					k++
				}
				if k < len(lines) && isStatusBodyLine(lines[k]) {
					j = k
					continue
				}
				break
			}
			if !isStatusBodyLine(line) {
				break
			}
			j++
			bodyLines++
		}
		if bodyLines == 0 {
			out = append(out, lines[i])
			i++
			continue
		}
		bodies++
		removed += bodyLines
		i = j
	}
	if bodies == 0 {
		return text, 0, 0
	}
	return strings.Join(out, "\n"), bodies, removed
}
