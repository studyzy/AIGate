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

// Package dto 存放管理面（admin）与用户面（userapi）共用的对外数据结构与组装逻辑，
// 保证两侧的 JSON 契约（密钥对象、绑定请求、MCP 授权）只有一个来源、不会漂移。
package dto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aigate/internal/model"
)

// KeyResponse 是密钥的对外表示：绝不含明文 token 与 token 哈希。
// Token 仅在创建/rotate 响应中填充一次（其余场景为空串，经 omitempty 省略）。
type KeyResponse struct {
	ID               uint   `json:"id"`
	Name             string `json:"name"`
	UserID           uint   `json:"user_id"`
	GroupID          uint   `json:"group_id"`
	ProxyTokenPrefix string `json:"proxy_token_prefix"`
	MaxTokens        int    `json:"max_tokens"`
	// RPMLimit / TPMLimit 密钥整体每分钟请求数 / token 上限（0 = 不限）。
	RPMLimit int `json:"rpm_limit"`
	TPMLimit int `json:"tpm_limit"`
	// ModelRPMLimit / ModelTPMLimit 按下游名给出上限：只含非零项，未配置为 {}。
	ModelRPMLimit map[string]int `json:"model_rpm_limit"`
	ModelTPMLimit map[string]int `json:"model_tpm_limit"`
	// TokenQuotaRules 密钥级周期配额（空串 = 未配置/不限制）；仅管理面可写，用户面只读。
	TokenQuotaRules string                          `json:"token_quota_rules"`
	Enabled         bool                            `json:"enabled"`
	ExpiresAt       *time.Time                      `json:"expires_at"` // 可选有效期（UTC）；null = 永不过期（仅管理面可写，用户面只读）
	ExpiredAt       *time.Time                      `json:"expired_at"` // 首次因过期被拒绝的观测时间；null = 未发生
	CreatedAt       time.Time                       `json:"created_at"`
	UpdatedAt       time.Time                       `json:"updated_at"`
	Bindings        []model.ServiceModelBindingInfo `json:"bindings"`
	MCPServers      []KeyMCPServerGrant             `json:"mcp_servers"`
	Token           string                          `json:"token,omitempty"`
}

// KeyMCPServerGrant 是密钥级 MCP 服务器授权的对外表示，也用作请求项：
// Name/Prefix 由服务器配置补出（只读），请求侧只认 ServerID 与 AllowedTools。
// AllowedTools 为空数组表示该服务器的全部工具（仍受服务器级白/黑名单约束）。
type KeyMCPServerGrant struct {
	ServerID     uint     `json:"server_id"`
	Name         string   `json:"name"`
	Prefix       string   `json:"prefix"`
	AllowedTools []string `json:"allowed_tools"`
}

// BindingRequest 是密钥绑定请求体的一项：只表达「该密钥可见哪个下游模型」。
//
// 下游模型（ai_model 的 down 行）是稳定的对外名；具体路由到哪个上游由该下游名的
// 关联边与策略决定，与密钥绑定无关。因此这里没有 role/sort_order/api_key。
type BindingRequest struct {
	ServiceModelID uint `json:"service_model_id"`
}

// NewKeyResponse 由实体与绑定/授权/限流视图组装响应（列表路径批量取回视图后复用）；
// 绑定与授权为空时返回空数组、按模型限流映射为空时返回空对象（都不是 null）。
func NewKeyResponse(
	k *model.APIKey,
	bindings []model.ServiceModelBindingInfo,
	grants []KeyMCPServerGrant,
	modelRPM, modelTPM map[string]int,
) KeyResponse {
	if bindings == nil {
		bindings = []model.ServiceModelBindingInfo{}
	}
	if grants == nil {
		grants = []KeyMCPServerGrant{}
	}
	if modelRPM == nil {
		modelRPM = map[string]int{}
	}
	if modelTPM == nil {
		modelTPM = map[string]int{}
	}
	return KeyResponse{
		ID:               k.ID,
		Name:             k.Name,
		UserID:           k.UserID,
		GroupID:          k.GroupID,
		ProxyTokenPrefix: k.ProxyTokenPrefix,
		MaxTokens:        k.MaxTokens,
		RPMLimit:         k.RPMLimit,
		TPMLimit:         k.TPMLimit,
		ModelRPMLimit:    modelRPM,
		ModelTPMLimit:    modelTPM,
		TokenQuotaRules:  k.TokenQuotaRules,
		Enabled:          k.Enabled,
		ExpiresAt:        k.ExpiresAt,
		ExpiredAt:        k.ExpiredAt,
		CreatedAt:        k.CreatedAt,
		UpdatedAt:        k.UpdatedAt,
		Bindings:         bindings,
		MCPServers:       grants,
	}
}

// BuildKeyResponse 组装密钥对外表示（含绑定、MCP 授权与按模型限流视图；查询失败返回错误）。
func BuildKeyResponse(ctx context.Context, store *model.Store, k *model.APIKey) (KeyResponse, error) {
	bindings, err := store.ListKeyServiceModelBindings(ctx, k.ID, false)
	if err != nil {
		return KeyResponse{}, err
	}
	allModels, err := store.HasAllModelsBinding(ctx, k.ID)
	if err != nil {
		return KeyResponse{}, fmt.Errorf("check all-models binding for key %d: %w", k.ID, err)
	}
	if allModels {
		bindings = withAllModelsBinding(bindings)
	}
	servers, err := mcpServersByID(ctx, store)
	if err != nil {
		return KeyResponse{}, err
	}
	grants, err := keyMCPGrants(ctx, store, k.ID, servers)
	if err != nil {
		return KeyResponse{}, err
	}
	rows, err := store.ListAPIKeyModelRateLimits(ctx, k.ID)
	if err != nil {
		return KeyResponse{}, err
	}
	names, err := serviceModelNames(ctx, store)
	if err != nil {
		return KeyResponse{}, err
	}
	rpm, tpm := keyModelRateLimitMaps(rows, names)
	return NewKeyResponse(k, bindings, grants, rpm, tpm), nil
}

