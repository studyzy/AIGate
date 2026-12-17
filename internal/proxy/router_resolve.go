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

// 本文件实现策略可用的外部能力（决策模型调用、按 service model 隔离的熔断器、记账）。
// 解析链本体（下游名 → 候选 → 策略 → 装配）在 proxy.go。
//
// 不变量：除「没有候选」这类配置型错误外，策略失败一律兜底到首个候选；
// 路由不能把一条正常请求变成错误。

import (
	"context"
	"errors"
	"sync"
	"time"

	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/routemetrics"
)

// decisionQuestionName 是路由决策题的名字（决策协议的固定题面标识）。
const decisionQuestionName = "auto"

// autoRoutedHeader 在路由生效时携带实际使用的上游模型名。
const autoRoutedHeader = "X-AIGate-Routed-Model"

// autoCause 是一次路由的判定原因，用于日志与排障。
//
// 多跳递归（down 候选 → 子路由 → … → up）时，路由器层报告的 cause 始终是最外层 hop 的
// 判定原因（本层策略的结论）；被递归的子 hop 的 cause（内层原因）不覆盖它，另行记在
// 解析结果的 Detail["down_cause"]（预览接口原样回传）与日志的 down_cause 字段。
type autoCause string

const (
	causeSingleCandidate autoCause = "single_candidate"
	causeShortCircuit    autoCause = "short_circuit"
	causeLLMClassifier   autoCause = "llm_classifier"
	// causeFirstCandidate 是「策略未给出可用结论，按不变量取候选集首个」的判定原因。
	// 旧值 fallback_primary 是 primary/fallback 时代的对外契约值：那个语义（回退到 primary）
	// 已随旧结构删除，继续沿用它会让预览与日志指向一个不存在的概念。
	causeFirstCandidate autoCause = "first_candidate"
)

// SetAutoPriceSource 装配路由取价来源（与记账共用同一个 billing.StoreSource）。
func (h *Handler) SetAutoPriceSource(src PriceSource) {
	h.autoPrices = src
}

// strategyDeps 组装策略可用的外部能力。
func (h *Handler) strategyDeps() StrategyDeps {
	return StrategyDeps{
		Prices:  h.autoPrices,
		Decide:  h,
		Breaker: h,
	}
}

// jsonRaw 把落库的配置字符串转成 json.RawMessage（空串按空对象处理）。
func jsonRaw(s string) []byte {
	if s == "" {
		return []byte("{}")
	}
	return []byte(s)
}

// ---------------------------------------------------------------------------
// DecisionCaller 实现：调用决策模型
// ---------------------------------------------------------------------------

// errDecisionModelProtocol 表示配置的 decision_model_id 指向的行不是决策协议模型。
// 文案按设计评审口径（MUST 逐字一致）：`decision model is not a decision-protocol model`。
var errDecisionModelProtocol = errors.New("decision model is not a decision-protocol model")

