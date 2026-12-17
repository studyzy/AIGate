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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"aigate/internal/dto"
	"aigate/internal/event"
	"aigate/internal/httpx"
	"aigate/internal/model"
)

// key.disabled 事件的原因取值。
const (
	keyDisabledReasonDisabled = "disabled"
	keyDisabledReasonDeleted  = "deleted"
)

// keyResponse 是密钥的对外表示：绝不含明文 token 与 token 哈希。
// Token 仅在创建/rotate 响应中填充一次（其余场景为空串，经 omitempty 省略）。
type keyResponse = dto.KeyResponse

// bindingRequest 是绑定关系请求体。
type bindingRequest = dto.BindingRequest

type keyCreateRequest struct {
	Name            string           `json:"name"`
	UserID          uint             `json:"user_id"`
	GroupID         uint             `json:"group_id"`
	MaxTokens       int              `json:"max_tokens"`
	RPMLimit        int              `json:"rpm_limit"`         // 0 = 不限
	TPMLimit        int              `json:"tpm_limit"`         // 0 = 不限
	ModelRPMLimit   map[string]int   `json:"model_rpm_limit"`   // 下游名 → 上限；可空/缺省
	ModelTPMLimit   map[string]int   `json:"model_tpm_limit"`   // 下游名 → 上限；可空/缺省
	TokenQuotaRules *string          `json:"token_quota_rules"` // 可选：密钥级周期配额（空串 = 不限制）
	ExpiresAt       *string          `json:"expires_at"`        // 可选，RFC3339；缺省/null = 永不过期
	Bindings        []bindingRequest `json:"bindings"`
}

// keyUpdateRequest 是局部更新请求：指针字段用于区分「未传」与「零值」；
// bindings、mcp_servers 为指针，非 nil 时整体替换（含空数组 → 清空）；
// model_rpm_limit / model_tpm_limit 非 nil 时按指标整体替换；
// expires_at 为 RawMessage：缺省 = 不变，显式 null = 清除。
type keyUpdateRequest struct {
	Name            *string                  `json:"name"`
	MaxTokens       *int                     `json:"max_tokens"`
	RPMLimit        *int                     `json:"rpm_limit"`
	TPMLimit        *int                     `json:"tpm_limit"`
	ModelRPMLimit   *map[string]int          `json:"model_rpm_limit"`
	ModelTPMLimit   *map[string]int          `json:"model_tpm_limit"`
	TokenQuotaRules *string                  `json:"token_quota_rules"`
	Enabled         *bool                    `json:"enabled"`
	ExpiresAt       json.RawMessage          `json:"expires_at"`
	Bindings        *[]bindingRequest        `json:"bindings"`
	MCPServers      *[]dto.KeyMCPServerGrant `json:"mcp_servers"`
}

func handleCreateKey(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req keyCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 所有校验/解析先完成，再执行任何写操作：非法限流配置不得留下孤儿密钥。
		if req.RPMLimit < 0 {
			httpx.WriteError(w, http.StatusBadRequest, "rpm_limit must not be negative")
			return
		}
		if req.TPMLimit < 0 {
			httpx.WriteError(w, http.StatusBadRequest, "tpm_limit must not be negative")
			return
		}
		rpm, msg, err := resolveModelRateLimitMaps(r.Context(), store, req.ModelRPMLimit, "model_rpm_limit")
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		tpm, msg, err := resolveModelRateLimitMaps(r.Context(), store, req.ModelTPMLimit, "model_tpm_limit")
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		rateLimitRows := mergeModelRateLimitRows(nil, rpm, tpm, true, true)
		expiresAt, err := parseCreateExpiresAt(req.ExpiresAt)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		rules := ""
		if req.TokenQuotaRules != nil {
			normalized, err := normalizeKeyRules(*req.TokenQuotaRules)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			rules = normalized
		}
		if _, err := store.GetUserByID(r.Context(), req.UserID); err != nil {
			if model.IsNotFound(err) {
				httpx.WriteError(w, http.StatusBadRequest, "user_id does not exist")
				return
			}
			writeInternalError(w, err)
			return
		}

		plain, hash, prefix, err := model.GenerateToken(model.TokenPrefixKey)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		key := &model.APIKey{
			Name:             req.Name,
			UserID:           req.UserID,
			GroupID:          req.GroupID,
			ProxyTokenHash:   hash,
			ProxyTokenPrefix: prefix,
			MaxTokens:        req.MaxTokens,
			RPMLimit:         req.RPMLimit,
			TPMLimit:         req.TPMLimit,
			TokenQuotaRules:  rules,
			Enabled:          true,
			ExpiresAt:        expiresAt,
		}
		// 绑定、限流行与密钥行在同一事务：绑定非法（未知/重复/0 与正 ID 混用）不得留下孤儿密钥。
		if err := store.CreateAPIKeyWithServiceModelsAndRateLimits(
			r.Context(), key, dto.ToServiceModelIDs(req.Bindings), rateLimitRows,
		); err != nil {
			writeMutationError(w, err)
			return
		}
		resp, err := dto.BuildKeyResponse(r.Context(), store, key)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		resp.Token = plain
		httpx.WriteJSON(w, http.StatusCreated, resp)
	}
}