// ListKeyResponses 批量组装密钥对外表示：一次取回全部绑定视图、限流行与服务器目录
// （避免按密钥逐条查询绑定的 N+1；授权行没有批量查询接口，仍需按密钥取回）。
func ListKeyResponses(ctx context.Context, store *model.Store, keys []model.APIKey) ([]KeyResponse, error) {
	ids := make([]uint, 0, len(keys))
	for i := range keys {
		ids = append(ids, keys[i].ID)
	}
	bindingsByKey, err := store.ListKeyServiceModelBindingsByKeyIDs(ctx, ids, false)
	if err != nil {
		return nil, err
	}
	allModelsKeyIDs, err := store.ListAllModelsBindingKeyIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list all-models binding key ids: %w", err)
	}
	for id := range allModelsKeyIDs {
		bindingsByKey[id] = withAllModelsBinding(bindingsByKey[id])
	}
	servers, err := mcpServersByID(ctx, store)
	if err != nil {
		return nil, err
	}
	limitsByKey, err := store.ListAPIKeyModelRateLimitsByKeyIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	names, err := serviceModelNames(ctx, store)
	if err != nil {
		return nil, err
	}
	out := make([]KeyResponse, 0, len(keys))
	for i := range keys {
		grants, err := keyMCPGrants(ctx, store, keys[i].ID, servers)
		if err != nil {
			return nil, err
		}
		rpm, tpm := keyModelRateLimitMaps(limitsByKey[keys[i].ID], names)
		out = append(out, NewKeyResponse(&keys[i], bindingsByKey[keys[i].ID], grants, rpm, tpm))
	}
	return out, nil
}

// allModelsBindingView 是 service_model_id = 0 通配绑定的展示项：
// JOIN 型绑定视图取不到哨兵行，故由组装层补出（其余字段无下游名可对应）。
func allModelsBindingView() model.ServiceModelBindingInfo {
	return model.ServiceModelBindingInfo{ServiceModelID: 0, Name: "*", Enabled: true}
}

// withAllModelsBinding 在绑定视图首位补出通配项；nil 输入也返回非 nil 切片。
func withAllModelsBinding(bindings []model.ServiceModelBindingInfo) []model.ServiceModelBindingInfo {
	out := make([]model.ServiceModelBindingInfo, 0, len(bindings)+1)
	out = append(out, allModelsBindingView())
	return append(out, bindings...)
}

// mcpServersByID 一次取回服务器目录，供授权视图补出 name/prefix。
func mcpServersByID(ctx context.Context, store *model.Store) (map[uint]model.MCPServer, error) {
	rows, err := store.ListMCPServers(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("list mcp servers: %w", err)
	}
	out := make(map[uint]model.MCPServer, len(rows))
	for i := range rows {
		out[rows[i].ID] = rows[i]
	}
	return out, nil
}

// keyMCPGrants 组装一把密钥的授权视图；授权行指向已删除服务器时与数据面一致跳过。
func keyMCPGrants(
	ctx context.Context,
	store *model.Store,
	keyID uint,
	servers map[uint]model.MCPServer,
) ([]KeyMCPServerGrant, error) {
	rows, err := store.ListKeyMCPServers(ctx, keyID)
	if err != nil {
		return nil, fmt.Errorf("list key mcp servers: %w", err)
	}
	out := make([]KeyMCPServerGrant, 0, len(rows))
	for i := range rows {
		srv, ok := servers[rows[i].MCPServerID]
		if !ok {
			continue
		}
		allowed, err := decodeMCPStrings(rows[i].AllowedTools)
		if err != nil {
			return nil, fmt.Errorf("decode allowed tools for mcp server %d: %w", srv.ID, err)
		}
		out = append(out, KeyMCPServerGrant{
			ServerID:     srv.ID,
			Name:         srv.Name,
			Prefix:       srv.Prefix,
			AllowedTools: allowed,
		})
	}
	return out, nil
}

// ToServiceModelIDs 把请求绑定提取为下游模型 ID 列表（保持请求顺序）。
func ToServiceModelIDs(reqs []BindingRequest) []uint {
	out := make([]uint, 0, len(reqs))
	for _, b := range reqs {
		out = append(out, b.ServiceModelID)
	}
	return out
}

// ToKeyMCPServers 将请求授权转为存储层实体：AllowedTools 编码为 JSON 数组文本
// （空数组存空串 = 不收窄工具），并拒绝零值 id 与重复授权。
func ToKeyMCPServers(reqs []KeyMCPServerGrant) ([]model.APIKeyMCPServer, error) {
	out := make([]model.APIKeyMCPServer, 0, len(reqs))
	seen := make(map[uint]struct{}, len(reqs))
	for _, g := range reqs {
		if g.ServerID == 0 {
			return nil, errors.New("mcp server id must be > 0")
		}
		if _, ok := seen[g.ServerID]; ok {
			return nil, errors.New("duplicate mcp server grant")
		}
		seen[g.ServerID] = struct{}{}
		allowed := ""
		if len(g.AllowedTools) > 0 {
			raw, err := json.Marshal(g.AllowedTools)
			if err != nil {
				return nil, fmt.Errorf("encode allowed tools: %w", err)
			}
			allowed = string(raw)
		}
		out = append(out, model.APIKeyMCPServer{MCPServerID: g.ServerID, AllowedTools: allowed})
	}
	return out, nil
}
