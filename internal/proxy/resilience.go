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

package proxy

// 本文件是数据面的高可用层：让「上游偶发不可用」不再直接变成用户看到的失败。
//
// 三层，从便宜到贵：
//
//	L1 重试（同模型）  连接失败 / 429 / 5xx / 529 在首字节前重发（见 internal/provider/resilience.go）
//	L2 熔断（快速失败） 按模型统计失败，连续失败即短路一段时间，避免把请求打进一个已经挂掉的上游
//	L3 Fallback（换模型）L1 用尽后，在本次解析出的候选集内按 (priority, provider_model_id) 切下一个上游
//
// 三条硬约束，违反其中任何一条都会把一次「可恢复的故障」变成「协议损坏」或「隐蔽的错误」：
//
//  1. 只能发生在**首字节写出之前**。流式响应一旦写出 response.created（或任何增量），
//     换模型会产生第二个 created，客户端的 SSE 状态机随即坏掉。因此本层的判据一律是
//     「尚未向 ResponseWriter 写出任何字节」，而不是「上游是否返回了 200」。
//  2. fallback 目标必须放得下同一份历史。切到 context_window 更小的模型时，同样的历史会立刻
//     触发上下文超限——所以候选要按窗口过滤，而不是盲目按候选集顺序取下一个。
//  3. 4xx 一律不 fallback。400001 / context_length_exceeded / invalid_request_error 说明请求本身
//     有问题，换模型救不了，只会把真正的缺陷掩盖成「偶尔换了个模型」。
//
// 全部行为由模型级 compat_options 开启；未配置时行为与旧版本逐字一致（零回归面）。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"aigate/internal/model"
	"aigate/internal/provider"
)

// --- compat_options 扩展 ---

// fallback 策略取值（CompatOptions.Fallback）。
const (
	// FallbackOff 关闭换模型（默认，行为与旧版本一致）。
	FallbackOff = "off"
	// FallbackOn 开启换模型：L1 用尽后按绑定顺序切下一个 fallback 模型。
	FallbackOn = "on"
)

// 熔断默认值。刻意取小：熔断的作用是「别再往一个刚挂掉的上游打请求」，
// 窗口太长会把一次抖动放大成一段不可用。
const (
	// defaultBreakerFailureThreshold 是连续失败多少次后打开熔断。
	defaultBreakerFailureThreshold = 3
	// defaultBreakerCooldown 是熔断打开后多久放一个探测请求进来。
	defaultBreakerCooldown = 30 * time.Second
)

// upstreamFailure 是「上游不可用」的归一化结论。
//
// 只覆盖可用性问题：连接失败、429、5xx、529。4xx（请求本身有问题）恒为 false。
type upstreamFailure struct {
	// retryable 为 true 表示这是可用性问题，值得重试或换模型。
	retryable bool
	// status 是上游状态码（0 表示请求从未完成）。
	status int
	// err 是传输层错误（可能为 nil）。
	err error
}

// classifyUpstreamError 把 provider 层的错误归一化成 upstreamFailure。
//
// 判定口径：
//   - *provider.UpstreamStatusError：只有 429 / 5xx 算可用性问题；
//   - 其余错误（连接 / DNS / TLS / 超时 / ctx 取消）：ctx 已取消时不算失败
//     （用户主动断开不应计入上游健康度，否则一次取消就把熔断器打开）。
func classifyUpstreamError(ctx context.Context, status int, err error) upstreamFailure {
	if err == nil {
		if provider.IsRetryableStatus(status) {
			return upstreamFailure{retryable: true, status: status}
		}
		return upstreamFailure{status: status}
	}
	var statusErr *provider.UpstreamStatusError
	if errors.As(err, &statusErr) {
		if provider.IsRetryableStatus(statusErr.StatusCode) {
			return upstreamFailure{retryable: true, status: statusErr.StatusCode, err: err}
		}
		return upstreamFailure{status: statusErr.StatusCode, err: err}
	}
	// 用户取消 / 超时属于「这一轮不要了」，与上游健康度无关。
	if ctx.Err() != nil {
		return upstreamFailure{status: status, err: err}
	}
	return upstreamFailure{retryable: true, status: status, err: err}
}

// --- L2：按模型的进程内熔断器 ---

// 熔断计数的窗口语义。
//
// 熔断要表达的是「短时间内连续频繁失败」，不是「任意长时间内累计失败」：
//   - 计数窗口：距上一次失败超过 defaultBreakerFailureWindow 的失败不计入，从头算起。
//     否则一个每天失败两次的模型会在第二天被熔断，把偶发抖动当成了故障。
//   - 冷却归零：熔断打开后过了冷却期，失败计数必须清零。
//     否则冷却后的第一次探测只要失败就立刻重新熔断，一个持续挂掉的上游会被永久跳过、
//     再也得不到探测机会。
const (
	// defaultBreakerFailureWindow 是失败计数的有效期：距上次失败超过它，计数从头算起。
	defaultBreakerFailureWindow = 60 * time.Second
)

