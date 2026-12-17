//
//
// Tencent is pleased to support the open source community by making Tencent Cloud AIGate available.
//
// Copyright (C) 2026 Tencent.
// All rights reserved.
//
// If you have downloaded a copy of the Tencent Cloud AIGate source code from Tencent,
// please note that Tencent Cloud AIGate source code is licensed under the Apache 2.0 License,
// A copy of the Apache 2.0 License is included in this file.
//
//

// Package proxy 实现数据面转发管道：鉴权 → 模型解析 → 参数强制 → 上游转发 → 用量记账。
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"aigate/internal/callback"
	"aigate/internal/event"
	"aigate/internal/guardrail"
	"aigate/internal/guardrail/preset"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/quota"
	"aigate/internal/ratelimit"
	"aigate/internal/routemetrics"
)

// IngressKind 是入口类型：决定解析链按哪种协议过滤候选集。
type IngressKind int

const (
	// KindChat 覆盖 chat / Anthropic / Responses 入口：排除决策协议模型。
	KindChat IngressKind = iota
	// KindDecision 覆盖 /v1/decisions 与 /v1/systemone：只保留决策协议模型。
	KindDecision
	// KindEmbedding 覆盖 /v1/embeddings：只保留嵌入协议模型。
	KindEmbedding
)

// maxRoutingDepth 是 down 候选递归解析的深度上限：超过它返回 ErrRoutingDepth（400）。
const maxRoutingDepth = 4

// errRoutingConfig 表示下游行引用了未知路由策略（映射 400 routing strategy is not available）。
var errRoutingConfig = errors.New(msgRoutingConfig)

// Handler 数据面处理器。
type Handler struct {
	store               *model.Store
	usage               *UsageWriter
	quotaExceededStatus int // 配额超限状态码（429 或 403，默认 429）

	// allowResponseStorage 是 Responses 站点级存储开关（-allow-response-storage，默认 true）。
	// false 时所有请求按 store:false 处理、显式 store:true 与有状态字段一律 400。
	// 由 SetResponseStorage 在装配阶段设置，运行期只读，故不需要加锁。
	allowResponseStorage bool

	// pruneStartOnce / pruneCancel 是保留期清理循环的启停句柄（StartResponseRetention 注册，
	// StopResponseRetention 取消；未启动时 pruneCancel 为 nil）。
	pruneStartOnce sync.Once
	pruneCancel    context.CancelFunc

	// responseBackgroundTimeout 是 background:true 后台执行的总时长上限
	// （-response-background-timeout，默认 responseBackgroundDefaultTimeout）。
	// 与 allowResponseStorage 同口径：装配阶段由 SetResponseBackgroundTimeout 设置，
	// 运行期只读（后台 goroutine 每个任务读一次），因此不需要加锁。
	responseBackgroundTimeout time.Duration

	// backgroundRuns 登记在途后台任务的可取消 ctx（键为 respID），
	// 由 registerBackgroundRun / releaseBackgroundRun 维护，cancel 时据此中断上游请求
	// （见 responses_background.go 顶部的「在途后台任务的注册表」一节）。
	backgroundMu   sync.Mutex
	backgroundRuns map[string]context.CancelFunc

	// autoPrices 是路由取价目的来源（与记账共用同一个 billing.StoreSource，复用其缓存）。
	// 装配阶段由 SetAutoPriceSource 设置，运行期只读，故不需要加锁；为 nil 时策略无法比价。
	autoPrices PriceSource

	// routerBreakers 是按 service model 隔离的进程内熔断器（自带锁，并发安全）。
	routerBreakers breakerStates

	// modelBreakers 是按上游模型隔离的进程内熔断器（自带锁，并发安全）。
	// 只统计「可用性失败」（连接失败 / 429 / 5xx / 529），用于 L2 快速失败与 L3 fallback 候选过滤。
	modelBreakers modelBreakers

	// maxBodyBytes 是数据面请求体上限（-max-request-body-mb）；0 表示沿用 httpx.MaxBodyBytes。
	// 装配阶段由 SetMaxRequestBodyBytes 设置，运行期只读，故不需要加锁。
	maxBodyBytes int64

	// guardrails 是护栏引擎（设计 §数据面调用顺序）；nil 表示本次部署未启用护栏，
	// 入口的所有护栏步骤被跳过，行为与接入前完全一致。
	// 装配阶段由 SetGuardrailEngine 设置，运行期只读（引擎自身并发安全），故不需要加锁。
	guardrails *guardrail.Engine

	// rateLimiter 是限流引擎；nil 表示本次部署未启用限流，入口的准入与预留步骤全部跳过。
	// 装配阶段由 SetRateLimiter 设置，运行期只读（引擎自身并发安全），故不需要加锁。
	rateLimiter ratelimit.Limiter

	// routerMetrics 是路由策略可见的运行态指标来源（在途/延迟/冷却）；nil 表示未装配，
	// RuntimeAware 策略仍会看到零值快照（不阻断请求）。
	// 装配阶段由 SetRouterMetrics 设置，运行期只读（实现自身并发安全），故不需要加锁。
	routerMetrics routemetrics.Metrics
}

// SetGuardrailEngine 装配护栏引擎。传入 nil 表示关闭护栏（所有护栏步骤跳过）。
//
// 这里会显式预热 preset 数据：预置模式的加载在首次 Lookup/Names 触发（sync.Once），
// 其数据错误以 panic 形式暴露。必须在启动期把它触发出来，而不是让首个命中
// patterns[].preset 的请求去承担一次进程级 panic。
func (h *Handler) SetGuardrailEngine(eng *guardrail.Engine) {
	if eng == nil {
		h.guardrails = nil
		return
	}
	h.guardrails = eng
	// 预热只为触发加载与数据校验，返回值不用。
	_ = preset.Names()
}

// SetMaxRequestBodyBytes 设置数据面请求体上限（字节）；n <= 0 时恢复默认 httpx.MaxBodyBytes。
// 只影响 /v1/* 数据面入口，管理面与用户面仍使用 1 MiB 上限。
func (h *Handler) SetMaxRequestBodyBytes(n int64) {
	if n <= 0 {
		n = 0
	}
	h.maxBodyBytes = n
}

// SetRateLimiter 装配限流引擎；传入 nil 表示关闭限流（行为零变化）。
func (h *Handler) SetRateLimiter(l ratelimit.Limiter) {
	h.rateLimiter = l
}

// SetRouterMetrics 装配路由运行态指标来源；传入 nil 表示未启用，
// RuntimeAware 策略看到的 inflight/延迟/冷却为零值。
func (h *Handler) SetRouterMetrics(m routemetrics.Metrics) {
	h.routerMetrics = m
}