func handleListKeys(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		keys, err := store.ListAPIKeys(r.Context())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out, err := dto.ListKeyResponses(r.Context(), store, keys)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"keys": out})
	}
}

func handleGetKey(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid key id")
			return
		}
		key, err := store.GetAPIKeyByID(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "key")
			return
		}
		resp, err := dto.BuildKeyResponse(r.Context(), store, key)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, resp)
	}
}

func handleUpdateKey(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid key id")
			return
		}
		before, err := store.GetAPIKeyByID(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "key")
			return
		}
		var req keyUpdateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 所有校验/解析先完成，再执行任何写操作：参数错误返回时不得留下半更新。
		fields := make(map[string]any)
		if req.Name != nil {
			fields["name"] = *req.Name
		}
		if req.MaxTokens != nil {
			fields["max_tokens"] = *req.MaxTokens
		}
		if req.RPMLimit != nil {
			if *req.RPMLimit < 0 {
				httpx.WriteError(w, http.StatusBadRequest, "rpm_limit must not be negative")
				return
			}
			fields["rpm_limit"] = *req.RPMLimit
		}
		if req.TPMLimit != nil {
			if *req.TPMLimit < 0 {
				httpx.WriteError(w, http.StatusBadRequest, "tpm_limit must not be negative")
				return
			}
			fields["tpm_limit"] = *req.TPMLimit
		}
		if req.TokenQuotaRules != nil {
			normalized, err := normalizeKeyRules(*req.TokenQuotaRules)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			fields["token_quota_rules"] = normalized
		}
		if req.Enabled != nil {
			fields["enabled"] = *req.Enabled
		}
		if len(req.ExpiresAt) > 0 {
			val, clear, err := parseUpdateExpiresAt(req.ExpiresAt)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			if clear {
				fields["expires_at"] = nil
			} else {
				fields["expires_at"] = val
			}
			// 有效期变更 → 过期观测随生命周期重置（续期后再次过期会重新发出事件）。
			fields["expired_at"] = nil
		}
		var grants []model.APIKeyMCPServer
		if req.MCPServers != nil {
			var err error
			grants, err = dto.ToKeyMCPServers(*req.MCPServers)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			known, err := keyMCPServersExist(r.Context(), store, grants)
			if err != nil {
				writeInternalError(w, err)
				return
			}
			if !known {
				httpx.WriteError(w, http.StatusBadRequest, "mcp server not found")
				return
			}
		}
		// 按模型限流：按指标整体替换，先在内存算出最终行集（校验失败不发生任何写）。
		var rateLimitRows []model.APIKeyModelRateLimit
		rateLimitsProvided := req.ModelRPMLimit != nil || req.ModelTPMLimit != nil
		if rateLimitsProvided {
			existing, err := store.ListAPIKeyModelRateLimits(r.Context(), id)
			if err != nil {
				writeInternalError(w, err)
				return
			}
			var rpm, tpm map[uint]int
			if req.ModelRPMLimit != nil {
				resolved, msg, err := resolveModelRateLimitMaps(
					r.Context(), store, *req.ModelRPMLimit, "model_rpm_limit",
				)
				if err != nil {
					writeInternalError(w, err)
					return
				}
				if msg != "" {
					httpx.WriteError(w, http.StatusBadRequest, msg)
					return
				}
				rpm = resolved
			}
			if req.ModelTPMLimit != nil {
				resolved, msg, err := resolveModelRateLimitMaps(
					r.Context(), store, *req.ModelTPMLimit, "model_tpm_limit",
				)
				if err != nil {
					writeInternalError(w, err)
					return
				}
				if msg != "" {
					httpx.WriteError(w, http.StatusBadRequest, msg)
					return
				}
				tpm = resolved
			}
			rateLimitRows = mergeModelRateLimitRows(
				existing, rpm, tpm, req.ModelRPMLimit != nil, req.ModelTPMLimit != nil,
			)
		}
		// 绑定、MCP 授权与限流行各自单事务，最后更新标量字段。
		if req.Bindings != nil {
			if err := store.ReplaceKeyServiceModels(
				r.Context(), id, dto.ToServiceModelIDs(*req.Bindings),
			); err != nil {
				writeMutationError(w, err)
				return
			}
		}
		if req.MCPServers != nil {
			if err := store.ReplaceKeyMCPServers(r.Context(), id, grants); err != nil {
				writeMutationError(w, err)
				return
			}
		}
		if rateLimitsProvided {
			if err := store.ReplaceAPIKeyModelRateLimits(r.Context(), id, rateLimitRows); err != nil {
				writeMutationError(w, err)
				return
			}
		}
		key, err := store.UpdateAPIKey(r.Context(), id, fields)
		if err != nil {
			writeLookupError(w, err, "key")
			return
		}
		resp, err := dto.BuildKeyResponse(r.Context(), store, key)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, resp)
		// 仅在「启用 → 禁用」的真实跃迁上发出事件（已是禁用态不重复发）。
		if before.Enabled && !key.Enabled {
			emitKeyDisabled(key, keyDisabledReasonDisabled)
		}
	}
}

