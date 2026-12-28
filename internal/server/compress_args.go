package server

import (
	"fmt"
	"regexp"
	"strings"

	"billioncontext/internal/jsonkit"
)

// compressRangeLine matches one compress range header: an mNNNNN unit ref or
// a bN summary ref at either end, followed by an optional topic.
var compressRangeLine = regexp.MustCompile("(?i)^\\s*([mb][0-9]{1,7})\\s*(?:[\u2013\u2014~-]\\s*([mb][0-9]{1,7}))?\\s*(.*)$")

// parsePipelineCompressArgs accepts the public tool shape (one content string)
// and the legacy object shape (startRef/endRef/summary/topic). It returns the
// ranges in the same form the pipeline consumes. content may also be a JSON
// array (or a string holding a JSON array) of block strings or objects, for
// gateways that stringify arrays.
func parsePipelineCompressArgs(args any) ([]pipelineRangeSpec, error) {
	object, ok := args.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("arguments must be an object")
	}
	if content, ok := object["content"]; ok {
		switch value := content.(type) {
		case string:
			return parsePipelineCompressContent(value)
		case []any:
			return parsePipelineCompressArray(value)
		}
	}
	start := compressStringValue(object["startRef"])
	if start == "" {
		return nil, fmt.Errorf("missing content")
	}
	spec := pipelineRangeSpec{StartRef: start, EndRef: compressStringValue(object["endRef"]), Summary: compressStringValue(object["summary"])}
	if strings.TrimSpace(spec.Summary) == "" {
		return nil, fmt.Errorf("missing summary")
	}
	return []pipelineRangeSpec{spec}, nil
}

func parsePipelineCompressContent(content string) ([]pipelineRangeSpec, error) {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "[") {
		var items []any
		if err := jsonkit.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("invalid JSON array content: %w", err)
		}
		return parsePipelineCompressArray(items)
	}
	return parsePipelineCompressBlocks(content)
}

func parsePipelineCompressArray(items []any) ([]pipelineRangeSpec, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("no range line found")
	}
	var ranges []pipelineRangeSpec
	for _, item := range items {
		switch value := item.(type) {
		case string:
			parsed, err := parsePipelineCompressBlocks(value)
			if err != nil {
				return nil, err
			}
			ranges = append(ranges, parsed...)
		case map[string]any:
			start := compressStringValue(value["startRef"])
			if start == "" {
				return nil, fmt.Errorf("content array object missing startRef")
			}
			spec := pipelineRangeSpec{StartRef: start, EndRef: compressStringValue(value["endRef"]), Summary: compressStringValue(value["summary"])}
			if strings.TrimSpace(spec.Summary) == "" {
				return nil, fmt.Errorf("missing summary")
			}
			ranges = append(ranges, spec)
		default:
			return nil, fmt.Errorf("content array items must be block strings or objects")
		}
	}
	if len(ranges) == 0 {
		return nil, fmt.Errorf("no range line found")
	}
	return ranges, nil
}

func parsePipelineCompressBlocks(content string) ([]pipelineRangeSpec, error) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var ranges []pipelineRangeSpec
	var current *pipelineRangeSpec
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
		m := compressRangeLine.FindStringSubmatch(line)
		if m != nil {
			flush()
			current = &pipelineRangeSpec{StartRef: strings.ToLower(m[1]), EndRef: strings.ToLower(m[2])}
			continue
		}
		if current != nil {
			body = append(body, line)
		}
	}
	flush()
	if len(ranges) == 0 {
		return nil, fmt.Errorf("no range line found")
	}
	for _, spec := range ranges {
		if spec.Summary == "" {
			return nil, fmt.Errorf("range %s has no summary", spec.StartRef)
		}
	}
	return ranges, nil
}

func compressStringValue(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}
