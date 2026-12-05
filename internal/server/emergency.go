package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"billioncontext/internal/core"
	"billioncontext/internal/wire/responses"
)

// Emergency compression is the asynchronous replacement for the old
// synchronous overflow retry: when the upstream rejects a request as too
// long (or rate-limits it with 429), the proxy answers the client with a
// retryable error immediately and folds the transcript in a background job.
// The job deliberately never re-sends the original request; the client comes
// back with the same request after Retry-After and then sees the compressed
// state.
//
// The HTTP server itself is Go's net/http server, whose Linux transport is
// driven by the runtime netpoller (epoll). A job only runs in a goroutine and
// has no concurrency cap; it never occupies the request path.
const (
	emergencyRetryAfter  = 60
	emergencyBusyAfter   = 30
	emergencyJobTimeout  = 4 * time.Hour
	emergencyMinTokenGap = 256
	// A prompt estimated above one million tokens (about 7.5M characters)
	// must not be posted at all. It enters emergency compression directly
	// with an initial probe budget of 4M characters (half of the 8M
	// failed-body budget passed to the overflow loop).
	emergencyDirectTokenLimit  = 1_000_000
	emergencyDirectFailedChars = 8_000_000
)

// emergencyFailedChars is the failed-body character count handed to the
// overflow loop. The loop derives its initial l as failedChars/2, so a very
// large prompt starts with l = 4M characters instead of the much larger
// value implied by its token estimate.
func emergencyFailedChars(turn *preparedTurn) int {
	if turn == nil {
		return 1
	}
	if turn.TokenCount > emergencyDirectTokenLimit {
		return emergencyDirectFailedChars
	}
	chars := turn.TokenCount * 4
	if chars < 1 {
		return 1
	}
	return chars
}

type emergencyFingerprint struct {
	lastUserHash [32]byte
	lastUserLen  int
	sourceTokens int
	sourceLen    int
}

func fingerprintTurn(turn *preparedTurn) emergencyFingerprint {
	fp := emergencyFingerprint{}
	if turn == nil {
		return fp
	}
	fp.sourceTokens = turn.SourceTokens
	fp.sourceLen = len(turn.Source)
	for i := len(turn.Source) - 1; i >= 0; i-- {
		message := turn.Source[i]
		if message.Role != core.RoleUser {
			continue
		}
		text := message.TextBody()
		if text == "" {
			continue
		}
		fp.lastUserHash = sha256.Sum256([]byte(text))
		fp.lastUserLen = len(text)
		break
	}
	return fp
}

// similar reports whether two requests are the same turn for compression
// purposes: the current user message is byte-identical and the transcript is
// the same size within a small tolerance. A retry of the triggering request
// matches exactly; a new turn with a different user message does not.
func (a emergencyFingerprint) similar(b emergencyFingerprint) bool {
	if a.lastUserHash != b.lastUserHash || a.lastUserLen != b.lastUserLen {
		return false
	}
	if a.sourceLen != b.sourceLen {
		return false
	}
	diff := a.sourceTokens - b.sourceTokens
	if diff < 0 {
		diff = -diff
	}
	tolerance := a.sourceTokens / 20
	if tolerance < emergencyMinTokenGap {
		tolerance = emergencyMinTokenGap
	}
	return diff <= tolerance
}

type emergencyJob struct {
	key     string
	scope   string
	finger  emergencyFingerprint
	started time.Time
	done    chan struct{}
}

type emergencyManager struct {
	mu   sync.Mutex
	jobs map[string]*emergencyJob
}

func newEmergencyManager() *emergencyManager {
	return &emergencyManager{jobs: make(map[string]*emergencyJob)}
}

func emergencyKey(scope string, fp emergencyFingerprint) string {
	if scope != "" && scope != "default" {
		return scope
	}
	return "fp:" + hex.EncodeToString(fp.lastUserHash[:8])
}

// begin starts a background job. started is false when an equivalent job is
// already running or the same conversation is already being compacted. There
// is no cap on the number of concurrent jobs.
func (m *emergencyManager) begin(key, scope string, fp emergencyFingerprint) (*emergencyJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		if job.finger.similar(fp) || (scope != "" && scope != "default" && job.scope == scope) {
			return job, false
		}
	}
	job := &emergencyJob{key: key, scope: scope, finger: fp, started: time.Now(), done: make(chan struct{})}
	m.jobs[key] = job
	return job, true
}

