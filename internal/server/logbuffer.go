package server

import (
	"strings"
	"sync"
	"time"
)

// defaultLogBufferLines bounds the in-memory run-log ring used by
// /__bili/logs. The TypeScript product keeps a rotated file set on disk; the
// Go build has no file logger, so a bounded ring is the equivalent source.
const defaultLogBufferLines = 10000

// logLine is one physical log line and the wall-clock instant it was captured.
type logLine struct {
	Seq  uint64
	At   time.Time
	Text string
}

// LogBuffer is a concurrency-safe, bounded ring of recent log lines. It is
// populated by the process logf sink and read by the management logs endpoint.
type LogBuffer struct {
	mu       sync.Mutex
	lines    []logLine
	maxLines int
	seq      uint64
}

// NewLogBuffer returns a ring retaining at most max lines. A non-positive max
// selects defaultLogBufferLines.
func NewLogBuffer(maxLines int) *LogBuffer {
	if maxLines <= 0 {
		maxLines = defaultLogBufferLines
	}
	return &LogBuffer{maxLines: maxLines}
}

// Add timestamps and records one message. Multi-line messages become one ring
// entry per physical line, mirroring the TypeScript logger's per-line prefix.
func (b *LogBuffer) Add(text string) {
	b.addAt(time.Now(), text)
}

func (b *LogBuffer) addAt(at time.Time, text string) {
	if b == nil {
		return
	}
	text = strings.TrimSuffix(text, "\n")
	text = strings.TrimSuffix(text, "\r")
	physical := strings.Split(text, "\n")
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, line := range physical {
		line = strings.TrimSuffix(line, "\r")
		b.seq++
		b.lines = append(b.lines, logLine{Seq: b.seq, At: at, Text: line})
	}
	if overflow := len(b.lines) - b.maxLines; overflow > 0 {
		copy(b.lines, b.lines[overflow:])
		b.lines = b.lines[:b.maxLines]
	}
}

// Snapshot returns the retained lines oldest first. The returned slice is a
// copy; callers may freely inspect it.
func (b *LogBuffer) Snapshot() []logLine {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]logLine, len(b.lines))
	copy(out, b.lines)
	return out
}
