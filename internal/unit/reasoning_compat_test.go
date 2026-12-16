package unit

import (
	"testing"

	"billioncontext/internal/core"
)

func reasoningTestPtr(s string) *string { return &s }

func TestReasoningIsItsOwnUnit(t *testing.T) {
	messages := []core.CoreMessage{
		{ID: "reason", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: reasoningTestPtr("think")},
		{ID: "call-a", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: reasoningTestPtr("{}"), ToolName: reasoningTestPtr("bash"), ToolCallID: reasoningTestPtr("a")},
		{ID: "call-b", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: reasoningTestPtr("{}"), ToolName: reasoningTestPtr("bash"), ToolCallID: reasoningTestPtr("b")},
		{ID: "result-a", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: reasoningTestPtr("ok"), ToolCallID: reasoningTestPtr("a")},
		{ID: "result-b", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: reasoningTestPtr("ok"), ToolCallID: reasoningTestPtr("b")},
	}
	units, sources, err := buildUnits(messages)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 3 {
		t.Fatalf("got %d units, want reasoning + two tool units", len(units))
	}
	if units[0].Kind != KindMessage || units[0].Message.ContentType != core.ContentReasoning {
		t.Fatalf("first unit is not the reasoning unit: %#v", units[0])
	}
	wantSources := [][]int{{0}, {1, 3}, {2, 4}}
	for i, want := range wantSources {
		got := sources[i]
		if len(got) != len(want) {
			t.Fatalf("unit %d sources = %v, want %v", i, got, want)
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("unit %d sources = %v, want %v", i, got, want)
			}
		}
	}
}
