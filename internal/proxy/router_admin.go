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

// 本文件实现管理面注入的两个能力：策略目录（驱动前端表单）与路由预览。
//
// 它们放在 proxy 是因为策略是数据面的概念；管理面（internal/admin）只持有接口，
// 由 cmd/aigate 在装配时注入，避免管理面依赖数据面的内部结构。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"

	"aigate/internal/dto"
)

// previewRandIntn 是预览路径的随机源注入点：默认与生产策略同一份随机源，
// 测试可替换它固定预览结果（预览不产生副作用，只用于展示判定）。
var previewRandIntn = rand.IntN

// List 实现 admin.RouterStrategies：返回全部可用策略。
func (h *Handler) List() []dto.RouterStrategy {
	out := make([]dto.RouterStrategy, 0, 4)
	for _, d := range ListStrategies() {
		fields := make([]dto.RouterStrategyField, 0, len(d.Fields))
		for _, f := range d.Fields {
			fields = append(fields, dto.RouterStrategyField(f))
		}
		out = append(out, dto.RouterStrategy{
			Name:        d.Name,
			Title:       d.Title,
			Description: d.Description,
			Fields:      fields,
		})
	}
	return out
}

// ValidateConfig 实现 admin.RouterStrategies：委托给具体策略；策略不存在时返回
// dto.ErrUnknownStrategy（管理面据此固定映射为 400）。
func (h *Handler) ValidateConfig(ctx context.Context, strategy, raw string) (json.RawMessage, error) {
	s, err := StrategyByName(strategy)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", dto.ErrUnknownStrategy, strategy)
	}
	return s.ValidateConfig(ctx, raw)
}

// Preview 实现 admin.RouterPreviewer：对指定下游模型跑一次策略判断，不发出转发请求。
//
// 决策策略在预览时会真实调用一次决策模型（否则预览结果与线上不一致）；
// 调用成本照常记账，与线上路径同口径。策略报错时按线上同样的不变量兜底到首个候选。
//
// 选中的是 down 候选时与数据面同样递归解析到最终 up 行（同一切换顺序、循环与深度上限），
// 预览结果报告最终 up 的 provider_model_id / model_id / model_name；Cause 始终是外层策略的
// 判定原因，递归层的判定原因记在 Detail["down_cause"]。
func (h *Handler) Preview(
	ctx context.Context, serviceModelID, keyID uint, reqBody map[string]any,
) (dto.RouterPreviewResult, error) {
	key, err := h.store.GetAPIKeyByID(ctx, keyID)
	if err != nil {
		return dto.RouterPreviewResult{}, fmt.Errorf("api key %d not found", keyID)
	}
	svc, err := h.store.GetServiceModel(ctx, serviceModelID)
	if err != nil {
		return dto.RouterPreviewResult{}, fmt.Errorf("service model %d not found", serviceModelID)
	}
	strategy, err := StrategyByName(svc.RoutingStrategy)
	if err != nil {
		return dto.RouterPreviewResult{}, err
	}
	pool, err := h.store.MatchTargets(ctx, svc.ID, key)
	if err != nil {
		return dto.RouterPreviewResult{}, fmt.Errorf("match targets: %w", err)
	}
	// 预览契约没有入口 kind：从候选集推断，避免决策型下游名被误判成配置错误。
	candidates := candidatesForKind(pool, candidatesKind(pool))
	if len(candidates) == 0 {
		return dto.RouterPreviewResult{}, errors.New("this service model has no routable candidates")
	}

	shape := requestShape(reqBody)
	// 预览没有准入/限流上下文：只计入候选上游的 TPM 上限（密钥与密钥模型上限按 0 处理），
	// 与线上候选过滤同一预留公式。
	shape.TPMReserveTokens = int(reserveTokens(reqBody, reserveTokenLimits(0, 0, nil, candidates)...))
	chosen, result := selectCandidate(ctx, strategy, jsonRaw(svc.RoutingStrategyArgs), RouteInput{
		ServiceModel: svc,
		Candidates:   candidates,
		Request:      shape,
		Runtime:      h.fetchRuntime(ctx, strategy, candidates),
		Now:          autoNow(),
		RandIntn:     previewRandIntn,
	}, h.strategyDeps())

	// 目标装配与数据面共用同一条顺延链：down 候选递归解析到最终 up 行，
	// 循环/深度守卫与凭据顺延口径完全一致。
	path := map[uint]bool{svc.ID: true}
	res, innerCause, rerr := h.resolveCandidateOrder(ctx, key, reqBody, candidatesKind(pool),
		svc, 0, path, candidateOrder(candidates, chosen))
	if rerr != nil {
		return dto.RouterPreviewResult{}, rerr
	}
	detail := result.Detail
	if innerCause != "" {
		detail = make(map[string]any, len(result.Detail)+1)
		for k, v := range result.Detail {
			detail[k] = v
		}
		detail["down_cause"] = string(innerCause)
	}
	return dto.RouterPreviewResult{
		ServiceModelID:  svc.ID,
		Strategy:        svc.RoutingStrategy,
		ProviderModelID: res.ProviderModelID,
		ModelID:         res.ModelID,
		ModelName:       res.ModelName,
		Cause:           result.Cause,
		Detail:          detail,
	}, nil
}