// fetchRuntime 为 RuntimeAware 策略合并候选运行态快照：routemetrics 的
// inflight/延迟/冷却 + ratelimit 当前窗口的 RPM/TPM 已用量。
// 非 RuntimeAware 返回 nil（不拉快照，selectCandidate 也不做冷却过滤）。
// 两个查询各用 200ms 派生超时；任何失败都只告警并保留可用部分，绝不阻断请求。
func (h *Handler) fetchRuntime(
	ctx context.Context, strategy Strategy, candidates []model.Candidate,
) map[uint]CandidateRuntime {
	if !strategyUsesRuntime(strategy) {
		return nil
	}
	ids := make([]uint, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.ProviderModelID)
	}
	out := make(map[uint]CandidateRuntime, len(ids))
	if h.routerMetrics != nil {
		sctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		states := h.routerMetrics.Snapshot(sctx, ids)
		cancel()
		for _, id := range ids {
			st := states[id]
			out[id] = CandidateRuntime{
				Inflight: st.Inflight, TTFT: st.TTFT, Total: st.Total, Cooldown: st.Cooldown,
			}
		}
	} else {
		for _, id := range ids {
			out[id] = CandidateRuntime{}
		}
	}
	if h.rateLimiter != nil {
		scopes := upstreamUsageScopes(ids)
		uctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		usage, err := h.rateLimiter.Snapshot(uctx, scopes, time.Now())
		cancel()
		if err != nil {
			slog.Warn("routing usage snapshot failed; using zero usage", "error", err)
		} else {
			for _, id := range ids {
				rt := out[id]
				rt.RPM = usage[upstreamRPMKey(id)]
				rt.TPM = usage[upstreamTPMKey(id)]
				out[id] = rt
			}
		}
	}
	return out
}

// readRequestBody 按数据面上限读取请求体；超限返回 httpx.ErrBodyTooLarge。
func (h *Handler) readRequestBody(r *http.Request) ([]byte, error) {
	return httpx.ReadBodyLimit(r, h.maxBodyBytes)
}

// NewHandler 创建数据面处理器。quotaExceededStatus 非 429/403 时回退 429。
//
// Responses 存储默认开启（与 -allow-response-storage 的默认值一致）；
// 站点关闭存储与保留期清理分别由 SetResponseStorage / StartResponseRetention 装配。
func NewHandler(store *model.Store, usage *UsageWriter, quotaExceededStatus int) *Handler {
	if quotaExceededStatus != 429 && quotaExceededStatus != 403 {
		quotaExceededStatus = http.StatusTooManyRequests
	}
	return &Handler{
		store:                     store,
		usage:                     usage,
		quotaExceededStatus:       quotaExceededStatus,
		allowResponseStorage:      true,
		responseBackgroundTimeout: responseBackgroundDefaultTimeout,
	}
}

// Register 注册数据面路由。
//
// Responses 的四条路由：创建 + 三个生命周期端点（design §5.6）。生命周期端点必须带 {id}，
// 与 POST /v1/responses 是不同模式，互不影响（Ruling 3：后加的路由只追加，不重写本函数）。
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/chat/completions", h.handleChatCompletions)
	mux.HandleFunc("POST /v1/messages", h.handleAnthropicMessages)
	mux.HandleFunc("POST /v1/responses", h.handleResponses)
	mux.HandleFunc("GET /v1/responses/{id}", h.handleGetResponse)
	mux.HandleFunc("DELETE /v1/responses/{id}", h.handleDeleteResponse)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", h.handleCancelResponse)
	// 决策模型入口（spec §7.2）：两个协议各一条，外加无版本别名以适配
	// TypeSafe SDK（base_url 只写 origin）与 OpenAI SDK（base_url 含 /v1）两种配置习惯。
	mux.HandleFunc("POST /v1/decisions", h.handleDecisions)
	mux.HandleFunc("POST /decisions", h.handleDecisions)
	mux.HandleFunc("POST /v1/systemone", h.handleSystemOne)
	mux.HandleFunc("POST /systemone", h.handleSystemOne)
	mux.HandleFunc("GET /v1/models", h.handleModels)
	// 嵌入入口：只接受 openai-embeddings 协议模型。
	mux.HandleFunc("POST /v1/embeddings", h.handleEmbeddings)
}

func (h *Handler) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// 1. 密钥鉴权（哈希查询）。
	key := h.authKey(w, r)
	if key == nil {
		return
	}

	// 2. 读取请求体并解析目标模型。
	body, err := h.readRequestBody(r)
	if err != nil {
		if errors.Is(err, httpx.ErrBodyTooLarge) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, msgBodyTooLarge)
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, msgReadRequestBody)
		return
	}
	var reqBody map[string]any
	if err := json.Unmarshal(body, &reqBody); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, msgInvalidJSON)
		return
	}

	// 3. 模型解析 → 配额检查 → max_tokens 强制 → body 重写（与 /v1/messages 共用）。
	resolved, modifiedBody, ok := h.prepareForward(w, r, key, reqBody, KindChat)
	if !ok {
		return
	}
	isStreaming, _ := reqBody["stream"].(bool)

	// 密钥限流准入（设计 §5.4a）：用 prepareForward 收敛后的 reqBody 计算 TPM 预留，
	// 排在护栏 pre_call 之前；超限已写出 429，直接返回。
	st, ok := h.admitKeyRateLimit(w, r, key, resolved, reqBody, KindChat)
	if !ok {
		return
	}
	r = r.WithContext(withRateLimitState(r.Context(), st))
	defer st.refundUnsettled()

	// 4. 护栏 pre_call（设计 §数据面调用顺序 第 4 步）：引擎为 nil 时原样返回，
	//    后续路径与未接入护栏时完全一致。
	pre, ok := h.runChatPreCall(w, r, key, resolved, reqBody, modifiedBody, isStreaming)
	if !ok {
		return
	}
	modifiedBody = pre.body

	// 5. 按模型类型分派到上游 provider（失败时按 L1 重试 → L3 fallback 依次尝试）。
	//    sink 挂在整个降级/重试循环之外：非流式在这里只累积 body，循环返回后
	//    由 Commit 统一跑 post_call 并下发（设计 §响应侧接入点 不变式 1）。
	if h.guardrails == nil {
		// 未启用护栏：writer 原样透传，行为与接入前逐字一致。
		h.forwardChatWithFallback(w, r, key, resolved, reqBody, modifiedBody, isStreaming, start, KindChat)
		return
	}
	sink := newGuardrailSink(w, h.guardrails, pre.meta)
	sink.ctx = r.Context()
	sink.SetDetokenizer(h.guardrails.DetokenizerFor(r.Context(), pre.meta, pre.producedTokens))
	h.forwardChatWithFallback(sink, r, key, resolved, reqBody, modifiedBody, isStreaming, start, KindChat)
	_ = sink.Commit(newChatResponseSurface)
}

