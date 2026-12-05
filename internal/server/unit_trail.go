package server

import (
	"time"

	"billioncontext/internal/flatledger"
)

// unitBrief names one unit for the log without keeping its body.
type unitBrief struct {
	hash  flatledger.Hash
	role  string
	ctype string
	tool  string
	text  string
}

type unitTrail struct {
	stamp time.Time
	units []unitBrief
}

const (
	unitTrailUnits = 50000
	unitTrailText  = 96
	unitTrailTTL   = 30 * time.Minute
)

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
		}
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
			s.logf("[units] scope=%s diverged at unit %d of %d: prev %s/%s/%s %q now %s/%s/%s %q",
				scope, i, len(units),
				prev.units[i].role, prev.units[i].ctype, prev.units[i].tool, prev.units[i].text,
				units[i].role, units[i].ctype, units[i].tool, units[i].text)
			return
		}
	}
	if len(prev.units) != len(units) {
		s.logf("[units] scope=%s shared prefix %d units, count changed %d -> %d", scope, limit, len(prev.units), len(units))
	}
}

// unitTrailReset drops the remembered sequences (the mode switch does not keep
// the views the trail describes).
func (s *Server) unitTrailReset() {
	s.unitMu.Lock()
	s.unitTrail = nil
	s.unitMu.Unlock()
}

