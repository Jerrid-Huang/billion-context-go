package server

import (
	"strings"
	"testing"
)

func TestParsePipelineCompressArgsShapes(t *testing.T) {
	ranges, err := parsePipelineCompressArgs(map[string]any{"content": "M0\u2013M1 topic\nline one\nline two"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0].StartRef != "m0" || ranges[0].EndRef != "m1" || ranges[0].Summary != "line one\nline two" {
		t.Fatalf("content shape = %#v", ranges)
	}
	ranges, err = parsePipelineCompressArgs(map[string]any{"startRef": " m0 ", "endRef": "m1", "summary": "legacy summary"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0].StartRef != " m0 " || ranges[0].EndRef != "m1" || ranges[0].Summary != "legacy summary" {
		t.Fatalf("legacy shape = %#v", ranges)
	}
	if _, err := parsePipelineCompressArgs(nil); err == nil || !strings.Contains(err.Error(), "arguments must be an object") {
		t.Fatalf("nil args error = %v", err)
	}
	if _, err := parsePipelineCompressArgs(map[string]any{"startRef": "m0", "summary": " "}); err == nil || !strings.Contains(err.Error(), "missing summary") {
		t.Fatalf("missing summary error = %v", err)
	}
	if _, err := parsePipelineCompressArgs(map[string]any{"content": "no range"}); err == nil || !strings.Contains(err.Error(), "no range line found") {
		t.Fatalf("no range error = %v", err)
	}
}

func TestParsePipelineCompressArgsJSONArray(t *testing.T) {
	ranges, err := parsePipelineCompressArgs(map[string]any{
		"content": `["m0-m1 topic\nfirst summary\nline two", "b2\nsecond summary"]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 {
		t.Fatalf("array ranges = %#v", ranges)
	}
	if ranges[0].StartRef != "m0" || ranges[0].EndRef != "m1" || ranges[0].Summary != "first summary\nline two" {
		t.Fatalf("first array range = %#v", ranges[0])
	}
	if ranges[1].StartRef != "b2" || ranges[1].EndRef != "" || ranges[1].Summary != "second summary" {
		t.Fatalf("second array range = %#v", ranges[1])
	}
	ranges, err = parsePipelineCompressArgs(map[string]any{
		"content": []any{
			"m3\nthird summary",
			map[string]any{"startRef": "m4", "endRef": "m5", "summary": "fourth summary"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 || ranges[0].StartRef != "m3" || ranges[1].StartRef != "m4" || ranges[1].EndRef != "m5" {
		t.Fatalf("mixed array ranges = %#v", ranges)
	}
	if _, err := parsePipelineCompressArgs(map[string]any{"content": "[not json"}); err == nil || !strings.Contains(err.Error(), "invalid JSON array content") {
		t.Fatalf("invalid array error = %v", err)
	}
	if _, err := parsePipelineCompressArgs(map[string]any{"content": "[]"}); err == nil || !strings.Contains(err.Error(), "no range line found") {
		t.Fatalf("empty array error = %v", err)
	}
}
