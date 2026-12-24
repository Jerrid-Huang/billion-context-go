package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"fmt"
	"strings"
	"time"

	"billioncontext/internal/core"
	"billioncontext/internal/marker"
	"billioncontext/internal/storage"
	"billioncontext/internal/summary"
)

// prepareFlatTurn builds the wire view from the unit-hash ledger. The session
// (and therefore the m/b numbering) is reused for every refresh of the same
// downstream request; a request whose source changed gets a new one.
func (s *Server) prepareFlatTurn(scope, lane string, messages []core.CoreMessage) *preparedTurn {
	return s.prepareFlatTurnTimed(nil, scope, lane, messages)
}

func (s *Server) prepareFlatTurnTimed(timing *requestTiming, scope, lane string, messages []core.CoreMessage) *preparedTurn {
	if s.flatStore == nil {
		return nil
	}
	clean := messages
	var stages prepareStages
	var profile *prepareStages
	if timing != nil {
		profile = &stages
	}
	session, err := newFlatSessionProfiled(clean, s.flatStore, s.imageBilling, s.imageTokenCap, profile)
	if timing != nil {
		timing.split = stages.split
		timing.hash = stages.hash
		timing.canonicalize = stages.canonicalize
		timing.canonicalText = stages.canonicalText
		timing.normText = stages.normText
		timing.stripMarkup = stages.stripMarkup
		timing.canonImage = stages.canonImage
		timing.stripSpace = stages.stripSpace
		timing.segmentHash = stages.segmentHash
		timing.outerHash = stages.outerHash
		timing.match = stages.match
		timing.render = stages.render
	}
	if err != nil {
		s.logf("[flat] session scope=%s err=%v", scope, err)
		return s.flatDegradedTurn(scope, lane, clean)
	}
	turn := s.flatTurnFromSession(scope, lane, clean, 0, session, nil)
	s.retainTurn(turn)
	s.compareUnits(scope, session)
	// The entry log reports the sum of every source unit's cached token count.
	s.logf("[flat] scope=%s source=%d messages=%d source_tokens=%d tokens=%d max_request_bytes=%d blocks=%d covered=%d",
		scope, len(turn.Source), len(turn.Messages), turn.SourceTokens, turn.SourceTokens, maxRequestBytes, turn.MatchedBlocks, turn.CoveredMessages)
	return turn
}

// refreshPreparedTurn re-renders one turn between upstream rounds. The flat
// turn keeps its own session (and numbering).
func (s *Server) refreshPreparedTurn(turn *preparedTurn) *preparedTurn {
	if turn == nil {
		return nil
	}
	if turn.Flat != nil {
		if err := turn.Flat.Refresh(); err != nil {
			s.logf("[flat] refresh scope=%s err=%v", turn.Scope, err)
			return turn
		}
		fresh := s.flatTurnFromSession(turn.Scope, turn.Lane, turn.Source, turn.BiliFixedTokens, turn.Flat, turn.Notes)
		fresh.PluginMode = turn.PluginMode
		return fresh
	}
	// A degraded turn has no session to re-render; keep its source token count
	// and update the fixed proxy overhead once the lane has resolved it.
	if turn.System != "" || turn.BiliFixedTokens > 0 {
		turn.TokenCount = turn.SourceTokens + turn.BiliFixedTokens
	}
	return turn
}

// flatTurnFromSession builds the wire-independent turn from one rendered view.
func (s *Server) flatTurnFromSession(scope, lane string, source []core.CoreMessage, biliFixed int, session *flatSession, notes []string) *preparedTurn {
	view := session.View()
	viewTokens := 0
	for _, tokens := range view.ElementTokens {
		viewTokens += tokens
	}
	viewTokens += view.ExtraTokens
	compressible := make([]bool, len(view.Messages))
	for i := range compressible {
		compressible[i] = view.UnitOf[i] >= 0
	}
	turn := &preparedTurn{
		Scope:           scope,
		Lane:            lane,
		Source:          source,
		Messages:        view.Messages,
		Compressible:    compressible,
		SourceTokens:    session.sourceTokens,
		TokenCount:      viewTokens + biliFixed,
		BiliFixedTokens: biliFixed,
		ContextLimit:    maxRequestBytes,
		KeepFrom:        len(source),
		ProtectedAt:     flatProtectedAt(view),
		MatchedBlocks:   len(view.Blocks),
		CoveredMessages: len(view.Hashes) - len(view.VisibleUnits),
		Flat:            session,
		Notes:           notes,
	}
	turn.System = s.flatStandingSystem(source)
	s.appendContextUsage(turn)
	return turn
}