// Decide 实现 DecisionCaller：按下游模型隔离熔断，调用决策模型并把选项作为 choice 题下发。
//
// 决策调用是一次真实的上游消耗：成本照记，但不计入用户配额（见 logDecisionCall）。
// decision_model_id 指向 ai_model 行（up 决策协议行；down 行不支持——down 行没有协议值，
// 递归解析到最终 up 需要候选集与策略，超出决策调用「站点级直连」的契约），
// 指向非决策协议行时必须返回明确的协议错误，而不是让 GetDecisionProvider 的泛化错误漏出去。
func (h *Handler) Decide(
	ctx context.Context,
	serviceModelID, decisionModelID uint,
	state string,
	options []DecisionOption,
	timeout time.Duration,
) (string, error) {
	// 先按 ID 读任意 ai_model 行做协议校验：down 行没有 protocol_type，直接按协议报错。
	m, err := h.store.GetAIModelByID(ctx, decisionModelID)
	if err != nil {
		return "", err
	}
	if !m.IsUp() || !provider.IsDecisionModelType(m.ProtocolType) {
		return "", errDecisionModelProtocol
	}
	// 上游密钥只经 credential_id 实时解密（ResolveAPIKeyForModel），不回退模型自带 key。
	res, err := h.store.ResolveUpstreamByID(ctx, decisionModelID)
	if err != nil {
		return "", err
	}
	decider, err := provider.GetDecisionProvider(res.ModelType)
	if err != nil {
		return "", err
	}

	choices := make([]provider.DecisionOption, 0, len(options))
	for _, o := range options {
		choices = append(choices, provider.DecisionOption{Value: o.Value, Description: o.Description})
	}
	req := &provider.DecisionRequest{
		Model: res.ModelID,
		State: marshalAutoState(state),
		Questions: []provider.DecisionQuestion{{
			Name:         decisionQuestionName,
			Type:         provider.DecisionPick,
			Instructions: autoInstructions,
			Choices:      choices,
		}},
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()

	// 自定义头传 nil：extractCustomHeaders 的契约是「把入站请求确实带着的头回传给上游」，
	// 用于多租户隔离；路由的决策调用没有对应的入站请求，硬塞配置值会绕过该契约。
	am := h.beginAttemptMetrics(cctx, res, false)
	outcome := routemetrics.OutcomeFailure
	defer func() { am.finish(outcome) }()
	result, derr := decider.Decide(cctx, res.APIKey, res.URL, res.ModelID, req, nil)
	status := 0
	if result != nil {
		status = result.StatusCode
	}
	outcome = attemptHealthOutcome(status, derr, derr == nil, cctx)
	if derr != nil || result == nil || result.StatusCode != 200 {
		h.logDecisionCall(res, nil, status, start, serviceModelID)
		if derr != nil {
			return "", derr
		}
		return "", errDecisionFailed
	}

	h.logDecisionCall(res, usageOf(result.Resp), result.StatusCode, start, serviceModelID)
	choice := firstChoice(result.Resp)
	if choice == "" {
		return "", errDecisionFailed
	}
	return choice, nil
}

// logDecisionCall 记一笔路由决策调用：记账但不占用户配额。
func (h *Handler) logDecisionCall(
	deciderModel *model.Resolved,
	usage *provider.Usage,
	statusCode int,
	start time.Time,
	serviceModelID uint,
) {
	if h.usage == nil {
		return
	}
	entry := model.LLMUsageLog{
		// 上游维度记决策模型自己（价目与成本按它算）；
		// 归属维度记本次请求命中的下游名，供按下游名聚合路由开销。
		ProviderModelID: deciderModel.ProviderModelID,
		ServiceModelID:  serviceModelID,
		Model:           deciderModel.ModelID,
		Provider:        deciderModel.Provider,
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
		entry.ReportedCost = usage.ReportedCost
	}
	// 与 /v1/decisions 入口同口径：input_only 模型的输出通常免费。
	if deciderModel.BillingMode == model.BillingModeInputOnly {
		entry.CompletionTokens = 0
		entry.TotalTokens = entry.PromptTokens
	}
	// 网关内部开销：记账但不占用户配额。
	entry.SetCountTowardQuota(false)
	h.usage.Submit(entry)
}

// usageOf 取出决策响应里的用量（可能为 nil）。
func usageOf(resp *provider.DecisionResponse) *provider.Usage {
	if resp == nil {
		return nil
	}
	return resp.Usage
}

// firstChoice 取出第一个 choice 答案的值（决策协议可能返回多题，路由只有一个）。
func firstChoice(resp *provider.DecisionResponse) string {
	if resp == nil {
		return ""
	}
	for _, a := range resp.Answers {
		if a.Choice != "" {
			return a.Choice
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// BreakerSource 实现：按 service model 隔离的进程内熔断器
// ---------------------------------------------------------------------------

// routerBreaker 是单个下游模型的熔断状态。
type routerBreaker struct {
	openTill time.Time
}

// breakerStates 是按 service model ID 索引的熔断表（由 Handler 持有）。
type breakerStates struct {
	mu     sync.Mutex
	states map[uint]*routerBreaker
}

// Allow 实现 BreakerSource。
func (b *breakerStates) Allow(serviceModelID uint) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[serviceModelID]
	return !ok || time.Now().After(st.openTill)
}

// Fail 实现 BreakerSource。
func (b *breakerStates) Fail(serviceModelID uint, cooldown time.Duration) {
	if cooldown <= 0 {
		cooldown = time.Duration(model.DefaultAutoRouterCooldownSeconds) * time.Second
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states == nil {
		b.states = make(map[uint]*routerBreaker)
	}
	b.states[serviceModelID] = &routerBreaker{openTill: time.Now().Add(cooldown)}
}

// Succeed 实现 BreakerSource。
func (b *breakerStates) Succeed(serviceModelID uint) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states != nil {
		delete(b.states, serviceModelID)
	}
}

// Allow 实现 BreakerSource（Handler 委托给按下游模型的熔断表）。
func (h *Handler) Allow(serviceModelID uint) bool { return h.routerBreakers.Allow(serviceModelID) }

// Fail 实现 BreakerSource。
func (h *Handler) Fail(serviceModelID uint, cooldown time.Duration) {
	h.routerBreakers.Fail(serviceModelID, cooldown)
}

// Succeed 实现 BreakerSource。
func (h *Handler) Succeed(serviceModelID uint) { h.routerBreakers.Succeed(serviceModelID) }

// errDecisionFailed 表示决策调用未给出可用结论。
var errDecisionFailed = errDecisionFailedErr{}

type errDecisionFailedErr struct{}

func (errDecisionFailedErr) Error() string { return "decision model gave no usable answer" }
