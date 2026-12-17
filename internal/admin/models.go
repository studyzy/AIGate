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

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"aigate/internal/billing"
	"aigate/internal/httpx"
	"aigate/internal/model"
)

// modelResponse 是模型的对外表示：绝不包含 api_key。
type modelResponse struct {
	ID uint `json:"id"`
	// Kind 是资源种类（up / down），所有模型响应共用 kindOf；协议值输出在 protocol_type。
	Kind              string            `json:"kind"`
	Provider          string            `json:"provider"`
	ModelID           string            `json:"model_id"`
	ModelName         string            `json:"model_name"`
	URL               string            `json:"url"`
	CredentialID      uint              `json:"credential_id"`
	ProtocolType      string            `json:"protocol_type"`
	BillingMode       string            `json:"billing_mode"`
	CustomHTTPHeaders map[string]string `json:"custom_http_headers"`
	QuotaDay          int               `json:"quota_day"`
	// RPMLimit / TPMLimit 上游模型每分钟请求数 / token 上限（0 = 不限）。
	RPMLimit int  `json:"rpm_limit"`
	TPMLimit int  `json:"tpm_limit"`
	Enabled  bool `json:"enabled"`
	// Currency 模型计价币种（ISO 4217）；空串表示未配置，不参与金额记账。
	Currency string `json:"currency"`
	// EnablePeakPricing 是否启用峰谷定价（时段配置在价目快照里）。
	EnablePeakPricing bool `json:"enable_peak_pricing"`
	// UseUpstreamCost 是否优先采信上游自报的 usage.cost。
	UseUpstreamCost bool `json:"use_upstream_cost"`
	// ContextWindow 上下文窗口 token 数；0 表示未配置（仅展示）。
	ContextWindow int `json:"context_window"`
	// MaxOutputTokens 模型级输出上限；0 表示未配置。
	MaxOutputTokens int `json:"max_output_tokens"`
	// SupportsImage 是否支持图片输入（能力声明，当前不拦截）。
	SupportsImage bool `json:"supports_image"`
	// EffortLevels 支持的 reasoning_effort 等级（升序）；未配置时为空数组。
	EffortLevels []string `json:"effort_levels"`
	// CompatOptions 模型级兼容选项（见 internal/model/compat.go）；未配置时为空对象。
	CompatOptions model.CompatOptions `json:"compat_options"`
	// CurrentPrice 当前生效的价目快照；无价目时为 null。
	CurrentPrice *priceResponse `json:"current_price"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

// modelCreateRequest 是创建请求；quota_day / enabled 缺省时分别取 -1 / true。
//
// 已退役的 BYOK 字段（按上游自备密钥开关与模型自带密钥）不再出现在契约里：
// 上游密钥只经 credential_id 实时解析，模型行不再保存任何密钥。
// use_upstream_cost 缺省为 true（与列默认值一致），enable_peak_pricing 缺省为 false。
type modelCreateRequest struct {
	Provider          string           `json:"provider"`
	ModelID           string           `json:"model_id"`
	ModelName         string           `json:"model_name"`
	URL               string           `json:"url"`
	CredentialID      *uint            `json:"credential_id"`
	ModelType         string           `json:"model_type"`
	BillingMode       string           `json:"billing_mode"`
	CustomHTTPHeaders *json.RawMessage `json:"custom_http_headers"`
	QuotaDay          *int             `json:"quota_day"`
	RPMLimit          *int             `json:"rpm_limit"`
	TPMLimit          *int             `json:"tpm_limit"`
	Enabled           *bool            `json:"enabled"`
	Currency          string           `json:"currency"`
	EnablePeakPricing *bool            `json:"enable_peak_pricing"`
	UseUpstreamCost   *bool            `json:"use_upstream_cost"`
	ContextWindow     *int             `json:"context_window"`
	MaxOutputTokens   *int             `json:"max_output_tokens"`
	SupportsImage     *bool            `json:"supports_image"`
	EffortLevels      *[]string        `json:"effort_levels"`
	CompatOptions     *json.RawMessage `json:"compat_options"`
}

// modelUpdateRequest 是局部更新请求：指针字段用于区分「未传」与「零值」。
type modelUpdateRequest struct {
	Provider          *string          `json:"provider"`
	ModelID           *string          `json:"model_id"`
	ModelName         *string          `json:"model_name"`
	URL               *string          `json:"url"`
	CredentialID      *uint            `json:"credential_id"`
	ModelType         *string          `json:"model_type"`
	BillingMode       *string          `json:"billing_mode"`
	CustomHTTPHeaders *json.RawMessage `json:"custom_http_headers"`
	QuotaDay          *int             `json:"quota_day"`
	RPMLimit          *int             `json:"rpm_limit"`
	TPMLimit          *int             `json:"tpm_limit"`
	Enabled           *bool            `json:"enabled"`
	Currency          *string          `json:"currency"`
	EnablePeakPricing *bool            `json:"enable_peak_pricing"`
	UseUpstreamCost   *bool            `json:"use_upstream_cost"`
	ContextWindow     *int             `json:"context_window"`
	MaxOutputTokens   *int             `json:"max_output_tokens"`
	SupportsImage     *bool            `json:"supports_image"`
	EffortLevels      *[]string        `json:"effort_levels"`
	CompatOptions     *json.RawMessage `json:"compat_options"`
}

// buildModelFromCreateRequest 校验并构造创建用的模型基础字段（不含 credential_id）。
// 返回 (模型基础行, 零值补丁, 错误消息)；错误消息非空时为 400。
func buildModelFromCreateRequest(req *modelCreateRequest) (*model.AIModel, map[string]any, string) {
	if msg := validateModelCreate(req); msg != "" {
		return nil, nil, msg
	}
	headers, _, err := resolveCustomHeaders(req.CustomHTTPHeaders)
	if err != nil {
		return nil, nil, err.Error()
	}
	compat, _, err := resolveCompatOptions(req.CompatOptions)
	if err != nil {
		return nil, nil, err.Error()
	}
	currency, ok := normalizeCurrency(req.Currency)
	if !ok {
		return nil, nil, "currency must be a 3-letter ISO 4217 code"
	}
	billingMode, msg := resolveBillingMode(req.ModelType, req.BillingMode)
	if msg != "" {
		return nil, nil, msg
	}
	m := &model.AIModel{
		Provider: req.Provider, ModelID: req.ModelID, ModelName: req.ModelName,
		URL: req.URL, ProtocolType: req.ModelType, BillingMode: billingMode,
		CustomHTTPHeaders: headers, CompatOptions: compat,
		QuotaDay: -1, Enabled: true, Currency: currency,
		RPMLimit:          0,
		TPMLimit:          0,
		UseUpstreamCost:   req.UseUpstreamCost == nil || *req.UseUpstreamCost,
		EnablePeakPricing: req.EnablePeakPricing != nil && *req.EnablePeakPricing,
	}
	if req.QuotaDay != nil {
		m.QuotaDay = *req.QuotaDay
	}
	if req.RPMLimit != nil {
		m.RPMLimit = *req.RPMLimit
	}
	if req.TPMLimit != nil {
		m.TPMLimit = *req.TPMLimit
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
		m.EffortLevels = model.JoinEffortLevels(*req.EffortLevels)
	}
	return m, modelZeroValuePatch(*req), ""
}

// handleCreateModel 创建模型；成功后失效该模型的计价缓存（币种/开关即刻对数据面生效）。
func handleCreateModel(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req modelCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		m, patch, msg := buildModelFromCreateRequest(&req)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		if req.CredentialID != nil && *req.CredentialID > 0 {
			ok, err := credentialExists(r.Context(), store, *req.CredentialID)
			if err != nil {
				writeInternalError(w, err)
				return
			}
			if !ok {
				httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf("credential %d not found", *req.CredentialID))
				return
			}
		}
		if req.CredentialID != nil {
			m.CredentialID = *req.CredentialID
		}
		// 单事务内创建上游行、补写零值并 ensure 自动路由实例（带 default 标签的零值字段在
		// INSERT 时会被 GORM 跳过，enabled=false / quota_day=0 / use_upstream_cost=false 需定向更新）。
		if err := store.CreateProviderModelWithAutoServiceModel(r.Context(), m, patch); err != nil {
			writeInternalError(w, err)
			return
		}
		// 新模型的计价配置即刻对数据面生效（没有自动失效钩子）。
		invalidateModel(src, m.ID)
		httpx.WriteJSON(w, http.StatusCreated, toModelResponse(m))
	}
}

func handleListModels(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := store.ListProviderModels(r.Context())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out, err := toModelResponsesWithPrice(r, store, list)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"models": out})
	}
}

func handleGetModel(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		m, err := store.GetProviderModel(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "model")
			return
		}
		resp, err := toModelResponseWithPrice(r, store, m)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, resp)
	}
}

// handleUpdateModel 局部更新模型；改动计价相关字段（currency / 两个开关）后失效该模型的计价缓存。
func handleUpdateModel(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		var req modelUpdateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		before, err := store.GetProviderModel(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "model")
			return
		}
		if msg := validateModelUpdate(&req); msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		// 跨族变更（chat ↔ 决策）且模型仍被手工候选边引用时拒绝：改动会让该下游名在
		// 数据面立刻因「候选协议不符」而失败。自动候选边（auto_created=true）不阻塞：
		// 自动边由自动维护流程产生、会随模型族变更被入口过滤，不代表管理员的手工意图。
		//
		// 判据用 CountManualProviderModelTargets（手工关联边）而不是密钥绑定数：密钥只绑定下游名，
		// 从不直接引用上游，`/admin/keys` 的写路径根本不产生可计数的上游绑定行——
		// 按密钥绑定数判断会让这道防御在生产上永远为 0（看起来有校验，实际不生效）。
		if req.ModelType != nil && modelTypeFamily(*req.ModelType) != modelTypeFamily(before.ProtocolType) {
			targets, err := store.CountManualProviderModelTargets(r.Context(), id)
			if err != nil {
				writeInternalError(w, err)
				return
			}
			if targets > 0 {
				httpx.WriteError(w, http.StatusBadRequest,
					fmt.Sprintf("upstream model is a target of %d service model(s); detach it before changing model_type family",
						targets))
				return
			}
		}

		fields, msg := modelUpdateFields(&req)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		if req.CredentialID != nil && *req.CredentialID > 0 {
			ok, err := credentialExists(r.Context(), store, *req.CredentialID)
			if err != nil {
				writeInternalError(w, err)
				return
			}
			if !ok {
				httpx.WriteError(
					w,
					http.StatusBadRequest,
					fmt.Sprintf("credential %d not found", *req.CredentialID),
				)
				return
			}
		}
		headers, present, err := resolveCustomHeaders(req.CustomHTTPHeaders)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if present {
			fields["custom_http_headers"] = headers
		}
		compat, present, err := resolveCompatOptions(req.CompatOptions)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if present {
			fields["compat_options"] = compat
		}

		m, err := store.UpdateProviderModel(r.Context(), id, fields)
		if err != nil {
			writeLookupError(w, err, "model")
			return
		}
		// 任何字段变更都失效该模型的计价缓存（幂等：未改计价字段时只是多读一次库）。
		invalidateModel(src, id)
		resp, err := toModelResponseWithPrice(r, store, m)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, resp)
	}
}

func handleDeleteModel(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		if _, err := store.GetProviderModel(r.Context(), id); err != nil {
			writeLookupError(w, err, "model")
			return
		}
		if err := store.DeleteProviderModel(r.Context(), id); err != nil {
			// 自动候选边由 store 在同一事务内清理；仍被手工边引用时拒绝删除。
			var refErr *model.ProviderModelTargetRefsError
			if errors.As(err, &refErr) {
				httpx.WriteError(w, http.StatusConflict,
					fmt.Sprintf("upstream model is referenced by %d service model target(s); detach them before deleting", refErr.Count))
				return
			}
			writeInternalError(w, err)
			return
		}
		// 价目快照随模型同事务删除，计价缓存没有自动失效钩子。
		invalidateModel(src, id)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// kindOf 返回 ai_model 行的 kind 字符串：up 或 down（模型响应与 target 响应共用）。
func kindOf(m model.AIModel) string {
	if m.IsDown() {
		return string(model.AIModelKindDown)
	}
	return string(model.AIModelKindUp)
}

// toModelResponse 将模型实体转为对外表示（丢弃 api_key）。
func toModelResponse(m *model.AIModel) modelResponse {
	return modelResponse{
		ID:                m.ID,
		Kind:              kindOf(*m),
		Provider:          m.Provider,
		ModelID:           m.ModelID,
		ModelName:         m.ModelName,
		URL:               m.URL,
		CredentialID:      m.CredentialID,
		ProtocolType:      m.ProtocolType,
		BillingMode:       billingModeOrDefault(m.BillingMode),
		CustomHTTPHeaders: m.GetCustomHTTPHeaders(),
		QuotaDay:          m.QuotaDay,
		RPMLimit:          m.RPMLimit,
		TPMLimit:          m.TPMLimit,
		Enabled:           m.Enabled,
		Currency:          m.Currency,
		EnablePeakPricing: m.EnablePeakPricing,
		UseUpstreamCost:   m.UseUpstreamCost,
		ContextWindow:     m.ContextWindow,
		MaxOutputTokens:   m.MaxOutputTokens,
		SupportsImage:     m.SupportsImage,
		EffortLevels:      model.SplitEffortLevels(m.EffortLevels),
		CompatOptions:     m.GetCompatOptions(),
		CreatedAt:         m.CreatedAt,
		UpdatedAt:         m.UpdatedAt,
	}
}

// toModelResponseWithPrice 在模型对外表示上附带当前生效价目（无价目为 null）。
func toModelResponseWithPrice(r *http.Request, store *model.Store, m *model.AIModel) (modelResponse, error) {
	resp := toModelResponse(m)
	price, err := currentPrice(r, store, m.ID)
	if err != nil {
		return modelResponse{}, err
	}
	resp.CurrentPrice = price
	return resp, nil
}

// toModelResponsesWithPrice 批量补当前价目后转成对外表示（列表与组接口共用）。
func toModelResponsesWithPrice(r *http.Request, store *model.Store, rows []model.AIModel) ([]modelResponse, error) {
	ids := make([]uint, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	prices, err := store.ListProviderModelCurrentPrices(r.Context(), ids, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	out := make([]modelResponse, 0, len(rows))
	for i := range rows {
		resp := toModelResponse(&rows[i])
		if snap, ok := prices[rows[i].ID]; ok {
			pr := toPriceResponse(snap, 0)
			resp.CurrentPrice = &pr
		}
		out = append(out, resp)
	}
	return out, nil
}

// validateModelCreate 校验模型创建请求的纯字段约束，返回错误消息（空串表示通过）。
// 依赖存储的校验（凭据存在性等）留在 handler 内执行。
func validateModelCreate(req *modelCreateRequest) string {
	if strings.TrimSpace(req.ModelID) == "" {
		return "model_id is required"
	}
	if strings.TrimSpace(req.URL) == "" {
		return "url is required"
	}
	if !validModelType(req.ModelType) {
		return "model_type must be one of: " + modelTypeList()
	}
	if req.ContextWindow != nil && *req.ContextWindow < 0 {
		return "context_window must not be negative"
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens < 0 {
		return "max_output_tokens must not be negative"
	}
	if req.RPMLimit != nil && *req.RPMLimit < 0 {
		return "rpm_limit must not be negative"
	}
	if req.TPMLimit != nil && *req.TPMLimit < 0 {
		return "tpm_limit must not be negative"
	}
	if req.EffortLevels != nil {
		if msg := model.ValidateEffortLevels(*req.EffortLevels); msg != "" {
			return msg
		}
	}
	return ""
}

// validateModelUpdate 校验模型更新请求的纯字段约束，返回错误消息（空串表示通过）。
// 与既有状态相关的约束（跨族变更、凭据存在性）留在 handler 内执行。
func validateModelUpdate(req *modelUpdateRequest) string {
	if req.ContextWindow != nil && *req.ContextWindow < 0 {
		return "context_window must not be negative"
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens < 0 {
		return "max_output_tokens must not be negative"
	}
	if req.RPMLimit != nil && *req.RPMLimit < 0 {
		return "rpm_limit must not be negative"
	}
	if req.TPMLimit != nil && *req.TPMLimit < 0 {
		return "tpm_limit must not be negative"
	}
	if req.EffortLevels != nil {
		if msg := model.ValidateEffortLevels(*req.EffortLevels); msg != "" {
			return msg
		}
	}
	return ""
}

// modelUpdateFields 汇总局部更新的字段集；入场校验（空值、类型）失败时返回错误消息。
func modelUpdateFields(req *modelUpdateRequest) (map[string]any, string) {
	fields := make(map[string]any)
	if req.Provider != nil {
		fields["provider"] = *req.Provider
	}
	if req.ModelID != nil {
		if strings.TrimSpace(*req.ModelID) == "" {
			return nil, "model_id must not be empty"
		}
		fields["model_id"] = *req.ModelID
	}
	if req.ModelName != nil {
		fields["model_name"] = *req.ModelName
	}
	if req.URL != nil {
		if strings.TrimSpace(*req.URL) == "" {
			return nil, "url must not be empty"
		}
		fields["url"] = *req.URL
	}
	if req.ModelType != nil {
		if !validModelType(*req.ModelType) {
			return nil, "model_type must be one of: " + modelTypeList()
		}
		// 请求体 model_type 是协议值，落库列改名为 protocol_type（与 ai_model 列名一致）。
		fields["protocol_type"] = *req.ModelType
	}
	if req.BillingMode != nil {
		if !model.ValidBillingMode(*req.BillingMode) {
			return nil, "billing_mode must be per_token or input_only"
		}
		fields["billing_mode"] = *req.BillingMode
	}
	if req.CredentialID != nil {
		fields["credential_id"] = *req.CredentialID
	}
	if req.QuotaDay != nil {
		fields["quota_day"] = *req.QuotaDay
	}
	if req.RPMLimit != nil {
		fields["rpm_limit"] = *req.RPMLimit
	}
	if req.TPMLimit != nil {
		fields["tpm_limit"] = *req.TPMLimit
	}
	if req.Enabled != nil {
		fields["enabled"] = *req.Enabled
	}
	if req.Currency != nil {
		currency, ok := normalizeCurrency(*req.Currency)
		if !ok {
			return nil, "currency must be a 3-letter ISO 4217 code"
		}
		fields["currency"] = currency
	}
	if req.EnablePeakPricing != nil {
		fields["enable_peak_pricing"] = *req.EnablePeakPricing
	}
	if req.UseUpstreamCost != nil {
		fields["use_upstream_cost"] = *req.UseUpstreamCost
	}
	if req.ContextWindow != nil {
		fields["context_window"] = *req.ContextWindow
	}
	if req.MaxOutputTokens != nil {
		fields["max_output_tokens"] = *req.MaxOutputTokens
	}
	if req.SupportsImage != nil {
		fields["supports_image"] = *req.SupportsImage
	}
	if req.EffortLevels != nil {
		fields["effort_levels"] = model.JoinEffortLevels(*req.EffortLevels)
	}
	return fields, ""
}

// validModelType 校验模型接口类型取值。
func validModelType(t string) bool {
	switch t {
	case model.ModelTypeOpenAI, model.ModelTypeAnthropic, model.ModelTypeResponses,
		model.ModelTypeDecisions, model.ModelTypeSystemOne, model.ModelTypeGemini,
		model.ModelTypeEmbeddings:
		return true
	default:
		return false
	}
}

// modelTypeList 是 model_type 合法取值的文案（四处错误消息共用）。
func modelTypeList() string {
	return model.ModelTypeOpenAI + ", " + model.ModelTypeAnthropic + ", " + model.ModelTypeResponses +
		", " + model.ModelTypeDecisions + ", " + model.ModelTypeSystemOne + ", " + model.ModelTypeGemini +
		" or " + model.ModelTypeEmbeddings
}

// billingModeOrDefault 把空值按 per_token 回显（加列前的存量行没有该字段）。
func billingModeOrDefault(m string) string {
	if m == "" {
		return model.BillingModePerToken
	}
	return m
}

// IsDecisionModelType 报告 model_type 是否是决策协议；与 provider 侧白名单同口径，
// admin 包不 import provider，故在此重复一次（取值仍来自 internal/model）。
func IsDecisionModelType(t string) bool {
	return t == model.ModelTypeDecisions || t == model.ModelTypeSystemOne
}

// modelTypeFamily 返回 model_type 的协议族（chat / decision / embedding），与 provider.ProtocolFamily 同口径；
// admin 包不 import provider，故在此重复一次。跨族变更判定用它做比较。
func modelTypeFamily(t string) string {
	switch t {
	case model.ModelTypeDecisions, model.ModelTypeSystemOne:
		return "decision"
	case model.ModelTypeEmbeddings:
		return "embedding"
	default:
		return "chat"
	}
}

// resolveBillingMode 决定创建模型时的计费口径：
//   - 显式给出：必须是合法值；
//   - 未给出：决策模型默认 input_only（决策的输出通常免费），其余默认 per_token。
func resolveBillingMode(modelType, requested string) (string, string) {
	if requested == "" {
		if IsDecisionModelType(modelType) || modelType == model.ModelTypeEmbeddings {
			return model.BillingModeInputOnly, ""
		}
		return model.BillingModePerToken, ""
	}
	if !model.ValidBillingMode(requested) {
		return "", "billing_mode must be per_token or input_only"
	}
	return requested, ""
}

// modelZeroValuePatch 返回创建后需要补写的零值字段（见 handleCreateModel 中说明）。
func modelZeroValuePatch(req modelCreateRequest) map[string]any {
	patch := make(map[string]any)
	if req.Enabled != nil && !*req.Enabled {
		patch["enabled"] = false
	}
	if req.QuotaDay != nil && *req.QuotaDay == 0 {
		patch["quota_day"] = 0
	}
	// use_upstream_cost 列默认 true：显式传 false 时 Create 会跳过零值，需补写。
	if req.UseUpstreamCost != nil && !*req.UseUpstreamCost {
		patch["use_upstream_cost"] = false
	}
	return patch
}

// resolveCustomHeaders 归一化 custom_http_headers：
// 返回值 (存储用 JSON 字符串, 请求中是否出现, 错误)。未出现时返回 ("", false, nil)。
func resolveCustomHeaders(raw *json.RawMessage) (string, bool, error) {
	if raw == nil {
		return "", false, nil
	}
	if strings.TrimSpace(string(*raw)) == "null" {
		return "", true, nil
	}
	var headers map[string]string
	if err := json.Unmarshal(*raw, &headers); err != nil {
		return "", false, fmt.Errorf("custom_http_headers must be a JSON object of string values")
	}
	encoded, err := json.Marshal(headers)
	if err != nil {
		return "", false, fmt.Errorf("custom_http_headers cannot be encoded")
	}
	return string(encoded), true, nil
}

// resolveCompatOptions 严格解析 compat_options：
// 返回值 (存储用 JSON 字符串, 请求中是否出现, 错误)。null / {} 表示清空，落 "{}"。
func resolveCompatOptions(raw *json.RawMessage) (string, bool, error) {
	if raw == nil {
		return "{}", false, nil
	}
	opts, err := model.ParseCompatOptions(*raw)
	if err != nil {
		return "", false, err
	}
	encoded, err := model.EncodeCompatOptions(opts)
	if err != nil {
		return "", false, err
	}
	return encoded, true, nil
}

// writeLookupError 统一处理「查找/更新目标」错误：不存在或种类不符 → 404，其余 → 500。
// 种类不符按 404 处理：down 行不在 /admin/provider-models 视图里，与不存在等价。
func writeLookupError(w http.ResponseWriter, err error, name string) {
	if model.IsNotFound(err) || errors.Is(err, model.ErrNotUpstreamModel) {
		httpx.WriteError(w, http.StatusNotFound, name+" not found")
		return
	}
	writeInternalError(w, err)
}