// appendContextUsage appends the live context estimate as a trailing system
// message of the view. Keeping it a separate message, instead of gluing the
// note onto the last user/tool-result text, leaves the last unit byte-stable
// for the provider prompt cache and for the flat ledger's unit hashes; the
// anthropic encoder emits it as a trailing system message. An assistant
// tool-call tail is left alone because it must be followed by a tool result.
//
// contextUsageTargetTokens is the input length the tail note asks the model to
// stay under: 256K tokens, independent of the provider window. A longer input
// costs more and loses cache locality long before the window is full.
const contextUsageTargetTokens = 262144

func (s *Server) appendContextUsage(turn *preparedTurn) {
	if turn == nil || len(turn.Messages) == 0 {
		return
	}
	last := turn.Messages[len(turn.Messages)-1]
	if last.Role == core.RoleAssistant {
		return
	}
	lines := make([]string, 0, len(turn.Notes)+1)
	// The usage note rides the tail only once the view has actually reached the
	// target: below it the note is pure overhead and shifts the provider prompt
	// cache every round.
	if s.contextUsage && turn.ContextLimit > 0 && turn.TokenCount > 0 {
		if nudge := s.nudgeText(turn); nudge != "" {
			lines = append(lines, nudge)
		}
	}
	lines = append(lines, turn.Notes...)
	if len(lines) == 0 {
		return
	}
	body := strings.Join(lines, "\n")
	note := core.CoreMessage{ID: core.ContextUsageMessageID, Role: core.RoleSystem, ContentType: core.ContentText, Text: &body}
	turn.Messages = append(turn.Messages, note)
	turn.Compressible = append(turn.Compressible, false)
}

