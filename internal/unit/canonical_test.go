package unit

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"billioncontext/internal/core"
)

func canonicalIDs(t *testing.T, messages []core.CoreMessage) []string {
	t.Helper()
	table, err := BuildTable(messages)
	if err != nil {
		t.Fatal(err)
	}
	return append([]string(nil), table.IDs...)
}

func canonicalSame(t *testing.T, label string, left, right []string) {
	t.Helper()
	if len(left) != len(right) {
		t.Fatalf("%s: unit count %d != %d", label, len(left), len(right))
	}
	for i := range left {
		if left[i] != right[i] {
			t.Fatalf("%s: unit %d differs", label, i)
		}
	}
}

func TestReasoningAttachmentDoesNotChangeIdentity(t *testing.T) {
	withReasoning := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("hello")},
		{ID: "r1", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: unitStr("think")},
		{ID: "a2", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("world")},
		{ID: "r2", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: unitStr("tail")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("next")},
	}
	withoutReasoning := []core.CoreMessage{
		withReasoning[0], withReasoning[1], withReasoning[3], withReasoning[5],
	}
	with := canonicalIDs(t, withReasoning)
	without := canonicalIDs(t, withoutReasoning)
	canonicalSame(t, "reasoning removal", with, without)

	table, err := BuildTable(withReasoning)
	if err != nil {
		t.Fatal(err)
	}
	if got := table.Messages(1); len(got) != 4 {
		t.Fatalf("assistant unit sources = %v, want both texts and both reasoning messages", got)
	}
}

func TestReasoningOnlyAndEmptySegmentsUseSamePlaceholder(t *testing.T) {
	withReasoning := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
		{ID: "r1", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: unitStr("only")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("v")},
	}
	empty := []core.CoreMessage{withReasoning[0], withReasoning[2]}
	with := canonicalIDs(t, withReasoning)
	without := canonicalIDs(t, empty)
	canonicalSame(t, "reasoning-only segment", with, without)
}

func TestBlankAssistantTextDoesNotChangeUnitIdentity(t *testing.T) {
	base := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("answer")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("next")},
	}
	withBlank := []core.CoreMessage{
		base[0],
		{ID: "blank", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("\n\n")},
		base[1], base[2],
	}
	canonicalSame(t, "blank assistant text", canonicalIDs(t, base), canonicalIDs(t, withBlank))
	table, err := BuildTable(withBlank)
	if err != nil {
		t.Fatal(err)
	}
	if table.UnitOf[1] != table.UnitOf[2] {
		t.Fatalf("blank text was not attached to the following assistant unit: %v", table.UnitOf)
	}
}

func TestSystemReminderWrapperMatchesSystemMessage(t *testing.T) {
	base := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("answer")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("next")},
	}
	withSystem := []core.CoreMessage{
		base[0],
		{ID: "s1", Role: core.RoleSystem, ContentType: core.ContentText, Text: unitStr("mid-history note")},
		base[1], base[2],
	}
	withReminder := []core.CoreMessage{
		base[0],
		{ID: "r1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("<system-reminder>\nmid-history note\n</system-reminder>")},
		base[1], base[2],
	}
	canonicalSame(t, "system reminder wrapper", canonicalIDs(t, withSystem), canonicalIDs(t, withReminder))
	if !isSystemReminderMessage(withReminder[1]) {
		t.Fatal("reminder wrapper was not recognized")
	}
	literary := core.CoreMessage{Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("please discuss <system-reminder> in prose")}
	if isSystemReminderMessage(literary) {
		t.Fatal("ordinary prose mentioning the tag was treated as a reminder")
	}
}

