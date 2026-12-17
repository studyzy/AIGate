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

// 本文件实现嵌入入口 POST /v1/embeddings：鉴权 → 读取并解析请求体 → 模型解析 + 配额 →
// 协议守卫（只接受 openai-embeddings）→ 限流准入 → 上游转发（限流桶 + 熔断 + fallback）→ 记账。
// 精简管线：不做 chat 专属的 max_tokens 强制与护栏 pre/post；非流式；2xx 响应才回显下游名。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"aigate/internal/callback"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/routemetrics"
)

// handleEmbeddings 处理 POST /v1/embeddings。
func (h *Handler) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// 1. 密钥鉴权。
	key := h.authKey(w, r)
	if key == nil {
		return
	}

	// 2. 读取并解析请求体。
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
	if err := json.Unmarshal(body, &reqBody); err != nil || reqBody == nil {
		httpx.WriteError(w, http.StatusBadRequest, msgInvalidJSON)
		return
	}

	// 3. 模型解析 + 配额。
	resolved, ok := h.resolveAndCheckQuota(w, r, key, reqBody, KindEmbedding)
	if !ok {
		return
	}

	// 4. 协议守卫：嵌入入口只接受嵌入协议的上游模型。
	// 正常路径下非嵌入模型已在候选过滤（candidatesForKind）阶段被挡成
	// no available upstream model；这里再守一次，防止未来某条直接构造 resolved 的路径绕过过滤。
	if !provider.IsEmbeddingModelType(resolved.ModelType) {
		httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf(msgNotEmbeddingModel, resolved.ModelType))
		return
	}

	// 5. 上游 model 名替换为绑定的原始 ID。
	reqBody["model"] = resolved.ModelID
	modifiedBody, err := json.Marshal(reqBody)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, msgInvalidJSON)
		return
	}

	// 6. 限流准入。
	st, ok := h.admitKeyRateLimit(w, r, key, resolved, reqBody, KindEmbedding)
	if !ok {
		return
	}
	r = r.WithContext(withRateLimitState(r.Context(), st))
	defer st.refundUnsettled()

	// 7. 上游转发（fallback + 熔断 + 上游桶）。
	h.forwardEmbeddings(w, r, key, resolved, reqBody, modifiedBody, start)
}

// forwardEmbeddings 在嵌入入口按 L1 重试 → L3 fallback 的顺序尝试候选（非流式、无护栏）。
func (h *Handler) forwardEmbeddings(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	primary *model.Resolved,
	reqBody map[string]any,
	modifiedBody []byte,
	start time.Time,
) {
	ctx := r.Context()
	chain := h.fallbackChainFor(ctx, key, primary, reqBody, KindEmbedding)
	tried := map[uint]bool{}
	sel := &fallbackSelection{}
	st := rateLimitStateFromContext(ctx)
	reserved := int64(0)
	if st != nil {
		reserved = st.reserve()
	}

	for attempt := 0; ; attempt++ {
		target := h.nextAttemptTarget(ctx, chain, tried, sel, reserved)
		if target == nil {
			if !sel.attempted && sel.rateLimited {
				h.writeRateLimitExceeded(w, r, msgUpstreamRateLimit, sel.effectiveRetryAfter())
				return
			}
			httpx.WriteError(w, http.StatusBadGateway, msgUpstreamConnect)
			return
		}
		sel.attempted = true
		callback.ObserveAttempt(ctx)
		setFallbackHeader(w, primary, target)

		body := modifiedBody
		if isFallbackTarget(primary, target) {
			body = embeddingBodyForTarget(reqBody, target)
		}
		p := provider.GetProvider(target.ModelType)
		customHeaders := upstreamHeaders(r, target)
		attemptCtx := provider.WithRetryBudget(ctx, target.Compat.MaxRetries)
		if fallbackEnabled(target) || breakerEnabled(target) {
			attemptCtx = provider.WithDeferredUpstreamError(attemptCtx)
		}

		outcome, result, statusCode := h.embeddingAttempt(attemptCtx, target, p, body, customHeaders)
		if outcome.shouldFallback() && h.nextFallbackTarget(chain, tried) != nil {
			h.observeAttempt(target, outcome)
			slog.Warn("embedding upstream unavailable, falling back",
				"model", target.ModelID, "status", outcome.failure.status,
				"error", outcome.failure.err, "attempt", attempt)
			if st != nil {
				st.refundUpstream()
			}
			continue
		}
		h.observeAttempt(target, outcome)
		if outcome.err != nil {
			if errors.Is(outcome.err, provider.ErrInvalidEmbeddingBody) {
				httpx.WriteError(w, http.StatusBadRequest, msgInvalidJSON)
				return
			}
			slog.Error("upstream request error", "error", outcome.err, "model", target.ModelID)
			if isUpstreamBodyReadError(outcome.err) {
				h.logUsage(ctx, key, target, nil, http.StatusInternalServerError, start)
			}
			httpx.WriteError(w, http.StatusBadGateway, msgUpstreamConnect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		out := result.Body
		if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
			out = rewriteJSONModelField(result.Body, primary.ServiceModelName)
		}
		_, _ = w.Write(out)
		usage := result.Usage
		if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices && usage != nil {
			// 嵌入没有输出 token：completion 恒 0、total 等于 prompt（UpsertDailyUsage 要求 total>0）。
			usage.CompletionTokens = 0
			usage.TotalTokens = usage.PromptTokens
		}
		h.logUsage(ctx, key, target, usage, statusCode, start)
		return
	}
}

// embeddingAttempt 发起一次嵌入上游尝试。
func (h *Handler) embeddingAttempt(
	ctx context.Context,
	target *model.Resolved,
	p provider.Provider,
	body []byte,
	customHeaders map[string]string,
) (attemptOutcome, *provider.CompletionResult, int) {
	am := h.beginAttemptMetrics(ctx, target, false)
	outcome := routemetrics.OutcomeFailure
	defer func() { am.finish(outcome) }()

	result, statusCode, err := p.Embedding(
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

// embeddingBodyForTarget 换目标模型时改写请求体里的 model 字段（嵌入请求没有输出预算可收敛）。
func embeddingBodyForTarget(reqBody map[string]any, target *model.Resolved) []byte {
	reqBody["model"] = target.ModelID
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil
	}
	return body
}
