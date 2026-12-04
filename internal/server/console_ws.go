package server

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

const websocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

var errNotWebSocket = errors.New("not a websocket upgrade")

func websocketAccept(key string) string {
	sum := sha1.Sum([]byte(key + websocketGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerHasToken(value, token string) bool {
	for _, part := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

type wsConn struct{ conn net.Conn }

func (c *wsConn) Close() error { return c.conn.Close() }

func (c *wsConn) WriteText(payload []byte) error {
	_, err := c.conn.Write(websocketTextFrame(payload))
	return err
}

func websocketTextFrame(payload []byte) []byte {
	n := len(payload)
	frame := make([]byte, 0, 10+n)
	frame = append(frame, 0x81)
	switch {
	case n < 126:
		frame = append(frame, byte(n))
	case n <= 0xffff:
		frame = append(frame, 126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 127)
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(n))
		frame = append(frame, length[:]...)
	}
	return append(frame, payload...)
}

func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!headerHasToken(r.Header.Get("Connection"), "upgrade") ||
		strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		return nil, errNotWebSocket
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errNotWebSocket
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("websocket: hijacker unavailable")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", websocketAccept(key)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn}, nil
}

func (s *Server) serveConsoleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgradeWebSocket(w, r)
	if err != nil {
		if errors.Is(err, errNotWebSocket) {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}
	defer conn.Close()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		payload, err := json.Marshal(s.consolePayload())
		if err != nil {
			return
		}
		if err := conn.WriteText(payload); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) consolePayload() map[string]any {
	totals := s.stats.snapshot()
	return map[string]any{
		"mode":     s.modeName(),
		"settings": s.settingsPayload(),
		"requests": s.requestsReport(),
		"health":   map[string]any{"ok": true, "version": serverVersion},
		"stats": map[string]any{
			"ok": true, "version": serverVersion, "totals": totals,
			"metrics": statsMetrics(totals), "emergency": s.emergencyJobs(),
		},
		"upstreams": s.upstreamsReport(),
		"logs":      s.logsReport(500),
	}
}

func (s *Server) upstreamsReport() upstreamHealthReport {
	if s.upstreamHealth == nil {
		return upstreamHealthReport{Upstreams: []upstreamHealthEntry{}}
	}
	return s.upstreamHealth.report()
}

type consoleLogEntry struct {
	Seq  uint64 `json:"seq"`
	Text string `json:"text"`
}

type consoleLogs struct {
	Total   int               `json:"total"`
	Shown   int               `json:"shown"`
	Omitted int               `json:"omitted"`
	Entries []consoleLogEntry `json:"entries"`
}

func (s *Server) logsReport(lines int) consoleLogs {
	if lines <= 0 {
		lines = 500
	}
	out := consoleLogs{Entries: []consoleLogEntry{}}
	if s.logs == nil {
		return out
	}
	all := s.logs.Snapshot()
	out.Total = len(all)
	start := len(all) - lines
	if start < 0 {
		start = 0
	}
	out.Omitted = start
	out.Shown = len(all) - start
	for _, line := range all[start:] {
		out.Entries = append(out.Entries, consoleLogEntry{Seq: line.Seq, Text: formatLogLine(line)})
	}
	return out
}