func TestEmptyToolResultSentinelMatchesEmptyAndMissing(t *testing.T) {
	makeConversation := func(result *string, parts []core.ContentPart) []core.CoreMessage {
		args := `{"cmd":"echo a"}`
		id := "call1"
		name := "bash"
		msgs := []core.CoreMessage{
			{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
			{ID: "call", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: &args, ToolName: &name, ToolCallID: &id},
		}
		if result != nil || parts != nil {
			msgs = append(msgs, core.CoreMessage{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: result, ToolCallID: &id, ContentParts: parts})
		}
		return append(msgs, core.CoreMessage{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("v")})
	}
	empty := ""
	base := canonicalIDs(t, makeConversation(&empty, nil))
	canonicalSame(t, "missing result", base, canonicalIDs(t, makeConversation(nil, nil)))
	for _, sentinel := range []string{"(no tool output)", "(no output)", "(no tool result)", "No result provided", "(see attached image)"} {
		value := sentinel
		canonicalSame(t, sentinel, base, canonicalIDs(t, makeConversation(&value, nil)))
	}
	parts := []core.ContentPart{{Kind: core.ContentPartText, Text: "(no tool output)"}}
	canonicalSame(t, "sentinel content part", base, canonicalIDs(t, makeConversation(nil, parts)))
}

func TestSystemAndDeveloperSourcesAreTransparent(t *testing.T) {
	base := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("answer")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("next")},
	}
	withSystem := []core.CoreMessage{
		base[0],
		{ID: "s1", Role: core.RoleSystem, ContentType: core.ContentText, Text: unitStr("system")},
		{ID: "d1", Role: core.RoleSystem, ContentType: core.ContentText, RenderHints: core.RenderHints{OriginalRole: "developer"}, Text: unitStr("developer")},
		base[1], base[2],
	}

	canonicalSame(t, "system sources", canonicalIDs(t, base), canonicalIDs(t, withSystem))
}

func TestRoleIgnoredForTextIdentity(t *testing.T) {
	user := []core.CoreMessage{{ID: "u", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("same")}}
	assistant := []core.CoreMessage{{ID: "a", Role: core.RoleAssistant, ContentType: core.ContentText, Text: unitStr("same")}}
	canonicalSame(t, "role", canonicalIDs(t, user), canonicalIDs(t, assistant))
}

func TestToolResultCanonicalContent(t *testing.T) {
	makeConversation := func(result string) []core.CoreMessage {
		args := `{"cmd":"echo a"}`
		id := "call1"
		name := "bash"
		return []core.CoreMessage{
			{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("u")},
			{ID: "call", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: &args, ToolName: &name, ToolCallID: &id},
			{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: &result, ToolCallID: &id},
			{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("v")},
		}
	}
	base := canonicalIDs(t, makeConversation("out a"))
	for _, result := range []string{
		`{"output":"out a"}`,
		`{"content":[{"type":"text","text":"out a"}]}`,
		`[{"type":"text","text":"out a"}]`,
	} {
		canonicalSame(t, result, base, canonicalIDs(t, makeConversation(result)))
	}
}

func TestImageHandleMatchesImagePartDigest(t *testing.T) {
	data := []byte("image bytes")
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	encoded := base64.StdEncoding.EncodeToString(data)
	imageText := "[image]"
	image := []core.CoreMessage{{
		ID: "img", Role: core.RoleUser, ContentType: core.ContentText, Text: &imageText,
		ImagePart: true, ImageBase64: encoded, ImageMediaType: "image/png",
	}}
	handle := `Image "x.png" (` + digest + `) preview 10x10`
	omitted := []core.CoreMessage{{
		ID: "img", Role: core.RoleUser, ContentType: core.ContentText, Text: &handle,
	}}
	canonicalSame(t, "image digest", canonicalIDs(t, image), canonicalIDs(t, omitted))
}

