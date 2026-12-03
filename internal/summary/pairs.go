package summary

import "billioncontext/internal/core"

// widenReasoningPairs keeps a reasoning part together with the assistant turn
// it belongs to. Strict providers reject a history that ships reasoning
// without its response (or the reverse), the kernel pulls the orphan half into
// the range before folding (kernel/src/reasoning-pairs.ts).
func widenReasoningPairs(start, end int, messages []core.CoreMessage) (int, int) {
	if start > end {
		return start, end
	}
	newStart, newEnd := start, end
	for i := start; i <= end && i < len(messages); i++ {
		message := messages[i]
		if message.ContentType == core.ContentReasoning {
			j := i
			for j+1 < len(messages) && messages[j+1].ContentType == core.ContentReasoning {
				j++
			}
			if j+1 < len(messages) && isAssistantContent(messages[j+1]) {
				burst := j + 1
				for burst+1 < len(messages) && isAssistantContent(messages[burst+1]) {
					burst++
				}
				if burst > newEnd {
					newEnd = burst
				}
			}
		}
		if isAssistantContent(message) {
			k := i - 1
			for k >= 0 && messages[k].ContentType == core.ContentReasoning {
				k--
			}
			if runStart := k + 1; runStart < i && runStart < newStart {
				newStart = runStart
			}
		}
	}
	return newStart, newEnd
}

func isAssistantContent(message core.CoreMessage) bool {
	if message.Role != core.RoleAssistant {
		return false
	}
	return message.ContentType == core.ContentText || message.ContentType == core.ContentToolCall
}

// buildToolPairExtremes records where each toolCallId lives. A legal history
// can interleave unrelated messages between a call and its result, so pairing
// is id-exact: every message claiming the id widens to the extremes.
func buildToolPairExtremes(messages []core.CoreMessage) map[string][2]int {
	extremes := make(map[string][2]int, len(messages))
	for i := range messages {
		id := messages[i].ToolCallID
		if id == nil || *id == "" {
			continue
		}
		current, ok := extremes[*id]
		if !ok {
			extremes[*id] = [2]int{i, i}
			continue
		}
		if i < current[0] {
			current[0] = i
		}
		if i > current[1] {
			current[1] = i
		}
		extremes[*id] = current
	}
	return extremes
}

func widenToolPairs(start, end int, messages []core.CoreMessage, extremes map[string][2]int) (int, int) {
	newStart, newEnd := start, end
	settled := make(map[string]bool, newEnd-newStart+1)
	for changed := true; changed; {
		changed = false
		for i := newStart; i <= newEnd && i < len(messages); i++ {
			id := messages[i].ToolCallID
			if id == nil || *id == "" || settled[*id] {
				continue
			}
			if messages[i].ToolName != nil && *messages[i].ToolName == "compress" {
				continue
			}
			settled[*id] = true
			ext, ok := extremes[*id]
			if !ok {
				continue
			}
			if ext[0] < newStart {
				newStart = ext[0]
				changed = true
			}
			if ext[1] > newEnd {
				newEnd = ext[1]
				changed = true
			}
		}
	}
	return newStart, newEnd
}

// widenRange composes both adjustments to a fixpoint, the way the kernel does:
// reasoning may pull in a tool call whose result then extends the range, and a
// tool pair may pull in a call whose preceding reasoning is then drawn in. The
// passes only ever widen.
func widenRange(start, end int, messages []core.CoreMessage) (int, int) {
	extremes := buildToolPairExtremes(messages)
	from, to := start, end
	for pass := 0; pass < 2; pass++ {
		reasoningFrom, reasoningTo := widenReasoningPairs(from, to, messages)
		toolFrom, toolTo := widenToolPairs(reasoningFrom, reasoningTo, messages, extremes)
		changed := toolFrom != from || toolTo != to
		from, to = toolFrom, toolTo
		if !changed {
			break
		}
	}
	return from, to
}

// closeToolPairsAround pulls a tool pair's earlier half into the protected zone
// when its later half already sits inside: a zone that splits a call from its
// result leaves the fold with an orphan half, which strict wire validators
// reject (kernel/src/recommend.ts:78 pair gap #2886).
func closeToolPairsAround(messages []core.CoreMessage, from int) int {
	if from <= 0 || from >= len(messages) {
		return from
	}
	inside := make(map[string]bool)
	for i := from; i < len(messages); i++ {
		if messages[i].ToolCallID != nil {
			inside[*messages[i].ToolCallID] = true
		}
	}
	for i := from - 1; i >= 0; i-- {
		if messages[i].ToolCallID == nil || !inside[*messages[i].ToolCallID] {
			continue
		}
		from = i
	}
	return from
}
