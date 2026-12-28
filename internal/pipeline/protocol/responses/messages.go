package responses

import (
	"fmt"

	"billioncontext/internal/pipeline"
)

// Stage 3 of the Responses parse: pair function/custom calls with their output
// items and merge adjacent same-role/same-type message or reasoning blocks.

type rMessage struct {
	role     string
	typ      pipeline.MessageType
	parts    []pipeline.ContentPart
	segments []rHashSegment
	images   int
	call     *rHashedCall
}

func assembleResponsesMessages(blocks []*rHashedMessage) ([]*rMessage, error) {
	callBlocks := make(map[string]*rHashedMessage)
	resultBlocks := make(map[string]*rHashedMessage)
	for _, block := range blocks {
		if block.call != nil && block.requiresResult {
			id := block.call.tool.ID
			if _, exists := callBlocks[id]; exists {
				return nil, fmt.Errorf("responses: duplicate tool call for call_id %q", id)
			}
			callBlocks[id] = block
		}
		if block.result != nil {
			id := block.result.callID
			if _, exists := resultBlocks[id]; exists {
				return nil, fmt.Errorf("responses: duplicate tool result for call_id %q", id)
			}
			resultBlocks[id] = block
		}
	}
	for id, result := range resultBlocks {
		call, ok := callBlocks[id]
		if !ok {
			return nil, fmt.Errorf("responses: orphan tool result: mismatched call_id %q", id)
		}
		if call.call.tool.Kind != result.result.family {
			return nil, fmt.Errorf("responses: mismatched tool result type for call_id %q", id)
		}
	}
	for id := range callBlocks {
		if _, ok := resultBlocks[id]; !ok {
			return nil, fmt.Errorf("responses: tool call %q missing tool result", id)
		}
	}
	var out []*rMessage
	for _, block := range blocks {
		if block.call != nil {
			parts := append([]pipeline.ContentPart(nil), block.parts...)
			segments := append([]rHashSegment(nil), block.segments...)
			images := block.images
			if block.requiresResult {
				result := resultBlocks[block.call.tool.ID]
				parts = append(parts, result.parts...)
				segments = append(segments, result.segments...)
				images += result.images
			}
			out = append(out, &rMessage{role: block.role, typ: block.typ, parts: parts, segments: segments, images: images, call: block.call})
			continue
		}
		if block.result != nil {
			continue
		}
		out = append(out, &rMessage{role: block.role, typ: block.typ, parts: block.parts, segments: block.segments, images: block.images})
	}
	merged := make([]*rMessage, 0, len(out))
	for _, msg := range out {
		if (msg.typ == pipeline.MessageTypeMessage || msg.typ == pipeline.MessageTypeReasoning) && len(merged) > 0 {
			prev := merged[len(merged)-1]
			if prev.typ == msg.typ && prev.role == msg.role {
				prev.parts = append(prev.parts, msg.parts...)
				prev.segments = append(prev.segments, msg.segments...)
				prev.images += msg.images
				continue
			}
		}
		merged = append(merged, msg)
	}
	return merged, nil
}
