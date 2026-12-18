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

package admin

// 管理面的下游模型（ai_model 的 down 行）API：对外模型名的增删改查、关联边管理、
// 路由策略目录与策略预览。
//
// 策略是数据面的概念（internal/proxy），本包不 import 它——那样管理面就会依赖数据面的
// 内部结构。策略能力由装配方（cmd/aigate）经 SetServiceModelStrategies /
// SetServiceModelPreviewer 注入；未注入时策略相关端点返回 503，其余 CRUD 照常可用。
//
// 校验分工：
//   - 本包负责「结构性」校验：名字、能力声明取值、策略名存在、配置是合法 JSON；
//   - 策略的 ValidateConfig 负责「语义」校验（字段类型、必填项、取值范围）。
// 两者都过才落库。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"aigate/internal/dto"
	"aigate/internal/guardrail"
	"aigate/internal/httpx"
	"aigate/internal/model"
)

// RouterStrategies 是可注入的策略能力集合。
type RouterStrategies interface {
	// List 返回全部可用策略（按名字排序）。
	List() []dto.RouterStrategy
	// ValidateConfig 校验并规范化配置；策略不存在时返回 ErrUnknownStrategy。
	ValidateConfig(ctx context.Context, strategy, raw string) (json.RawMessage, error)
}

// ErrUnknownStrategy 是 dto.ErrUnknownStrategy 的别名（单一哨兵，见 dto/routers.go）。
// 策略实现（internal/proxy）返回它，本包据此在 validate 路径上明确按 400（而非 500）映射。
var ErrUnknownStrategy = dto.ErrUnknownStrategy

// RouterPreviewer 让管理面在不发真实转发请求的前提下跑一次路由判断。
//
// 对 decision 策略，预览会真实调用一次决策模型（否则结果与线上不一致），
// 因此「不发真实请求」只对纯本地策略成立。
type RouterPreviewer interface {
	// Preview 对指定下游模型执行其策略；返回选定的上游模型与该策略给出的原因。
	Preview(ctx context.Context, serviceModelID uint, keyID uint, reqBody map[string]any) (dto.RouterPreviewResult, error)
}

var (
	routerStrategies RouterStrategies
	routerPreviewer  RouterPreviewer
)

// SetServiceModelStrategies 装配策略能力（由 cmd/aigate 在 Register 之前调用）。
func SetServiceModelStrategies(s RouterStrategies) { routerStrategies = s }

// SetServiceModelPreviewer 装配路由预览能力（由 cmd/aigate 在 Register 之前调用）。
func SetServiceModelPreviewer(p RouterPreviewer) { routerPreviewer = p }

// serviceModelResponse 是下游模型的对外表示。
//
// name_key 只读（由 name 归一化派生）；routing_strategy_args 是策略私有配置 JSON 原文，
// 前端按策略描述渲染表单。
type serviceModelResponse struct {
	ID                  uint     `json:"id"`
	Kind                string   `json:"kind"`
	ProtocolType        string   `json:"protocol_type"`
	Name                string   `json:"name"`
	NameKey             string   `json:"name_key"`
	DisplayName         string   `json:"display_name"`
	Description         string   `json:"description"`
	Enabled             bool     `json:"enabled"`
	RoutingStrategy     string   `json:"routing_strategy"`
	RoutingStrategyArgs string   `json:"routing_strategy_args"`
	ContextWindow       int      `json:"context_window"`
	MaxOutputTokens     int      `json:"max_output_tokens"`
	SupportsImage       bool     `json:"supports_image"`
	EffortLevels        []string `json:"effort_levels"`
	CreatedAt           string   `json:"created_at"`
	UpdatedAt           string   `json:"updated_at"`
}

