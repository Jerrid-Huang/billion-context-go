package server

import (
	"billioncontext/internal/jsonkit"
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/wire/google"
)

// googleStreamWriter emits a Gemini streaming response either as SSE frames or
// as one JSON array, matching the shape the client asked for.
type googleStreamWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	sse     bool
	wrote   bool
}

func newGoogleStreamWriter(w http.ResponseWriter, sse bool) *googleStreamWriter {
	g := &googleStreamWriter{w: w, sse: sse}
	g.flusher, _ = w.(http.Flusher)
	return g
}

func (g *googleStreamWriter) start() {
	header := g.w.Header()
	if g.sse {
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		header.Set("X-Accel-Buffering", "no")
	} else {
		header.Set("Content-Type", "application/json")
	}
	header.Del("Content-Length")
	g.w.WriteHeader(http.StatusOK)
}

func (g *googleStreamWriter) frame(raw []byte) {
	if len(raw) == 0 {
		return
	}
	compact := bytes.Buffer{}
	if err := jsonkit.Compact(&compact, raw); err != nil {
		compact.Reset()
		compact.Write(raw)
	}
	if g.sse {
		_, _ = g.w.Write([]byte("data: "))
		_, _ = g.w.Write(compact.Bytes())
		_, _ = g.w.Write([]byte("\n\n"))
	} else {
		if !g.wrote {
			_, _ = g.w.Write([]byte("["))
		} else {
			_, _ = g.w.Write([]byte(","))
		}
		_, _ = g.w.Write(compact.Bytes())
	}
	g.wrote = true
	if g.flusher != nil {
		g.flusher.Flush()
	}
}

func (g *googleStreamWriter) end() {
	if !g.sse {
		_, _ = g.w.Write([]byte("]"))
	}
	if g.flusher != nil {
		g.flusher.Flush()
	}
}

// googleStreamRound is the client-visible view of one upstream round.
type googleStreamRound struct {
	calls      []acpCall
	clientTool bool
	parts      []google.GooglePart
	tail       []byte
	seen       bool
	compat     bool
}

