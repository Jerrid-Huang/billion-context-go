package openai

import (
	"fmt"

	"billioncontext/internal/pipeline"
)

// Stage 3 of the OpenAI parse: pair tool calls with their results and merge
// adjacent same-role/same-type message or reasoning blocks.

type openAIMessage struct {
	role     string
	typ      pipeline.MessageType
	parts    []pipeline.ContentPart
	segments []hashSegment
	images   int
	call     *hashedCall
}

type openAICallEntry struct {
	msg       *openAIMessage
	id        string
	name      string
	legacy    bool
	hasResult bool
}

func assembleOpenAIMessages(blocks []*hashedMessage) ([]*openAIMessage, error) {
	var out []*openAIMessage
	calls := make(map[string]*openAICallEntry)
	var callList []*openAICallEntry
	var legacyPending *openAICallEntry
	seenResults := make(map[string]bool)
	var unknownResults []string

	for _, block := range blocks {
		switch {
		case block.call != nil:
			call := block.call
			msg := &openAIMessage{role: block.role, typ: block.typ, parts: block.parts, segments: block.segments, images: block.images, call: call}
			out = append(out, msg)
			entry := &openAICallEntry{
				msg:    msg,
				id:     call.tool.ID,
				name:   call.tool.Name,
				legacy: call.tool.Kind == "function_call",
			}
			if entry.legacy {
				legacyPending = entry
			} else {
				if _, duplicate := calls[entry.id]; duplicate {
					return nil, fmt.Errorf("openai: duplicate tool call id %q", entry.id)
				}
				calls[entry.id] = entry
			}
			callList = append(callList, entry)
		case block.result != nil:
			result := block.result
			if result.legacy {
				if legacyPending == nil {
					return nil, fmt.Errorf("openai: orphan function result")
				}
				if legacyPending.hasResult {
					return nil, fmt.Errorf("openai: duplicate function result for function %q", legacyPending.name)
				}
				if result.name != legacyPending.name {
					return nil, fmt.Errorf("openai: function result name %q does not match function call %q", result.name, legacyPending.name)
				}
				legacyPending.msg.parts = append(legacyPending.msg.parts, block.parts...)
				legacyPending.msg.segments = append(legacyPending.msg.segments, block.segments...)
				legacyPending.msg.images += block.images
				legacyPending.hasResult = true
				legacyPending = nil
				continue
			}
			if seenResults[result.id] {
				return nil, fmt.Errorf("openai: duplicate tool result for tool_call_id %q", result.id)
			}
			seenResults[result.id] = true
			entry, ok := calls[result.id]
			if !ok {
				unknownResults = append(unknownResults, result.id)
				continue
			}
			entry.msg.parts = append(entry.msg.parts, block.parts...)
			entry.msg.segments = append(entry.msg.segments, block.segments...)
			entry.msg.images += block.images
			entry.hasResult = true
		default:
			out = append(out, &openAIMessage{role: block.role, typ: block.typ, parts: block.parts, segments: block.segments, images: block.images})
		}
	}

	var missing []string
	for _, entry := range callList {
		if entry.hasResult {
			continue
		}
		if entry.legacy {
			missing = append(missing, "function "+entry.name)
		} else {
			missing = append(missing, entry.id)
		}
	}
	if len(unknownResults) > 0 && len(missing) > 0 {
		return nil, fmt.Errorf("openai: mismatched tool_call_id: result(s) %q do not match missing call(s) %q", unknownResults, missing)
	}
	if len(unknownResults) > 0 {
		return nil, fmt.Errorf("openai: orphan tool result for unknown tool_call_id %q", unknownResults[0])
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("openai: missing tool result for tool call id %q", missing[0])
	}

	merged := make([]*openAIMessage, 0, len(out))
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