// serviceModelCreateRequest 是新建下游模型的请求体；enabled 缺省为 true。
type serviceModelCreateRequest struct {
	Name                string    `json:"name"`
	DisplayName         string    `json:"display_name"`
	Description         string    `json:"description"`
	Enabled             *bool     `json:"enabled"`
	RoutingStrategy     string    `json:"routing_strategy"`
	RoutingStrategyArgs string    `json:"routing_strategy_args"`
	ContextWindow       *int      `json:"context_window"`
	MaxOutputTokens     *int      `json:"max_output_tokens"`
	SupportsImage       *bool     `json:"supports_image"`
	EffortLevels        *[]string `json:"effort_levels"`
}

// serviceModelUpdateRequest 是局部更新请求；nil 字段表示不变。
type serviceModelUpdateRequest struct {
	Name                *string   `json:"name"`
	DisplayName         *string   `json:"display_name"`
	Description         *string   `json:"description"`
	Enabled             *bool     `json:"enabled"`
	RoutingStrategy     *string   `json:"routing_strategy"`
	RoutingStrategyArgs *string   `json:"routing_strategy_args"`
	ContextWindow       *int      `json:"context_window"`
	MaxOutputTokens     *int      `json:"max_output_tokens"`
	SupportsImage       *bool     `json:"supports_image"`
	EffortLevels        *[]string `json:"effort_levels"`
}

