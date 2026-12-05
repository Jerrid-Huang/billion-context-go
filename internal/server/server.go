// Package server implements the protocol-agnostic compression proxy pipeline.
package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"billioncontext/internal/acp"
	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/imgtokens"
	"billioncontext/internal/marker"
	"billioncontext/internal/media"
	"billioncontext/internal/storage"
	"billioncontext/internal/tokenize"
	"billioncontext/internal/wire/anthropic"
)

const (
	messagesPath     = "/v1/messages"
	maxRequestBody   = 100 << 20
	defaultMaxRounds = 10
	// defaultContextLimit is the window used when neither the host plugin nor
	// an operator setting names one: 256K tokens, the same target the tail note
	// asks the model to stay under.
	defaultContextLimit = 262144
	// defaultOutputHeadroomMaxPct caps the output reservation at a quarter of
	// the window (compress.outputHeadroomMaxPct, #896).
	defaultOutputHeadroomMaxPct = 0.25
)

// StatsStore persists process-wide counters.
type StatsStore interface {
	LoadStats(ctx context.Context) (storage.Stats, error)
	SaveStats(ctx context.Context, stats storage.Stats) error
}

// Options configures a Server.
type Options struct {
	Config            core.Config
	ModelContextLimit int
	// ModelContextLimitSet marks ModelContextLimit as an explicit operator
	// window. Without it the per-model table decides (config.LookupContextLimit).
	ModelContextLimitSet bool
	Client               *http.Client
	Logf                 func(format string, args ...any)
	Logs                 *LogBuffer
	MaxRounds            int
	ImageRescale         *bool
	ImageMaxDim          int
	ImageBilling         string
	ImageTokenCap        int
	MessageTimestamps    *bool
	// OutputHeadroomMaxPct caps the outbound-budget reservation taken out of
	// the context window (compress.outputHeadroomMaxPct, default 0.25).
	OutputHeadroomMaxPct float64
	// AsyncEmergencyCompression answers an upstream context-overflow (or 429)
	// immediately and compacts the transcript in the background. Nil means on;
	// the test helper turns it off so synchronous overflow tests stay valid.
	AsyncEmergencyCompression *bool
	Stats                     storage.Stats
	StatsStore                StatsStore
	// FlatBlocks seeds the unit-hash ledger and FlatStore persists it.
	FlatBlocks []flatledger.Block
	FlatStore  UnitBlockStore
	// ContextUsage appends a trailing "[Context usage: ...]" message with the
	// live estimate and the recommended cap. Nil means on; tests that assert
	// exact message counts turn it off.
	ContextUsage *bool
	// AgentMode hands the ACP tool loop to the host: plugin requests forward
	// compress/decompress/delete/search_context to the harness, which executes
	// them through /__bili/plugin/tool. Proxy mode (default) intercepts them.
	AgentMode bool
	// AgentRetention is how long a finished request's view stays addressable by
	// that endpoint. Zero keeps agentRetentionDefault.
	AgentRetention time.Duration
	// ContextTarget is the token count the nudge asks the model to stay under.
	// Zero keeps contextUsageTargetTokens.
	ContextTarget int
	// SettingsPath is the per-user settings file the console writes; empty
	// disables persistence (changes still apply to this process).
	SettingsPath string
}