// modelBreaker 是单个模型的熔断状态。
type modelBreaker struct {
	// consecutiveFailures 是窗口内的连续失败次数（窗口外或冷却后归零）。
	consecutiveFailures int
	// lastFailureAt 是最近一次失败的时刻，用于判断计数是否已过期。
	lastFailureAt time.Time
	// openTill 是熔断打开的截止时刻；零值表示未打开。
	openTill time.Time
}

// modelBreakers 是按上游模型 ID（provider_model_id）索引的熔断表（由 Handler 持有，自带锁）。
//
// 与 routerBreakers 的区别：那个按 router 隔离、保护「决策模型调用」；
// 这个按 provider model 隔离、保护「用户请求的上游模型」，两者互不影响。
type modelBreakers struct {
	mu     sync.Mutex
	states map[uint]*modelBreaker
}

// Allow 报告该模型当前是否放行（熔断未打开）。
func (b *modelBreakers) Allow(modelID uint) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[modelID]
	if !ok {
		return true
	}
	return time.Now().After(st.openTill)
}

// RecordSuccess 清空该模型的失败计数（并关闭熔断）。
func (b *modelBreakers) RecordSuccess(modelID uint) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states != nil {
		delete(b.states, modelID)
	}
}

// RecordFailure 记一次失败；**窗口内**连续失败达到 threshold 时打开熔断 cooldown 秒。
//
// 两条归零规则（缺一条都会把偶发抖动放大成不可用）：
//   - 距上一次失败超过窗口：上一次不计入，计数从 1 重新开始；
//   - 熔断已过冷却期：计数归零，冷却后的第一次探测失败不会立刻重新熔断。
//
// 返回熔断是否因此打开（仅用于日志）。
func (b *modelBreakers) RecordFailure(modelID uint, threshold int, cooldown time.Duration) bool {
	if threshold <= 0 {
		threshold = defaultBreakerFailureThreshold
	}
	if cooldown <= 0 {
		cooldown = defaultBreakerCooldown
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states == nil {
		b.states = make(map[uint]*modelBreaker)
	}
	st, ok := b.states[modelID]
	if !ok {
		st = &modelBreaker{}
		b.states[modelID] = st
	}
	// 冷却已过：这是一个新的探测周期，计数必须归零。
	if !st.openTill.IsZero() && now.After(st.openTill) {
		st.consecutiveFailures = 0
		st.openTill = time.Time{}
	}
	// 上一次失败已超出窗口：不构成「连续频繁失败」，从头算起。
	if st.consecutiveFailures > 0 && now.Sub(st.lastFailureAt) > defaultBreakerFailureWindow {
		st.consecutiveFailures = 0
	}
	st.consecutiveFailures++
	st.lastFailureAt = now
	if st.consecutiveFailures < threshold {
		return false
	}
	st.openTill = now.Add(cooldown)
	return true
}

// expireForTest 把该模型的上一次失败与熔断截止时刻一起往回拨 age（仅供包内测试使用）：
// 相当于「距上次失败已经过去 age」，冷却期也一并视为已过。
func (b *modelBreakers) expireForTest(modelID uint, age time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st, ok := b.states[modelID]; ok {
		past := time.Now().Add(-age)
		st.lastFailureAt = past
		if !st.openTill.IsZero() {
			st.openTill = past
		}
	}
}

// --- L3：fallback 候选链 ---

// fallbackCandidate 是一次 fallback 尝试的目标。
type fallbackCandidate struct {
	resolved *model.Resolved
	// reason 为空表示可用；非空表示该候选被跳过的原因（只进日志）。
	reason string
}

// fallbackChain 是本次请求的候选序列：primary 在前，其余按候选集的 (priority, provider_model_id)。
type fallbackChain struct {
	// targets 是按顺序尝试的模型（第一个是 primary）。
	targets []*model.Resolved
	// skipped 记录被过滤掉的候选与原因（只用于排障日志）。
	skipped []fallbackCandidate
}

// buildFallbackChain 组装候选链。
//
// 过滤规则（两条都会让「切过去立刻失败」，所以宁可不切）：
//   - 决策协议模型（openai-decisions / systemone）不能作为 chat/messages 的上游；
//   - context_window 已配置且小于本次输入估算的模型：同一份历史放不下。
//
// 窗口取的是候选自己声明的值：Resolved.ContextWindow 与 Candidate.ContextWindow 来自同一条
// ai_model 行（MatchTargets 已 SELECT context_window），两处口径必然一致。
//
// primary 永远在链上（它已经通过了配额与解析），fallback 只在其后追加。
func buildFallbackChain(primary *model.Resolved, fallbacks []*model.Resolved, inputTokens int) fallbackChain {
	chain := fallbackChain{targets: []*model.Resolved{primary}}
	for _, fb := range fallbacks {
		if fb == nil || fb.ProviderModelID == primary.ProviderModelID {
			continue
		}
		if provider.ProtocolFamily(fb.ModelType) != provider.ProtocolFamily(primary.ModelType) {
			chain.skipped = append(chain.skipped, fallbackCandidate{
				resolved: fb, reason: "protocol family mismatch",
			})
			continue
		}
		// 窗口未知（0）时不做判断：宁可切过去试一次，也不要因为「没配窗口」而放弃降级。
		if fb.ContextWindow > 0 && inputTokens > 0 && inputTokens >= fb.ContextWindow {
			chain.skipped = append(chain.skipped, fallbackCandidate{
				resolved: fb,
				reason:   fmt.Sprintf("context window %d smaller than input estimate %d", fb.ContextWindow, inputTokens),
			})
			continue
		}
		chain.targets = append(chain.targets, fb)
	}
	return chain
}

// fallbackEnabled 报告该模型是否开启了换模型。
func fallbackEnabled(resolved *model.Resolved) bool {
	return resolved != nil && resolved.Compat.Fallback == FallbackOn
}

// breakerEnabled 报告该模型是否开启了熔断。
func breakerEnabled(resolved *model.Resolved) bool {
	return resolved != nil && resolved.Compat.BreakerThreshold > 0
}

// resolveFallbacks 把本次解析出的候选集转成兜底目标（失败时返回 nil，绝不影响主流程）。
//
// 只取 primary.Candidates —— 候选集由解析链按下游名与作用域产出，fallback 不再读密钥绑定池：
//   - 排除已选中的 provider_model_id（它已经在链首，重试它只是一次无意义的重复请求）；
//   - up 候选经 ResolveUpstreamByID 实时解析凭据，失败（如凭据被禁用）跳过并 Warn；
//   - down 候选按递归路由解析成最终 up 目标（同 resolveRouter 的环/深度守卫，只看 global
//     作用域），解析失败（凭据不可用、无可解析候选、成环、超深）跳过并 Warn；
//   - 顺序沿用候选集的 (priority, provider_model_id)。
func (h *Handler) resolveFallbacks(
	ctx context.Context,
	key *model.APIKey,
	primary *model.Resolved,
	reqBody map[string]any,
	kind IngressKind,
) []*model.Resolved {
	if primary == nil {
		return nil
	}
	out := make([]*model.Resolved, 0, len(primary.Candidates))
	for _, c := range primary.Candidates {
		if c.ProviderModelID == primary.ProviderModelID {
			continue
		}
		if c.IsDownstream {
			down, derr := h.store.GetAIModelByID(ctx, c.DownstreamID)
			if derr != nil {
				slog.Warn("resolve fallback downstream candidate failed, skipping",
					"error", derr, "downstream_id", c.DownstreamID,
					"service_model_id", primary.ServiceModelID)
				continue
			}
			// 成环检查以最外层 router 为根：path 始终包含根 id，并在递归前加入本层 down id。
			// 若 down 候选指回请求命名的下游（根），直接判定成环并跳过。
			path := map[uint]bool{primary.ServiceModelID: true}
			if path[down.ID] {
				slog.Warn("fallback downstream candidate forms a routing loop, skipping",
					"downstream_id", c.DownstreamID, "service_model_id", primary.ServiceModelID)
				continue
			}
			path[down.ID] = true
			// 递归深度从 root=0 起算，down 候选本身是第一层（depth 0 → 递归深度 1）。
			sub, _, rerr := h.resolveRouter(ctx, key, reqBody, kind, down, 1, path)
			if rerr != nil {
				slog.Warn("resolve fallback downstream candidate failed, skipping",
					"error", rerr, "downstream_id", c.DownstreamID,
					"service_model_id", primary.ServiceModelID)
				continue
			}
			sub.ServiceModelID = primary.ServiceModelID
			sub.ServiceModelName = primary.ServiceModelName
			out = append(out, sub)
			continue
		}
		res, err := h.store.ResolveUpstreamByID(ctx, c.ProviderModelID)
		if err != nil {
			slog.Warn("resolve fallback candidate failed, skipping",
				"error", err, "provider_model_id", c.ProviderModelID,
				"model", c.ModelID, "service_model_id", primary.ServiceModelID)
			continue
		}
		res.ServiceModelID = primary.ServiceModelID
		res.ServiceModelName = primary.ServiceModelName
		out = append(out, res)
	}
	return out
}

// --- 转发尝试结果 ---

// attemptOutcome 是一次上游尝试的结论。
type attemptOutcome struct {
	// committed 表示已经向客户端写出过字节（此后**绝不能**换模型）。
	committed bool
	// failure 非 nil 表示这次尝试失败（可 fallback）。
	failure *upstreamFailure
	// err 是要回写给调用方的错误（已经确认不可 fallback 时）。
	err error
}

// shouldFallback 报告这次失败是否值得切下一个模型。
func (o attemptOutcome) shouldFallback() bool {
	return !o.committed && o.failure != nil && o.failure.retryable
}

// nextFallbackTarget 返回链上下一个放行的目标（跳过熔断打开的模型）。
//
// 返回 nil 表示链已用尽：调用方应把最后一次失败原样回写给客户端。
func (h *Handler) nextFallbackTarget(chain fallbackChain, tried map[uint]bool) *model.Resolved {
	for _, target := range chain.targets {
		if tried[target.ProviderModelID] {
			continue
		}
		if !h.modelBreakers.Allow(target.ProviderModelID) {
			slog.Warn("skipping fallback target with open breaker",
				"provider_model_id", target.ProviderModelID, "model", target.ModelID)
			continue
		}
		return target
	}
	return nil
}

// observeAttempt 把一次尝试的结果记进熔断器。
func (h *Handler) observeAttempt(resolved *model.Resolved, outcome attemptOutcome) {
	if !breakerEnabled(resolved) {
		return
	}
	switch {
	case outcome.failure != nil && outcome.failure.retryable:
		if h.modelBreakers.RecordFailure(resolved.ProviderModelID,
			resolved.Compat.BreakerThreshold, time.Duration(resolved.Compat.BreakerCooldownSeconds)*time.Second) {
			slog.Warn("model circuit breaker opened",
				"provider_model_id", resolved.ProviderModelID, "model", resolved.ModelID,
				"threshold", resolved.Compat.BreakerThreshold,
				"cooldown_seconds", resolved.Compat.BreakerCooldownSeconds)
		}
	default:
		h.modelBreakers.RecordSuccess(resolved.ProviderModelID)
	}
}

// fallbackHeader 是 fallback 生效时回给客户端的响应头（便于排障与计费核对）。
const fallbackHeader = "X-AIGate-Fallback-Model"

// setFallbackHeader 记录本次实际使用的模型。
//
// 必须在**尝试这个目标之前**调用：响应头只在首字节写出之前可改，流式路线一旦开始写
// SSE 就没有机会再补了。
//
// 判据是「这个目标是不是本次请求的主模型」，而不是循环次数：主模型熔断打开时它会被
// nextFallbackTarget 跳过，此时第一次真正发出去的请求已经是兜底模型（attempt 仍为 0）。
// 按 attempt 判会把这个最需要留痕的切换记成「没换过模型」，调用方与排障都看不到换过。
//
// 换模型生效时 X-AIGate-Routed-Model 也要改成最终目标：它的语义是「本次实际选中的
// 上游 model_id」，停留在主模型上会让排障与计费核对都看到错的上游。
func setFallbackHeader(w http.ResponseWriter, primary, target *model.Resolved) {
	if primary == nil || target == nil || target.ProviderModelID == primary.ProviderModelID {
		return
	}
	w.Header().Set(fallbackHeader, target.ModelID)
	w.Header().Set(autoRoutedHeader, target.ModelID)
}

// isFallbackTarget 报告 target 是否本次请求的兜底模型（不是主模型）。
//
// 三条入口的「换模型」动作（写响应头、按目标重新收敛 body）都以它为判据，与 setFallbackHeader
// 保持同一口径：主模型被熔断跳过时，第一次尝试也要按兜底模型处理。
func isFallbackTarget(primary, target *model.Resolved) bool {
	return primary != nil && target != nil && target.ProviderModelID != primary.ProviderModelID
}

// upstreamStatusMessageForFallback 合成 fallback 全部用尽时的错误文案。
func upstreamStatusMessageForFallback(status int) string {
	if status == 0 {
		return msgUpstreamConnect
	}
	return upstreamStatusMessage(status)
}

// isRetryableUpstreamStatus 报告上游状态码是否属于可用性问题（数据面侧的薄封装）。
func isRetryableUpstreamStatus(status int) bool {
	return provider.IsRetryableStatus(status)
}

// stringsJoinNonEmpty 拼非空片段（仅用于日志）。
func stringsJoinNonEmpty(parts []string, sep string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

// statusOrZero 安全读取响应状态码（resp 为 nil 时返回 0）。
func statusOrZero(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}
