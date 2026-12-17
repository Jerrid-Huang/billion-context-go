package server

import (
	"strings"
	"testing"

	"billioncontext/internal/acp"
	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/imgtokens"
	"billioncontext/internal/jsonkit"
	"billioncontext/internal/marker"
	"billioncontext/internal/tokenize"
	"billioncontext/internal/unit"
)

func testTurnMessages() []core.CoreMessage {
	return []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("first user message")},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: flatViewStrPtr("first assistant reply")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("current user message")},
	}
}

func TestUnitTokensCacheInlineImageCost(t *testing.T) {
	image := "aGVsbG8="
	messages := []core.CoreMessage{
		{ID: "text", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("look at this")},
		{ID: "image", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr(""), ImagePart: true, ImageBase64: image},
	}
	table, err := unit.BuildTable(messages)
	if err != nil {
		t.Fatal(err)
	}
	tokens := unitTokensForSource(messages, table, imgtokens.BillingPixels, 0)
	if len(tokens) != table.Len() {
		t.Fatalf("unit tokens = %d, want %d", len(tokens), table.Len())
	}
	if want := tokenize.CachedCountTokens("look at this"); tokens[table.UnitOf[0]] < want {
		t.Fatalf("text unit tokens = %d, want at least %d", tokens[table.UnitOf[0]], want)
	}
	wantImage := tokenize.CachedCountTokens("") + imgtokens.Base64ImageCost(image, imgtokens.BillingPixels, 0)
	if got := tokens[table.UnitOf[1]]; got != wantImage {
		t.Fatalf("image unit tokens = %d, want %d", got, wantImage)
	}
	session, err := newFlatSession(messages, newFlatStore(nil, nil), imgtokens.BillingPixels, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := session.sourceTokens, tokens[table.UnitOf[0]]+tokens[table.UnitOf[1]]; got != want {
		t.Fatalf("source tokens = %d, want %d", got, want)
	}
}

func TestUnitMessageTokensSumsContentParts(t *testing.T) {
	message := core.CoreMessage{
		Role: core.RoleTool, ContentType: core.ContentToolResult,
		ContentParts: []core.ContentPart{
			{Kind: core.ContentPartText, Text: "hello"},
			{Kind: core.ContentPartImage, ImageWidth: 100, ImageHeight: 100, ImageEncodedLen: 1234},
			{Kind: core.ContentPartText, Text: "world"},
		},
	}
	want := tokenize.CachedCountTokens("hello") + imgtokens.ImagePartCost(100, 100, 1234, imgtokens.BillingPixels, 0) + tokenize.CachedCountTokens("world")
	if got := unitMessageTokens(message, imgtokens.BillingPixels, 0); got != want {
		t.Fatalf("content-part tokens = %d, want %d", got, want)
	}
}

func TestFlatTurnCountsVisibleBlocksAndFixedTokens(t *testing.T) {
	messages := testTurnMessages()
	table, err := unit.BuildTable(messages)
	if err != nil {
		t.Fatal(err)
	}
	hashes := make([]flatledger.Hash, table.Len())
	for i, id := range table.IDs {
		hash, ok := flatledger.FromIdentity(id)
		if !ok {
			t.Fatalf("identity %q is not a hash", id)
		}
		hashes[i] = hash
	}
	block := flatledger.NewBlock([]flatledger.Hash{hashes[0]}, hashes[1], "summary", 7)
	store := newFlatStore(nil, nil)
	store.load([]flatledger.Block{block})
	session, err := newFlatSession(messages, store, imgtokens.BillingPixels, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{flatStore: store, logf: func(string, ...any) {}, staticSystem: "standing"}
	fixed := 123
	turn := s.flatTurnFromSession("scope", "lane", messages, fixed, session, nil)
	wantSource := 0
	for _, count := range session.unitTokens {
		wantSource += count
	}
	if turn.SourceTokens != wantSource {
		t.Fatalf("source tokens = %d, want %d", turn.SourceTokens, wantSource)
	}
	wantVisible := block.SummaryTokens + session.unitTokens[2]
	if turn.TokenCount != wantVisible+fixed {
		t.Fatalf("exit tokens = %d, want visible %d + fixed %d", turn.TokenCount, wantVisible, fixed)
	}
	if turn.ContextLimit != maxRequestBytes {
		t.Fatalf("context limit = %d, want maxRequestBytes %d", turn.ContextLimit, maxRequestBytes)
	}
}

func TestBiliFixedTokensIncludeStandingPromptAndTools(t *testing.T) {
	no := false
	s, err := New(Options{
		Logf:                      func(string, ...any) {},
		ContextUsage:              &no,
		AsyncEmergencyCompression: &no,
	})
	if err != nil {
		t.Fatal(err)
	}
	static := marker.DecoratePrompt(acp.PromptFor(true))
	wantSystem := tokenize.CachedCountTokens(static + SystemBoundaryNote)
	messages := testTurnMessages()
	if got := s.biliFixedTokens(messages, "openai", "", true); got != wantSystem {
		t.Fatalf("plugin fixed tokens = %d, want system-only %d", got, wantSystem)
	}
	toolsTokens := s.biliToolsTokens["openai:"]
	if toolsTokens == 0 {
		t.Fatal("openai tool declarations were not cached")
	}
	if got := s.biliFixedTokens(messages, "openai", "", false); got != wantSystem+toolsTokens {
		t.Fatalf("proxy fixed tokens = %d, want %d", got, wantSystem+toolsTokens)
	}
	boundary := []core.CoreMessage{
		{ID: "b1", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("see m99999")},
		{ID: "b2", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("and m88888")},
	}
	wantBoundary := tokenize.CachedCountTokens(static + "\n\n" + marker.GenerationBoundaryNote + SystemBoundaryNote)
	if got := s.biliFixedTokens(boundary, "openai", "", true); got != wantBoundary {
		t.Fatalf("boundary fixed tokens = %d, want %d", got, wantBoundary)
	}
}

func TestCompressCachesSummaryTokens(t *testing.T) {
	messages := testTurnMessages()
	view, err := buildFlatViewClean(messages, flatledger.New(nil), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	summary := "a compact summary"
	block, err := flatCompressBlock(view, 0, 1, summary)
	if err != nil {
		t.Fatal(err)
	}
	if want := tokenize.CachedCountTokens(summary); block.SummaryTokens != want {
		t.Fatalf("summary tokens = %d, want %d", block.SummaryTokens, want)
	}
}

func TestOverContextUsesRequestLengthNotModelWindow(t *testing.T) {
	turn := &preparedTurn{
		TokenCount:   10_000_000,
		ContextLimit: maxRequestBytes,
		Messages:     []core.CoreMessage{{Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("small")}},
	}
	if turn.overContext() {
		t.Fatal("large token count alone triggered the request-length guard")
	}
	turn.Messages[0].Text = flatViewStrPtr(strings.Repeat("x", maxRequestBytes+1))
	if !turn.overContext() {
		t.Fatal("oversized outbound text did not trigger the request-length guard")
	}
}

func TestRestoreOutputBudgetIsIndependentOfContextWindow(t *testing.T) {
	raw := map[string]jsonkit.RawMessage{
		"max_tokens": jsonkit.RawMessage("100"),
		"tools":      jsonkit.RawMessage(`[{}]`),
	}
	restoreOutputBudget(nil, "", raw)
	if got, want := string(raw["max_tokens"]), "32768"; got != want {
		t.Fatalf("restored max_tokens = %s, want %s", got, want)
	}
}