func handleDeleteKey(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid key id")
			return
		}
		key, err := store.GetAPIKeyByID(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "key")
			return
		}
		if err := store.DeleteAPIKey(r.Context(), id); err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		emitKeyDisabled(key, keyDisabledReasonDeleted)
	}
}

func handleRotateKey(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid key id")
			return
		}
		key, err := store.GetAPIKeyByID(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "key")
			return
		}
		plain, displayPrefix, err := store.RotateAPIKey(r.Context(), id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		key.ProxyTokenPrefix = displayPrefix
		resp, err := dto.BuildKeyResponse(r.Context(), store, key)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		resp.Token = plain
		httpx.WriteJSON(w, http.StatusOK, resp)
	}
}

// emitKeyDisabled 发出 key.disabled 事件（reason 为 disabled/deleted）。
// 埋点只调 event.Emit，未装配投递器时为 no-op，不影响管理面响应。
func emitKeyDisabled(k *model.APIKey, reason string) {
	event.Emit(event.TypeKeyDisabled, map[string]any{
		"key_id":  k.ID,
		"name":    k.Name,
		"user_id": k.UserID,
		"reason":  reason,
	})
}

// parseCreateExpiresAt 解析创建请求的 expires_at（可选，RFC3339；空串视为未设置）。
func parseCreateExpiresAt(raw *string) (*time.Time, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(*raw))
	if err != nil {
		return nil, fmt.Errorf("expires_at must be an RFC3339 timestamp")
	}
	utc := t.UTC()
	return &utc, nil
}

