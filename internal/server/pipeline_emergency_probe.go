package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
	"billioncontext/internal/pipeline/session"
	"billioncontext/internal/pipeline/view"
)

// pipelineOverflowInstruction is appended at the end of every compression-only
// probe. It keeps the normal request prefix byte-for-byte and asks the model
// for compress blocks (mNNNNN/bN ranges), never tool calls.
var pipelineOverflowInstruction = strings.Join([]string{
	"Compression-only pass. The transcript above is the longest prefix of this conversation that fits the current probe budget; you are not talking to the user and must not continue the conversation.",
	"",
	"Decide which visible spans are safe to fold into summaries. Compress spans whose details have already been consumed or whose information density is low. Return one or more compress blocks in this single answer: each block becomes its own compress call, committed in the order you write them. Never compress the most recent turns or the current user request; they are not included in this probe.",
	"",
	"Do not call any tool. Answer in plain text using exactly this format, with no prose before the first block:",
	"mNNNNN\u2013mMMMMM optional topic",
	"summary text",
	"",
	"mNNNNN\u2013mMMMMM optional topic",
	"summary text",
	"Rules:",
	"- Emit every compress block you want committed in this answer; do not wait for another probe.",
	"- This pass exists to make the transcript fit. Prefer a few large, coherent ranges over many small ones; folding 50k-200k tokens in one block is normal when the detail is consumed and the summary can stay compact.",
	"- Do not fold a span if its summary would be nearly as long as the span. Leave that span raw.",
	"- Blocks must not overlap, and each block is committed as a separate compress call in order.",
	"- Use only refs from the 'Visible refs in this window' list at the end of this message. Tags elsewhere in the transcript may belong to already-compressed or protected messages and are NOT legal endpoints. Never invent a ref.",
	"- Both ends of a range must be refs from that visible list. A range may cover visible original messages and existing compressed blocks.",
	"- A legal range is a contiguous run of that visible list: if the list skips a ref number, that gap is already separate history. Split the fold into separate blocks around the gap instead of spanning it.",
	"- Keep tool calls and their results together in one range.",
	"- If a folded range contains an image, record that in its summary on one line, e.g. [image: png 400x300]. The pixels are restored by decompressing the folded span; the summary is the only remaining record that the image existed, so never drop it silently.",
	"- Each summary must be self-contained and preserve decisions, numbers, file paths, errors, and constraints.",
	"- You may return blocks or NONE. NONE means there is nothing worth folding in this window.",
}, "\n")