// forwardChatWithFallback 把 chat 请求交给 provider 管线，并在**首字节写出之前**按
// L1 重试 → L3 fallback 的顺序重试。
//
// 不变式（见 resilience.go 顶部）：只要已经向客户端写出过字节，就绝不换模型——
// 流式响应换模型会产生第二个起始事件，客户端的 SSE 状态机随即坏掉。
func (h *Handler) forwardChatWithFallback(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	primary *model.Resolved,
	reqBody map[string]any,
	modifiedBody []byte,
	isStreaming bool,
	start time.Time,
	kind IngressKind,
) {
	ctx := r.Context()
	chain := h.fallbackChainFor(ctx, key, primary, reqBody, kind)
	tried := map[uint]bool{}
	sel := &fallbackSelection{}
	st := rateLimitStateFromContext(ctx)
	reserved := int64(0)
	if st != nil {
		reserved = st.reserve()
	}

	for attempt := 0; ; attempt++ {
		// 候选选择处同时占用上游桶；被限流跳过的候选也已标记进 tried（预检与失败语义一致）。
		target := h.nextAttemptTarget(ctx, chain, tried, sel, reserved)
		if target == nil {
			// 一次尝试都没发出、且至少跳过过一个满的上游桶：回 429 而非既有 502。
			if !sel.attempted && sel.rateLimited {
				h.writeRateLimitExceeded(w, r, msgUpstreamRateLimit, sel.effectiveRetryAfter())
				return
			}
			// 链已用尽：按最后一次失败回写（调用方在循环内已处理，这里只是防御）。
			abortGuardrailSink(w, nil)
			httpx.WriteError(w, http.StatusBadGateway, msgUpstreamConnect)
			return
		}
		sel.attempted = true
		// 每次上游尝试开始时计数：失败尝试通常不经过记账点，只能在这里计入。
		callback.ObserveAttempt(ctx)
		// 响应头必须在首字节之前写：流式路线开始写 SSE 之后就没有机会再改了。
		setFallbackHeader(w, primary, target)

		// 换模型必须重新按目标模型收敛输出预算与 body：不同模型的窗口与上限不同，
		// 沿用上一个模型的 body 会让上游直接 400。主模型被熔断跳过时，第一次尝试就是兜底模型，
		// 判据是「是不是主模型」而不是循环次数，否则 body 仍按主模型收敛，切过去立刻 400。
		body := modifiedBody
		if isFallbackTarget(primary, target) {
			body = h.rewriteBodyForTarget(reqBody, key, target)
		}
		p := provider.GetProvider(target.ModelType)
		customHeaders := upstreamHeaders(r, target)
		attemptCtx := provider.WithRetryBudget(ctx, target.Compat.MaxRetries)
		if fallbackEnabled(target) || breakerEnabled(target) {
			attemptCtx = provider.WithDeferredUpstreamError(attemptCtx)
		}

		if isStreaming {
			outcome, wrote := h.chatStreamAttempt(
				w, attemptCtx, key, target, primary.ServiceModelName, p, body, customHeaders, start,
			)
			if outcome.shouldFallback() {
				h.observeAttempt(target, outcome)
				slog.Warn("chat upstream unavailable, falling back",
					"model", target.ModelID, "status", outcome.failure.status,
					"error", outcome.failure.err, "attempt", attempt)
				if h.nextFallbackTarget(chain, tried) != nil {
					if st != nil {
						st.refundUpstream()
					}
					continue
				}
			}
			h.observeAttempt(target, outcome)
			if outcome.err != nil && !wrote {
				abortGuardrailSink(w, outcome.err)
				httpx.WriteError(w, http.StatusBadGateway, msgUpstreamConnect)
			}
			// 上游流中途失败且已写出字节：内层按 committed 语义收尾，缓冲内容
			// 必须丢弃，Commit 不再跑 After（§5.4）。
			if outcome.err != nil && wrote {
				abortGuardrailSink(w, outcome.err)
			}
			return
		}

		outcome, result, statusCode := h.chatAttempt(attemptCtx, key, target, p, body, customHeaders, start)
		if outcome.shouldFallback() && h.nextFallbackTarget(chain, tried) != nil {
			h.observeAttempt(target, outcome)
			slog.Warn("chat upstream unavailable, falling back",
				"model", target.ModelID, "status", outcome.failure.status,
				"error", outcome.failure.err, "attempt", attempt)
			if st != nil {
				st.refundUpstream()
			}
			continue
		}
		h.observeAttempt(target, outcome)
		if outcome.err != nil {
			// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
			slog.Error("upstream request error", "error", outcome.err, "model", target.ModelID)
			// 记账完整性：上游已回包但响应体读取中断（截断）时，这次请求确实被消耗掉了，必须落库。
			// 完全无响应（连接/DNS 失败）没有任何计费依据，不记。
			if isUpstreamBodyReadError(outcome.err) {
				h.logUsage(ctx, key, target, nil, http.StatusInternalServerError, start)
			}
			abortGuardrailSink(w, outcome.err)
			httpx.WriteError(w, http.StatusBadGateway, msgUpstreamConnect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		// 回显下游名（设计 §7）：模型名换成客户端请求的那个下游名，
		// 其余字节保持与上游逐字一致。
		_, _ = w.Write(rewriteJSONModelField(result.Body, primary.ServiceModelName))
		// 降级循环写出非 2xx 时以错误收尾：Abort 保留内层错误响应、令 Commit 直接放行。
		if statusCode >= http.StatusBadRequest {
			abortGuardrailSink(w, nil)
		}
		// 护栏启用时把记账推迟到 sink.Commit：post_call 可能把结论改成 block（400），
		// 而 token 已经在上游消耗，用量行必须记最终状态码（设计 §5.1、§5.7）。
		h.logUsageDeferred(ctx, w, key, target, result.Usage, statusCode, start)
		return
	}
}

// chatStreamAttempt 发起一次流式尝试；返回结论与「是否已向客户端写出过字节」。
//
// 写出过字节后的失败一律不再 fallback：此时只能按既有语义收尾（502 或让流自然结束）。
func (h *Handler) chatStreamAttempt(
	w http.ResponseWriter,
	ctx context.Context,
	key *model.APIKey,
	target *model.Resolved,
	downstreamName string,
	p provider.Provider,
	body []byte,
	customHeaders map[string]string,
	start time.Time,
) (attemptOutcome, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return attemptOutcome{err: errStreamNotSupported}, false
	}
	// SSE 的 model 字段同样回显下游名；echo 为 nil 时逐字透传。
	// flush 必须走 echo：它缓冲未完整的行，先下发残留再刷新底层 writer。
	var out http.ResponseWriter = w
	var flush http.Flusher = flusher
	echo := newSSEModelEchoWriter(w, flusher, downstreamName)
	if echo != nil {
		out = echo
		flush = echo
	}
	am := h.beginAttemptMetrics(ctx, target, true)
	outcome := routemetrics.OutcomeFailure
	defer func() { am.finish(outcome) }()

	sw := &streamWriter{ResponseWriter: observeFirstWrite(out, am), flusher: flush}
	result, statusCode, err := p.ChatCompletionStream(
		ctx, target.APIKey, target.URL, target.ModelID, body, sw, flush, customHeaders,
	)
	outcome = attemptHealthOutcome(statusCode, err, err == nil, ctx)
	if echo != nil {
		echo.Finish()
	}
	if err != nil {
		failure := classifyUpstreamError(ctx, statusCode, err)
		if sw.wrote {
			// 已经写出过内容：只能收尾，不能换模型。
			slog.Error("upstream stream error after output", "error", err, "model", target.ModelID)
			return attemptOutcome{committed: true, failure: &failure, err: err}, true
		}
		slog.Error("upstream stream error", "error", err, "model", target.ModelID)
		return attemptOutcome{failure: &failure, err: err}, false
	}
	var usage *provider.Usage
	if result != nil {
		usage = result.Usage
	}
	if result != nil || statusCode != 0 {
		// 护栏启用时 w 是 sink：推迟到 Commit 按最终状态码记账（§5.7），
		// buffer block 的 400 才能进用量行；引擎为 nil 时逐字等价于原 logUsage。
		h.logUsageDeferred(ctx, w, key, target, usage, statusCode, start)
	}
	return attemptOutcome{committed: sw.wrote}, sw.wrote
}

// chatAttempt 发起一次非流式尝试。
func (h *Handler) chatAttempt(
	ctx context.Context,
	key *model.APIKey,
	target *model.Resolved,
	p provider.Provider,
	body []byte,
	customHeaders map[string]string,
	start time.Time,
) (attemptOutcome, *provider.CompletionResult, int) {
	am := h.beginAttemptMetrics(ctx, target, false)
	outcome := routemetrics.OutcomeFailure
	defer func() { am.finish(outcome) }()

	result, statusCode, err := p.ChatCompletion(
		ctx, target.APIKey, target.URL, target.ModelID, body, customHeaders,
	)
	outcome = attemptHealthOutcome(statusCode, err, err == nil, ctx)
	if err != nil {
		failure := classifyUpstreamError(ctx, statusCode, err)
		return attemptOutcome{failure: &failure, err: err}, nil, statusCode
	}
	if provider.IsRetryableStatus(statusCode) {
		failure := upstreamFailure{retryable: true, status: statusCode}
		return attemptOutcome{failure: &failure}, result, statusCode
	}
	return attemptOutcome{}, result, statusCode
}

// fallbackChainFor 组装本次请求的 fallback 候选链；未开启 fallback 时只含 primary。
func (h *Handler) fallbackChainFor(
	ctx context.Context,
	key *model.APIKey,
	primary *model.Resolved,
	reqBody map[string]any,
	kind IngressKind,
) fallbackChain {
	if !fallbackEnabled(primary) {
		return fallbackChain{targets: []*model.Resolved{primary}}
	}
	chain := buildFallbackChain(primary, h.resolveFallbacks(ctx, key, primary, reqBody, kind), estimateInputTokens(reqBody))
	for _, skipped := range chain.skipped {
		slog.Info("fallback candidate skipped",
			"model", skipped.resolved.ModelID, "reason", skipped.reason)
	}
	return chain
}

// rewriteBodyForTarget 按目标模型重新收敛输出预算并改写 model 字段。
//
// 换模型不能沿用上一个模型的 body：不同模型的 context_window / max_output_tokens 不同，
// 原样下发会让新上游直接 400（正是 fallback 要避免的「切过去立刻失败」）。
func (h *Handler) rewriteBodyForTarget(reqBody map[string]any, key *model.APIKey, target *model.Resolved) []byte {
	enforceMaxTokens(reqBody, key.MaxTokens)
	capOutputBudgetByModel(reqBody, target)
	reqBody["model"] = target.ModelID
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil
	}
	return body
}