func formatTokenCount(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.0fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// flatDegradedTurn keeps a request alive when no ledger view can be built: it
// sends the cleaned history uncompressed instead of failing the turn.
func (s *Server) flatDegradedTurn(scope, lane string, source []core.CoreMessage) *preparedTurn {
	compressible := make([]bool, len(source))
	for i := range compressible {
		compressible[i] = true
	}
	sourceTokens := 0
	for _, message := range source {
		sourceTokens += unitMessageTokens(message, s.imageBilling, s.imageTokenCap)
	}
	turn := &preparedTurn{
		Scope:        scope,
		Lane:         lane,
		Source:       source,
		Messages:     source,
		Compressible: compressible,
		SourceTokens: sourceTokens,
		TokenCount:   sourceTokens,
		ContextLimit: maxRequestBytes,
		KeepFrom:     len(source),
		ProtectedAt:  len(source),
	}
	turn.System = s.flatStandingSystem(source)
	s.appendContextUsage(turn)
	return turn
}

// flatProtectedAt is the first view position of the newest visible unit: the
// overflow probe stops there, so the current turn is never folded.
func flatProtectedAt(view flatView) int {
	if len(view.RefAt) == 0 {
		return len(view.Messages)
	}
	return view.RefAt[len(view.RefAt)-1]
}

func (s *Server) flatStandingSystem(source []core.CoreMessage) string {
	if s.staticSystem == "" {
		return ""
	}
	if generationBoundary(source, len(source)) {
		return s.staticSystem + "\n\n" + marker.GenerationBoundaryNote
	}
	return s.staticSystem
}

// biliFixedTokens returns the already-computed token cost of the proxy's own
// system prompt and appended tool declarations for this request shape. Nothing
// is tokenized here.
func (s *Server) biliFixedTokens(source []core.CoreMessage, protocol, mode string, plugin bool) int {
	if s == nil {
		return 0
	}
	total := s.biliSystemTokens
	if generationBoundary(source, len(source)) {
		total = s.biliSystemBoundaryTokens
	}
	if !plugin {
		total += s.biliToolsTokens[protocol+":"+mode]
	}
	return total
}

// executeFlatTool handles the compression surface against the flat ledger. The
// third result reports whether the call was handled here. It is the single-call
// entry point (non-loop callers and tests); the upstream loop uses
// applyFlatCalls, which resolves a whole round against one view snapshot.
func (s *Server) executeFlatTool(session *flatSession, lane string, call acpCall) (string, bool, bool) {
	switch call.Name {
	case "compress", "decompress", "delete", "search_context":
	default:
		return "", false, false
	}
	if session == nil {
		return "no flat-ledger view for this request", true, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outcomes := s.applyFlatCalls(ctx, session, lane, []acpCall{call})
	if len(outcomes) == 0 {
		return "", false, true
	}
	outcome := outcomes[0]
	parts := make([]string, 0, 3)
	if outcome.Receipt != "" {
		parts = append(parts, outcome.Receipt)
	}
	if outcome.Note != "" {
		parts = append(parts, outcome.Note)
	}
	if outcome.Failure != "" {
		parts = append(parts, "rejected "+outcome.Failure)
	}
	return strings.Join(parts, "\n"), outcome.Failure != "" && !outcome.Committed, true
}

// executeTurnTool runs one intercepted ACP call against the turn's flat view.
func (s *Server) executeTurnTool(call acpCall, turn *preparedTurn) (string, bool) {
	if turn != nil && turn.Flat != nil {
		if text, failed, handled := s.executeFlatTool(turn.Flat, turn.Lane, call); handled {
			return text, failed
		}
	}
	return "unknown ACP tool: " + call.Name, true
}

// flatToolOutcome reports one intercepted call. The ledger change itself is
// visible in the re-rendered view, so no tool result is synthesized: a failure
// or a result the model must read (search hits, a file receipt) rides the next
// request's tail note.
type flatToolOutcome struct {
	Name      string
	Committed bool
	Progress  bool
	Failure   string
	Note      string
	Receipt   string
}

// applyFlatCalls resolves a whole ACP round against ONE view snapshot: every
// range, bN and search sees the same render the model saw, so an earlier call
// can never renumber a later one. Mutations commit together and the session
// re-renders once.
func (s *Server) applyFlatCalls(ctx context.Context, session *flatSession, lane string, calls []acpCall) []flatToolOutcome {
	out := make([]flatToolOutcome, len(calls))
	for i, call := range calls {
		out[i].Name = call.Name
	}
	if session == nil {
		for i := range out {
			out[i].Failure = "no flat-ledger view for this request"
		}
		return out
	}
	if err := session.Refresh(); err != nil {
		for i := range out {
			out[i].Failure = "flat view refresh failed: " + err.Error()
		}
		return out
	}
	ops := make([]flatOp, 0, len(calls))
	owners := make([]int, 0, len(calls))
	for i, call := range calls {
		switch call.Name {
		case "compress":
			specs, err := parseCompressRanges(call.Input)
			if err != nil {
				out[i].Failure = "invalid compress input: " + err.Error()
				continue
			}
			if len(specs) == 0 {
				out[i].Failure = "compress needs at least one range"
				continue
			}
			for _, spec := range specs {
				startRef := strings.TrimSpace(spec.StartRef)
				endRef := strings.TrimSpace(spec.EndRef)
				if startRef == "" {
					out[i].Failure = appendFailure(out[i].Failure, "range without a start ref")
					continue
				}
				label := startRef
				if endRef != "" && endRef != startRef {
					label += "\u2013" + endRef
				}
				if spec.Topic != nil && strings.TrimSpace(*spec.Topic) != "" {
					label += " " + truncateForLog(strings.TrimSpace(*spec.Topic), 60)
				}
				ops = append(ops, flatOp{Kind: "compress", StartRef: startRef, EndRef: endRef, Summary: spec.Summary, Label: label})
				owners = append(owners, i)
			}
		case "delete":
			number, err := parseFlatBlockArg(call.Input, "delete")
			if err != nil {
				out[i].Failure = err.Error()
				continue
			}
			ops = append(ops, flatOp{Kind: "delete", Number: number, Label: fmt.Sprintf("b%d", number)})
			owners = append(owners, i)
		case "decompress":
			var input struct {
				BlockID   string `json:"blockId"`
				SegmentID string `json:"segmentId"`
				ToFile    string `json:"toFile"`
				Full      bool   `json:"full"`
				ImageRef  string `json:"imageRef"`
			}
			if err := jsonkit.Unmarshal(call.Input, &input); err != nil {
				out[i].Failure = "invalid decompress input: " + err.Error()
				continue
			}
			if strings.TrimSpace(input.ImageRef) != "" {
				text, failed, _ := decompressImageRef(input.ImageRef, input.ToFile, session.sourceCopy(), lane)
				if failed {
					out[i].Failure = text
				} else {
					out[i].Note = text
					out[i].Progress = true
				}
				continue
			}
			blockID := strings.TrimSpace(input.BlockID)
			if blockID == "" {
				blockID = strings.TrimSpace(input.SegmentID)
			}
			if blockID == "" {
				out[i].Failure = "invalid decompress input: blockId is required"
				continue
			}
			number, err := flatBlockNumber(blockID)
			if err != nil {
				out[i].Failure = err.Error()
				continue
			}
			ops = append(ops, flatOp{Kind: "decompress", Number: number, Label: fmt.Sprintf("b%d", number)})
			owners = append(owners, i)
		case "search_context":
			text, failed, _ := s.flatSearchTool(session, call)
			if failed {
				out[i].Failure = text
			} else {
				out[i].Note = text
				out[i].Progress = true
			}
		default:
			out[i].Failure = "unknown ACP tool: " + call.Name
		}
	}
	results := session.ApplyOps(ctx, ops)
	for k, result := range results {
		outcome := &out[owners[k]]
		if result.Committed {
			outcome.Committed = true
			outcome.Progress = true
			outcome.Receipt = appendReceipt(outcome.Receipt, flatOpReceipt(result))
			continue
		}
		if result.Err != nil {
			outcome.Failure = appendFailure(outcome.Failure, fmt.Sprintf("%s: %s", result.Op.Label, flatOpError(result.Err)))
		}
	}
	return out
}

// flatOpReceipt formats one committed mutation for logs and single-call tests.
func flatOpReceipt(result flatOpResult) string {
	switch result.Op.Kind {
	case "compress":
		if result.BlockNumber >= 0 {
			return fmt.Sprintf("[Compressed %s \u2192 b%d, ~%d tokens saved.]", result.Op.Label, result.BlockNumber, result.Saved)
		}
		return fmt.Sprintf("[Compressed %s \u2192 block %s, nested inside a visible block, ~%d tokens saved.]", result.Op.Label, shortHash(result.BlockID), result.Saved)
	case "delete":
		return fmt.Sprintf("[Deleted b%d permanently. It no longer folds; its content is inline again.]", result.Op.Number)
	case "decompress":
		return fmt.Sprintf("[Decompressed b%d: its content is appended to the end of this request; the ledger is unchanged.]", result.Op.Number)
	}
	return ""
}

func flatOpError(err error) string {
	if isLastTaken(err) {
		return "the last id of this range already ends another block (last ides are unique); choose a range that ends elsewhere"
	}
	return err.Error()
}

func appendFailure(existing, next string) string {
	if existing == "" {
		return next
	}
	return existing + "\n" + next
}

func appendReceipt(existing, next string) string {
	if next == "" {
		return existing
	}
	if existing == "" {
		return next
	}
	return existing + next
}

// parseCompressRanges decodes one compress call into its range specs.
func parseCompressRanges(input jsonkit.RawMessage) ([]core.CompressRangeSpec, error) {
	var args any
	if len(input) > 0 {
		if err := jsonkit.Unmarshal(input, &args); err != nil {
			return nil, err
		}
	}
	parsed, err := summary.ParseCompressArgs(args, "")
	if err != nil {
		return nil, err
	}
	return parsed.Ranges, nil
}

// parseFlatBlockArg decodes a {blockId} argument and parses the bN number.
func parseFlatBlockArg(input jsonkit.RawMessage, tool string) (int, error) {
	var body struct {
		BlockID string `json:"blockId"`
	}
	if err := jsonkit.Unmarshal(input, &body); err != nil {
		return 0, fmt.Errorf("invalid %s input: %w", tool, err)
	}
	return flatBlockNumber(body.BlockID)
}

func flatCompressError(err error) string {
	if err == nil {
		return ""
	}
	if isLastTaken(err) {
		return "the last id of this range already ends another block (last ides are unique); choose a range that ends elsewhere"
	}
	return err.Error()
}

func isLastTaken(err error) bool {
	return err != nil && strings.Contains(err.Error(), storage.ErrUnitBlockLastIDTaken.Error())
}

func (s *Server) flatSearchTool(session *flatSession, call acpCall) (string, bool, bool) {
	var input struct {
		Query string `json:"query"`
	}
	if err := jsonkit.Unmarshal(call.Input, &input); err != nil {
		return "invalid search_context input: " + err.Error(), true, true
	}
	query := strings.ToLower(strings.TrimSpace(input.Query))
	if query == "" {
		return "invalid search_context input: query is required", true, true
	}
	type hit struct{ label, summary string }
	hits := make([]hit, 0, 8)
	view := session.View()
	for _, entry := range view.Blocks {
		if strings.Contains(strings.ToLower(entry.Block.Summary), query) {
			hits = append(hits, hit{label: fmt.Sprintf("b%d", entry.Number), summary: entry.Block.Summary})
		}
	}
	// Units carry the raw content of the current round. Block summaries are the
	// only text the ledger keeps, so a search that skipped units missed every
	// message no block ever folded; unit hits are labelled mNNNNN so the model
	// can address them directly.
	for i, unitIndex := range view.VisibleUnits {
		if len(hits) >= 10 {
			break
		}
		if text, ok := flatUnitSearchText(view, unitIndex, query); ok {
			hits = append(hits, hit{label: fmt.Sprintf("m%05d", i), summary: text})
		}
	}
	for _, block := range s.flatStore.snapshot() {
		if !block.Alive || !strings.Contains(strings.ToLower(block.Summary), query) {
			continue
		}
		label := "block " + shortHash(block.ID())
		duplicate := false
		for _, existing := range hits {
			if existing.label == label {
				duplicate = true
				break
			}
		}
		if !duplicate {
			hits = append(hits, hit{label: label, summary: block.Summary})
		}
		if len(hits) >= 10 {
			break
		}
	}
	if len(hits) == 0 {
		return "no unit or compressed block matches " + input.Query, false, true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d match(es) for %q:\n", len(hits), input.Query)
	for _, item := range hits {
		fmt.Fprintf(&b, "- %s: %s\n", item.label, oneLine(item.summary, 240))
	}
	return b.String(), false, true
}

func (s *flatSession) sourceCopy() []core.CoreMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]core.CoreMessage{}, s.source...)
}

// flatUnitSearchText reports whether one visible unit contains the query and
// returns a short window around the first match. A tool call contributes its
// canonical arguments, a tool result its text.
func flatUnitSearchText(view flatView, unitIndex int, query string) (string, bool) {
	var b strings.Builder
	for _, at := range view.Units.Messages(unitIndex) {
		if at < 0 || at >= len(view.Clean) {
			continue
		}
		message := view.Clean[at]
		if message.Text != nil && *message.Text != "" {
			b.WriteString(*message.Text)
			b.WriteByte('\n')
		}
		if message.CanonicalArgs != "" {
			b.WriteString(message.CanonicalArgs)
			b.WriteByte('\n')
		}
	}
	text := b.String()
	at := strings.Index(strings.ToLower(text), query)
	if at < 0 {
		return "", false
	}
	start := at - 80
	if start < 0 {
		start = 0
	}
	end := at + len(query) + 160
	if end > len(text) {
		end = len(text)
	}
	return oneLine(text[start:end], 240), true
}

func oneLine(text string, limit int) string {
	collapsed := strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " ")), " ")
	if len(collapsed) <= limit {
		return collapsed
	}
	return collapsed[:limit] + "\u2026"
}