// pipelineVisibleRefList lists the refs (mN source unit or bN block) of every
// visible view element in [start,end) in view order.
func pipelineVisibleRefList(v view.View, start, end int) []string {
	if start < 0 {
		start = 0
	}
	if end > len(v.Elements) {
		end = len(v.Elements)
	}
	if end < start {
		return nil
	}
	refs := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		if ref := pipelineElementRef(v, i); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

func pipelineVisibleRefMap(v view.View, start, end int) map[string]bool {
	list := pipelineVisibleRefList(v, start, end)
	refs := make(map[string]bool, len(list))
	for _, ref := range list {
		refs[ref] = true
	}
	return refs
}

// pipelineRangeHasUnit reports whether [start,end) contains at least one
// original visible unit. Windows made only of existing blocks are not probed,
// because folding a block into another block without new source content would
// not make progress.
func pipelineRangeHasUnit(v view.View, start, end int) bool {
	if start < 0 {
		start = 0
	}
	if end > len(v.Elements) {
		end = len(v.Elements)
	}
	for i := start; i < end; i++ {
		if v.Elements[i].Unit >= 0 {
			return true
		}
	}
	return false
}

func pipelineWindowHasUnit(v view.View, w pipelineOverflowWindow) bool {
	return pipelineRangeHasUnit(v, w.start, w.count)
}

// pipelineProtectedEnd is the exclusive end of the compressible prefix: the
// newest user unit and everything after it stay out of the window sweep.
func pipelineProtectedEnd(v view.View) int {
	end := len(v.Elements)
	if v.LastUserUnit >= 0 && v.LastUserUnit < len(v.UnitElementAt) {
		if element := v.UnitElementAt[v.LastUserUnit]; element >= 0 {
			end = element
		}
	}
	if end < 0 {
		end = 0
	}
	if end > len(v.Elements) {
		end = len(v.Elements)
	}
	return end
}

func pipelineWindowUserRefCount(v view.View, start, end int) int {
	if start < 0 {
		start = 0
	}
	if end > len(v.Elements) {
		end = len(v.Elements)
	}
	n := 0
	for i := start; i < end; i++ {
		el := v.Elements[i]
		if el.Unit < 0 || el.Unit >= len(v.Hunits) {
			continue
		}
		u := v.Hunits[el.Unit].Unit
		if u == nil || u.Body == nil || u.Body.Role != "user" {
			continue
		}
		if pipelineElementRef(v, i) != "" {
			n++
		}
	}
	return n
}

func pipelineElementPrimaryRole(v view.View, element int) string {
	role := ""
	for _, message := range v.Messages {
		if message.ElementAt != element {
			continue
		}
		if message.Render.Type == pipeline.MessageTypeReasoning {
			continue
		}
		role = message.Render.Role
	}
	return role
}

func pipelineGoogleWireRole(role string) string {
	if role == "assistant" || role == "model" {
		return "model"
	}
	return "user"
}

// safePipelineWindowEnd avoids ending a probe inside a run of wire items that
// the renderer merges: Gemini merges adjacent same-role contents, and
// Responses merges adjacent user items. A window never cuts such a merged item.
func safePipelineWindowEnd(v view.View, start, count, max int, protocolName string) int {
	if start < 0 {
		start = 0
	}
	if count > max {
		count = max
	}
	if count > len(v.Elements) {
		count = len(v.Elements)
	}
	if count < start {
		count = start
	}
	switch protocolName {
	case "google":
		for count > start && count < len(v.Elements) {
			if pipelineGoogleWireRole(pipelineElementPrimaryRole(v, count-1)) == pipelineGoogleWireRole(pipelineElementPrimaryRole(v, count)) {
				count--
				continue
			}
			break
		}
	case "responses":
		for count > start && count < len(v.Elements) {
			if pipelineElementPrimaryRole(v, count-1) == "user" && pipelineElementPrimaryRole(v, count) == "user" {
				count--
				continue
			}
			break
		}
	}
	return count
}

func pipelineElementImages(v view.View, element int) int {
	if element < 0 || element >= len(v.Elements) {
		return 0
	}
	el := v.Elements[element]
	unitImages := func(unit int) int {
		if unit < 0 || unit >= len(v.Hunits) || v.Hunits[unit].Unit == nil {
			return 0
		}
		return v.Hunits[unit].Unit.Images
	}
	if el.Unit >= 0 {
		return unitImages(el.Unit)
	}
	// A matched block renders only its summary text; the images it covered are
	// no longer present in the outbound request.
	return 0
}

func pipelineViewImageCount(v view.View) int {
	total := 0
	for i := range v.Elements {
		total += pipelineElementImages(v, i)
	}
	return total
}

// pipelineElementChars estimates one view element's encoded size for window
// packing. The probe body is measured exactly with utf8.RuneCount when it is
// built; this estimate only chooses chunk boundaries.
func pipelineElementChars(v view.View, element int) int {
	size := 0
	for _, message := range v.Messages {
		if message.ElementAt != element {
			continue
		}
		size += len(message.Render.Tag) + 64
		for _, part := range message.Render.Parts {
			if len(part.Raw) > 0 {
				size += len(part.Raw)
			} else {
				size += len(part.Text)
			}
		}
	}
	return size
}

// pipelineWindowImages reports how many images one window still sends to the
// upstream. Matched blocks contribute zero because only their summary text is
// rendered.
func pipelineWindowImages(v view.View, w pipelineOverflowWindow) int {
	total := 0
	for element := w.start; element < w.count && element < len(v.Elements); element++ {
		total += pipelineElementImages(v, element)
	}
	return total
}

// splitPipelineOverflowWindows packs contiguous view elements into chunks whose
// estimated encoded size stays under charBudget and whose image count stays
// under maxImages. Boundaries follow view element units, and chunks cover
// [start,end) without gaps.
func splitPipelineOverflowWindows(v view.View, start, end, charBudget, maxImages, maxWindows int, protocolName string) []pipelineOverflowWindow {
	if charBudget < 1 {
		charBudget = 1
	}
	if maxImages < 1 {
		maxImages = 1
	}
	if start < 0 {
		start = 0
	}
	if end > len(v.Elements) {
		end = len(v.Elements)
	}
	windows := make([]pipelineOverflowWindow, 0, 8)
	for pos := start; pos < end && (maxWindows <= 0 || len(windows) < maxWindows); {
		aligned := pos
		used := 0
		images := 0
		next := aligned
		for next < end {
			size := pipelineElementChars(v, next)
			if used+size > charBudget && next > aligned {
				break
			}
			msgImages := pipelineElementImages(v, next)
			if images+msgImages > maxImages && next > aligned {
				break
			}
			used += size
			images += msgImages
			next++
		}
		count := safePipelineWindowEnd(v, aligned, next, end, protocolName)
		if count <= aligned {
			count = aligned + 1
			if count > end {
				break
			}
		}
		refs := pipelineVisibleRefMap(v, aligned, count)
		if len(refs) > 0 {
			windows = append(windows, pipelineOverflowWindow{start: aligned, count: count, refs: refs})
		}
		if count <= pos {
			break
		}
		pos = count
	}
	return windows
}

type pipelineJSONSet struct {
	key   string
	value []byte
}

// rewritePipelineJSONObject keeps the original top-level field order and raw
// values, drops removed keys, replaces the last occurrence of set keys, and
// appends set keys that were not originally present.
func rewritePipelineJSONObject(body []byte, remove map[string]bool, set []pipelineJSONSet) ([]byte, error) {
	fields, err := rawjson.ObjectFields(body)
	if err != nil {
		return nil, err
	}
	setMap := make(map[string][]byte, len(set))
	for _, item := range set {
		setMap[item.key] = item.value
	}
	last := make(map[string]int, len(fields))
	for i := range fields {
		last[fields[i].Key] = i
	}
	seen := make(map[string]bool, len(set))
	out := make([]byte, 0, len(body)+64)
	out = append(out, '{')
	first := true
	emit := func(keyRaw, value []byte) {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, keyRaw...)
		out = append(out, ':')
		out = append(out, value...)
	}
	for i := range fields {
		field := fields[i]
		if remove[field.Key] {
			continue
		}
		if value, ok := setMap[field.Key]; ok {
			if i != last[field.Key] || seen[field.Key] {
				continue
			}
			emit(field.KeyRaw, value)
			seen[field.Key] = true
			continue
		}
		emit(field.KeyRaw, field.ValueRaw)
	}
	for _, item := range set {
		if seen[item.key] {
			continue
		}
		emit(jsonkit.AppendString(nil, item.key), item.value)
		seen[item.key] = true
	}
	out = append(out, '}')
	return out, nil
}