// errStreamNotSupported 表示客户端不支持流式（与既有文案同口径）。
var errStreamNotSupported = errors.New(msgStreamNotSupported)

// isUpstreamBodyReadError 判断错误是否来自「上游已回包、但响应体读取中断」。
// provider 对读体失败统一用 richErrorf 包装底层错误（如 io.ErrUnexpectedEOF），errors.Is 可穿透；
// 连接/拨号阶段的失败发生在拿到响应头之前，不会被判为 true。
func isUpstreamBodyReadError(err error) bool {
	return errors.Is(err, io.ErrUnexpectedEOF)
}

// prepareForward 完成「模型解析 → 配额检查 → max_tokens 强制 → body 重写」；
// 失败时已写出错误响应并返回 ok=false。
//
// 返回的 body 是「model 替换为上游原始 ID、max_tokens 已施加密钥上限」后的请求体字节。
// 错误响应风格按当前路由选择（见 writeIngressError / writeIngressQuotaExceeded）。
func (h *Handler) prepareForward(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	reqBody map[string]any,
	kind IngressKind,
) (resolved *model.Resolved, body []byte, ok bool) {
	// 解析模型 + 配额检查。
	res, ok := h.resolveAndCheckQuota(w, r, key, reqBody, kind)
	if !ok {
		return nil, nil, false
	}

	// 协议守卫：chat 系入口不接受决策模型。GetProvider 对未知类型会兜底到 chat，
	// 决策模型若漏到这里会被当成 chat 发给上游（静默错发），因此在分派前拒绝。
	if provider.ProtocolFamily(res.ModelType) != provider.FamilyChat {
		h.writeIngressError(w, r, http.StatusBadRequest, fmt.Sprintf(msgDecisionOnChatRoute, res.ModelType))
		return nil, nil, false
	}

	// 强制 max_tokens 上限，并把上游 model 名替换为绑定的原始 ID。
	enforceMaxTokens(reqBody, key.MaxTokens)
	// 模型声明的输出/上下文上限同样是约束：客户端自报的 max_tokens 常常大于上游真实能力，
	// 原样下发会被上游 400。这里在密钥级上限之后再收紧一次（只压低，不放大）。
	capOutputBudgetByModel(reqBody, res)
	reqBody["model"] = res.ModelID
	modifiedBody, err := json.Marshal(reqBody)
	if err != nil {
		h.writeIngressError(w, r, http.StatusInternalServerError, msgInvalidJSON)
		return nil, nil, false
	}
	return res, modifiedBody, true
}

// resolveAndCheckQuota 只完成 prepareForward 的前半段：「模型解析 → 配额检查」；
// 不做 max_tokens 压制与 body 重写。失败时已写出错误响应并返回 ok=false。
//
// 拆成两段是为了让调用方能「只做解析与配额、不碰请求体」：Responses 入口用它拿 resolved
// 再按 ModelType 分派，避免把 Responses 形态 body 交给 prepareForward 的改写步骤
// （那会二次压制并掩盖 §5.4.1 第 4 步）。每条路径对它的调用恰好一次。
//
// 七步链：取下游名与候选 → 按入口 kind 过滤 → 取策略 → 跑策略（守住兜底不变量）→
// 装配 Resolved（凭据不可用顺延下一候选）→ 配额检查 → 响应头回告选中的上游 model_id。
func (h *Handler) resolveAndCheckQuota(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	reqBody map[string]any,
	kind IngressKind,
) (*model.Resolved, bool) {
	ctx := r.Context()
	svc, _, err := h.store.LookupServiceModel(ctx, key, extractRequestedModel(reqBody))
	if err != nil {
		switch {
		case errors.Is(err, model.ErrModelRequired):
			h.writeIngressError(w, r, http.StatusBadRequest, msgModelRequired)
		case errors.Is(err, model.ErrUnknownModel):
			h.writeIngressError(w, r, http.StatusBadRequest, msgUnknownModel)
		case errors.Is(err, model.ErrModelNotAllowed):
			h.writeIngressError(w, r, http.StatusBadRequest, msgModelNotAllowed)
		case errors.Is(err, model.ErrNoUsableTarget):
			h.writeIngressError(w, r, http.StatusBadRequest, msgNoUsableTarget)
		default:
			slog.Error("lookup service model failed", "error", err, "key_id", key.ID)
			h.writeIngressError(w, r, http.StatusInternalServerError, msgInternalError)
		}
		return nil, false
	}

	res, _, rerr := h.resolveRouter(ctx, key, reqBody, kind, svc, 0, map[uint]bool{svc.ID: true})
	if rerr != nil {
		switch {
		case errors.Is(rerr, model.ErrNoUsableTarget):
			h.writeIngressError(w, r, http.StatusBadRequest, msgNoUsableTarget)
		case errors.Is(rerr, errRoutingConfig):
			h.writeIngressError(w, r, http.StatusBadRequest, msgRoutingConfig)
		case errors.Is(rerr, model.ErrRoutingLoop):
			h.writeIngressError(w, r, http.StatusBadRequest, msgRoutingLoop)
		case errors.Is(rerr, model.ErrRoutingDepth):
			h.writeIngressError(w, r, http.StatusBadRequest, msgRoutingDepth)
		default:
			slog.Error("resolve routing candidate failed", "error", rerr, "key_id", key.ID)
			h.writeIngressError(w, r, http.StatusInternalServerError, msgInternalError)
		}
		return nil, false
	}

	// 最外层 router 的 id/name 覆盖递归返回的最终 up 目标：响应体 model 回显请求命名的下游名，
	// 用量/事件的下游维度同样取最外层。X-AIGate-Routed-Model 仍是最终 up 的 model_id。
	res.ServiceModelID = svc.ID
	res.ServiceModelName = svc.Name

	// 响应头只回告实际选中的上游 model_id（下游名由响应体的 model 字段回显）。
	w.Header().Set(autoRoutedHeader, res.ModelID)

	return res, h.checkQuota(w, r, key, res)
}