func (m *emergencyManager) finish(job *emergencyJob) {
	if job == nil {
		return
	}
	m.mu.Lock()
	if current, ok := m.jobs[job.key]; ok && current == job {
		delete(m.jobs, job.key)
	}
	m.mu.Unlock()
	close(job.done)
}

// busyFor reports a running job whose turn is an equivalent request. Only a
// retry of the triggering request is rejected up front; another turn in the
// same conversation is allowed to proceed and will either fit the current
// compressed state or start/queue its own recovery if the upstream rejects it.
func (m *emergencyManager) busyFor(fp emergencyFingerprint) (*emergencyJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		if job.finger.similar(fp) {
			return job, true
		}
	}
	return nil, false
}

func (m *emergencyManager) active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.jobs)
}

// emergencyJobView is a read-only copy of one running job for the stats
// endpoint. The manager owns the channel and the map entry, so callers only
// ever see this snapshot.
type emergencyJobView struct {
	Scope        string
	Key          string
	Started      time.Time
	SourceTokens int
}

func (m *emergencyManager) snapshot() []emergencyJobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]emergencyJobView, 0, len(m.jobs))
	for _, job := range m.jobs {
		out = append(out, emergencyJobView{Scope: job.scope, Key: job.key, Started: job.started, SourceTokens: job.finger.sourceTokens})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}

// busyScope reports a running background job for this conversation. Unlike
// busyFor it ignores the fingerprint: any turn of a conversation that is
// currently being folded is rejected, because a render that races the job
// would show a half-compressed view.
func (m *emergencyManager) busyScope(scope string) bool {
	if scope == "" || scope == "default" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		if job.scope == scope {
			return true
		}
	}
	return false
}

// beingCompressed answers a request whose conversation is already being folded
// in the background ("beingCompressed" in the tool-loop design). It is
// deliberately scope-wide and read-only, so it never waits for the job.
func (s *Server) beingCompressed(w http.ResponseWriter, turn *preparedTurn) bool {
	if s.emergency == nil || turn == nil || !s.emergency.busyScope(turn.Scope) {
		return false
	}
	// This rejection happens before any upstream call, so it is the one
	// emergency response that leaves no [overflow] trail. Log it with the age
	// of the blocking job: without the age a stuck fold is indistinguishable
	// from a fresh one.
	age := s.emergency.busyAge(turn.Scope)
	s.logf("[emergency] busy scope=%s age=%s retry_after=%ds", turn.Scope, age.Round(time.Second), emergencyBusyAfter)
	writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
	return true
}

// busyAge reports how long the job blocking scope has been running, zero when
// no job matches.
func (m *emergencyManager) busyAge(scope string) time.Duration {
	if scope == "" || scope == "default" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		if job.scope == scope {
			return time.Since(job.started)
		}
	}
	return 0
}

type emergencyRun func(context.Context, *http.Request, *preparedTurn) (bool, error)

// startEmergency reserves a job and starts it with a request clone whose
// context survives this handler. Every lane hands it deep-copied request
// state: the handler releases its pooled body as soon as it returns.
func (s *Server) startEmergency(r *http.Request, turn *preparedTurn, run emergencyRun) bool {
	if s.emergency == nil || turn == nil {
		return false
	}
	fp := fingerprintTurn(turn)
	key := emergencyKey(turn.Scope, fp)
	job, started := s.emergency.begin(key, turn.Scope, fp)
	if !started {
		s.logf("[emergency] scope=%s lane=%s already running", turn.Scope, turn.Lane)
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), emergencyJobTimeout)
	request := r.Clone(ctx)
	request.Body = http.NoBody
	cloned := clonePreparedTurn(turn)
	go func() {
		defer cancel()
		defer s.emergency.finish(job)
		// The probes register themselves (postProbe/postProbeQuery), so the column
		// counts the requests actually waiting on the provider, not the job.
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logf("[emergency] scope=%s panic: %v", turn.Scope, recovered)
			}
		}()
		startedAt := time.Now()
		s.logf("[emergency] start scope=%s lane=%s source=%d tokens=%d", turn.Scope, turn.Lane, len(cloned.Source), cloned.SourceTokens)
		applied, err := run(ctx, request, cloned)
		elapsed := time.Since(startedAt)
		if err != nil {
			s.logf("[emergency] done scope=%s lane=%s applied=%v elapsed=%s error=%v", turn.Scope, turn.Lane, applied, elapsed.Round(time.Millisecond), err)
		} else {
			s.logf("[emergency] done scope=%s lane=%s applied=%v elapsed=%s", turn.Scope, turn.Lane, applied, elapsed.Round(time.Millisecond))
		}
	}()
	return true
}

