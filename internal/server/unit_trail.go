package server

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
)

// unitBrief names one unit for the log without keeping its body.
type unitBrief struct {
	hash flatledger.Hash
	// loose is the render-tolerant identity of the same unit. A divergence the
	// loose identity still matches costs nothing, so the line says which kind it
	// was: kept means the folds survived, broken means they did not.
	loose flatledger.Hash
	role  string
	ctype string
	tool  string
	text  string
	// srcs fingerprints every source message of the unit: role, content type,
	// tool name, text length and a short hash of the exact bytes the unit hash
	// consumes. A diverged unit then names the message that changed instead of
	// only showing the first characters of the first one.
	srcs string
	// texts keeps the exact text of every source message (bounded) so a
	// divergence can print the bytes that differ instead of only a digest.
	texts []string
}

type unitTrail struct {
	stamp time.Time
	units []unitBrief
}

const (
	unitTrailUnits    = 50000
	unitTrailText     = 96
	unitTrailFullText = 8192
	unitTrailTTL      = 30 * time.Minute
)

// boundText keeps at most limit bytes of s.
func boundText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit]
}

// unitTextDiff prints the first differing bytes of every message the two
// versions of a unit share, so a divergence names the exact change instead of
// only its length.
func unitTextDiff(prev, now unitBrief) string {
	var out strings.Builder
	for m := 0; m < len(prev.texts) && m < len(now.texts); m++ {
		if prev.texts[m] == now.texts[m] {
			continue
		}
		at := 0
		for at < len(prev.texts[m]) && at < len(now.texts[m]) && prev.texts[m][at] == now.texts[m][at] {
			at++
		}
		start := at - 24
		if start < 0 {
			start = 0
		}
		endPrev := at + 48
		if endPrev > len(prev.texts[m]) {
			endPrev = len(prev.texts[m])
		}
		endNow := at + 48
		if endNow > len(now.texts[m]) {
			endNow = len(now.texts[m])
		}
		fmt.Fprintf(&out, " msg%d@%d prev=%q now=%q", m, at, prev.texts[m][start:endPrev], now.texts[m][start:endNow])
	}
	return out.String()
}

// compareUnits remembers the unit sequence of one request and logs the first
// position where it differs from the previous request of the same conversation.
// Matching is a subsequence match over content hashes, so one unit whose text,
// type or tool framing changed kills every block containing it; this line names
// that unit instead of leaving only a collapsed covered number.
func (s *Server) compareUnits(scope string, session *flatSession) {
	if s == nil || scope == "" || session == nil {
		return
	}
	view := session.View()
	units := make([]unitBrief, 0, len(view.Hashes))
	for i, hash := range view.Hashes {
		if i >= unitTrailUnits {
			break
		}
		brief := unitBrief{hash: hash}
		if i < len(view.Loose) {
			brief.loose = view.Loose[i]
		}
		var srcs strings.Builder
		for _, at := range view.Units.Messages(i) {
			if at < 0 || at >= len(view.Clean) {
				continue
			}
			message := view.Clean[at]
			if brief.role == "" {
				brief.role = string(message.Role)
			}
			if brief.ctype == "" {
				brief.ctype = string(message.ContentType)
			}
			if brief.tool == "" && message.ToolName != nil {
				brief.tool = *message.ToolName
			}
			if brief.text == "" && message.Text != nil {
				brief.text = oneLine(*message.Text, unitTrailText)
			}
			brief.texts = append(brief.texts, boundText(message.TextBody(), unitTrailFullText))
			writeSourceDigest(&srcs, message)
		}
		brief.srcs = srcs.String()
		units = append(units, brief)
	}
	s.unitMu.Lock()
	if s.unitTrail == nil {
		s.unitTrail = make(map[string]*unitTrail, 4)
	}
	prev := s.unitTrail[scope]
	s.unitTrail[scope] = &unitTrail{stamp: time.Now(), units: units}
	for key, trail := range s.unitTrail {
		if key != scope && time.Since(trail.stamp) > unitTrailTTL {
			delete(s.unitTrail, key)
		}
	}
	s.unitMu.Unlock()
	if prev == nil {
		return
	}
	limit := len(prev.units)
	if len(units) < limit {
		limit = len(units)
	}
	for i := 0; i < limit; i++ {
		if prev.units[i].hash != units[i].hash {
			verdict := "broken"
			if prev.units[i].loose == units[i].loose && prev.units[i].loose != (flatledger.Hash{}) {
				verdict = "kept"
			}
			s.logf("[units] scope=%s diverged at unit %d of %d (loose %s): prev %s/%s/%s %q [%s] now %s/%s/%s %q [%s]%s",
				scope, i, len(units), verdict,
				prev.units[i].role, prev.units[i].ctype, prev.units[i].tool, prev.units[i].text, prev.units[i].srcs,
				units[i].role, units[i].ctype, units[i].tool, units[i].text, units[i].srcs,
				unitTextDiff(prev.units[i], units[i]))
			return
		}
	}
	if len(prev.units) != len(units) {
		s.logf("[units] scope=%s shared prefix %d units, count changed %d -> %d", scope, limit, len(prev.units), len(units))
	}
}

// writeSourceDigest appends one compact fingerprint per source message. The
// hash covers what the unit identity hashes, so two digests that differ name the
// component that changed even when the first characters are identical.
func writeSourceDigest(b *strings.Builder, message core.CoreMessage) {
	text := message.TextBody()
	tool := ""
	if message.ToolName != nil {
		tool = *message.ToolName
	}
	sum := sha256.Sum256([]byte(string(message.Role) + "\x00" + string(message.ContentType) + "\x00" + tool + "\x00" + text))
	if b.Len() > 0 {
		b.WriteByte(' ')
	}
	fmt.Fprintf(b, "%s/%s/%s/%d:%x", message.Role, message.ContentType, tool, len(text), sum[:4])
}

// unitTrailReset drops the remembered sequences (the mode switch does not keep
// the views the trail describes).
func (s *Server) unitTrailReset() {
	s.unitMu.Lock()
	s.unitTrail = nil
	s.unitMu.Unlock()
}