func buildPipelineJSONObject(set []pipelineJSONSet) ([]byte, error) {
	return rewritePipelineJSONObject([]byte("{}"), nil, set)
}

// buildPipelineProbeBody renders the current compressed view (a window prefix,
// or the whole view for the final full-context probe) followed by the
// compression-only instruction. The probe strips tools and disables streaming
// and leaves the request's reasoning/thinking configuration unchanged. Output
// token limits are omitted where the protocol allows it; Anthropic's required
// max_tokens keeps the original request value.
func buildPipelineProbeBody(sess *session.Session, protocolName string, start, count int, full bool, feedback string, allowedStart, allowedEnd int) ([]byte, error) {
	if sess == nil || sess.Protocol == nil {
		return nil, fmt.Errorf("overflow: no pipeline session for this probe")
	}
	v := sess.View
	out := make([]view.Message, 0, len(v.Messages)+1)
	if full {
		out = append(out, v.Messages...)
	} else {
		if start < 0 {
			start = 0
		}
		if count < start {
			count = start
		}
		for _, message := range v.Messages {
			if message.ElementAt >= start && message.ElementAt < count {
				out = append(out, message)
			}
		}
	}
	instruction := pipelineOverflowInstruction
	if feedback != "" {
		instruction += "\n\nThe previous compression attempt was rejected: " + feedback + "\nReturn only valid, fully visible ranges."
	}
	if refs := pipelineVisibleRefList(v, allowedStart, allowedEnd); len(refs) > 0 {
		instruction += "\n\nVisible refs in this window (use only these): " + strings.Join(refs, ", ")
	}
	out = append(out, view.Message{
		Render: protocol.RenderMessage{
			Role:  "user",
			Type:  pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Text: instruction}},
		},
		UnitOf:    -1,
		ElementAt: -1,
	})
	probe := &session.Session{Protocol: sess.Protocol, View: view.View{Messages: out}, SystemText: sess.SystemText}
	body, err := probe.Render()
	if err != nil {
		return nil, err
	}
	return rewritePipelineProbeBody(body, protocolName)
}

