package openai

import (
	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
)

// Stage 4 of the OpenAI parse: build units and hunit hashes, hoist the leading
// system/developer message (only when it has no reasoning), and record trailing
// reasoning.

func buildOpenAIUnits(messages []*openAIMessage) ([]pipeline.Hunit, []pipeline.CoreMessage, []pipeline.ContentPart, string) {
	units := make([]pipeline.Hunit, 0, len(messages))
	var pendingReasoning []pipeline.CoreMessage
	for _, msg := range messages {
		body := pipeline.CoreMessage{Role: msg.role, Type: msg.typ, Parts: msg.parts}
		partHashes := segmentHashes(msg.segments)
		if msg.call != nil {
			body.ToolCall = msg.call.tool
		}
		if msg.typ == pipeline.MessageTypeReasoning {
			pendingReasoning = append(pendingReasoning, body)
			continue
		}
		var toolHash *[32]byte
		if msg.call != nil {
			h := msg.call.hash
			toolHash = &h
		}
		unit := &pipeline.Unit{Reasonings: pendingReasoning, Body: &body, Images: msg.images}
		pendingReasoning = nil
		units = append(units, pipeline.Hunit{Unit: unit, Hash: identity.UnitHash(msg.typ, msg.role, toolHash, partHashes)})
	}
	tail := pendingReasoning
	var systemParts []pipeline.ContentPart
	systemRole := ""
	if len(units) > 0 {
		unit := units[0].Unit
		if unit != nil && unit.Body != nil && len(unit.Reasonings) == 0 &&
			unit.Body.Type == pipeline.MessageTypeMessage &&
			(unit.Body.Role == "system" || unit.Body.Role == "developer") {
			systemParts = unit.Body.Parts
			systemRole = unit.Body.Role
			units = units[1:]
		}
	}
	return units, tail, systemParts, systemRole
}

func segmentHashes(segments []hashSegment) [][32]byte {
	hashes := make([][32]byte, 0, len(segments))
	for _, seg := range segments {
		if seg.hashed {
			hashes = append(hashes, seg.hash)
		}
	}
	return hashes
}

func hoistableSystemUnit(hunit pipeline.Hunit) bool {
	unit := hunit.Unit
	if unit == nil || unit.Body == nil || len(unit.Reasonings) != 0 {
		return false
	}
	role := unit.Body.Role
	return unit.Body.Type == pipeline.MessageTypeMessage && (role == "system" || role == "developer")
}
