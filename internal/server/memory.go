package server

import (
	"billioncontext/internal/jsonkit"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
)

type memoryProcess struct {
	RSSBytes       uint64  `json:"rssBytes"`
	HeapUsedBytes  uint64  `json:"heapUsedBytes"`
	HeapTotalBytes uint64  `json:"heapTotalBytes"`
	ExternalBytes  uint64  `json:"externalBytes"`
	PeakRSSBytes   *uint64 `json:"peakRssBytes"`
}

type memoryReport struct {
	OK      bool          `json:"ok"`
	Process memoryProcess `json:"process"`
}

// procStatusKB reads a Vm* counter from /proc/self/status, in bytes.
func procStatusKB(key string) (uint64, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, key+":") {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, key+":")))
		if len(fields) == 0 {
			return 0, false
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}

// buildMemoryReport maps Go runtime counters and Linux procfs onto the process
// leg of the TypeScript memory report.
func buildMemoryReport() memoryReport {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	report := memoryReport{
		OK: true,
		Process: memoryProcess{
			HeapUsedBytes:  stats.HeapAlloc,
			HeapTotalBytes: stats.HeapSys,
		},
	}
	if stats.Sys > stats.HeapSys {
		report.Process.ExternalBytes = stats.Sys - stats.HeapSys
	}
	if rss, ok := procStatusKB("VmRSS"); ok {
		report.Process.RSSBytes = rss
	}
	if hwm, ok := procStatusKB("VmHWM"); ok {
		report.Process.PeakRSSBytes = &hwm
	}
	return report
}

func (s *Server) serveMemory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	payload, err := jsonkit.MarshalIndent(buildMemoryReport(), "", "  ")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode memory report")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}
