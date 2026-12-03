package server

import (
	"billioncontext/internal/jsonkit"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	logsDefaultLines = 500
	logsMaxLines     = 2000
	logsMaxContext   = 50
	logsMaxWindowSec = 3600
)

type logsResponse struct {
	Path       string   `json:"path"`
	Retention  any      `json:"retention"`
	Total      int      `json:"total"`
	Shown      int      `json:"shown"`
	Omitted    int      `json:"omitted"`
	Lines      []string `json:"lines"`
	IsMatch    *[]bool  `json:"isMatch,omitempty"`
	Unreadable []string `json:"unreadable,omitempty"`
}

type logSelection struct {
	total    int
	omitted  int
	lines    []string
	isMatch  []bool
	filtered bool
}

// formatLogLine mirrors src/logger.ts logTimestamp: local wall-clock time with
// millisecond precision and no zone suffix.
func formatLogLine(line logLine) string {
	return line.At.Format("2006-01-02T15:04:05.000") + " " + line.Text
}

func renderLogLines(lines []logLine) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = formatLogLine(line)
	}
	return out
}

// tailIndexes keeps the newest n selected indexes and reports how many older
// selected rows were dropped.
func tailIndexes(indexes []int, n int) ([]int, int) {
	if n < 1 {
		n = 1
	}
	if len(indexes) <= n {
		return indexes, 0
	}
	return indexes[len(indexes)-n:], len(indexes) - n
}

func indexesToSelection(all []logLine, indexes []int, n int, flags []bool, filtered bool) logSelection {
	kept, omitted := tailIndexes(indexes, n)
	lines := make([]string, len(kept))
	match := make([]bool, len(kept))
	for i, index := range kept {
		lines[i] = formatLogLine(all[index])
		if flags != nil {
			match[i] = flags[index]
		}
	}
	if filtered && match == nil {
		match = []bool{}
	}
	return logSelection{omitted: omitted, lines: lines, isMatch: match, filtered: filtered}
}

// selectLogs applies the TypeScript viewer's selection policy to the retained
// ring: raw tail, exact hits, per-hit context, or a time window around the
// first and last hit. win wins over ctx; both lose to an empty query.
func selectLogs(all []logLine, query string, n, contextLines, windowSec int) logSelection {
	query = strings.TrimSpace(query)
	if query == "" {
		indexes := make([]int, len(all))
		for i := range all {
			indexes[i] = i
		}
		sel := indexesToSelection(all, indexes, n, nil, false)
		sel.total = len(all)
		return sel
	}
	lower := strings.ToLower(query)
	hits := make([]bool, len(all))
	total := 0
	for i, line := range all {
		if strings.Contains(strings.ToLower(formatLogLine(line)), lower) {
			hits[i] = true
			total++
		}
	}
	if total == 0 {
		return logSelection{lines: []string{}, isMatch: []bool{}, filtered: true}
	}

	if windowSec > 0 {
		first, last := -1, -1
		for i, hit := range hits {
			if !hit {
				continue
			}
			if first < 0 {
				first = i
			}
			last = i
		}
		loT := all[first].At.Add(-time.Duration(windowSec) * time.Second)
		hiT := all[last].At.Add(time.Duration(windowSec) * time.Second)
		lo := first
		for lo > 0 && !all[lo-1].At.Before(loT) {
			lo--
		}
		hi := last
		for hi+1 < len(all) && !all[hi+1].At.After(hiT) {
			hi++
		}
		indexes := make([]int, 0, hi-lo+1)
		for i := lo; i <= hi; i++ {
			indexes = append(indexes, i)
		}
		sel := indexesToSelection(all, indexes, n, hits, true)
		sel.total = total
		return sel
	}

	if contextLines > 0 {
		selected := make([]bool, len(all))
		selectedCount := 0
		for i, hit := range hits {
			if !hit {
				continue
			}
			from := i - contextLines
			if from < 0 {
				from = 0
			}
			to := i + contextLines
			if to >= len(all) {
				to = len(all) - 1
			}
			for j := from; j <= to; j++ {
				if !selected[j] {
					selected[j] = true
					selectedCount++
				}
			}
		}
		indexes := make([]int, 0, selectedCount)
		for i, ok := range selected {
			if ok {
				indexes = append(indexes, i)
			}
		}
		sel := indexesToSelection(all, indexes, n, hits, true)
		sel.total = total
		return sel
	}

	indexes := make([]int, 0, total)
	for i, hit := range hits {
		if hit {
			indexes = append(indexes, i)
		}
	}
	sel := indexesToSelection(all, indexes, n, hits, true)
	sel.total = total
	return sel
}

func queryInt(values map[string][]string, key string, fallback int) int {
	raw := ""
	if list := values[key]; len(list) > 0 {
		raw = list[0]
	}
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func clampLogsQuery(query map[string][]string) (q string, n, contextLines, windowSec int, raw, full bool) {
	if list := query["q"]; len(list) > 0 {
		q = strings.TrimSpace(list[0])
	}
	n = queryInt(query, "lines", logsDefaultLines)
	if n <= 0 {
		n = logsDefaultLines
	}
	if n > logsMaxLines {
		n = logsMaxLines
	}
	contextLines = queryInt(query, "ctx", 0)
	if contextLines < 0 {
		contextLines = 0
	}
	if contextLines > logsMaxContext {
		contextLines = logsMaxContext
	}
	windowSec = queryInt(query, "win", 0)
	if windowSec < 0 {
		windowSec = 0
	}
	if windowSec > logsMaxWindowSec {
		windowSec = logsMaxWindowSec
	}
	raw = firstQuery(query, "raw") == "1"
	full = raw && firstQuery(query, "all") == "1"
	return
}

func firstQuery(query map[string][]string, key string) string {
	if list := query[key]; len(list) > 0 {
		return list[0]
	}
	return ""
}

func writeLogDownload(w http.ResponseWriter, filename, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (s *Server) serveLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	q, n, contextLines, windowSec, raw, full := clampLogsQuery(r.URL.Query())
	all := s.logs.Snapshot()

	if full {
		writeLogDownload(w, "billion-context-full-log.txt", strings.Join(renderLogLines(all), "\n"))
		return
	}

	sel := selectLogs(all, q, n, contextLines, windowSec)
	if raw {
		writeLogDownload(w, "billion-context-log.txt", strings.Join(sel.lines, "\n"))
		return
	}

	body := logsResponse{
		Path:      "memory",
		Retention: nil,
		Total:     sel.total,
		Shown:     len(sel.lines),
		Omitted:   sel.omitted,
		Lines:     sel.lines,
	}
	if body.Lines == nil {
		body.Lines = []string{}
	}
	if sel.filtered {
		match := sel.isMatch
		if match == nil {
			match = []bool{}
		}
		body.IsMatch = &match
	}
	payload, err := jsonkit.MarshalIndent(body, "", "  ")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode logs")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}
