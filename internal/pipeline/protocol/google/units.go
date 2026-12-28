package google

import (
	"strings"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
)

// Stage 4 of the Google parse: build units and hunit hashes, hoist the leading
// system message when it has no reasoning, and record trailing reasoning.

func buildGoogleUnits(messages []*gMessage) ([]pipeline.Hunit, []pipeline.CoreMessage, []pipeline.ContentPart, string) {
	units := make([]pipeline.Hunit, 0, len(messages))
	var pendingReasoning []pipeline.CoreMessage
	for _, msg := range messages {
		body := pipeline.CoreMessage{Role: msg.role, Type: msg.typ, Parts: msg.parts}
		hashes := gSegmentHashes(msg.segments)
		if msg.typ == pipeline.MessageTypeReasoning {
			pendingReasoning = append(pendingReasoning, body)
			continue
		}
		var toolHash *[32]byte
		if msg.call != nil {
			body.ToolCall = msg.call.tool
			h := msg.call.hash
			toolHash = &h
		}
		unit := &pipeline.Unit{Reasonings: pendingReasoning, Body: &body, Images: msg.images}
		pendingReasoning = nil
		units = append(units, pipeline.Hunit{Unit: unit, Hash: identity.UnitHash(msg.typ, msg.role, toolHash, hashes)})
	}
	tail := pendingReasoning
	var systemParts []pipeline.ContentPart
	systemRole := ""
	if len(units) > 0 {
		unit := units[0].Unit
		if unit != nil && unit.Body != nil && len(unit.Reasonings) == 0 &&
			unit.Body.Type == pipeline.MessageTypeMessage && strings.EqualFold(unit.Body.Role, "system") {
			systemParts = unit.Body.Parts
			systemRole = unit.Body.Role
			units = units[1:]
		}
	}
	return units, tail, systemParts, systemRole
}

func gSegmentHashes(segments []gHashSegment) [][32]byte {
	hashes := make([][32]byte, 0, len(segments))
	for _, seg := range segments {
		if seg.hashed {
			hashes = append(hashes, seg.hash)
		}
	}
	return hashes
}