// emergencyStatus is the upstream signal that starts asynchronous recovery.
// Only a genuine "request too long" rejection qualifies: a rate limit (429)
// says the provider is busy, and folding the context behind the client's back
// would neither fix it nor be safe.
func emergencyStatus(status int, body []byte) bool {
	return isContextOverflow(status, body)
}

func writeEmergencyResponse(w http.ResponseWriter, status, retryAfter int, kind, message string) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("X-Bili-Emergency", "compression")
	writeError(w, status, kind, message)
}

func (s *Server) writeEmergencyResult(w http.ResponseWriter, upstreamStatus int, started bool) {
	if !started {
		writeEmergencyResponse(w, http.StatusTooManyRequests, emergencyBusyAfter, "emergency_compression", "an equivalent request is already being emergency-compressed; retry after 30 seconds")
		return
	}
	status := http.StatusServiceUnavailable
	if upstreamStatus == http.StatusTooManyRequests {
		status = http.StatusTooManyRequests
	}
	writeEmergencyResponse(w, status, emergencyRetryAfter, "context_length_exceeded", "context is too long; emergency compression is running in the background; retry after 60 seconds")
}

// emergencyBusy rejects a retry of a turn that is already being compacted in
// the background. Other turns in the same conversation are not blocked; they
// either fit the current state or trigger their own recovery. The state is
// read-only here, so this check is cheap and never waits for the job.
func (s *Server) emergencyBusy(w http.ResponseWriter, turn *preparedTurn) bool {
	if s.emergency == nil || turn == nil {
		return false
	}
	job, similar := s.emergency.busyFor(fingerprintTurn(turn))
	if job == nil {
		return false
	}
	message := "this conversation is being emergency-compressed; retry after 30 seconds"
	if similar {
		message = "an equivalent request is already being emergency-compressed; retry after 30 seconds"
	}
	writeEmergencyResponse(w, http.StatusTooManyRequests, emergencyBusyAfter, "emergency_compression", message)
	return true
}

func deepCloneCoreMessages(in []core.CoreMessage) []core.CoreMessage {
	if in == nil {
		return nil
	}
	out := make([]core.CoreMessage, len(in))
	for i := range in {
		out[i] = in[i]
		if in[i].Text != nil {
			value := *in[i].Text
			out[i].Text = &value
		}
		if in[i].ToolName != nil {
			value := *in[i].ToolName
			out[i].ToolName = &value
		}
		if in[i].ToolCallID != nil {
			value := *in[i].ToolCallID
			out[i].ToolCallID = &value
		}
		if in[i].ThinkingTokens != nil {
			value := *in[i].ThinkingTokens
			out[i].ThinkingTokens = &value
		}
		if in[i].Ts != nil {
			value := *in[i].Ts
			out[i].Ts = &value
		}
		if in[i].RawUnchangedText != nil {
			value := *in[i].RawUnchangedText
			out[i].RawUnchangedText = &value
		}
		out[i].RawUnchangedBlock = cloneRaw(in[i].RawUnchangedBlock)
		out[i].RawAnthropicBlock = cloneRaw(in[i].RawAnthropicBlock)
		out[i].RawAnthropicMessage = cloneRaw(in[i].RawAnthropicMessage)
		out[i].RawOpenaiContent = cloneRaw(in[i].RawOpenaiContent)
		out[i].RawResponsesItem = cloneRaw(in[i].RawResponsesItem)
		if in[i].RawOpenaiContentParts != nil {
			out[i].RawOpenaiContentParts = make([]jsonkit.RawMessage, len(in[i].RawOpenaiContentParts))
			for j := range in[i].RawOpenaiContentParts {
				out[i].RawOpenaiContentParts[j] = cloneRaw(in[i].RawOpenaiContentParts[j])
			}
		}
		if in[i].RawGoogleParts != nil {
			out[i].RawGoogleParts = make([]jsonkit.RawMessage, len(in[i].RawGoogleParts))
			for j := range in[i].RawGoogleParts {
				out[i].RawGoogleParts[j] = cloneRaw(in[i].RawGoogleParts[j])
			}
		}
		out[i].MediaRefs = append([]string(nil), in[i].MediaRefs...)
		out[i].MediaSeeds = append([]string(nil), in[i].MediaSeeds...)
	}
	return out
}