// resolveRouter 递归解析一个 router（down 行）：
//   - 取候选集并按入口 kind 过滤；
//   - 跑策略选出候选（candidateKey 对 down 候选是 "down:<id>"）；
//   - 对选中的候选装配目标：up 候选经 ResolveUpstreamByID；down 候选先查环与深度
//     （path 命中 → ErrRoutingLoop；depth+1 > 4 → ErrRoutingDepth），再以该 down 行
//     为 router 递归解析，返回的 Resolved 是最终 up 目标；
//   - 凭据不可用沿候选顺序顺延（选中目标优先 + 候选集其余按 (priority, upstream_id)）。
//
// 返回的 Resolved 属于最终选中的 up 行；ServiceModelID/Name 由最外层调用者
// （resolveAndCheckQuota）统一改为请求命名的下游行，响应体回显它。
func (h *Handler) resolveRouter(
	ctx context.Context,
	key *model.APIKey,
	reqBody map[string]any,
	kind IngressKind,
	router *model.AIModel,
	depth int,
	path map[uint]bool,
) (*model.Resolved, autoCause, error) {
	// 递归跳转（depth>0）只看 global 作用域：递归到的 down 候选不经过密钥绑定校验，
	// 按请求密钥匹配 key/user 级边会绕过「密钥必须绑定该下游」的权限口径（见 MatchGlobalTargets）。
	var pool []model.Candidate
	var err error
	if depth > 0 {
		pool, err = h.store.MatchGlobalTargets(ctx, router.ID)
	} else {
		pool, err = h.store.MatchTargets(ctx, router.ID, key)
	}
	if err != nil {
		return nil, "", err
	}
	candidates := candidatesForKind(pool, kind)
	if len(candidates) == 0 {
		return nil, "", model.ErrNoUsableTarget
	}
	strategy, err := StrategyByName(router.RoutingStrategy)
	if err != nil {
		slog.Error("service model references an unknown strategy",
			"error", err, "service_model_id", router.ID, "strategy", router.RoutingStrategy)
		return nil, "", errRoutingConfig
	}
	shape := requestShape(reqBody)
	// 运行态策略的 TPM 预过滤必须与准入/强制使用同一预留量：这里用实际的密钥、密钥模型
	// 限流与全部候选 TPM 上限计算（只有 RuntimeAware 策略会读取 Request.TPMReserveTokens）。
	if strategyUsesRuntime(strategy) {
		shape.TPMReserveTokens = int(h.routingTPMReserve(ctx, key, router.ID, candidates, reqBody, kind))
	}
	chosen, result := selectCandidate(ctx, strategy, jsonRaw(router.RoutingStrategyArgs), RouteInput{
		ServiceModel: router,
		Candidates:   candidates,
		Request:      shape,
		Runtime:      h.fetchRuntime(ctx, strategy, candidates),
		Now:          autoNow(),
	}, h.strategyDeps())

	// 顺延顺序为「选中目标优先 + 候选集其余按 (priority, upstream_id)」。
	// down 候选与 up 候选在同一条候选集内比较时，用 candidateKey 判等（down 的键是 down:<id>）。
	order := candidateOrder(candidates, chosen)
	res, innerCause, rerr := h.resolveCandidateOrder(ctx, key, reqBody, kind, router, depth, path, order)
	if rerr != nil {
		return nil, "", rerr
	}
	if innerCause != "" {
		if result.Detail == nil {
			result.Detail = make(map[string]any, 1)
		}
		result.Detail["down_cause"] = string(innerCause)
	}
	res.ServiceModelID = router.ID
	res.ServiceModelName = router.Name
	// 候选集只登记最外层 router 的候选：内层候选集属于递归下来的那个 down 模型，
	// 不能覆盖掉外层 fallback / 限流预留使用的候选集。
	if depth == 0 {
		res.Candidates = candidates
	}

	slog.Debug("service model routing decision",
		"key_id", key.ID, "service_model_id", router.ID, "provider_model_id", res.ProviderModelID,
		"cause", result.Cause, "down_cause", string(innerCause), "model", res.ModelID, "depth", depth)
	return res, autoCause(result.Cause), nil
}

// candidateOrder 返回候选的顺延顺序：选中目标优先，其余按候选集原序（priority, upstream_id）。
// down 候选与 up 候选在同一条候选集内比较时，用 candidateKey 判等（down 的键是 down:<id>）。
func candidateOrder(candidates []model.Candidate, chosen model.Candidate) []model.Candidate {
	order := make([]model.Candidate, 0, len(candidates))
	order = append(order, chosen)
	for _, c := range candidates {
		if candidateKey(c) != candidateKey(chosen) {
			order = append(order, c)
		}
	}
	return order
}