// rewritePipelineProbeBody turns one rendered view body into a compression-only
// non-streaming probe body.
func rewritePipelineProbeBody(body []byte, protocolName string) ([]byte, error) {
	switch protocolName {
	case "openai":
		remove := map[string]bool{
			"max_completion_tokens": true,
			"max_tokens":            true,
			"stream_options":        true,
			"tools":                 true,
			"tool_choice":           true,
			"parallel_tool_calls":   true,
			"function_call":         true,
			"functions":             true,
			"response_format":       true,
		}
		set := []pipelineJSONSet{
			{key: "stream", value: []byte("false")},
			{key: "n", value: []byte("1")},
		}
		return rewritePipelineJSONObject(body, remove, set)
	case "anthropic":
		remove := map[string]bool{
			"tools":       true,
			"tool_choice": true,
		}
		set := []pipelineJSONSet{
			{key: "stream", value: []byte("false")},
		}
		return rewritePipelineJSONObject(body, remove, set)
	case "google":
		var generation []byte
		fields, err := rawjson.ObjectFields(body)
		if err != nil {
			return nil, err
		}
		for i := range fields {
			if fields[i].Key != "generationConfig" {
				continue
			}
			trimmed := bytes.TrimSpace(fields[i].ValueRaw)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				generation, err = rewritePipelineJSONObject(fields[i].ValueRaw, map[string]bool{"maxOutputTokens": true}, []pipelineJSONSet{
					{key: "candidateCount", value: []byte("1")},
				})
				if err != nil {
					generation = nil
				}
			}
		}
		if generation == nil {
			generation, err = buildPipelineJSONObject([]pipelineJSONSet{
				{key: "candidateCount", value: []byte("1")},
			})
			if err != nil {
				return nil, err
			}
		}
		remove := map[string]bool{
			"tools":         true,
			"toolConfig":    true,
			"cachedContent": true,
			"stream":        true,
			"streamOptions": true,
		}
		return rewritePipelineJSONObject(body, remove, []pipelineJSONSet{{key: "generationConfig", value: generation}})
	case "responses":
		remove := map[string]bool{
			"max_tokens":            true,
			"max_output_tokens":     true,
			"max_completion_tokens": true,
			"stream_options":        true,
			"instructions":          true,
			"tools":                 true,
			"tool_choice":           true,
			"parallel_tool_calls":   true,
			"max_tool_calls":        true,
		}
		set := []pipelineJSONSet{
			{key: "stream", value: []byte("false")},
		}
		return rewritePipelineJSONObject(body, remove, set)
	default:
		return nil, fmt.Errorf("overflow: unsupported protocol %q", protocolName)
	}
}

func pipelineTruncateForLog(text string, max int) string {
	if len(text) <= max {
		return text
	}
	return text[:max] + "..."
}

var (
	pipelineOverflowRefPattern = regexp.MustCompile("m[0-9]{1,9}")
)

// pipelineOverflowText is one parsed compression-only answer.
type pipelineOverflowText struct {
	ranges    []pipelineRangeSpec
	hasRanges bool
}

// parsePipelineOverflowAnswer reads one compression-only answer.
func parsePipelineOverflowAnswer(text string) (pipelineOverflowText, error) {
	var answer pipelineOverflowText
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return answer, fmt.Errorf("empty compression answer")
	}
	if strings.HasPrefix(trimmed, "{") {
		var object map[string]any
		if jsonkit.Unmarshal([]byte(trimmed), &object) == nil {
			if content, ok := object["content"].(string); ok {
				trimmed = strings.TrimSpace(content)
			}
		}
	}
	if strings.HasPrefix(trimmed, "```") {
		if end := strings.LastIndex(trimmed, "```"); end > 3 {
			trimmed = strings.TrimSpace(trimmed[3:end])
			trimmed = strings.TrimPrefix(trimmed, "text")
			trimmed = strings.TrimSpace(trimmed)
		}
	}
	if trimmed == "" || strings.EqualFold(trimmed, "NONE") {
		return answer, nil
	}
	ranges, err := parsePipelineCompressContent(trimmed)
	if err != nil {
		if pipelineOverflowRefPattern.MatchString(trimmed) {
			return answer, err
		}
		// Prose without refs is a normal no-range answer, not a parse error.
		return answer, nil
	}
	answer.ranges = ranges
	answer.hasRanges = len(ranges) > 0
	return answer, nil
}

