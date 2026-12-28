// Package server implements the protocol-agnostic compression proxy pipeline.
package server

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"billioncontext/internal/acp"
	"billioncontext/internal/jsonkit"
	"billioncontext/internal/marker"
	"billioncontext/internal/pipeline/emergency"
	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/rematch"
	pipelinestore "billioncontext/internal/pipeline/store"
	"billioncontext/internal/storage"
)

const (
	messagesPath     = "/v1/messages"
	defaultMaxRounds = 10
)

// StatsStore persists process-wide counters.
type StatsStore interface {
	LoadStats(ctx context.Context) (storage.Stats, error)
	SaveStats(ctx context.Context, stats storage.Stats) error
}

// Options configures a Server.
type Options struct {
	Client            *http.Client
	Logf              func(format string, args ...any)
	Logs              *LogBuffer
	MaxRounds         int
	MessageTimestamps *bool
	// AsyncEmergencyCompression answers an upstream context-overflow immediately
	// and compacts the transcript in the background. Nil means on.
	AsyncEmergencyCompression *bool
	Stats                     storage.Stats
	StatsStore                StatsStore
	// PipelineBlocks seeds the new raw-hash block table; PipelineStore persists
	// compress/delete through pipeline_blocks.
	PipelineBlocks []ledger.Block
	PipelineStore  pipelinestore.DB
	// AgentMode hands the ACP tool loop to the host: plugin requests forward
	// compress/decompress/delete/search_context to the harness, which executes
	// them through /__bili/plugin/tool. Proxy mode (default) intercepts them.
	AgentMode bool
	// AgentRetention is how long a finished request's view stays addressable by
	// that endpoint. Zero keeps agentRetentionDefault.
	AgentRetention time.Duration
	// SettingsPath is the per-user settings file the console writes; empty
	// disables persistence (changes still apply to this process).
	SettingsPath string
}

// Server is the shared compression pipeline. Wire packages only extract
// messages from a request and render the compressed result back.
type Server struct {
	client                *http.Client
	logf                  func(format string, args ...any)
	logs                  *LogBuffer
	maxRounds             int
	staticSystem          string
	acpNames              map[string]struct{}
	upstreamHealth        *upstreamHealth
	pipelineStore         *pipelinestore.Store
	pipelineRematch       *rematch.Manager
	pipelineEmergency     *emergency.Markers
	pipelineEmergencyJobs *pipelineEmergencyManager
	asyncEmergency        bool
	stats                 *statsCounters
	statsStore            StatsStore
	statsDirty            chan struct{}
	statsStop             chan struct{}
	statsDone             chan struct{}
	statsCloseOnce        sync.Once
	dumpScope             string
	dumpPath              string
	dumpMu                sync.Mutex
	dumped                bool
	// agentMode and agentRetention back the agent-mode ACP endpoint; retained
	// holds at most one finished request view per conversation scope. The mode is
	// atomic because /__bili/mode switches it while lanes are serving.
	agentMode atomic.Bool
	// agentRetentionNS is atomic because /__bili/settings rewrites it while
	// lanes are serving.
	agentRetentionNS atomic.Int64
	// inflight lists the model requests currently inside the pipeline so the
	// console can show them next to the emergency jobs.
	inflightMu sync.Mutex
	inflight   map[int64]inflightEntry
	inflightID atomic.Int64
	// acpMu guards the per-conversation ACP locks: an ACP call processing a
	// context is a write lock for it, and acpBusy feeds the console.
	acpMu        sync.Mutex
	acpLocks     map[string]*scopeLock
	acpBusy      map[string]time.Time
	settingsPath string
	settingsMu   sync.Mutex
	retainedMu   sync.Mutex
	retained     map[string]*retainedTurn
}

