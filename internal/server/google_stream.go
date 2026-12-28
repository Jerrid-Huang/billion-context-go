package server

import (
	"billioncontext/internal/jsonkit"
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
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
	parts      []googleUpstreamPart
	tail       []byte
	seen       bool
	compat     bool
	readErr    error
	errBody    []byte
}

// serveGoogleStream relays a native Gemini stream. Visible parts are forwarded
// as they arrive; ACP functionCall parts are removed so the proxy can execute
// them and continue in the same client response. Every round is requested as a
// stream, so visible content never has to be replayed from a buffer.
// readGoogleStreamRound reads one upstream Gemini round, forwarding the
// client-visible parts as they arrive. ACP functionCall parts are collected
// instead of written, and the finish/usage chunk is held for the final round.
func (s *Server) readGoogleStreamRound(writer *googleStreamWriter, resp *http.Response, match func(string) bool) googleStreamRound {
	var round googleStreamRound
	consume := func(data []byte) {
		if len(strings.TrimSpace(string(data))) == 0 {
			return
		}
		if rawErr, ok := upstreamErrorPayload(data); ok {
			round.errBody = rawErr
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
				if !errors.Is(readErr, io.EOF) {
					round.readErr = readErr
				}
				break
			}
			if string(data) == "[DONE]" {
				break
			}
			consume(data)
			if len(round.errBody) > 0 {
				break
			}
		}
		return round
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		round.readErr = readErr
		return round
	}
	if len(bytes.TrimSpace(body)) == 0 {
		round.readErr = io.ErrUnexpectedEOF
		return round
	}
	if rawErr, ok := upstreamErrorPayload(body); ok {
		round.errBody = rawErr
		return round
	}
	var chunks []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(body, &chunks); err != nil {
		writer.frame(body)
		round.seen = true
		round.compat = true
		return round
	}
	for _, chunk := range chunks {
		consume(chunk)
		if len(round.errBody) > 0 {
			break
		}
	}
	return round
}

// googleStreamChunk removes ACP functionCall parts from one Gemini chunk. It
// returns the chunk to forward (nil when nothing visible remains), the calls it
// removed, the full original parts for conversation replay, and whether the
// chunk carries finishReason/usageMetadata that must wait for the ACP verdict.
func googleStreamChunk(data []byte, isACP func(string) bool) ([]byte, []acpCall, bool, []googleUpstreamPart, bool, error) {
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
	replay := make([]googleUpstreamPart, 0, len(rawParts))
	kept := make([]jsonkit.RawMessage, 0, len(rawParts))
	clientTool := false
	removed := false
	for _, rawPart := range rawParts {
		var part googleUpstreamPart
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