// pipelineProbeAnswerText extracts the plain-text assistant answer from one
// successful non-streaming probe response.
func pipelineProbeAnswerText(protocolName string, body []byte) (string, error) {
	switch protocolName {
	case "openai":
		var parsed openAIUpstreamResponse
		if err := jsonkit.Unmarshal(body, &parsed); err != nil {
			return "", err
		}
		if len(parsed.Choices) == 0 {
			return "", fmt.Errorf("no choices")
		}
		return openAIContentText(parsed.Choices[0].Message.Content), nil
	case "anthropic":
		var message upstreamMessage
		if err := jsonkit.Unmarshal(body, &message); err != nil {
			return "", err
		}
		var text strings.Builder
		for _, raw := range message.Content {
			var block contentBlock
			if err := jsonkit.Unmarshal(raw, &block); err != nil {
				continue
			}
			if block.Type == "text" {
				text.WriteString(block.Text)
			}
		}
		if text.Len() == 0 {
			return "", fmt.Errorf("no text content")
		}
		return text.String(), nil
	case "google":
		var parsed googleResponseContent
		if err := jsonkit.Unmarshal(body, &parsed); err != nil || len(parsed.Candidates) == 0 || parsed.Candidates[0].Content == nil {
			return "", nil
		}
		var out strings.Builder
		for _, part := range parsed.Candidates[0].Content.Parts {
			if part.Text != nil {
				out.WriteString(*part.Text)
			}
		}
		return out.String(), nil
	case "responses":
		var envelope struct {
			Output []struct {
				Type    string             `json:"type"`
				Role    string             `json:"role"`
				Content jsonkit.RawMessage `json:"content"`
			} `json:"output"`
		}
		if err := jsonkit.Unmarshal(body, &envelope); err != nil {
			return "", err
		}
		var text strings.Builder
		for _, item := range envelope.Output {
			if item.Type != "" && item.Type != "message" {
				continue
			}
			var direct string
			if jsonkit.Unmarshal(item.Content, &direct) == nil {
				text.WriteString(direct)
				continue
			}
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if jsonkit.Unmarshal(item.Content, &parts) != nil {
				continue
			}
			for _, part := range parts {
				if part.Type == "output_text" || part.Type == "text" {
					text.WriteString(part.Text)
				}
			}
		}
		if text.Len() == 0 {
			return "", fmt.Errorf("no text content")
		}
		return text.String(), nil
	default:
		return "", fmt.Errorf("overflow: unsupported protocol %q", protocolName)
	}
}

// postPipelineEmergencyProbe posts one probe through the original request's
// headers, path and upstream origin, retrying transport errors and retryable
// statuses exactly like the old overflow loop. A context-overflow status is
// returned immediately because it drives the budget backoff.
func (s *Server) postPipelineEmergencyProbe(r *http.Request, body []byte, protocolName string) (int, []byte, error) {
	proc := s.beginInflight(scopeFromRequest(r), "probe")
	defer s.endInflight(proc)
	var last error
	for attempt := 0; attempt < overflowRetryLimit; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 200 * time.Millisecond)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return 0, nil, r.Context().Err()
			case <-timer.C:
			}
		}
		if err := r.Context().Err(); err != nil {
			return 0, nil, err
		}
		var (
			resp *http.Response
			err  error
		)
		switch protocolName {
		case "google":
			resp, err = s.postUpstreamPathQuery(r, body, googleUpstreamPath(r.URL.Path), googleUpstreamQuery(r.URL.Query()))
		case "openai":
			resp, err = s.postUpstreamPath(r, body, wirePath(r, openAIChatPath))
		case "responses":
			resp, err = s.postUpstreamPath(r, body, wirePath(r, responsesUpstreamPath))
		default:
			resp, err = s.postUpstreamPath(r, body, wirePath(r, messagesPath))
		}
		if err != nil {
			if ctxErr := r.Context().Err(); ctxErr != nil {
				return 0, nil, ctxErr
			}
			last = err
			continue
		}
		data, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			last = readErr
			continue
		}
		if isContextOverflow(resp.StatusCode, data) || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
			return resp.StatusCode, data, nil
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			last = fmt.Errorf("status %d: %s", resp.StatusCode, pipelineTruncateForLog(string(data), 200))
			continue
		}
		return resp.StatusCode, data, nil
	}
	if last == nil {
		last = fmt.Errorf("probe failed")
	}
	return 0, nil, last
}
