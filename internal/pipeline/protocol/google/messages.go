package google

import (
	"fmt"

	"billioncontext/internal/pipeline"
)

// Stage 3 of the Google parse: pair functionCall with functionResponse and
// merge adjacent same-role/same-type message or reasoning blocks.

type gMessage struct {
	role     string
	typ      pipeline.MessageType
	parts    []pipeline.ContentPart
	segments []gHashSegment
	images   int
	call     *gHashedCall
}

type gCallEntry struct {
	msg     *gMessage
	name    string
	id      string
	matched bool
}

func assembleGoogleMessages(blocks []*gHashedMessage) ([]*gMessage, error) {
	queues := make(map[string][]*gCallEntry)
	matchedByName := make(map[string][]*gCallEntry)
	var allCalls []*gCallEntry
	var out []*gMessage
	for _, block := range blocks {
		if block.result != nil {
			name, id := block.result.name, block.result.id
			queue := queues[name]
			if len(queue) > 0 {
				idx := -1
				if id != "" {
					for i, call := range queue {
						if call.id == id {
							idx = i
							break
						}
					}
					if idx < 0 {
						hasDifferentID := false
						for _, call := range queue {
							if call.id != "" {
								hasDifferentID = true
								break
							}
						}
						if hasDifferentID {
							return nil, fmt.Errorf("google: mismatched tool result id %q for function %q", id, name)
						}
						idx = 0
					}
				} else {
					idx = 0
				}
				call := queue[idx]
				queues[name] = append(queue[:idx], queue[idx+1:]...)
				call.matched = true
				matchedByName[name] = append(matchedByName[name], call)
				call.msg.segments = append(call.msg.segments, block.segments...)
				call.msg.parts = append(call.msg.parts, block.parts...)
				call.msg.images += block.images
				continue
			}
			matched := matchedByName[name]
			if len(matched) == 0 {
				return nil, fmt.Errorf("google: orphan tool result for function %q", name)
			}
			if id != "" {
				for _, call := range matched {
					if call.id == id {
						return nil, fmt.Errorf("google: duplicate tool result for call id %q", id)
					}
				}
				for _, call := range matched {
					if call.id != "" {
						return nil, fmt.Errorf("google: mismatched tool result id %q for function %q", id, name)
					}
				}
				return nil, fmt.Errorf("google: duplicate tool result for function %q", name)
			}
			return nil, fmt.Errorf("google: duplicate tool result for function %q", name)
		}
		if block.call != nil {
			msg := &gMessage{role: block.role, typ: block.typ, parts: block.parts, segments: block.segments, images: block.images, call: block.call}
			out = append(out, msg)
			call := &gCallEntry{msg: msg, name: block.call.tool.Name, id: block.call.tool.ID}
			queues[call.name] = append(queues[call.name], call)
			allCalls = append(allCalls, call)
			continue
		}
		out = append(out, &gMessage{role: block.role, typ: block.typ, parts: block.parts, segments: block.segments, images: block.images})
	}
	for _, call := range allCalls {
		if !call.matched {
			return nil, fmt.Errorf("google: missing tool result for function %q", call.name)
		}
	}
	merged := make([]*gMessage, 0, len(out))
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