func clonePreparedTurn(turn *preparedTurn) *preparedTurn {
	if turn == nil {
		return nil
	}
	cloned := *turn
	cloned.Source = deepCloneCoreMessages(turn.Source)
	cloned.Messages = deepCloneCoreMessages(turn.Messages)
	cloned.Compressible = append([]bool(nil), turn.Compressible...)
	// The job probes and folds in its own session: sharing the live request's
	// session would renumber its view and leak its appendix into the probes.
	if turn.Flat != nil {
		cloned.Flat = turn.Flat.Detached()
	}
	return &cloned
}

func cloneRaw(in jsonkit.RawMessage) jsonkit.RawMessage {
	if in == nil {
		return nil
	}
	return append(jsonkit.RawMessage(nil), in...)
}

func cloneRawMap(in map[string]jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	if in == nil {
		return nil
	}
	out := make(map[string]jsonkit.RawMessage, len(in))
	for key, value := range in {
		out[key] = cloneRaw(value)
	}
	return out
}

func cloneRawStringMap(in map[string]jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	return cloneRawMap(in)
}

func (s *Server) startOpenAIEmergencyJob(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, systemText string, failedChars int) bool {
	body := cloneRawMap(rawBody)
	return s.startEmergency(r, turn, func(ctx context.Context, request *http.Request, cloned *preparedTurn) (bool, error) {
		applied, err := s.openAIOverflowCompress(request, cloned, body, systemText, failedChars)
		return applied, err
	})
}

func (s *Server) triggerOpenAIEmergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, systemText string, failedChars, upstreamStatus int) {
	started := s.startOpenAIEmergencyJob(r, turn, rawBody, systemText, failedChars)
	s.writeEmergencyResult(w, upstreamStatus, started)
}

func (s *Server) startAnthropicEmergencyJob(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, system jsonkit.RawMessage, cacheControls map[string]jsonkit.RawMessage, failedChars int) bool {
	body := cloneRawMap(rawBody)
	systemCopy := cloneRaw(system)
	cacheCopy := cloneRawStringMap(cacheControls)
	return s.startEmergency(r, turn, func(ctx context.Context, request *http.Request, cloned *preparedTurn) (bool, error) {
		_, applied, err := s.anthropicOverflowCompress(request, cloned, body, systemCopy, cacheCopy, failedChars)
		return applied, err
	})
}

func (s *Server) triggerAnthropicEmergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, system jsonkit.RawMessage, cacheControls map[string]jsonkit.RawMessage, failedChars, upstreamStatus int) {
	started := s.startAnthropicEmergencyJob(r, turn, rawBody, system, cacheControls, failedChars)
	s.writeEmergencyResult(w, upstreamStatus, started)
}

func (s *Server) startResponsesEmergencyJob(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, failedChars int) (bool, error) {
	encoded, err := jsonkit.Marshal(rawBody)
	if err != nil {
		return false, fmt.Errorf("encode responses emergency body: %w", err)
	}
	return s.startEmergency(r, turn, func(ctx context.Context, request *http.Request, cloned *preparedTurn) (bool, error) {
		req, body, decodeErr := responses.DecodeRequest(encoded)
		if decodeErr != nil {
			return false, fmt.Errorf("decode responses emergency body: %w", decodeErr)
		}
		projection := responses.ResponsesToCore(req)
		_, applied, err := s.responsesOverflowCompress(request, cloned, body, projection, failedChars)
		return applied, err
	}), nil
}

func (s *Server) triggerResponsesEmergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, failedChars, upstreamStatus int) {
	started, err := s.startResponsesEmergencyJob(r, turn, rawBody, failedChars)
	if err != nil {
		s.logf("[emergency] %v", err)
		writeError(w, http.StatusInternalServerError, "api_error", "failed to start emergency compression")
		return
	}
	s.writeEmergencyResult(w, upstreamStatus, started)
}

func (s *Server) startGoogleEmergencyJob(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, model, clientSystem, staticSystem string, failedChars int) bool {
	body := cloneRawMap(rawBody)
	return s.startEmergency(r, turn, func(ctx context.Context, request *http.Request, cloned *preparedTurn) (bool, error) {
		_, applied, err := s.googleOverflowCompress(request, cloned, body, model, clientSystem, staticSystem, failedChars)
		return applied, err
	})
}

func (s *Server) triggerGoogleEmergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, model, clientSystem, staticSystem string, failedChars, upstreamStatus int) {
	started := s.startGoogleEmergencyJob(r, turn, rawBody, model, clientSystem, staticSystem, failedChars)
	s.writeEmergencyResult(w, upstreamStatus, started)
}