// resolveCandidateOrder 沿顺延顺序装配目标：up 候选经 ResolveUpstreamByID；down 候选先查环与
// 深度守卫，再以该 down 行为 router 递归解析（只看 global 作用域），返回最终 up 目标。
// 凭据不可用或子路由无可解析目标时顺延下一候选；环、超深与加载失败直接返回错误。
// innerCause 是递归层的判定原因（仅 down 候选命中时非空），不覆盖调用方本层策略的 cause。
func (h *Handler) resolveCandidateOrder(
	ctx context.Context,
	key *model.APIKey,
	reqBody map[string]any,
	kind IngressKind,
	router *model.AIModel,
	depth int,
	path map[uint]bool,
	order []model.Candidate,
) (*model.Resolved, autoCause, error) {
	for _, c := range order {
		if c.IsDownstream {
			if path[c.DownstreamID] {
				return nil, "", model.ErrRoutingLoop
			}
			if depth+1 > maxRoutingDepth {
				return nil, "", model.ErrRoutingDepth
			}
			down, derr := h.store.GetAIModelByID(ctx, c.DownstreamID)
			if derr != nil {
				slog.Error("load downstream routing candidate failed",
					"error", derr, "service_model_id", router.ID, "downstream_id", c.DownstreamID)
				return nil, "", derr
			}
			next := make(map[uint]bool, len(path)+1)
			for id := range path {
				next[id] = true
			}
			next[down.ID] = true
			subRes, subCause, rerr := h.resolveRouter(ctx, key, reqBody, kind, down, depth+1, next)
			if rerr == nil {
				return subRes, subCause, nil
			}
			if errors.Is(rerr, model.ErrCredentialUnavailable) || errors.Is(rerr, model.ErrNoUsableTarget) {
				// 子 down 候选无可解析目标（全部禁用/被过滤）与凭据不可用同口径：跳过它看外层下一候选。
				slog.Warn("downstream candidate unresolvable, advancing to next candidate",
					"error", rerr, "service_model_id", router.ID, "downstream_id", c.DownstreamID)
				continue
			}
			return nil, "", rerr
		}
		candidateRes, rerr := h.store.ResolveUpstreamByID(ctx, c.ProviderModelID)
		if rerr == nil {
			return candidateRes, "", nil
		}
		if errors.Is(rerr, model.ErrCredentialUnavailable) {
			slog.Warn("candidate credential unavailable, advancing to next candidate",
				"error", rerr, "service_model_id", router.ID, "provider_model_id", c.ProviderModelID)
			continue
		}
		slog.Error("resolve routing candidate failed",
			"error", rerr, "service_model_id", router.ID, "provider_model_id", c.ProviderModelID)
		return nil, "", rerr
	}
	slog.Error("all routing candidates have unavailable credentials",
		"service_model_id", router.ID, "key_id", key.ID)
	return nil, "", model.ErrCredentialUnavailable
}

// checkQuota 做配额检查；超限时已写出错误响应并返回 false。
func (h *Handler) checkQuota(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	res *model.Resolved,
) bool {
	// 配额检查（全局 → 模型日配额 → 用户 → 密钥；首个超限即拒绝，带 Retry-After）。
	if st := quota.CheckRequest(r.Context(), h.store, key, res, time.Now()); st.Exceeded {
		h.writeIngressQuotaExceeded(w, r, key, res, st)
		return false
	}
	return true
}

// modelEntry 组装 /v1/models 里的一个模型项。
//
// 除 OpenAI 的标准字段（id/object/created/owned_by）外，额外下发四个能力声明：
// context_window、max_output_tokens、supports_image、effort_levels。它们只供下游 Agent
// 判断「这个模型能装多少、能不能收图、有哪些 effort 可选」，网关自身不据此做任何逻辑
// 处理（未配置时分别下发 null / false / null，语义是「未声明」，区别于 0 / 空数组）。
//
// 随后并入 modelAliases 的别名超集（name/display_name/context_length/max_input_tokens/
// input/input_modalities/output_modalities/mode/effort/supported_reasoning_levels/reasoning），
// 供各家下游 Agent 读取；这些别名是同一份真值的投影，与上面四个字段不冲突。
func modelEntry(id string, created int64, m model.AIModel, mode string) map[string]any {
	entry := map[string]any{
		"id":       id,
		"object":   "model",
		"created":  created,
		"owned_by": "aigate",
	}
	if m.ContextWindow > 0 {
		entry["context_window"] = m.ContextWindow
	} else {
		entry["context_window"] = nil
	}
	if m.MaxOutputTokens > 0 {
		entry["max_output_tokens"] = m.MaxOutputTokens
	} else {
		entry["max_output_tokens"] = nil
	}
	entry["supports_image"] = m.SupportsImage
	if levels := model.SplitEffortLevels(m.EffortLevels); len(levels) > 0 {
		entry["effort_levels"] = levels
	} else {
		entry["effort_levels"] = nil
	}
	for key, value := range modelAliases(id, m, mode) {
		entry[key] = value
	}
	return entry
}

// modelAliases 把同一份能力真值投影成下游 Agent 认得的别名超集。
//
// 常量/身份类别名字段（name/display_name/input/input_modalities/output_modalities/mode）
// 每行都发；能力派生字段在真值未配置时省略，不补 null / 空数组 / 空对象。
// max_input_tokens 是派生的输入上限（context_window - max_output_tokens），不是上游透传值，
// 结果非正时省略；context_window 语义为输入与输出 token 合计，context_length 与它同值。
func modelAliases(id string, m model.AIModel, mode string) map[string]any {
	name := m.DisplayName
	if name == "" {
		name = m.Name
	}
	if name == "" {
		name = id
	}
	if mode == "" {
		mode = "chat"
	}
	input := []string{"text"}
	if m.SupportsImage {
		input = []string{"text", "image"}
	}
	aliases := map[string]any{
		"name":              name,
		"display_name":      name,
		"input":             input,
		"input_modalities":  input,
		"output_modalities": []string{"text"},
		"mode":              mode,
	}
	if m.ContextWindow > 0 {
		aliases["context_length"] = m.ContextWindow
		inputBudget := m.ContextWindow
		if m.MaxOutputTokens > 0 {
			inputBudget -= m.MaxOutputTokens
		}
		if inputBudget > 0 {
			aliases["max_input_tokens"] = inputBudget
		}
	}
	levels := model.SplitEffortLevels(m.EffortLevels)
	if len(levels) > 0 {
		deepseekLevels := make([]string, 0, len(levels))
		reasoningLevels := make([]string, 0, len(levels))
		for _, level := range levels {
			// DeepSeek 标准的 effort.supported_levels 不含关闭推理的 none。
			if level != "none" {
				deepseekLevels = append(deepseekLevels, level)
			}
			// oh-my-pi 只接受 none 与 low..max，minimal 不在其阶梯内。
			if level != "minimal" {
				reasoningLevels = append(reasoningLevels, level)
			}
		}
		if len(deepseekLevels) > 0 {
			aliases["effort"] = map[string]any{"supported_levels": deepseekLevels}
		}
		if len(reasoningLevels) > 0 {
			aliases["supported_reasoning_levels"] = reasoningLevels
			aliases["reasoning"] = map[string]any{"supported_efforts": reasoningLevels}
		}
	}
	return aliases
}

