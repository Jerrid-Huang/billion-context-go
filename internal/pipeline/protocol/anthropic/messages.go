package anthropic

import (
	"fmt"

	"billioncontext/internal/pipeline"
)

// Stage 3 of the Anthropic parse: pair tool_use with tool_result and merge
// adjacent same-role/same-type message or reasoning blocks.

type anthMessage struct {
	role        string
	typ         pipeline.MessageType
	parts       []pipeline.ContentPart
	segments    []anthHashSegment
	images      int
	call        *anthHashedCall
	noMergePrev bool
}

type anthCallEntry struct {
	msg       *anthMessage
	id        string
	hasResult bool
}

func assembleAnthropicMessages(blocks []*anthHashedMessage) ([]*anthMessage, error) {
	calls := make(map[string]*anthCallEntry)
	var callOrder []string
	var out []*anthMessage
	for _, block := range blocks {
		if block.result != nil {
			entry, ok := calls[block.result.id]
			if !ok {
				return nil, fmt.Errorf("anthropic: tool_result %q does not match any tool_use", block.result.id)
			}
			if entry.hasResult {
				return nil, fmt.Errorf("anthropic: duplicate tool_result for tool_use %q", block.result.id)
			}
			entry.msg.parts = append(entry.msg.parts, block.parts...)
			entry.msg.segments = append(entry.msg.segments, block.segments...)
			entry.msg.images += block.images
			entry.hasResult = true
			continue
		}
		if block.call != nil {
			id := block.call.tool.ID
			if _, exists := calls[id]; exists {
				return nil, fmt.Errorf("anthropic: duplicate tool_use id %q", id)
			}
			msg := &anthMessage{
				role:        block.role,
				typ:         block.typ,
				parts:       block.parts,
				segments:    block.segments,
				images:      block.images,
				call:        block.call,
				noMergePrev: block.noMergePrev,
			}
			out = append(out, msg)
			calls[id] = &anthCallEntry{msg: msg, id: id}
			callOrder = append(callOrder, id)
			continue
		}
		out = append(out, &anthMessage{
			role:        block.role,
			typ:         block.typ,
			parts:       block.parts,
			segments:    block.segments,
			images:      block.images,
			noMergePrev: block.noMergePrev,
		})
	}
	for _, id := range callOrder {
		if !calls[id].hasResult {
			return nil, fmt.Errorf("anthropic: tool_use %q missing tool_result", id)
		}
	}
	merged := make([]*anthMessage, 0, len(out))
	for _, msg := range out {
		if (msg.typ == pipeline.MessageTypeMessage || msg.typ == pipeline.MessageTypeReasoning) && len(merged) > 0 {
			prev := merged[len(merged)-1]
			if !msg.noMergePrev && prev.typ == msg.typ && prev.role == msg.role {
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