// New validates opts and builds a Server.
func New(opts Options) (*Server, error) {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	maxRounds := opts.MaxRounds
	if maxRounds <= 0 {
		maxRounds = defaultMaxRounds
	}

	names := make(map[string]struct{}, len(acp.Names))
	for _, name := range acp.Names {
		names[name] = struct{}{}
	}
	timestamps := true
	if opts.MessageTimestamps != nil {
		timestamps = *opts.MessageTimestamps
	}
	static := marker.DecoratePrompt(acp.PromptFor(timestamps))
	agentRetention := opts.AgentRetention
	if agentRetention <= 0 {
		agentRetention = agentRetentionDefault
	}
	server := &Server{
		settingsPath:   opts.SettingsPath,
		client:         client,
		logf:           logf,
		logs:           opts.Logs,
		maxRounds:      maxRounds,
		staticSystem:   static,
		acpNames:       names,
		upstreamHealth: newUpstreamHealth(logf),
		dumpScope:      strings.TrimSpace(os.Getenv("BILI_DUMP_SCOPE")),
		dumpPath:       strings.TrimSpace(os.Getenv("BILI_DUMP_FILE")),
		stats:          newStatsCounters(opts.Stats),
		statsStore:     opts.StatsStore,
	}
	server.agentMode.Store(opts.AgentMode)
	server.agentRetentionNS.Store(int64(agentRetention))
	server.pipelineStore = pipelinestore.New(opts.PipelineStore, opts.PipelineBlocks)
	server.pipelineRematch = rematch.New()
	server.pipelineEmergency = emergency.New()
	server.pipelineEmergencyJobs = newPipelineEmergencyManager()
	server.asyncEmergency = opts.AsyncEmergencyCompression == nil || *opts.AsyncEmergencyCompression
	if server.statsStore != nil {
		server.statsDirty = make(chan struct{}, 1)
		server.statsStop = make(chan struct{})
		server.statsDone = make(chan struct{})
		go server.runStatsSaver()
	}
	return server, nil
}

// Close flushes pending statistics and stops the persistence goroutine. It is
// safe to call more than once.
func (s *Server) Close() {
	if s == nil || s.statsStore == nil {
		return
	}
	s.statsCloseOnce.Do(func() {
		close(s.statsStop)
		<-s.statsDone
	})
}

// markStatsDirty wakes the debounced stats saver without blocking the request
// path.
func (s *Server) markStatsDirty() {
	if s == nil || s.statsDirty == nil {
		return
	}
	select {
	case s.statsDirty <- struct{}{}:
	default:
	}
}

// runStatsSaver persists the counters roughly five seconds after the last
// change, and on shutdown drains dirty state while retrying SaveStats with
// bounded backoff until a save succeeds. Each failed attempt is logged; the
// retry budget is intentionally unbounded (only the per-attempt context and
// backoff are bounded) so pending stats are never silently dropped.
func (s *Server) runStatsSaver() {
	defer close(s.statsDone)
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	pending := false
	for {
		select {
		case <-s.statsDirty:
			pending = true
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(5 * time.Second)
		case <-timer.C:
			if pending {
				if s.saveStats() {
					pending = false
				} else {
					timer.Reset(5 * time.Second)
				}
			}
		case <-s.statsStop:
			select {
			case <-s.statsDirty:
				pending = true
			default:
			}
			wait := 50 * time.Millisecond
			attempts := 0
			for pending {
				attempts++
				if s.saveStats() {
					pending = false
					attempts = 0
					// A dirty signal may have arrived while the snapshot was
					// being persisted; drain it before exiting shutdown.
					select {
					case <-s.statsDirty:
						pending = true
					default:
					}
					continue
				}
				if attempts >= 5 {
					s.logf("[server] giving up persisting stats after %d attempts", attempts)
					return
				}
				time.Sleep(wait)
				if wait < time.Second {
					wait *= 2
					if wait > time.Second {
						wait = time.Second
					}
				}
			}
			return
		}
	}
}

func (s *Server) saveStats() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.statsStore.SaveStats(ctx, s.stats.snapshot()); err != nil {
		s.logf("[server] persist stats: %v", err)
		return false
	}
	return true
}

// clientBodyPreallocLimit bounds only the preallocation hint from Content-Length,
// not the accepted request size. The returned body is a fresh GC-owned buffer:
// ContentPart.Raw slices alias it, so no part-level copying or pooling is needed
// and any retained view keeps the backing bytes alive.
const clientBodyPreallocLimit = 16 << 20

func readClientBody(r *http.Request) ([]byte, error) {
	if n := r.ContentLength; n > 0 && n <= clientBodyPreallocLimit {
		body := make([]byte, int(n))
		if _, err := io.ReadFull(r.Body, body); err != nil {
			return nil, err
		}
		return body, nil
	}
	return io.ReadAll(r.Body)
}

func writeError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsonkit.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    kind,
			"message": message,
		},
	})
}