// handleModels 列出该密钥绑定的下游模型，通配密钥列出全部已启用名称（不再注入 auto 伪模型）。
func (h *Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	key := h.authKey(w, r)
	if key == nil {
		return
	}
	all, err := h.store.HasAllModelsBinding(r.Context(), key.ID)
	if err != nil {
		slog.Error("check all models binding failed", "error", err, "key_id", key.ID)
		httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
		return
	}
	var infos []model.AIModel
	if all {
		// 通配绑定可见所有已启用的下游名，含未来新增的。
		rows, err := h.store.ListServiceModels(r.Context())
		if err != nil {
			slog.Error("list service models failed", "error", err, "key_id", key.ID)
			httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
			return
		}
		for _, m := range rows {
			if m.Enabled && m.Name != "" {
				infos = append(infos, m)
			}
		}
	} else {
		infos, err = h.store.ListKeyServiceModels(r.Context(), key.ID, true)
		if err != nil {
			slog.Error("list key service models failed", "error", err, "key_id", key.ID)
			httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
			return
		}
	}
	// 下游行不保存上游协议，mode 由候选上游（up 行）的协议族推导；一次批量查询避免 N+1。
	ids := make([]uint, 0, len(infos))
	for _, m := range infos {
		if m.Name != "" {
			ids = append(ids, m.ID)
		}
	}
	protocols, err := h.store.ServiceModelProtocols(r.Context(), ids)
	if err != nil {
		slog.Error("list service model protocols failed", "error", err, "key_id", key.ID)
		httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
		return
	}
	data := make([]map[string]any, 0, len(infos))
	created := time.Now().Unix()
	for _, m := range infos {
		if m.Name == "" {
			continue
		}
		data = append(data, modelEntry(m.Name, created, m, modeForProtocols(protocols[m.ID])))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// modeForProtocols 把下游模型候选上游协议列表映射为 /v1/models 的 mode：
// 任一候选属嵌入族 → "embedding"；否则任一属决策族 → "decisions"；否则 "chat"（含无候选）。
func modeForProtocols(protocols []string) string {
	hasDecision := false
	for _, p := range protocols {
		switch provider.ProtocolFamily(p) {
		case provider.FamilyEmbedding:
			return "embedding"
		case provider.FamilyDecision:
			hasDecision = true
		}
	}
	if hasDecision {
		return "decisions"
	}
	return "chat"
}

// writeQuotaExceeded 写出配额超限响应：按配置的状态码（默认 429）+ Retry-After 头；
// 响应后发出 quota.exceeded 事件（key/resolved 提供事件维度字段）。
//
// 响应体在统一错误体之外补充 unit / currency：unit 为 token 或 cost，让调用方知道
// used / limit 是 token 还是金额；cost 规则另带结算币种，token 规则币种为空（省略）。
// 注意 Status.Unit 对 token 规则是空串（保持既有结果的零值约定），
// "token" 这个字面量只在此 JSON 输出边界补齐。
func (h *Handler) writeQuotaExceeded(
	w http.ResponseWriter,
	key *model.APIKey,
	resolved *model.Resolved,
	st quota.Status,
) {
	msg := msgUserQuotaExceeded
	switch st.Kind {
	case "global":
		msg = msgGlobalQuotaExceeded
	case "model":
		msg = msgModelQuotaExceeded
	case "key":
		msg = msgKeyQuotaExceeded
	}
	unit := st.Unit
	if unit == "" {
		unit = quota.UnitToken
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(st.RetryAfter)))
	httpx.WriteErrorDetail(w, h.quotaExceededStatus, httpx.ErrorDetail{
		Message:  msg,
		Unit:     unit,
		Currency: st.Currency,
	})
	emitQuotaExceeded(key, resolved, st)
}

// emitQuotaExceeded 发出 quota.exceeded 事件。
// 两个配额响应写出口（OpenAI 风格与 Anthropic 风格）互斥调用，事件不会重复发出。
func emitQuotaExceeded(key *model.APIKey, resolved *model.Resolved, st quota.Status) {
	modelName := resolved.ServiceModelName
	if modelName == "" {
		modelName = resolved.ModelID
	}
	event.Emit(event.TypeQuotaExceeded, map[string]any{
		"api_key_id": key.ID,
		"user_id":    key.UserID,
		"group_id":   key.GroupID,
		"model":      modelName,
		"kind":       st.Kind,
		"limit":      st.Limit,
		"used":       st.Used,
	})
}

// retryAfterSeconds 把重试间隔换算为秒（无法推算时回退 3600s，下限 1s）。
func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 3600
	}
	secs := int(d.Seconds())
	if secs < 1 {
		secs = 1
	}
	return secs
}

// authKey 解析 Bearer 密钥并校验启用状态与有效期；校验失败时直接写出 401 响应并返回 nil。
// 缺失凭据与无效凭据使用不同文案（missing / invalid），与 OpenAI 生态习惯一致；
// 已过期密钥按「无效凭据」口径拒绝（不暴露过期状态，管理员经事件与字段感知）。
func (h *Handler) authKey(w http.ResponseWriter, r *http.Request) *model.APIKey {
	token := extractBearerToken(r)
	if token == "" {
		httpx.WriteError(w, http.StatusUnauthorized, msgMissingAPIKey)
		return nil
	}
	key, err := h.store.GetAPIKeyByTokenHash(r.Context(), model.HashToken(token))
	if err != nil || !key.Enabled {
		httpx.WriteError(w, http.StatusUnauthorized, msgInvalidAPIKey)
		return nil
	}
	if rejectExpiredKey(r.Context(), h.store, key, time.Now()) {
		httpx.WriteError(w, http.StatusUnauthorized, msgInvalidAPIKey)
		return nil
	}
	return key
}

// streamWriter 记录流式路径是否已写出数据（用于判断失败时能否返回 502）。
type streamWriter struct {
	http.ResponseWriter
	flusher http.Flusher
	wrote   bool
}

func (s *streamWriter) Write(p []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(p)
}

// Flush 透传到底层 flusher。
func (s *streamWriter) Flush() {
	s.flusher.Flush()
}

// logUsage 投递用量日志（异步、不阻塞）并发出 request.completed 事件。
// 事件 data 的 usage 与用量记账口径一致（流式路径同样在流结束后调用本函数）。
func (h *Handler) logUsage(
	ctx context.Context,
	key *model.APIKey,
	resolved *model.Resolved,
	usage *provider.Usage,
	statusCode int,
	start time.Time,
) {
	// 限流结算（设计 §5.4d）：入口把租约挂在 ctx 上，正常记账点按真实 usage 结算一次；
	// 未到这里的提前返回由入口 defer 全额退回。logUsageDeferred 也汇入本函数。
	if st := rateLimitStateFromContext(ctx); st != nil {
		var actual int64
		if usage != nil {
			actual = int64(usage.PromptTokens + usage.CompletionTokens)
		}
		st.settle(resolved.ProviderModelID, actual)
	}

	entry := model.LLMUsageLog{
		APIKeyID:        key.ID,
		UserID:          key.UserID,
		GroupID:         key.GroupID,
		ProviderModelID: resolved.ProviderModelID,
		ServiceModelID:  resolved.ServiceModelID,
		Model:           resolved.ModelID,
		Provider:        resolved.Provider,
		StatusCode:      statusCode,
		Latency:         int(time.Since(start).Milliseconds()),
		CreatedAt:       time.Now().UTC(),
	}
	if usage != nil {
		entry.PromptTokens = usage.PromptTokens
		entry.CompletionTokens = usage.CompletionTokens
		entry.TotalTokens = usage.TotalTokens
		entry.PromptCacheReadTokens = usage.PromptCacheReadTokens
		entry.PromptCacheWriteTokens = usage.PromptCacheWriteTokens
		// 上游自报成本只做传输：由 UsageWriter 消费时按 use_upstream_cost 决定是否采信，不落库。
		entry.ReportedCost = usage.ReportedCost
	}
	// 普通请求一律计入配额；auto 路由的决策调用另走 logAutoUsage 显式置 false。
	entry.SetCountTowardQuota(true)

	var cbUsage *callback.Usage
	if usage != nil {
		cbUsage = &callback.Usage{
			PromptTokens:           usage.PromptTokens,
			CompletionTokens:       usage.CompletionTokens,
			TotalTokens:            usage.TotalTokens,
			PromptCacheReadTokens:  usage.PromptCacheReadTokens,
			PromptCacheWriteTokens: usage.PromptCacheWriteTokens,
		}
	}
	callback.Observe(ctx, callback.Facts{
		APIKeyID:      key.ID,
		UserID:        key.UserID,
		GroupID:       key.GroupID,
		ModelResolved: resolved.ModelID,
		Provider:      resolved.Provider,
		Usage:         cbUsage,
		StatusCode:    statusCode,
		LatencyMS:     entry.Latency,
	})

	h.usage.Submit(entry)

	// webhook 事件按回显口径用下游名，上游 model_id 只留给响应头与回调（裁决 38）。
	modelName := resolved.ServiceModelName
	if modelName == "" {
		modelName = resolved.ModelID
	}
	event.Emit(event.TypeRequestCompleted, map[string]any{
		"api_key_id":  key.ID,
		"user_id":     key.UserID,
		"group_id":    key.GroupID,
		"model":       modelName,
		"provider":    resolved.Provider,
		"status_code": statusCode,
		"latency_ms":  entry.Latency,
		"usage": map[string]any{
			"prompt_tokens":             entry.PromptTokens,
			"completion_tokens":         entry.CompletionTokens,
			"total_tokens":              entry.TotalTokens,
			"prompt_cache_read_tokens":  entry.PromptCacheReadTokens,
			"prompt_cache_write_tokens": entry.PromptCacheWriteTokens,
		},
	})
}