// Server is the shared compression pipeline. Wire packages only extract
// messages from a request and render the compressed result back.
type Server struct {
	config       core.Config
	client       *http.Client
	logf         func(format string, args ...any)
	logs         *LogBuffer
	maxRounds    int
	staticSystem string
	headroomCap  float64
	// modelContextLimit is this process's default denominator; configured says
	// an operator chose it, so it outranks the built-in model table.
	modelContextLimit           int
	modelContextLimitConfigured bool
	acpNames                    map[string]struct{}
	images                      *media.Engine
	imageBilling                string
	imageTokenCap               int
	upstreamHealth              *upstreamHealth
	flatStore                   *flatStore
	contextUsage                bool
	stats                       *statsCounters
	statsStore                  StatsStore
	statsDirty                  chan struct{}
	statsStop                   chan struct{}
	statsDone                   chan struct{}
	statsCloseOnce              sync.Once
	asyncEmergency              bool
	emergency                   *emergencyManager
	dumpScope                   string
	dumpPath                    string
	dumpMu                      sync.Mutex
	dumped                      bool
	// agentMode and agentRetention back the agent-mode ACP endpoint; retained
	// holds at most one finished request view per conversation scope. The mode is
	// atomic because /__bili/mode switches it while lanes are serving.
	agentMode atomic.Bool
	// agentRetentionNS and contextTarget are atomic because /__bili/settings
	// rewrites them while lanes are serving.
	agentRetentionNS atomic.Int64
	contextTarget    atomic.Int64
	// inflight lists the model requests currently inside the pipeline so the
	// console can show them next to the emergency jobs.
	inflightMu sync.Mutex
	inflight   map[int64]inflightEntry
	inflightID atomic.Int64
	// unitTrail remembers each conversation's unit hashes so a request can log
	// the first unit the next request no longer matches.
	unitMu    sync.Mutex
	unitTrail map[string]*unitTrail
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
	config := opts.Config
	limit := opts.ModelContextLimit
	if limit <= 0 {
		limit = config.ModelContextLimit
	}
	if limit <= 0 {
		limit = defaultContextLimit
	}
	config.ModelContextLimit = limit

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
	var images *media.Engine
	if opts.ImageRescale == nil || *opts.ImageRescale {
		images = media.NewEngine(opts.ImageMaxDim)
	}
	billing := strings.TrimSpace(opts.ImageBilling)
	if billing == "" {
		billing = imgtokens.BillingAuto
	}
	imageTokenCap := opts.ImageTokenCap
	if imageTokenCap < 0 {
		imageTokenCap = 0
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
	headroomCap := opts.OutputHeadroomMaxPct
	if headroomCap <= 0 || headroomCap > 1 {
		headroomCap = defaultOutputHeadroomMaxPct
	}
	agentRetention := opts.AgentRetention
	if agentRetention <= 0 {
		agentRetention = agentRetentionDefault
	}
	target := opts.ContextTarget
	if target <= 0 {
		target = contextUsageTargetTokens
	}
	server := &Server{
		settingsPath:                opts.SettingsPath,
		config:                      config,
		client:                      client,
		logf:                        logf,
		logs:                        opts.Logs,
		maxRounds:                   maxRounds,
		staticSystem:                static,
		headroomCap:                 headroomCap,
		modelContextLimit:           limit,
		modelContextLimitConfigured: opts.ModelContextLimitSet,
		acpNames:                    names,
		images:                      images,
		imageBilling:                billing,
		imageTokenCap:               imageTokenCap,
		upstreamHealth:              newUpstreamHealth(logf),
		asyncEmergency:              opts.AsyncEmergencyCompression == nil || *opts.AsyncEmergencyCompression,
		dumpScope:                   strings.TrimSpace(os.Getenv("BILI_DUMP_SCOPE")),
		dumpPath:                    strings.TrimSpace(os.Getenv("BILI_DUMP_FILE")),
		stats:                       newStatsCounters(opts.Stats),
		statsStore:                  opts.StatsStore,
	}
	server.agentMode.Store(opts.AgentMode)
	server.agentRetentionNS.Store(int64(agentRetention))
	server.contextTarget.Store(int64(target))
	server.flatStore = newFlatStore(opts.FlatStore, logf)
	server.flatStore.load(opts.FlatBlocks)
	total, alive := server.flatStore.count()
	logf("[flat] loaded blocks=%d alive=%d", total, alive)
	server.contextUsage = true
	if opts.ContextUsage != nil {
		server.contextUsage = *opts.ContextUsage
	}
	if server.asyncEmergency {
		server.emergency = newEmergencyManager()
	}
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
// change, and once more on shutdown.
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
				s.saveStats()
				pending = false
			}
		case <-s.statsStop:
			if pending {
				s.saveStats()
			}
			return
		}
	}
}

func (s *Server) saveStats() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.statsStore.SaveStats(ctx, s.stats.snapshot()); err != nil {
		s.logf("[server] persist stats: %v", err)
	}
}

// readClientBody sizes the body buffer from Content-Length so multi-megabyte
// transcripts are copied once instead of growing through bytes.Buffer.
func readClientBody(r *http.Request) ([]byte, error) {
	if n := r.ContentLength; n > 0 && n <= maxRequestBody {
		body := acquireClientBody(int(n))
		if _, err := io.ReadFull(r.Body, body); err != nil {
			releaseClientBody(body)
			return nil, err
		}
		return body, nil
	}
	return io.ReadAll(r.Body)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	body, err := readClientBody(r)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 100 MiB")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	markRead(r, len(body))
	defer releaseClientBody(body)

	req, rawBody, err := anthropic.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	markParsed(r)

	system := anthropic.ExtractSystem(req)
	flat := anthropic.AnthropicToCore(req)
	normalized := normalizeMessages(flat.Msgs)
	textTokens := normalized.MessageTokens + countTurnTokens(nil, system, req.Tools)
	tokenCount := textTokens + s.imageTokenCost("anthropic", body, normalized.HasImages)
	markCore(r)

	turn := s.prepareTurn(scopeFromRequest(r), laneFromRequest(r), s.judgeContextLimitFor(r, req.Model, rawBody), flat.Msgs, tokenCount)
	markPrepared(r)
	turn.PluginMode = s.pluginModeFromRequest(r)
	s.serveTurn(w, r, req, rawBody, system, flat.CacheControls, turn)
}

func countTurnTokens(messages []core.CoreMessage, system string, tools []jsonkit.RawMessage) int {
	total := 0
	for _, message := range messages {
		total += countMessageTokens(message)
	}
	total += tokenize.CachedCountTokens(system)
	parts := make([]string, 0, len(tools))
	for _, tool := range tools {
		parts = append(parts, string(tool))
	}
	total += tokenize.CachedCountTokens(strings.Join(parts, ""))
	return total
}

func (s *Server) imageTokenCost(protocol string, body []byte, hasImages bool) int {
	if !hasImages {
		return 0
	}
	return imgtokens.TokensInRawBody(protocol, body, imgtokens.ResolveBilling(s.imageBilling), s.imageTokenCap)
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