// serveGoogleStream relays a native Gemini stream. Visible parts are forwarded
// as they arrive; ACP functionCall parts are removed so the proxy can execute
// them and continue in the same client response. Every round is requested as a
// stream, so visible content never has to be replayed from a buffer.
func (s *Server) serveGoogleStream(w http.ResponseWriter, r *http.Request, rawBody map[string]jsonkit.RawMessage, contents []google.GoogleContent, clientSystem, staticSystem string, model string, upstreamPath, upstreamQuery string, turn *preparedTurn) {
	match := s.acpMatcher(turn)
	streamPath := googleStreamUpstreamPath(upstreamPath)
	streamQuery := googleEnsureSSE(upstreamQuery)
	altSSE := strings.EqualFold(r.URL.Query().Get("alt"), "sse")

	overflowAttempts := 0
	headLen := len(contents)
	var resp *http.Response
	for {
		roundBody, buildErr := s.buildGoogleOutboundBody(rawBody, contents, clientSystem, staticSystem, turn.PluginMode)
		if buildErr != nil {
			s.logf("[server] build google stream body: %v", buildErr)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}
		var err error
		resp, err = s.postUpstreamPathQuery(r, roundBody, streamPath, streamQuery)
		if err != nil {
			s.logf("[server] upstream google stream: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if s.asyncEmergency && emergencyStatus(resp.StatusCode, body) {
			s.triggerGoogleEmergency(w, r, turn, rawBody, model, clientSystem, staticSystem, utf8.RuneCount(roundBody), resp.StatusCode)
			return
		}
		if isContextOverflow(resp.StatusCode, body) && overflowAttempts < overflowRetryLimit {
			applied, oerr := s.foldGoogle(r, turn, rawBody, model, clientSystem, staticSystem, utf8.RuneCount(roundBody))
			if oerr != nil {
				s.logf("[overflow] google stream recovery: %v", oerr)
			}
			if applied > 0 {
				fresh := s.renderGoogleContents(turn, model)
				tail := contents[headLen:]
				contents = append(fresh, tail...)
				headLen = len(fresh)
				overflowAttempts++
				continue
			}
		}
		relayBytes(w, resp.StatusCode, resp.Header, body)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	writer := newGoogleStreamWriter(w, altSSE)
	writer.start()
	failedRounds := 0
	for round := 1; ; round++ {
		res := s.readGoogleStreamRound(writer, resp, match)
		_ = resp.Body.Close()
		s.recordGoogleUsage(res.tail)
		if res.compat {
			writer.end()
			return
		}
		if !res.seen {
			writer.end()
			return
		}
		s.logf("[stream] google round=%d calls=%d client_tool=%v tail_bytes=%d", round, len(res.calls), res.clientTool, len(res.tail))
		if res.clientTool || len(res.calls) == 0 {
			if res.clientTool && len(res.calls) > 0 && turn.Flat != nil {
				_, _ = s.applyFlatRound(turn, res.calls)
			}
			writer.frame(res.tail)
			writer.end()
			return
		}
		if round >= s.maxRounds {
			limited, limitErr := googleLimitResponse(s.maxRounds)
			if limitErr != nil {
				writer.end()
				return
			}
			writer.frame(limited)
			writer.end()
			return
		}
		if turn.Flat != nil {
			progress, roundNotes := s.applyFlatRound(turn, res.calls)
			if !progress {
				failedRounds++
			} else {
				failedRounds = 0
			}
			if failedRounds >= acpFailureLimit {
				frame, _ := jsonkit.Marshal(map[string]any{"error": map[string]any{"code": 500, "message": acpGiveUpMessage, "status": "INTERNAL"}})
				writer.frame(frame)
				writer.end()
				return
			}
			turn.Notes = roundNotes
			turn = s.refreshPreparedTurn(turn)
			contents = google.CoreToGoogle(s.rescaleOutboundLane(turn.Messages, turn.Source, turn.Lane), model)
			headLen = len(contents)
		} else {
			contents = append(contents, google.GoogleContent{Role: googleStrPtr("model"), Parts: res.parts, PartsPresent: true})
			parts := make([]google.GooglePart, 0, len(res.calls))
			for _, call := range res.calls {
				text, _, image := s.executeTurnTool(call, turn)
				parts = append(parts, googleFunctionResponsePart(call.Name, text))
				if image != nil {
					parts = append(parts, googleImagePart(image))
				}
			}
			contents = append(contents, google.GoogleContent{Role: googleStrPtr("user"), Parts: parts, PartsPresent: true})
		}

		overflowAttempts = 0
		for {
			body, buildErr := s.buildGoogleOutboundBody(rawBody, contents, clientSystem, staticSystem, turn.PluginMode)
			if buildErr != nil {
				s.logf("[server] build google loop body: %v", buildErr)
				writer.end()
				return
			}
			loopResp, reqErr := s.postUpstreamPathQuery(r, body, streamPath, streamQuery)
			if reqErr != nil {
				s.logf("[server] google loop upstream: %v", reqErr)
				writer.end()
				return
			}
			if loopResp.StatusCode >= 200 && loopResp.StatusCode < 300 {
				resp = loopResp
				break
			}
			respBody, readErr := io.ReadAll(loopResp.Body)
			_ = loopResp.Body.Close()
			if readErr != nil {
				writer.end()
				return
			}
			if s.asyncEmergency && emergencyStatus(loopResp.StatusCode, respBody) {
				started := s.startGoogleEmergencyJob(r, turn, rawBody, model, clientSystem, staticSystem, utf8.RuneCount(body))
				message := "context is too long; emergency compression is running in the background; retry after 60 seconds"
				if !started {
					message = "an equivalent request is already being emergency-compressed; retry after 30 seconds"
				}
				frame, _ := jsonkit.Marshal(map[string]any{"error": map[string]any{"code": 429, "message": message, "status": "RESOURCE_EXHAUSTED"}})
				writer.frame(frame)
				writer.end()
				return
			}
			if isContextOverflow(loopResp.StatusCode, respBody) && overflowAttempts < overflowRetryLimit {
				applied, oerr := s.foldGoogle(r, turn, rawBody, model, clientSystem, staticSystem, utf8.RuneCount(body))
				if oerr != nil {
					s.logf("[overflow] google stream loop recovery: %v", oerr)
				}
				if applied > 0 {
					fresh := s.renderGoogleContents(turn, model)
					tail := contents[headLen:]
					contents = append(fresh, tail...)
					headLen = len(fresh)
					overflowAttempts++
					continue
				}
			}
			writer.frame(respBody)
			writer.end()
			return
		}
	}
}

// readGoogleStreamRound reads one upstream Gemini round, forwarding the
// client-visible parts as they arrive. ACP functionCall parts are collected
// instead of written, and the finish/usage chunk is held for the final round.
func (s *Server) readGoogleStreamRound(writer *googleStreamWriter, resp *http.Response, match func(string) bool) googleStreamRound {
	var round googleStreamRound
	consume := func(data []byte) {
		if len(strings.TrimSpace(string(data))) == 0 {
			return
		}
		round.seen = true
		out, chunkCalls, chunkClient, parts, tail, parseErr := googleStreamChunk(data, match)
		if parseErr != nil {
			writer.frame(data)
			return
		}
		if chunkClient {
			round.clientTool = true
		}
		round.calls = append(round.calls, chunkCalls...)
		round.parts = append(round.parts, parts...)
		if tail {
			if len(out) > 0 {
				round.tail = out
			}
			return
		}
		writer.frame(out)
	}

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		reader := newBufioReader(resp.Body)
		for {
			_, data, readErr := readSSEEvent(reader)
			if readErr != nil {
				break
			}
			if string(data) == "[DONE]" {
				break
			}
			consume(data)
		}
		return round
	}
	body, _ := io.ReadAll(resp.Body)
	var chunks []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(body, &chunks); err != nil {
		writer.frame(body)
		round.seen = true
		round.compat = true
		return round
	}
	for _, chunk := range chunks {
		consume(chunk)
	}
	return round
}

// googleStreamChunk removes ACP functionCall parts from one Gemini chunk. It
// returns the chunk to forward (nil when nothing visible remains), the calls it
// removed, the full original parts for conversation replay, and whether the
// chunk carries finishReason/usageMetadata that must wait for the ACP verdict.
func googleStreamChunk(data []byte, isACP func(string) bool) ([]byte, []acpCall, bool, []google.GooglePart, bool, error) {
	var chunk map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(data, &chunk); err != nil {
		return data, nil, false, nil, false, err
	}
	var candidates []map[string]jsonkit.RawMessage
	_ = jsonkit.Unmarshal(chunk["candidates"], &candidates)
	tail := len(chunk["usageMetadata"]) > 0
	if len(candidates) == 0 {
		return data, nil, false, nil, tail, nil
	}
	first := candidates[0]
	if len(first["finishReason"]) > 0 {
		tail = true
	}
	var content map[string]jsonkit.RawMessage
	_ = jsonkit.Unmarshal(first["content"], &content)
	var rawParts []jsonkit.RawMessage
	_ = jsonkit.Unmarshal(content["parts"], &rawParts)
	if len(rawParts) == 0 {
		return data, nil, false, nil, tail, nil
	}

	calls := make([]acpCall, 0)
	replay := make([]google.GooglePart, 0, len(rawParts))
	kept := make([]jsonkit.RawMessage, 0, len(rawParts))
	clientTool := false
	removed := false
	for _, rawPart := range rawParts {
		var part google.GooglePart
		_ = jsonkit.Unmarshal(rawPart, &part)
		replay = append(replay, part)
		var object map[string]jsonkit.RawMessage
		if err := jsonkit.Unmarshal(rawPart, &object); err != nil {
			kept = append(kept, rawPart)
			continue
		}
		var functionCall map[string]jsonkit.RawMessage
		if raw, ok := object["functionCall"]; ok {
			_ = jsonkit.Unmarshal(raw, &functionCall)
		}
		if functionCall == nil {
			kept = append(kept, rawPart)
			continue
		}
		var name string
		_ = jsonkit.Unmarshal(functionCall["name"], &name)
		if name == "" || !isACP(name) {
			clientTool = true
			kept = append(kept, rawPart)
			continue
		}
		var id string
		_ = jsonkit.Unmarshal(functionCall["id"], &id)
		args := jsonkit.RawMessage(functionCall["args"])
		if len(bytes.TrimSpace(args)) == 0 {
			args = jsonkit.RawMessage("{}")
		}
		calls = append(calls, acpCall{ID: id, Name: name, Input: args})
		removed = true
	}
	if !removed {
		return data, calls, clientTool, replay, tail, nil
	}
	if len(kept) == 0 && !tail {
		return nil, calls, clientTool, replay, false, nil
	}
	encodedParts, err := jsonkit.Marshal(kept)
	if err != nil {
		return nil, calls, clientTool, replay, tail, err
	}
	content["parts"] = encodedParts
	encodedContent, err := jsonkit.Marshal(content)
	if err != nil {
		return nil, calls, clientTool, replay, tail, err
	}
	first["content"] = encodedContent
	encodedCandidates, err := jsonkit.Marshal(candidates)
	if err != nil {
		return nil, calls, clientTool, replay, tail, err
	}
	chunk["candidates"] = encodedCandidates
	encoded, err := jsonkit.Marshal(chunk)
	if err != nil {
		return nil, calls, clientTool, replay, tail, err
	}
	return encoded, calls, clientTool, replay, tail, nil
}

// googleStreamUpstreamPath maps a client generate/stream path to the streaming
// upstream endpoint.
func googleStreamUpstreamPath(path string) string {
	if strings.Contains(path, ":streamGenerateContent") {
		return path
	}
	return strings.Replace(path, ":generateContent", ":streamGenerateContent", 1)
}

// googleEnsureSSE forces alt=sse so the lane can parse individual chunks.
func googleEnsureSSE(rawQuery string) string {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		values = make(url.Values)
	}
	values.Set("alt", "sse")
	return values.Encode()
}

func newBufioReader(body io.Reader) *bufio.Reader {
	return bufio.NewReaderSize(body, 64*1024)
}