// parseUpdateExpiresAt 解析更新请求的 expires_at：显式 null = 清除；RFC3339 = 设置；其余非法。
func parseUpdateExpiresAt(raw json.RawMessage) (val *time.Time, clear bool, err error) {
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, true, nil
	}
	var s string
	if e := json.Unmarshal(raw, &s); e != nil {
		return nil, false, fmt.Errorf("expires_at must be an RFC3339 timestamp or null")
	}
	t, e := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if e != nil {
		return nil, false, fmt.Errorf("expires_at must be an RFC3339 timestamp or null")
	}
	utc := t.UTC()
	return &utc, false, nil
}

// keyMCPServersExist 校验授权引用的服务器都存在，避免写入幽灵授权行。
func keyMCPServersExist(ctx context.Context, store *model.Store, grants []model.APIKeyMCPServer) (bool, error) {
	if len(grants) == 0 {
		return true, nil
	}
	rows, err := store.ListMCPServers(ctx, false)
	if err != nil {
		return false, err
	}
	known := make(map[uint]struct{}, len(rows))
	for i := range rows {
		known[rows[i].ID] = struct{}{}
	}
	for i := range grants {
		if _, ok := known[grants[i].MCPServerID]; !ok {
			return false, nil
		}
	}
	return true, nil
}

// normalizeKeyRules 规范化密钥级配额文本：
//   - 空串（或仅空白）= 清除/未配置，原样返回空串（检查时不限制）；
//   - 其余非空值必须是合法 JSON 数组，并经配额规则校验与规范化后返回。
func normalizeKeyRules(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return normalizeRulesJSON("token_quota_rules", raw)
}

// resolveModelRateLimitMaps 把「下游名 → 上限」解析成「service_model_id → 上限」：
// 返回英文错误文案（空串 = 通过）与存储故障错误；下游名按归一化口径匹配，与数据面一致。
// 只有真正查不到的下游名才是 400，其余存储故障由调用方按 500 处理。
func resolveModelRateLimitMaps(
	ctx context.Context,
	store *model.Store,
	in map[string]int,
	field string,
) (map[uint]int, string, error) {
	out := make(map[uint]int, len(in))
	for name, limit := range in {
		if strings.TrimSpace(name) == "" {
			return nil, field + " key must not be empty", nil
		}
		if limit < 0 {
			return nil, field + " must not be negative", nil
		}
		svc, err := store.GetServiceModelByNameKey(ctx, model.NormalizeServiceModelName(name))
		if err != nil {
			if model.IsNotFound(err) {
				return nil, fmt.Sprintf("unknown service model %q", name), nil
			}
			return nil, "", fmt.Errorf("resolve service model name %q: %w", name, err)
		}
		out[svc.ID] = limit
	}
	return out, "", nil
}

// mergeModelRateLimitRows 按指标整体替换：对既有行与两张解析后映射的 ID 并集，
// 已提供的一侧整体替换（未列出的模型清 0），未提供的一侧保持既有值；
// 两个指标都为 0 的模型不落行（等同删除）。
func mergeModelRateLimitRows(
	existing []model.APIKeyModelRateLimit,
	rpm, tpm map[uint]int,
	rpmProvided, tpmProvided bool,
) []model.APIKeyModelRateLimit {
	before := make(map[uint][2]int, len(existing))
	ids := make(map[uint]struct{}, len(existing)+len(rpm)+len(tpm))
	for _, row := range existing {
		before[row.ServiceModelID] = [2]int{row.RPMLimit, row.TPMLimit}
		ids[row.ServiceModelID] = struct{}{}
	}
	for id := range rpm {
		ids[id] = struct{}{}
	}
	for id := range tpm {
		ids[id] = struct{}{}
	}
	out := make([]model.APIKeyModelRateLimit, 0, len(ids))
	for id := range ids {
		values := before[id]
		row := model.APIKeyModelRateLimit{ServiceModelID: id, RPMLimit: values[0], TPMLimit: values[1]}
		if rpmProvided {
			row.RPMLimit = rpm[id]
		}
		if tpmProvided {
			row.TPMLimit = tpm[id]
		}
		if row.RPMLimit == 0 && row.TPMLimit == 0 {
			continue
		}
		out = append(out, row)
	}
	return out
}