// serviceModelTargetResponse 是关联边的对外表示。
//
// auto_created 只读（由自动创建/维护流程落库）：创建/更新请求体没有该字段，
// 未知 JSON 字段被忽略，因此写入接口改不动它。
type serviceModelTargetResponse struct {
	ID              uint   `json:"id"`
	ServiceModelID  uint   `json:"service_model_id"`
	ProviderModelID uint   `json:"provider_model_id"`
	Scope           string `json:"scope"`
	ScopeID         uint   `json:"scope_id"`
	Priority        int    `json:"priority"`
	Enabled         bool   `json:"enabled"`
	AutoCreated     bool   `json:"auto_created"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// serviceModelTargetCreateRequest 是新建关联边的请求体；scope 缺省 global、enabled 缺省 true。
type serviceModelTargetCreateRequest struct {
	ProviderModelID uint   `json:"provider_model_id"`
	Scope           string `json:"scope"`
	ScopeID         uint   `json:"scope_id"`
	Priority        int    `json:"priority"`
	Enabled         *bool  `json:"enabled"`
}

// serviceModelTargetUpdateRequest 是局部更新关联边的请求体；nil 字段表示不变。
type serviceModelTargetUpdateRequest struct {
	ProviderModelID *uint   `json:"provider_model_id"`
	Scope           *string `json:"scope"`
	ScopeID         *uint   `json:"scope_id"`
	Priority        *int    `json:"priority"`
	Enabled         *bool   `json:"enabled"`
}

func toServiceModelResponse(m *model.AIModel) serviceModelResponse {
	return serviceModelResponse{
		ID:                  m.ID,
		Kind:                kindOf(*m),
		ProtocolType:        m.ProtocolType,
		Name:                m.Name,
		NameKey:             m.NameKey,
		DisplayName:         m.DisplayName,
		Description:         m.Description,
		Enabled:             m.Enabled,
		RoutingStrategy:     m.RoutingStrategy,
		RoutingStrategyArgs: m.RoutingStrategyArgs,
		ContextWindow:       m.ContextWindow,
		MaxOutputTokens:     m.MaxOutputTokens,
		SupportsImage:       m.SupportsImage,
		EffortLevels:        model.SplitEffortLevels(m.EffortLevels),
		CreatedAt:           m.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:           m.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func toServiceModelTargetResponse(t *model.AIModelTarget) serviceModelTargetResponse {
	return serviceModelTargetResponse{
		ID:              t.ID,
		ServiceModelID:  t.RouterID,
		ProviderModelID: t.UpstreamID,
		Scope:           t.Scope,
		ScopeID:         t.ScopeID,
		Priority:        t.Priority,
		Enabled:         t.Enabled,
		AutoCreated:     t.AutoCreated,
		CreatedAt:       t.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:       t.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// handleListServiceModels 实现 GET /admin/service-models。
func handleListServiceModels(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := store.ListServiceModels(r.Context())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out := make([]serviceModelResponse, 0, len(rows))
		for i := range rows {
			out = append(out, toServiceModelResponse(&rows[i]))
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"service_models": out}) // renamed:asserts-absence
	}
}

// handleGetServiceModel 实现 GET /admin/service-models/{id}。
func handleGetServiceModel(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		row, err := store.GetServiceModel(r.Context(), id)
		if err != nil {
			writeServiceModelError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, toServiceModelResponse(row))
	}
}

// handleCreateServiceModel 实现 POST /admin/service-models。
func handleCreateServiceModel(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req serviceModelCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		m := &model.AIModel{
			ModelType:           model.AIModelKindDown,
			Name:                strings.TrimSpace(req.Name),
			DisplayName:         strings.TrimSpace(req.DisplayName),
			Description:         strings.TrimSpace(req.Description),
			Enabled:             true,
			RoutingStrategy:     strings.TrimSpace(req.RoutingStrategy),
			RoutingStrategyArgs: req.RoutingStrategyArgs,
		}
		if req.Enabled != nil {
			m.Enabled = *req.Enabled
		}
		if req.ContextWindow != nil {
			m.ContextWindow = *req.ContextWindow
		}
		if req.MaxOutputTokens != nil {
			m.MaxOutputTokens = *req.MaxOutputTokens
		}
		if req.SupportsImage != nil {
			m.SupportsImage = *req.SupportsImage
		}
		if req.EffortLevels != nil {
			// 先校验原值再归一化：JoinEffortLevels 会静默丢弃未知等级，先校验才报得出来。
			if msg := model.ValidateEffortLevels(*req.EffortLevels); msg != "" {
				httpx.WriteError(w, http.StatusBadRequest, msg)
				return
			}
			m.EffortLevels = model.JoinEffortLevels(*req.EffortLevels)
		}
		if !validateServiceModelFields(w, r, m) {
			return
		}
		if err := store.CreateServiceModel(r.Context(), m); err != nil {
			writeServiceModelError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, toServiceModelResponse(m))
	}
}

// handleUpdateServiceModel 实现 PUT /admin/service-models/{id}。
func handleUpdateServiceModel(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		var req serviceModelUpdateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 先读出既有行：策略校验需要知道最终生效的策略名与配置。
		current, err := store.GetServiceModel(r.Context(), id)
		if err != nil {
			writeServiceModelError(w, err)
			return
		}
		merged := *current
		fields := map[string]any{}
		if req.Name != nil {
			merged.Name = strings.TrimSpace(*req.Name)
			fields["name"] = merged.Name
		}
		if req.DisplayName != nil {
			merged.DisplayName = strings.TrimSpace(*req.DisplayName)
			fields["display_name"] = merged.DisplayName
		}
		if req.Description != nil {
			merged.Description = strings.TrimSpace(*req.Description)
			fields["description"] = merged.Description
		}
		if req.Enabled != nil {
			merged.Enabled = *req.Enabled
			fields["enabled"] = merged.Enabled
		}
		if req.RoutingStrategy != nil {
			merged.RoutingStrategy = strings.TrimSpace(*req.RoutingStrategy)
			fields["routing_strategy"] = merged.RoutingStrategy
		}
		if req.RoutingStrategyArgs != nil {
			merged.RoutingStrategyArgs = *req.RoutingStrategyArgs
			fields["routing_strategy_args"] = merged.RoutingStrategyArgs
		}
		if req.ContextWindow != nil {
			merged.ContextWindow = *req.ContextWindow
			fields["context_window"] = merged.ContextWindow
		}
		if req.MaxOutputTokens != nil {
			merged.MaxOutputTokens = *req.MaxOutputTokens
			fields["max_output_tokens"] = merged.MaxOutputTokens
		}
		if req.SupportsImage != nil {
			merged.SupportsImage = *req.SupportsImage
			fields["supports_image"] = merged.SupportsImage
		}
		if req.EffortLevels != nil {
			if msg := model.ValidateEffortLevels(*req.EffortLevels); msg != "" {
				httpx.WriteError(w, http.StatusBadRequest, msg)
				return
			}
			merged.EffortLevels = model.JoinEffortLevels(*req.EffortLevels)
			fields["effort_levels"] = merged.EffortLevels
		}
		if !validateServiceModelFields(w, r, &merged) {
			return
		}
		// 策略可能规范化了配置：任何更新都把校验后的配置写回（幂等）。
		if len(fields) > 0 {
			fields["routing_strategy_args"] = merged.RoutingStrategyArgs
		}
		updated, err := store.UpdateServiceModel(r.Context(), id, fields)
		if err != nil {
			writeServiceModelError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, toServiceModelResponse(updated))
	}
}

// handleDeleteServiceModel 实现 DELETE /admin/service-models/{id}：
// 同事务级联清理关联边、密钥绑定与 scope=model 的护栏绑定（见 model.DeleteServiceModel）。
//
// 该删除会改到 guardrail_bindings，因此与其它护栏写路径一样必须同步 Reload 引擎快照
// （设计 §6.4）——否则本实例的旧快照里仍留着已删下游名的绑定。
func handleDeleteServiceModel(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		if err := store.DeleteServiceModel(r.Context(), id); err != nil {
			writeServiceModelError(w, err)
			return
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleListRouterStrategies 实现 GET /admin/service-models/strategies：
// 返回可用策略及其配置字段，供前端渲染表单。
func handleListRouterStrategies() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if routerStrategies == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "routing strategies are not available")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"strategies": routerStrategies.List()})
	}
}

// handlePreviewServiceModel 实现 POST /admin/service-models/{id}/preview：
// 对一个真实密钥与一段请求体跑一次策略判断，不发出转发请求。
func handlePreviewServiceModel(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if routerPreviewer == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "service model preview is not available")
			return
		}
		id, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		if _, err := store.GetServiceModel(r.Context(), id); err != nil {
			writeServiceModelError(w, err)
			return
		}
		var req struct {
			APIKeyID uint           `json:"api_key_id"`
			Request  map[string]any `json:"request"`
		}
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.APIKeyID == 0 {
			httpx.WriteError(w, http.StatusBadRequest, "api_key_id is required")
			return
		}
		if req.Request == nil {
			req.Request = map[string]any{}
		}
		result, err := routerPreviewer.Preview(r.Context(), id, req.APIKeyID, req.Request)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		httpx.WriteJSON(w, http.StatusOK, result)
	}
}

// handleListServiceModelTargets 实现 GET /admin/service-models/{id}/targets。
func handleListServiceModelTargets(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		if _, err := store.GetServiceModel(r.Context(), id); err != nil {
			writeServiceModelError(w, err)
			return
		}
		rows, err := store.ListAIModelTargets(r.Context(), id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out := make([]serviceModelTargetResponse, 0, len(rows))
		for i := range rows {
			out = append(out, toServiceModelTargetResponse(&rows[i]))
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"targets": out})
	}
}

// handleCreateServiceModelTarget 实现 POST /admin/service-models/{id}/targets。
func handleCreateServiceModelTarget(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serviceModelID, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		if _, err := store.GetServiceModel(r.Context(), serviceModelID); err != nil {
			writeServiceModelError(w, err)
			return
		}
		var req serviceModelTargetCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.ProviderModelID == 0 {
			httpx.WriteError(w, http.StatusBadRequest, "provider_model_id is required")
			return
		}
		if _, err := store.GetAIModelByID(r.Context(), req.ProviderModelID); err != nil {
			if model.IsNotFound(err) {
				httpx.WriteError(w, http.StatusBadRequest,
					fmt.Sprintf("upstream model %d not found", req.ProviderModelID))
				return
			}
			writeInternalError(w, err)
			return
		}
		// 作用域规范化（global 清空 scope_id，其余要求 > 0）在写库前先做一次，
		// 让非法作用域得到 400 而不是 500。
		if _, _, err := model.NormalizeRouterScope(req.Scope, req.ScopeID); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		target := &model.AIModelTarget{
			RouterID:   serviceModelID,
			UpstreamID: req.ProviderModelID,
			Scope:      req.Scope,
			ScopeID:    req.ScopeID,
			Priority:   req.Priority,
			Enabled:    true,
		}
		if req.Enabled != nil {
			target.Enabled = *req.Enabled
		}
		if err := store.CreateAIModelTarget(r.Context(), target); err != nil {
			writeServiceModelTargetError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, toServiceModelTargetResponse(target))
	}
}

// handleUpdateServiceModelTarget 实现 PUT /admin/service-models/{id}/targets/{targetID}。
func handleUpdateServiceModelTarget(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serviceModelID, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		targetID, ok := httpx.ParseUintID(r, "target_id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid target id")
			return
		}
		var req serviceModelTargetUpdateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		current, err := store.GetAIModelTarget(r.Context(), targetID)
		if err != nil {
			writeServiceModelTargetError(w, err)
			return
		}
		// 边只在其所属下游名的作用域内可写：避免跨下游名改边。
		if current.RouterID != serviceModelID {
			httpx.WriteError(w, http.StatusNotFound, "target not found")
			return
		}
		fields := map[string]any{}
		if req.ProviderModelID != nil {
			if *req.ProviderModelID == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "provider_model_id must be > 0")
				return
			}
			if _, err := store.GetAIModelByID(r.Context(), *req.ProviderModelID); err != nil {
				if model.IsNotFound(err) {
					httpx.WriteError(w, http.StatusBadRequest,
						fmt.Sprintf("upstream model %d not found", *req.ProviderModelID))
					return
				}
				writeInternalError(w, err)
				return
			}
			fields["upstream_id"] = *req.ProviderModelID
		}
		if req.Scope != nil || req.ScopeID != nil {
			// 与创建路径同一口径：先规范化，非法作用域当场 400。
			// 只在 model 层报错会让 writeServiceModelTargetError 落到 default → 500。
			scope, scopeID := current.Scope, current.ScopeID
			if req.Scope != nil {
				scope = *req.Scope
			}
			if req.ScopeID != nil {
				scopeID = *req.ScopeID
			}
			normalizedScope, normalizedID, err := model.NormalizeRouterScope(scope, scopeID)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			fields["scope"] = normalizedScope
			fields["scope_id"] = normalizedID
		}
		if req.Priority != nil {
			fields["priority"] = *req.Priority
		}
		if req.Enabled != nil {
			fields["enabled"] = *req.Enabled
		}
		updated, err := store.UpdateAIModelTarget(r.Context(), targetID, fields)
		if err != nil {
			writeServiceModelTargetError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, toServiceModelTargetResponse(updated))
	}
}

// handleDeleteServiceModelTarget 实现 DELETE /admin/service-models/{id}/targets/{targetID}。
//
// 删边可能使自动下游模型候选边归零并被级联删除（连带 scope=model 护栏绑定），
// 必须同步 Reload 引擎快照（设计 §6.4）。
func handleDeleteServiceModelTarget(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serviceModelID, ok := parseServiceModelID(w, r)
		if !ok {
			return
		}
		targetID, ok := httpx.ParseUintID(r, "target_id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid target id")
			return
		}
		current, err := store.GetAIModelTarget(r.Context(), targetID)
		if err != nil {
			writeServiceModelTargetError(w, err)
			return
		}
		if current.RouterID != serviceModelID {
			httpx.WriteError(w, http.StatusNotFound, "target not found")
			return
		}
		if _, err := store.DeleteAIModelTarget(r.Context(), targetID); err != nil {
			writeServiceModelTargetError(w, err)
			return
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// validateServiceModelFields 做结构性校验并调用策略的语义校验；失败时已写出 400。
func validateServiceModelFields(w http.ResponseWriter, r *http.Request, m *model.AIModel) bool {
	if msg := applyServiceModelValidation(r.Context(), m); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, msg)
		return false
	}
	return true
}

// applyServiceModelValidation 校验下游模型字段并就地规范化策略配置（不写 HTTP 响应），
// 返回英文错误文案，空串表示通过。管理面端点与导入（POST /admin/import）共用本函数，
// 避免两条写路径的校验口径漂移。
func applyServiceModelValidation(ctx context.Context, m *model.AIModel) string {
	if strings.TrimSpace(m.Name) == "" {
		return "name is required"
	}
	if m.RoutingStrategy == "" {
		return "routing_strategy is required"
	}
	if m.ContextWindow < 0 {
		return "context_window must not be negative"
	}
	if m.MaxOutputTokens < 0 {
		return "max_output_tokens must not be negative"
	}
	if routerStrategies == nil {
		// 未装配策略能力（仅测试环境可能）：只校验 JSON 合法。
		if m.RoutingStrategyArgs != "" && !json.Valid([]byte(m.RoutingStrategyArgs)) {
			return "routing_strategy_args must be valid json"
		}
		return ""
	}
	normalized, err := routerStrategies.ValidateConfig(ctx, m.RoutingStrategy, m.RoutingStrategyArgs)
	if err != nil {
		// 未知策略与非法配置都是调用方的输入问题，一律 400；这里显式区分出
		// 共享哨兵 dto.ErrUnknownStrategy（经 ErrUnknownStrategy 别名），保证装配方
		// 换了包装方式也不会退化成 500。
		if errors.Is(err, ErrUnknownStrategy) {
			return ErrUnknownStrategy.Error() + ": " + m.RoutingStrategy
		}
		return err.Error()
	}
	m.RoutingStrategyArgs = string(normalized)
	return ""
}

// writeServiceModelError 把 model 层错误映射成 HTTP 响应。
func writeServiceModelError(w http.ResponseWriter, err error) {
	var refErr *model.ServiceModelTargetRefsError
	if errors.As(err, &refErr) {
		httpx.WriteError(w, http.StatusConflict,
			fmt.Sprintf("this service model is a target of %d service model(s); detach it before deleting", refErr.Count))
		return
	}
	switch {
	case errors.Is(err, model.ErrServiceModelNotFound), errors.Is(err, model.ErrNotDownstreamModel):
		httpx.WriteError(w, http.StatusNotFound, "service model not found")
	case errors.Is(err, model.ErrNameKeyTaken):
		httpx.WriteError(w, http.StatusConflict, "a service model with the same name already exists")
	case model.IsNotFound(err):
		httpx.WriteError(w, http.StatusNotFound, "service model not found")
	case model.IsValidationError(err):
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		writeInternalError(w, err)
	}
}

// writeServiceModelTargetError 把关联边的 model 层错误映射成 HTTP 响应。
//
// 四元组重复由唯一约束报出，按 409 处理：它是「资源已存在」而非参数非法，
// 前端据此提示「该上游在该作用域下已存在」。
func writeServiceModelTargetError(w http.ResponseWriter, err error) {
	switch {
	case model.IsDuplicated(err):
		httpx.WriteError(w, http.StatusConflict,
			"this upstream model is already a target in the same scope")
	case model.IsNotFound(err):
		httpx.WriteError(w, http.StatusNotFound, "target not found")
	case model.IsValidationError(err):
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		writeInternalError(w, err)
	}
}

// parseServiceModelID 解析路径里的下游模型 ID；非法时写出 400。
func parseServiceModelID(w http.ResponseWriter, r *http.Request) (uint, bool) {
	id, ok := httpx.ParseUintID(r, "id")
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "invalid service model id")
		return 0, false
	}
	return id, true
}
