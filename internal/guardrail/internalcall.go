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

package guardrail

// 本文件实现裁判 / 决策模型 / 模板 llm_enrichment 共用的「内部直连调用」：
// 不经过数据面 handler、鉴权、配额与日志，避免递归与副作用（设计 §前置调研结论 2/9/10）。
//
// 两步取数必须分开：GetProviderModel 返回 *model.AIModel，用来做 Enabled / ProtocolType 校验；
// ResolveUpstreamByID 才返回 *model.Resolved，其 APIKey 已由
// ResolveAPIKeyForModel 解析凭据引用，可直接传给 provider 直连调用（设计 §总体架构）。
// 只调其中一个会漏掉校验或拿到空 key。
//
// 类型校验读 ProtocolType（协议值）而不是 ModelType（up/down 种类）：
// 合并 ai_model 后 ModelType 是种类列，拿它判决策协议永远不会命中。
//
// 维度（设计裁决 37/38）：这里的 model_id 是**站点级上游** provider model 直连，
// 不经过下游 ai_model 的 down 行名，因此不带 ServiceModelID；候选顺延（裁决 30）也不适用
// ——没有候选集，失败按各护栏既有的 fail_closed / fail_open 语义处理。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"aigate/internal/model"
	"aigate/internal/provider"
)

// ResolveChatModel 解析并校验供裁判 / 模板 enrichment 使用的 chat 模型。
//
// 两道校验缺一不可：Store.ResolveUpstreamByID 不校验 enabled，
// provider.GetProvider 对未知 protocol_type 兜底到 OpenAI。
//
// BYOK 退役后不再校验「按上游自备密钥」开关：凭据只经 credential_id 取首条 header 密钥
// （设计裁决 38），该标记既不是拒绝条件、也不影响凭据解析。
func ResolveChatModel(ctx context.Context, store *model.Store, modelID uint) (*model.Resolved, error) {
	m, err := checkedProviderModel(ctx, store, modelID)
	if err != nil {
		return nil, err
	}
	if provider.ProtocolFamily(m.ProtocolType) != provider.FamilyChat {
		return nil, fmt.Errorf("%w: model %d has protocol %q, expected a chat model protocol",
			ErrInvalidConfig, modelID, m.ProtocolType)
	}
	return resolveProviderModel(ctx, store, modelID)
}

// ResolveDecisionModel 解析并校验供 decision_model 护栏使用的决策协议模型。
// 与 ResolveChatModel 的类型校验相反：这里必须是决策协议，否则 Decide 无法组包。
func ResolveDecisionModel(ctx context.Context, store *model.Store, modelID uint) (*model.Resolved, error) {
	m, err := checkedProviderModel(ctx, store, modelID)
	if err != nil {
		return nil, err
	}
	if !provider.IsDecisionModelType(m.ProtocolType) {
		return nil, fmt.Errorf("%w: model %d has protocol %q, expected a decision model protocol",
			ErrInvalidConfig, modelID, m.ProtocolType)
	}
	return resolveProviderModel(ctx, store, modelID)
}

// CallChatModel 用已解析的模型直连发起一次非流式 chat 调用，返回首条回复文本。
//
// customHeaders 恒为 nil：内部调用没有对应的入站请求，透传入站头会绕过
// extractCustomHeaders 的既有契约（auto 路由的决策调用同样传 nil）。
// provider.ChatCompletion 在非 200 时 err==nil，因此必须显式判状态码。
func CallChatModel(ctx context.Context, r *model.Resolved, reqBody []byte) (string, error) {
	if r == nil {
		return "", fmt.Errorf("%w: resolved model is nil", ErrGuardrailUnavailable)
	}
	result, status, err := provider.GetProvider(r.ModelType).ChatCompletion(
		ctx, r.APIKey, r.URL, r.ModelID, reqBody, nil)
	if err != nil {
		return "", fmt.Errorf("internal chat call failed: %w", err)
	}
	if result == nil {
		return "", fmt.Errorf("internal chat call returned no result (status %d)", status)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("internal chat call returned status %d", status)
	}
	return chatMessageContent(result.Body)
}

// chatMessageContent 取出 OpenAI 兼容 chat 响应体里首条回复的文本。
// provider 的各实现（含 Anthropic / Gemini / Responses）在 200 时都会转成该形状。
func chatMessageContent(body []byte) (string, error) {
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode internal chat response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("internal chat response has no choices")
	}
	return parsed.Choices[0].Message.Content, nil
}

// checkedProviderModel 是两步取数的第一步：取到 *model.AIModel 并做通用校验。
func checkedProviderModel(ctx context.Context, store *model.Store, modelID uint) (*model.AIModel, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: model store is not configured", ErrGuardrailUnavailable)
	}
	if modelID == 0 {
		return nil, fmt.Errorf("%w: model_id is required", ErrInvalidConfig)
	}
	m, err := store.GetProviderModel(ctx, modelID)
	if err != nil {
		return nil, fmt.Errorf("%w: load provider model %d: %v", ErrGuardrailUnavailable, modelID, err)
	}
	if !m.Enabled {
		return nil, fmt.Errorf("%w: provider model %d is disabled", ErrInvalidConfig, modelID)
	}
	return m, nil
}

// resolveProviderModel 是两步取数的第二步：拿已解析凭据的 *model.Resolved。
//
// 凭据不可用（禁用/不存在/首条 header 密钥为空/解密失败）原样上抛：
// 内部直连没有候选集，不套用「顺延下一候选」，由各护栏按 failure_mode 处理
// （设计裁决 38）。
func resolveProviderModel(ctx context.Context, store *model.Store, modelID uint) (*model.Resolved, error) {
	r, err := store.ResolveUpstreamByID(ctx, modelID)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve provider model %d: %v", ErrGuardrailUnavailable, modelID, err)
	}
	if r == nil {
		return nil, fmt.Errorf("%w: resolve provider model %d returned nil", ErrGuardrailUnavailable, modelID)
	}
	return r, nil
}