// extractBearerToken 从 Authorization 头提取 Bearer token。
func extractBearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
}

// extractRequestedModel 读取请求体中的 model 字段（空串表示未指定）。
func extractRequestedModel(reqBody map[string]any) string {
	if v, ok := reqBody["model"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// maxTokensChatFields 是 chat 协议的输出长度字段（缺少时以 max_tokens 注入上限）。
// 用数组而非切片：包级变量不可被误改写。
var maxTokensChatFields = [...]string{"max_tokens", "max_completion_tokens"}

// maxTokensCappedFields 是全部受密钥上限压制的输出长度字段：
// chat 协议的 max_tokens / max_completion_tokens，以及 Responses 协议的 max_output_tokens。
var maxTokensCappedFields = [...]string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// maxTokensFieldsProvided 报告请求是否在某组字段上给出了有效数值。
//
// 只有 float64 才算「有效数值」，与压制循环的判定一致：
//   - JSON null 经 json.Unmarshal 得到 nil 但 key 保留，实质等同于「未提供」；
//   - 字符串 "9999"、布尔 true 等非数值同样不构成上限（逐字约束：非数值忽略）。
//
// 三种情况都不算客户端自己给了上限，否则会留下「有字段、无上限、也不注入」的空窗，
// 让上游收到无上限的输出预算。
func maxTokensFieldsProvided(reqBody map[string]any, fields []string) bool {
	for _, key := range fields {
		if _, ok := reqBody[key].(float64); ok {
			return true
		}
	}
	return false
}

// isResponsesShaped 判断请求体是否 Responses 形态：带 max_output_tokens 且没有 chat 的 messages。
//
// 协议完全由请求体自身的形态判定，不依赖 model_type（签名拿不到，见 design §5.4.1）。
//
// 顺序契约（design §5.4.1）：调用方必须**在把 Responses 请求转成 chat 形状之前**调用
// enforceMaxTokens。Responses 入口的既定流程是
// 「对 Responses 形态 body 先调 enforceMaxTokens → 再 responsesRequestToChat 转 chat 形状
// → 再走 prepareForward 的其余步骤」，转换后得到的 chat 字段 max_tokens 已是压制后的值。
//
// 顺序颠倒（先转 chat 再压制）会让 Responses 请求退化为 chat 形态（带 messages），
// max_output_tokens 随之失去密钥上限保护——这是明令禁止的执行顺序，不是设计意图。
func isResponsesShaped(reqBody map[string]any) bool {
	if _, ok := reqBody["max_output_tokens"]; !ok {
		return false
	}
	_, hasMessages := reqBody["messages"]
	return !hasMessages
}

// enforceMaxTokens 对请求体的输出长度字段施加密钥上限（三个数据面入口共用）。
// 数值字段超限、非正数（部分后端把 -1 视作「不限」）时统一收敛为上限。
//
// 哪些请求形态会把 max_output_tokens 转为数值下发：
//   - Responses 形态（带 max_output_tokens、无 messages）：字段超限/非正数时收敛为上限；
//     没有有效数值（null / 字符串 / 布尔）时改写为上限；此时不注入 chat 专有的 max_tokens。
//   - chat 形态（带 messages）：max_output_tokens 是非标准字段，逐字透传——不压制、不改写、不删除，
//     上限一律经 chat 字段按既有语义施加，避免严格校验的上游因多出的字段 400。
func enforceMaxTokens(reqBody map[string]any, limit int) {
	if limit <= 0 {
		return
	}
	cappedFields := maxTokensChatFields[:]
	outputTokensIsResponses := isResponsesShaped(reqBody)
	if outputTokensIsResponses {
		cappedFields = maxTokensCappedFields[:]
	}
	for _, key := range cappedFields {
		v, ok := reqBody[key]
		if !ok {
			continue
		}
		f, ok := v.(float64)
		if !ok {
			continue
		}
		// 用浮点比较而非 int(f)：避免超大值在 float→int 转换上的实现定义行为（可绕过上限）。
		if f <= 0 || f > float64(limit) {
			reqBody[key] = float64(limit)
		}
	}
	if maxTokensFieldsProvided(reqBody, cappedFields) {
		return
	}
	// Responses 形态且没有有效数值（null / 非数值）：补 max_output_tokens，
	// 别注入 chat 专有的 max_tokens，避免污染 Responses 请求体。
	if outputTokensIsResponses {
		reqBody["max_output_tokens"] = float64(limit)
		return
	}
	reqBody["max_tokens"] = float64(limit)
}

// upstreamHeaders 合成一次转发要附带的额外上游头：
//   - compat_options.upstream_headers：网关无条件注入的固定头（如 anthropic-beta）；
//   - custom_http_headers：仅当客户端带了同值时透传（extractCustomHeaders 的既有语义）。
//
// 两者键冲突时以固定头为准：固定头是管理员对上游的显式声明，不应被客户端侧的值改变。
func upstreamHeaders(r *http.Request, resolved *model.Resolved) map[string]string {
	passthrough := extractCustomHeaders(r, resolved.CustomHTTPHeaders)
	fixed := resolved.Compat.UpstreamHeaders
	if len(fixed) == 0 {
		return passthrough
	}
	out := make(map[string]string, len(fixed)+len(passthrough))
	for k, v := range passthrough {
		out[k] = v
	}
	for k, v := range fixed {
		out[http.CanonicalHeaderKey(k)] = v
	}
	return out
}

// extractCustomHeaders 从入站请求提取需透传给上游的自定义头。
// 语义：任一配置头的值与请求不一致时整体不透传并告警；全部一致时按配置键透传。
func extractCustomHeaders(r *http.Request, configured map[string]string) map[string]string {
	if len(configured) == 0 {
		return nil
	}
	result := make(map[string]string, len(configured))
	for key := range configured {
		if v := r.Header.Get(key); v != "" && v == configured[key] {
			result[http.CanonicalHeaderKey(key)] = v
		} else {
			slog.Warn("custom header value mismatch, passthrough disabled", "header", key)
			return nil
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