func TestUserAndToolContentSegmentsShareOrderedHash(t *testing.T) {
	wireIndex := 1
	user := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("hello"), RenderHints: core.RenderHints{WireIndex: &wireIndex}},
		{ID: "img", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("[image]"), ImagePart: true, MediaSeeds: []string{"sha256:abc"}, RenderHints: core.RenderHints{WireIndex: &wireIndex}},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("world"), RenderHints: core.RenderHints{WireIndex: &wireIndex}},
	}
	tool := []core.CoreMessage{{
		ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult,
		ContentParts: []core.ContentPart{
			{Kind: core.ContentPartText, Text: "hello"},
			{Kind: core.ContentPartImage, ImageSeed: "sha256:abc"},
			{Kind: core.ContentPartText, Text: "world"},
		},
	}}
	if got, want := hashContentSegments(tool), hashContentSegments(user); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("tool segments = %v, user segments = %v", got, want)
	}
	table, err := BuildTable(user)
	if err != nil {
		t.Fatal(err)
	}
	if table.Len() != 1 {
		t.Fatalf("interleaved user content units = %d, want 1", table.Len())
	}
	ordered := hashContentSegments([]core.CoreMessage{tool[0]})
	reordered := []core.CoreMessage{{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, ContentParts: []core.ContentPart{
		{Kind: core.ContentPartImage, ImageSeed: "sha256:abc"},
		{Kind: core.ContentPartText, Text: "hello"},
		{Kind: core.ContentPartText, Text: "world"},
	}}}
	if got := hashContentSegments(reordered); len(got) == len(ordered) && got[0] == ordered[0] && got[1] == ordered[1] && got[2] == ordered[2] {
		t.Fatal("reordering image and text kept the same hash")
	}
}

func TestConsecutiveUserMessagesMergeAcrossWireIndices(t *testing.T) {
	wireA, wireB := 0, 1
	separate := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("hello"), RenderHints: core.RenderHints{WireIndex: &wireA}},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("world"), RenderHints: core.RenderHints{WireIndex: &wireB}},
	}
	merged := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("hello"), RenderHints: core.RenderHints{WireIndex: &wireA}},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("world"), RenderHints: core.RenderHints{WireIndex: &wireA}},
	}
	canonicalSame(t, "consecutive user wire grouping", canonicalIDs(t, separate), canonicalIDs(t, merged))
	table, err := BuildTable(separate)
	if err != nil {
		t.Fatal(err)
	}
	if table.Len() != 1 {
		t.Fatalf("consecutive user units = %d, want 1", table.Len())
	}
	if got := table.Messages(0); len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Fatalf("consecutive user sources = %v, want [0 1]", got)
	}
}

func TestConsecutiveUserMergeStopsAtTool(t *testing.T) {
	args := `{}`
	callID := "call1"
	name := "bash"
	result := ""
	table, err := BuildTable([]core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("before")},
		{ID: "call", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: &args, ToolName: &name, ToolCallID: &callID},
		{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: &result, ToolCallID: &callID},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: unitStr("after")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if table.Len() != 3 {
		t.Fatalf("tool boundary units = %d, want 3", table.Len())
	}
}

func TestTextOnlyToolResultContentPartsMatchPlainString(t *testing.T) {
	args := `{"cmd":"echo ok"}`
	callID := "call1"
	name := "run_code"
	text := "package unit\nconst digest = \"sha256:56204ccd9f2b5c1e4a7d3b8f6e2a1c0d5b9f8e7a6c5d4b3a2f1e0d9c8b7a6f5e\"\n"
	makeConversation := func(parts []core.ContentPart) []core.CoreMessage {
		result := core.CoreMessage{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: &text, ToolCallID: &callID, ContentParts: parts}
		return []core.CoreMessage{
			{ID: "call", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: &args, ToolName: &name, ToolCallID: &callID},
			result,
		}
	}
	plain := canonicalIDs(t, makeConversation(nil))
	withParts := canonicalIDs(t, makeConversation([]core.ContentPart{{Kind: core.ContentPartText, Text: text}}))
	canonicalSame(t, "text-only tool result content parts", plain, withParts)

	multi := "hello\nworld"
	multiPlain := []core.CoreMessage{
		{ID: "call", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: &args, ToolName: &name, ToolCallID: &callID},
		{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: &multi, ToolCallID: &callID},
	}
	multiParts := []core.CoreMessage{
		{ID: "call", Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: &args, ToolName: &name, ToolCallID: &callID},
		{ID: "res", Role: core.RoleTool, ContentType: core.ContentToolResult, Text: &multi, ToolCallID: &callID, ContentParts: []core.ContentPart{
			{Kind: core.ContentPartText, Text: "hello"},
			{Kind: core.ContentPartText, Text: "world"},
		}},
	}
	canonicalSame(t, "multi-part text-only tool result", canonicalIDs(t, multiPlain), canonicalIDs(t, multiParts))
}

func unitStr(value string) *string { return &value }
