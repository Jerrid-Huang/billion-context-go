package server

import (
	"testing"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
)

func flatViewStrPtr(s string) *string { return &s }

func TestFlatViewAddsEmptyThinkingToSplitToolUnits(t *testing.T) {
	reason := core.CoreMessage{ID: "reason", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: flatViewStrPtr("think")}
	callA := core.CoreMessage{ID: "call-a", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: flatViewStrPtr("{}"), ToolName: flatViewStrPtr("bash"), ToolCallID: flatViewStrPtr("a")}
	callA.ReasoningPresent = true
	callB := core.CoreMessage{ID: "call-b", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: flatViewStrPtr("{}"), ToolName: flatViewStrPtr("bash"), ToolCallID: flatViewStrPtr("b")}
	callB.ReasoningPresent = true
	resultA := core.CoreMessage{ID: "result-a", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: flatViewStrPtr("ok"), ToolCallID: flatViewStrPtr("a")}
	resultB := core.CoreMessage{ID: "result-b", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: flatViewStrPtr("ok"), ToolCallID: flatViewStrPtr("b")}
	messages := []core.CoreMessage{reason, callA, callB, resultA, resultB}
	view, err := buildFlatViewClean(messages, flatledger.New(nil), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Messages) != 6 {
		t.Fatalf("view has %d messages, want 6 (reasoning + call/result pair + synthetic thinking + call/result pair): %#v", len(view.Messages), view.Messages)
	}
	wantTypes := []core.MessageContentType{
		core.ContentReasoning,
		core.ContentToolCall,
		core.ContentToolResult,
		core.ContentReasoning,
		core.ContentToolCall,
		core.ContentToolResult,
	}
	wantUnit := []int{0, 0, 0, 1, 1, 1}
	for i, message := range view.Messages {
		if message.ContentType != wantTypes[i] {
			t.Fatalf("message %d content type = %q, want %q", i, message.ContentType, wantTypes[i])
		}
		if view.UnitOf[i] != wantUnit[i] {
			t.Fatalf("message %d unit = %d, want %d", i, view.UnitOf[i], wantUnit[i])
		}
	}
	if view.Messages[0].TextBody() != "think" {
		t.Fatalf("first reasoning = %q, want think", view.Messages[0].TextBody())
	}
	for _, index := range []int{3} {
		if view.Messages[index].TextBody() != "" || !view.Messages[index].ReasoningPresent {
			t.Fatalf("synthetic thinking at %d = %#v, want empty reasoning placeholder", index, view.Messages[index])
		}
	}
	wantRefs := []int{0, 3}
	for i, want := range wantRefs {
		if view.RefAt[i] != want {
			t.Fatalf("RefAt[%d] = %d, want %d", i, view.RefAt[i], want)
		}
	}
}

func TestFlatViewSkipsEmptyThinkingWithoutReasoning(t *testing.T) {
	call := core.CoreMessage{ID: "call-a", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: flatViewStrPtr("{}"), ToolName: flatViewStrPtr("bash"), ToolCallID: flatViewStrPtr("a")}
	result := core.CoreMessage{ID: "result-a", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: flatViewStrPtr("ok"), ToolCallID: flatViewStrPtr("a")}
	view, err := buildFlatViewClean([]core.CoreMessage{call, result}, flatledger.New(nil), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Messages) != 2 {
		t.Fatalf("view has %d messages, want call + result without a synthetic thinking message: %#v", len(view.Messages), view.Messages)
	}
}

func TestFlatViewRepresentsReasoningOnlyAndEmptySegments(t *testing.T) {
	u1 := core.CoreMessage{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("u")}
	reason := core.CoreMessage{ID: "r", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: flatViewStrPtr("only")}
	u2 := core.CoreMessage{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("v")}

	withReasoning, err := buildFlatViewClean([]core.CoreMessage{u1, reason, u2}, flatledger.New(nil), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	withoutReasoning, err := buildFlatViewClean([]core.CoreMessage{u1, u2}, flatledger.New(nil), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	if len(withReasoning.Elements) != len(withoutReasoning.Elements) || len(withReasoning.Elements) != 3 {
		t.Fatalf("elements = %d and %d, want 3 each", len(withReasoning.Elements), len(withoutReasoning.Elements))
	}
	for i := range withReasoning.Elements {
		if withReasoning.Elements[i] != withoutReasoning.Elements[i] {
			t.Fatalf("element %d differs between reasoning-only and empty segment", i)
		}
	}
}
