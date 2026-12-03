package summary

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"regexp"
	"strings"

	"billioncontext/internal/core"
)

// rangeLine matches one compress range header: an mNNNNN unit ref or a bN
// summary ref at either end, followed by an optional topic.
var rangeLine = regexp.MustCompile("(?i)^\\s*([mb][0-9]{1,7})\\s*(?:[\u2013\u2014~-]\\s*([mb][0-9]{1,7}))?\\s*(.*)$")

// ParseCompressArgs accepts the public tool shape (one content string) and
// the legacy object shape (startRef/endRef/summary/topic).
func ParseCompressArgs(args any, _ string) (core.CompressCall, error) {
	object, ok := args.(map[string]any)
	if !ok {
		return core.CompressCall{}, fmt.Errorf("arguments must be an object")
	}
	if content, ok := object["content"].(string); ok {
		return parseContent(content)
	}
	start := stringValue(object["startRef"])
	if start == "" {
		return core.CompressCall{}, fmt.Errorf("missing content")
	}
	spec := core.CompressRangeSpec{StartRef: start, EndRef: stringValue(object["endRef"]), Summary: stringValue(object["summary"])}
	if topic := stringValue(object["topic"]); topic != "" {
		spec.Topic = &topic
	}
	if limit, ok := intValue(object["summaryMaxChars"]); ok {
		spec.SummaryMaxChars = &limit
	}
	if strings.TrimSpace(spec.Summary) == "" {
		return core.CompressCall{}, fmt.Errorf("missing summary")
	}
	return core.CompressCall{Ranges: []core.CompressRangeSpec{spec}}, nil
}

func parseContent(content string) (core.CompressCall, error) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var ranges []core.CompressRangeSpec
	var current *core.CompressRangeSpec
	var body []string
	flush := func() {
		if current == nil {
			return
		}
		current.Summary = strings.TrimSpace(strings.Join(body, "\n"))
		ranges = append(ranges, *current)
		current = nil
		body = body[:0]
	}
	for _, line := range lines {
		m := rangeLine.FindStringSubmatch(line)
		if m != nil {
			flush()
			spec := core.CompressRangeSpec{StartRef: strings.ToLower(m[1]), EndRef: strings.ToLower(m[2])}
			if topic := strings.TrimSpace(m[3]); topic != "" {
				spec.Topic = &topic
			}
			current = &spec
			continue
		}
		if current != nil {
			body = append(body, line)
		}
	}
	flush()
	if len(ranges) == 0 {
		return core.CompressCall{}, fmt.Errorf("no range line found")
	}
	for _, spec := range ranges {
		if spec.Summary == "" {
			return core.CompressCall{}, fmt.Errorf("range %s has no summary", spec.StartRef)
		}
	}
	return core.CompressCall{Ranges: ranges}, nil
}

func stringValue(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}

func intValue(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case jsonkit.Number:
		n, err := v.Int64()
		return int(n), err == nil
	}
	return 0, false
}
