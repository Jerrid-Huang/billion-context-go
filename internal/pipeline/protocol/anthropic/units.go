package anthropic

import (
	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
)

// Stage 4 of the Anthropic parse: build units and hunit hashes, hoist the
// leading system message when it has no reasoning, and record trailing
// reasoning.

func buildAnthropicUnits(messages []*anthMessage) ([]pipeline.Hunit, []pipeline.CoreMessage, []pipeline.ContentPart, string) {
	units := make([]pipeline.Hunit, 0, len(messages))
	var pendingReasoning []pipeline.CoreMessage
	for _, msg := range messages {
		body, hashes := anthSegmentsToCoreMessage(msg.role, msg.typ, msg.parts, msg.segments)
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
			unit.Body.Type == pipeline.MessageTypeMessage && unit.Body.Role == "system" {
			systemParts = unit.Body.Parts
			systemRole = unit.Body.Role
			units = units[1:]
		}
	}
	return units, tail, systemParts, systemRole
}

func anthSegmentsToCoreMessage(role string, typ pipeline.MessageType, msgParts []pipeline.ContentPart, segments []anthHashSegment) (pipeline.CoreMessage, [][32]byte) {
	parts := append([]pipeline.ContentPart(nil), msgParts...)
	hashes := make([][32]byte, 0, len(segments))
	for _, seg := range segments {
		hashes = append(hashes, seg.hash)
	}
	return pipeline.CoreMessage{Role: role, Type: typ, Parts: parts}, hashes
}
