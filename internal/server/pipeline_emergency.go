package server

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/emergency"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/view"
)

// pipelineMaxOutboundBytes is the hard outbound request size guard. A body
// larger than this is never sent upstream; it enters emergency compression.
const pipelineMaxOutboundBytes = protocol.MaxRenderBytes

// pipelineOutboundTooLarge reports whether a final outbound body must enter
// emergency compression instead of being sent upstream.
func pipelineOutboundTooLarge(n int) bool {
	return n > pipelineMaxOutboundBytes
}

// isContextOverflow reports whether an upstream error body carries a
// context-window / length signal. Rate limits, quota, auth and billing errors
// are deliberately excluded. The HTTP status is ignored because gateways wrap
// the same upstream body under different status codes.
func isContextOverflow(_ int, body []byte) bool {
	text := strings.ToLower(string(body))
	for _, needle := range []string{
		"budget_exceeded", "exceededbudget", "exceeded budget", "budget exceeded", "over budget",
		"quota", "rate limit", "rate_limit", "too many requests",
		"insufficient balance", "insufficient_balance", "billing", "payment", "credit balance",
		"refresh token", "revoked", "sign-in", "sign in", "unauthorized", "authentication",
		"invalid token", "token expired", "expired token", "access token", "authorization",
		"forbidden", "permission denied",
		"invalid api key", "switched off", "not served", "model not found", "model_not_found",
		"overloaded", "temporarily unavailable",
		// Transport and gateway failures can contain generic words such as
		// "token" or "length" without being a context-window rejection.
		"transferencodingerror", "transfer encoding", "transfer length header",
		"response payload is not completed", "apiconnectionerror",
		"connection reset", "connection refused", "connection closed", "broken pipe",
		"unexpected eof", "i/o timeout", "context deadline exceeded", "context canceled",
		"timeout", "tls handshake", "no such host", "network is unreachable",
		"bad gateway", "gateway timeout", "service unavailable",
		// Chinese transport/account wording.
		"超时", "网络", "连接", "配额", "余额", "欠费", "限流", "频率", "鉴权", "认证",
		"无效token", "无效 token", "token无效", "token 无效", "token过期", "token 过期",
		"无效令牌", "令牌无效", "密钥",
	} {
		if strings.Contains(text, needle) {
			return false
		}
	}
	for _, needle := range []string{
		// Match explicit context-window / prompt-size rejections only. Generic
		// stems such as "exceed", "token", "long" and "length" also appear in
		// HTTP framing and connection errors.
		"context_length_exceeded", "context length", "context window", "context limit",
		"maximum context", "max context", "exceeds context",
		"prompt is too long", "prompt too long", "prompt exceeds", "prompt length",
		"input is too long", "input too long", "input exceeds", "input length",
		"messages too long", "message is too long", "conversation is too long",
		"request is too long", "request too long",
		"reduce the length of the messages", "reduce your prompt",
		"shorten the prompt", "shorten your prompt",
		"too many tokens", "token count exceeds", "token count exceeded",
		"exceeds the maximum number of tokens", "exceeds max tokens",
		"exceeds the token limit", "token limit exceeded", "exceeded token limit",
		"requested too many tokens",
		// Chinese explicit context-window / prompt-size wording.
		"上下文长度", "上下文窗口", "上下文超过", "上下文超出", "上下文过长", "上下文超长",
		"上下文限制", "最大上下文", "超过最大上下文", "超出最大上下文",
		"提示词过长", "提示词超长", "提示过长", "输入过长", "输入超长", "输入超过", "输入超出",
		"内容过长", "内容超长", "消息过长", "消息超长", "对话过长", "对话超长",
		"会话过长", "会话超长", "请求过长", "请求超长", "文本过长", "文本超长",
		"输入长度", "内容长度", "提示长度", "消息长度", "请求长度",
		"超过最大长度", "超出最大长度", "超过长度限制", "超出长度限制", "长度超限",
		"长度超过限制", "长度超出限制",
		"token数量超过", "token 数量超过", "token数量超出", "token 数量超出",
		"token数量超限", "token 数量超限",
		"token数超过", "token 数超过", "token超出", "token 超出", "token超过", "token 超过",
		"token数超限", "token 数超限", "token超限", "token 超限",
		"tokens超过", "tokens 超过", "令牌数超过", "令牌数量超过", "令牌数量超出",
		"令牌数超限", "令牌数量超限",
		"image items", "image limit", "too many images", "image count",
		"maximum number of images",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// isImageLimitError reports whether an upstream rejection specifically says
// the request carried too many image items. It lets the emergency loop adapt
// its per-window image budget without shrinking the character budget.
func isImageLimitError(body []byte) bool {
	text := strings.ToLower(string(body))
	for _, needle := range []string{
		"image items", "image limit", "too many images", "image count",
		"maximum number of images",
		"图片数量", "图片过多", "图片超过", "图片超限", "图像数量", "照片数量",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// pipelineEmergencyFingerprint identifies the turn that started an emergency
// job. Equivalent requests (same newest user unit and same source length) are
// the same compression turn even under the shared default scope.
type pipelineEmergencyFingerprint struct {
	lastUserHash [32]byte
	sourceLen    int
}

func (a pipelineEmergencyFingerprint) similar(b pipelineEmergencyFingerprint) bool {
	return a.lastUserHash == b.lastUserHash && a.sourceLen == b.sourceLen
}

func pipelineEmergencyFingerprintFor(turn *preparedTurn) pipelineEmergencyFingerprint {
	var fp pipelineEmergencyFingerprint
	if turn == nil || turn.Pipeline == nil || turn.Pipeline.Protocol == nil {
		return fp
	}
	hunits := turn.Pipeline.Protocol.Hunits()
	fp.sourceLen = len(hunits)
	lastUser := -1
	if turn.Pipeline.View.LastUserUnit >= 0 && turn.Pipeline.View.LastUserUnit < len(hunits) {
		lastUser = turn.Pipeline.View.LastUserUnit
	}
	if lastUser < 0 {
		for i := range hunits {
			u := hunits[i].Unit
			if u == nil || u.Body == nil {
				continue
			}
			if u.Body.Role == "user" && u.Body.Type == pipeline.MessageTypeMessage {
				lastUser = i
			}
		}
	}
	if lastUser >= 0 {
		fp.lastUserHash = hunits[lastUser].Hash
	}
	return fp
}

// pipelineEmergencyKey names a job for the management surface. A named
// conversation keys by scope; the shared default scope keys by fingerprint.
func pipelineEmergencyKey(scope string, fp pipelineEmergencyFingerprint) string {
	if scope != "" && scope != "default" {
		return scope
	}
	return "fp:" + hex.EncodeToString(fp.lastUserHash[:8])
}

type pipelineEmergencyJob struct {
	scope       string
	key         string
	started     time.Time
	token       emergency.Token
	fingerprint pipelineEmergencyFingerprint
}

type pipelineEmergencyManager struct {
	mu   sync.Mutex
	jobs map[*pipelineEmergencyJob]struct{}
}

func newPipelineEmergencyManager() *pipelineEmergencyManager {
	return &pipelineEmergencyManager{jobs: make(map[*pipelineEmergencyJob]struct{})}
}

func (m *pipelineEmergencyManager) add(job *pipelineEmergencyJob) {
	if m == nil || job == nil {
		return
	}
	m.mu.Lock()
	if m.jobs == nil {
		m.jobs = make(map[*pipelineEmergencyJob]struct{})
	}
	m.jobs[job] = struct{}{}
	m.mu.Unlock()
}

// begin reserves a job. started is false when an equivalent request or the
// same named conversation is already being compacted.
func (m *pipelineEmergencyManager) begin(key, scope string, fp pipelineEmergencyFingerprint) (*pipelineEmergencyJob, bool) {
	if m == nil {
		return &pipelineEmergencyJob{key: key, scope: scope, started: time.Now(), fingerprint: fp}, true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for job := range m.jobs {
		if job.fingerprint.similar(fp) || (scope != "" && scope != "default" && job.scope == scope) {
			return job, false
		}
	}
	job := &pipelineEmergencyJob{key: key, scope: scope, started: time.Now(), fingerprint: fp}
	if m.jobs == nil {
		m.jobs = make(map[*pipelineEmergencyJob]struct{})
	}
	m.jobs[job] = struct{}{}
	return job, true
}

func (m *pipelineEmergencyManager) finish(job *pipelineEmergencyJob) {
	if m == nil || job == nil {
		return
	}
	m.mu.Lock()
	delete(m.jobs, job)
	m.mu.Unlock()
}

type pipelineEmergencyJobView struct {
	Scope   string
	Key     string
	Started time.Time
}

func (m *pipelineEmergencyManager) snapshot() []pipelineEmergencyJobView {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]pipelineEmergencyJobView, 0, len(m.jobs))
	for job := range m.jobs {
		out = append(out, pipelineEmergencyJobView{Scope: job.scope, Key: job.key, Started: job.started})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}

// maybeStartPipelineEmergency starts an asynchronous job for an upstream
// context-overflow response. It returns true when the overflow was accepted
// (including an already running equivalent job), so the lane answers
// being_compressed.
func (s *Server) maybeStartPipelineEmergency(r *http.Request, turn *preparedTurn, status int, body []byte, failedChars int) (handled bool) {
	if s == nil || !s.asyncEmergency || turn == nil || turn.Pipeline == nil || turn.Pipeline.Protocol == nil || r == nil {
		return false
	}
	if status == http.StatusTooManyRequests {
		return false
	}
	if !isContextOverflow(status, body) {
		return false
	}
	return s.startPipelineEmergency(r, turn, failedChars, fmt.Sprintf("upstream status %d", status))
}

// startPipelineEmergency marks the current conversation first, reserves one
// job, and launches the background compression loop on a local snapshot of the
// current results. It never re-matches the ledger.
func (s *Server) startPipelineEmergency(r *http.Request, turn *preparedTurn, failedChars int, reason string) (handled bool) {
	if s == nil || !s.asyncEmergency || turn == nil || turn.Pipeline == nil || turn.Pipeline.Protocol == nil || r == nil {
		return false
	}
	hunits := turn.Pipeline.Protocol.Hunits()
	if len(hunits) == 0 {
		return false
	}
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	// Entering emergency compression always marks the current conversation
	// first, before any job state or background work exists.
	token := s.pipelineEmergency.Mark(hashes)
	fp := pipelineEmergencyFingerprintFor(turn)
	key := pipelineEmergencyKey(turn.Scope, fp)
	job, started := s.pipelineEmergencyJobs.begin(key, turn.Scope, fp)
	if !started {
		// The duplicate marker we just added belongs to no job; drop it while the
		// original job keeps its own reference.
		s.pipelineEmergency.Clear(token)
		s.logf("[emergency] scope=%s lane=%s already running", turn.Scope, turn.Lane)
		return true
	}
	job.token = token
	launched := false
	defer func() {
		if launched {
			return
		}
		if rec := recover(); rec != nil {
			s.logf("[emergency] setup panic scope=%s: %v", turn.Scope, rec)
			handled = true
		}
		if s != nil && s.pipelineEmergency != nil {
			s.pipelineEmergency.Clear(job.token)
		}
		if s != nil {
			s.pipelineEmergencyJobs.finish(job)
		}
	}()
	failedChars = pipelineEmergencyCapChars(failedChars)
	jobTurn := &preparedTurn{
		Scope:      turn.Scope,
		Lane:       turn.Lane,
		Protocol:   turn.Protocol,
		PluginMode: turn.PluginMode,
		Pipeline:   turn.Pipeline.CloneForEmergency(),
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), emergencyJobTimeout)
	request := r.Clone(ctx)
	request.Body = http.NoBody
	s.logf("[emergency] trigger scope=%s reason=%q async=%v failed_body_chars=%d", turn.Scope, reason, s.asyncEmergency, failedChars)
	go func() {
		defer cancel()
		s.runPipelineEmergency(ctx, request, jobTurn, job, failedChars)
	}()
	launched = true
	return true
}

// runSyncPipelineEmergency applies the same marker discipline to the synchronous
// fallback used when async emergency compression is disabled.
func (s *Server) runSyncPipelineEmergency(r *http.Request, turn *preparedTurn, failedChars int) (int, error) {
	if s == nil || s.pipelineEmergency == nil || turn == nil || turn.Pipeline == nil || turn.Pipeline.Protocol == nil {
		return s.foldPipelineEmergency(r.Context(), r, turn, failedChars)
	}
	hunits := turn.Pipeline.Protocol.Hunits()
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	token := s.pipelineEmergency.Mark(hashes)
	defer s.pipelineEmergency.Clear(token)
	return s.foldPipelineEmergency(r.Context(), r, turn, failedChars)
}

// runPipelineEmergency owns one background job's complete lifecycle: all
// success, failure, cancel and panic paths clear the job's markers, remove its
// job entry and drop its rematch mappings.
func (s *Server) runPipelineEmergency(ctx context.Context, request *http.Request, turn *preparedTurn, job *pipelineEmergencyJob, failedChars int) {
	startedAt := time.Now()
	scope := ""
	if job != nil {
		scope = job.scope
	} else if turn != nil {
		scope = turn.Scope
	}
	defer func() {
		if rec := recover(); rec != nil {
			s.logf("[emergency] scope=%s panic: %v", scope, rec)
		}
		if job != nil {
			if s != nil && s.pipelineEmergency != nil {
				s.pipelineEmergency.Clear(job.token)
			}
			if s != nil {
				s.pipelineEmergencyJobs.finish(job)
			}
		}
		if turn != nil && turn.Pipeline != nil {
			turn.Pipeline.Cleanup()
		}
		if s != nil {
			s.logf("[emergency] done scope=%s elapsed=%s", scope, time.Since(startedAt).Round(time.Millisecond))
		}
	}()
	if s == nil || turn == nil || turn.Pipeline == nil || request == nil {
		return
	}
	s.logf("[emergency] start scope=%s lane=%s failed_body_chars=%d", scope, turn.Lane, failedChars)
	committed, err := s.foldPipelineEmergency(ctx, request, turn, failedChars)
	if err != nil {
		s.logf("[emergency] finish scope=%s lane=%s committed=%d error=%v", scope, turn.Lane, committed, err)
		return
	}
	s.logf("[emergency] finish scope=%s lane=%s committed=%d", scope, turn.Lane, committed)
}

func pipelineElementRef(v view.View, index int) string {
	if index < 0 || index >= len(v.Elements) {
		return ""
	}
	el := v.Elements[index]
	if el.Unit >= 0 {
		return fmt.Sprintf("m%d", el.Unit)
	}
	if el.Block >= 0 && el.Block < len(v.Blocks) {
		return fmt.Sprintf("b%d", v.Blocks[el.Block].Number)
	}
	return ""
}
