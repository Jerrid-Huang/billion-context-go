package server

import (
	"sort"
	"sync"
	"time"
)

// scopeLock is the per-conversation ACP write lock. count tracks holders plus
// waiters so the map entry disappears once nobody needs it.
type scopeLock struct {
	mu    sync.Mutex
	count int
}

// laneName is the console's label for a wire lane.
func laneName(lane laneKind) string {
	switch lane {
	case laneAnthropic:
		return "anthropic"
	case laneOpenAI:
		return "openai"
	case laneResponses:
		return "responses"
	case laneGoogle:
		return "google"
	}
	return "-"
}

// inflightEntry is one model request inside the pipeline. The console lists it
// as upstream while it waits on the provider; in agent mode a finished request
// whose view is still retained is listed as retained instead.
type inflightEntry struct {
	id      int64
	scope   string
	lane    string
	started time.Time
}

// beginInflight registers a request and returns the id endInflight takes.
func (s *Server) beginInflight(scope, lane string) int64 {
	id := s.inflightID.Add(1)
	s.inflightMu.Lock()
	if s.inflight == nil {
		s.inflight = make(map[int64]inflightEntry, 4)
	}
	s.inflight[id] = inflightEntry{id: id, scope: scope, lane: lane, started: time.Now()}
	s.inflightMu.Unlock()
	return id
}

func (s *Server) endInflight(id int64) {
	s.inflightMu.Lock()
	delete(s.inflight, id)
	s.inflightMu.Unlock()
}

// lockScope serializes the ACP calls of one conversation. A call processing the
// context is a write lock: another call for the same scope queues behind it,
// and the console reports the scope as in flight while it is held.
func (s *Server) lockScope(scope string) func() {
	s.acpMu.Lock()
	if s.acpLocks == nil {
		s.acpLocks = make(map[string]*scopeLock)
		s.acpBusy = make(map[string]time.Time)
	}
	lock, ok := s.acpLocks[scope]
	if !ok {
		lock = &scopeLock{}
		s.acpLocks[scope] = lock
	}
	lock.count++
	if _, busy := s.acpBusy[scope]; !busy {
		s.acpBusy[scope] = time.Now()
	}
	s.acpMu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		s.acpMu.Lock()
		lock.count--
		if lock.count == 0 {
			delete(s.acpLocks, scope)
			delete(s.acpBusy, scope)
		}
		s.acpMu.Unlock()
	}
}

// inflightCount reports how many requests inside the pipeline belong to a
// scope; the emergency table shows it next to the job.
func (s *Server) inflightCount(scope string) int {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	count := 0
	for _, entry := range s.inflight {
		if entry.scope == scope {
			count++
		}
	}
	return count
}

// inflightProbeCount reports how many emergency probes of a scope are waiting
// on the provider right now.
func (s *Server) inflightProbeCount(scope string) int {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	count := 0
	for _, entry := range s.inflight {
		if entry.scope == scope && entry.lane == "probe" {
			count++
		}
	}
	return count
}

// requestsReport lists every request inside the pipeline plus, in agent mode,
// every finished request whose view is retained. The console renders it as a
// live table; proxy mode always reports upstream for a row, so the UI hides
// the status column there.
func (s *Server) requestsReport() []map[string]any {
	now := time.Now()
	out := []map[string]any{}
	// A conversation that is requesting upstream has no retained row: the view
	// it would expose is the one being replaced. The row flips to retained when
	// the response ends and touchRetained re-arms the entry.
	busy := make(map[string]bool, len(s.inflight))
	s.inflightMu.Lock()
	for _, entry := range s.inflight {
		busy[entry.scope] = true
		out = append(out, map[string]any{
			"scope":      entry.scope,
			"lane":       entry.lane,
			"state":      "upstream",
			"started":    entry.started,
			"ageSeconds": int(now.Sub(entry.started).Seconds()),
		})
	}
	s.inflightMu.Unlock()
	s.acpMu.Lock()
	for scope, started := range s.acpBusy {
		busy[scope] = true
		out = append(out, map[string]any{
			"scope":      scope,
			"lane":       "acp",
			"state":      "acp",
			"started":    started,
			"ageSeconds": int(now.Sub(started).Seconds()),
		})
	}
	s.acpMu.Unlock()
	if s.agentEnabled() {
		window := s.agentRetention()
		s.retainedMu.Lock()
		for scope, entry := range s.retained {
			if entry == nil || now.After(entry.expires) || busy[scope] {
				continue
			}
			started := entry.expires.Add(-window)
			out = append(out, map[string]any{
				"scope":      scope,
				"lane":       entry.lane,
				"state":      "retained",
				"started":    started,
				"ageSeconds": int(now.Sub(started).Seconds()),
			})
		}
		s.retainedMu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		left, _ := out[i]["started"].(time.Time)
		right, _ := out[j]["started"].(time.Time)
		return left.Before(right)
	})
	return out
}
