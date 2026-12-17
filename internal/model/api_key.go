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

package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// APIKey 数据面密钥（sk-）。token 只存哈希，明文仅创建/rotate 时返回一次。
type APIKey struct {
	ID               uint       `gorm:"primaryKey"`
	Name             string     `gorm:"size:128;not null;default:''"`
	UserID           uint       `gorm:"not null;default:0;index"`
	GroupID          uint       `gorm:"not null;default:0;index"`
	ProxyTokenHash   string     `gorm:"size:64;not null;default:'';uniqueIndex:uk_api_keys_proxy_token_hash"`
	ProxyTokenPrefix string     `gorm:"column:proxy_token_prefix;size:32;not null;default:''"`
	MaxTokens        int        `gorm:"not null;default:0"` // >0 时截断请求的 max_tokens 上限
	TokenQuotaRules  string     `gorm:"type:text;not null"` // 密钥级周期配额 JSON（空串 = 不限制）
	RPMLimit         int        `gorm:"not null;default:0"` // 密钥整体每分钟请求数上限（0 = 不限）
	TPMLimit         int        `gorm:"not null;default:0"` // 密钥整体每分钟 token 上限（0 = 不限）
	Enabled          bool       `gorm:"not null;default:true"`
	ExpiresAt        *time.Time `gorm:"default:null"` // 可选有效期（UTC）；NULL = 永不过期
	ExpiredAt        *time.Time `gorm:"default:null"` // 首次因过期被拒绝的观测时间（key.expired 去重用）
	CreatedAt        time.Time  `gorm:"not null"`
	UpdatedAt        time.Time  `gorm:"not null"`
}

// APIKeyServiceModel 密钥与下游模型（ai_model 的 down 行）的绑定：只表达可见性，与上游无关。
// 列名 model_id 指向 ai_model.id；Go 字段名保留 ServiceModelID 以匹配调用方口径。
type APIKeyServiceModel struct {
	ID             uint      `gorm:"primaryKey"`
	APIKeyID       uint      `gorm:"not null;uniqueIndex:uk_api_key_service_model"`
	ServiceModelID uint      `gorm:"column:model_id;not null;uniqueIndex:uk_api_key_service_model;index:idx_api_key_service_models_model_id"`
	CreatedAt      time.Time `gorm:"not null"`
}

// ServiceModelBindingInfo 是密钥绑定的下游模型展示视图：只表达可见性。
//
// 能力声明取自下游名（ai_model 的 down 行）——它们是「对外承诺」的口径，
// 与实际路由到哪个上游无关。
type ServiceModelBindingInfo struct {
	ServiceModelID  uint   `json:"service_model_id"`
	Name            string `json:"name"`
	NameKey         string `json:"name_key"`
	DisplayName     string `json:"display_name"`
	Description     string `json:"description"`
	Enabled         bool   `json:"enabled"`
	ContextWindow   int    `json:"context_window"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	SupportsImage   bool   `json:"supports_image"`
	EffortLevels    string `json:"effort_levels"`
}

// Candidate 是路由候选：由 ai_model_targets 关联边 JOIN ai_model 构造。
// 需要 ModelType（排除决策协议）与 Currency（比价），故不并入 ServiceModelBindingInfo
// ——后者是对外展示视图，不应因路由需求而膨胀。
//
// 候选可指向 down 行（递归路由）：此时 IsDownstream=true、DownstreamID=该行 id，
// ModelType 为空串（down 行的 protocol_type 恒为空）；up 行 IsDownstream=false、
// DownstreamID=0、ModelType 为协议值。数据面据此区分二者（见设计 A2/评审修订）。
type Candidate struct {
	ProviderModelID uint
	// DownstreamID 是候选指向的 down 行 id（仅 IsDownstream=true 时有意义）。
	DownstreamID uint
	// IsDownstream 标记候选是否为 down 行（递归解析：该行自身还有候选边）。
	IsDownstream  bool
	ModelID       string
	ModelName     string
	Provider      string
	ModelType     string
	Currency      string
	Priority      int
	Scope         string
	ContextWindow int
	RPMLimit      int
	TPMLimit      int
}

// Resolved 是一次数据面请求解析出的目标模型。
type Resolved struct {
	ProviderModelID uint
	ServiceModelID  uint
	// ServiceModelName 是下游对外模型名（ai_model.name 的 down 行）：响应体与 /v1/models 回显它，
	// 与上游 model_id 刻意不同（裁决 38）。
	ServiceModelName  string
	ModelID           string
	ModelName         string
	Provider          string
	ModelType         string
	BillingMode       string
	URL               string
	APIKey            string
	QuotaDay          int
	CustomHTTPHeaders map[string]string
	// RPMLimit / TPMLimit 上游模型每分钟请求数 / token 上限（0 = 不限），
	// 选定候选后由数据面在发起尝试前检查。
	RPMLimit int
	TPMLimit int
	// ContextWindow 模型上下文窗口（token，0 表示未配置）：用于把 max_output_tokens
	// 压到「输入估算 + 输出 ≤ 窗口」的安全范围内。
	ContextWindow int
	// MaxOutputTokens 模型单次输出上限（0 表示未配置）。
	MaxOutputTokens int
	// Compat 模型级兼容选项（零值表示不做适配）。
	Compat CompatOptions
	// Candidates 是本次请求的候选集（按 (priority, upstream_id) 排序），
	// 由解析链装配后交给候选集内 fallback 链使用。
	Candidates []Candidate
}

var (
	// ErrModelRequired 表示请求未指定下游模型名（不再有 primary 兜底）。
	ErrModelRequired = errors.New("model is required")
	// ErrUnknownModel 表示归一化后的下游名未命中，或该下游名已停用。
	ErrUnknownModel = errors.New("unknown model")
	// ErrModelNotAllowed 表示下游名存在，但未绑定到该密钥。
	ErrModelNotAllowed = errors.New("model not allowed for this key")
	// ErrRoutingLoop 表示递归解析时当前路径成环（down 候选指向了路径上的某个 router）。
	ErrRoutingLoop = errors.New("routing loop detected")
	// ErrRoutingDepth 表示递归解析深度超过上限（4 层）。
	ErrRoutingDepth = errors.New("routing depth limit exceeded")
)

// CreateAPIKeyWithServiceModels 创建密钥并在同一事务内写入其下游模型可见性绑定。
//
// 单事务的理由：绑定校验失败（未知/重复 ID、非法的通配组合）必须连同密钥行一起回滚，
// 否则会留下「没有任何可见模型」的孤儿密钥——它既不能解析任何请求，
// 又占用用户的密钥名额。
func (s *Store) CreateAPIKeyWithServiceModels(
	ctx context.Context,
	key *APIKey,
	serviceModelIDs []uint,
) error {
	return s.createAPIKey(ctx, key, serviceModelIDs, nil)
}

// createAPIKey 是创建密钥的事务体：密钥行、下游绑定与限流行同生共死。
// 旧入口传 nil 限流行；带限流行的入口传待落库的行，APIKeyID 在密钥行插入后才可确定。
func (s *Store) createAPIKey(
	ctx context.Context,
	key *APIKey,
	serviceModelIDs []uint,
	rateLimits []APIKeyModelRateLimit,
) error {
	if err := validateKeyServiceModelIDs(serviceModelIDs); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(key).Error; err != nil {
			return fmt.Errorf("create api key: %w", err)
		}
		for _, id := range serviceModelIDs {
			// service_model_id = 0 是通配哨兵，不对应任何下游模型行，跳过存在性校验。
			if id != 0 {
				if err := ensureServiceModelExists(tx, id); err != nil {
					return err
				}
			}
			row := &APIKeyServiceModel{APIKeyID: key.ID, ServiceModelID: id}
			if err := tx.Create(row).Error; err != nil {
				return fmt.Errorf("create key service model: %w", err)
			}
		}
		now := time.Now()
		for _, row := range rateLimits {
			if err := ensureServiceModelExists(tx, row.ServiceModelID); err != nil {
				return err
			}
			row.APIKeyID = key.ID
			row.CreatedAt, row.UpdatedAt = now, now
			if err := tx.Create(&row).Error; err != nil {
				return fmt.Errorf("create api key model rate limit: %w", err)
			}
		}
		return nil
	})
}

// GetAPIKeyByID 按 ID 查询密钥。
func (s *Store) GetAPIKeyByID(ctx context.Context, id uint) (*APIKey, error) {
	var k APIKey
	if err := s.db.WithContext(ctx).First(&k, id).Error; err != nil {
		return nil, err
	}
	return &k, nil
}

// GetAPIKeyByTokenHash 按 token 哈希查询密钥（数据面鉴权入口）。
func (s *Store) GetAPIKeyByTokenHash(ctx context.Context, hash string) (*APIKey, error) {
	var k APIKey
	if err := s.db.WithContext(ctx).Where("proxy_token_hash = ?", hash).First(&k).Error; err != nil {
		return nil, err
	}
	return &k, nil
}

// MarkKeyExpiredIfFirst 记录密钥「首次因过期被拒绝」的观测时间（UTC）。
// 返回 true 表示本次是首次观测（调用方据此发出一次 key.expired 事件）；
// 条件更新保证并发下至多一次为 true，天然幂等。
func (s *Store) MarkKeyExpiredIfFirst(ctx context.Context, id uint, now time.Time) (bool, error) {
	res := s.db.WithContext(ctx).Model(&APIKey{}).
		Where("id = ? AND expired_at IS NULL", id).
		Update("expired_at", now)
	if res.Error != nil {
		return false, fmt.Errorf("mark key expired: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// ListAPIKeys 列出全部密钥。
func (s *Store) ListAPIKeys(ctx context.Context) ([]APIKey, error) {
	var keys []APIKey
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&keys).Error; err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	return keys, nil
}

// ListAPIKeysByOwner 列出某用户名下的全部密钥（按 ID 升序）；无密钥时返回空切片。
func (s *Store) ListAPIKeysByOwner(ctx context.Context, ownerID uint) ([]APIKey, error) {
	var keys []APIKey
	if err := s.db.WithContext(ctx).Where("user_id = ?", ownerID).Order("id ASC").Find(&keys).Error; err != nil {
		return nil, fmt.Errorf("list api keys by owner %d: %w", ownerID, err)
	}
	return keys, nil
}

// CountAPIKeysByOwner 统计某用户名下的密钥数量。
func (s *Store) CountAPIKeysByOwner(ctx context.Context, ownerID uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&APIKey{}).Where("user_id = ?", ownerID).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count api keys by owner %d: %w", ownerID, err)
	}
	return n, nil
}

// UpdateAPIKey 按字段更新密钥并返回更新后的实体。
func (s *Store) UpdateAPIKey(ctx context.Context, id uint, fields map[string]any) (*APIKey, error) {
	if len(fields) > 0 {
		if err := s.db.WithContext(ctx).Model(&APIKey{}).Where("id = ?", id).Updates(fields).Error; err != nil {
			return nil, fmt.Errorf("update api key: %w", err)
		}
	}
	return s.GetAPIKeyByID(ctx, id)
}

// DeleteAPIKey 删除密钥并清理其下游模型绑定、限流配置、护栏绑定与 scope=key 的路由关联边。
func (s *Store) DeleteAPIKey(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("api_key_id = ?", id).Delete(&APIKeyServiceModel{}).Error; err != nil {
			return fmt.Errorf("delete key service model bindings: %w", err)
		}
		if err := tx.Where("api_key_id = ?", id).Delete(&APIKeyModelRateLimit{}).Error; err != nil {
			return fmt.Errorf("delete api key model rate limits: %w", err)
		}
		if err := tx.Where("scope = ? AND target_id = ?", GuardrailScopeKey, id).
			Delete(&GuardrailBinding{}).Error; err != nil {
			return fmt.Errorf("delete guardrail bindings: %w", err)
		}
		if _, err := deleteAIModelTargetsByScope(tx, RouterScopeKey, id); err != nil {
			return err
		}
		if err := tx.Delete(&APIKey{}, id).Error; err != nil {
			return fmt.Errorf("delete api key: %w", err)
		}
		return nil
	})
}

// RotateAPIKey 换发密钥：生成新 token 并立即失效旧 token。
func (s *Store) RotateAPIKey(ctx context.Context, id uint) (plain, displayPrefix string, err error) {
	plain, hash, display, err := GenerateToken(TokenPrefixKey)
	if err != nil {
		return "", "", err
	}
	if err := s.db.WithContext(ctx).Model(&APIKey{}).Where("id = ?", id).
		Updates(map[string]any{"proxy_token_hash": hash, "proxy_token_prefix": display}).Error; err != nil {
		return "", "", fmt.Errorf("rotate api key: %w", err)
	}
	return plain, display, nil
}

// validateKeyServiceModelIDs 校验下游模型绑定集合：正 ID 不重复，
// service_model_id = 0（所有模型）只能单独出现。
// 创建与整体替换共用同一口径，避免两条写路径的规则漂移。
func validateKeyServiceModelIDs(serviceModelIDs []uint) error {
	seen := make(map[uint]struct{}, len(serviceModelIDs))
	hasAllModels := false
	for _, id := range serviceModelIDs {
		if id == 0 {
			hasAllModels = true
		}
		if _, dup := seen[id]; dup {
			return invalidInput("duplicate service model binding: service_model_id %d", id)
		}
		seen[id] = struct{}{}
	}
	// 重复 0 已被去重循环拦下；此处只处理 0 与正 ID 混用的情况。
	if hasAllModels && len(serviceModelIDs) > 1 {
		return invalidInput("service_model_id 0 must be exclusive")
	}
	return nil
}

// ReplaceKeyServiceModels 整体替换密钥绑定的下游模型（含空切片 → 清空）。
func (s *Store) ReplaceKeyServiceModels(ctx context.Context, keyID uint, serviceModelIDs []uint) error {
	if err := validateKeyServiceModelIDs(serviceModelIDs); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("api_key_id = ?", keyID).Delete(&APIKeyServiceModel{}).Error; err != nil {
			return fmt.Errorf("clear key service models: %w", err)
		}
		for _, id := range serviceModelIDs {
			if id != 0 {
				if err := ensureServiceModelExists(tx, id); err != nil {
					return err
				}
			}
			if err := tx.Create(&APIKeyServiceModel{APIKeyID: keyID, ServiceModelID: id}).Error; err != nil {
				return fmt.Errorf("create key service model: %w", err)
			}
		}
		return nil
	})
}

// HasAllModelsBinding 判断密钥是否持有 service_model_id = 0 的通配绑定。
func (s *Store) HasAllModelsBinding(ctx context.Context, keyID uint) (bool, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&APIKeyServiceModel{}).
		Where("api_key_id = ? AND model_id = ?", keyID, 0).
		Count(&n).Error; err != nil {
		return false, fmt.Errorf("check all-models binding for key %d: %w", keyID, err)
	}
	return n > 0, nil
}

// ListAllModelsBindingKeyIDs 一次查回哪些密钥持有 service_model_id = 0 的通配绑定，
// 供列表接口避免 N+1；返回的 map 只含持有哨兵的 keyID，值为 true。
func (s *Store) ListAllModelsBindingKeyIDs(ctx context.Context, keyIDs []uint) (map[uint]bool, error) {
	out := make(map[uint]bool, len(keyIDs))
	if len(keyIDs) == 0 {
		return out, nil
	}
	var ids []uint
	if err := s.db.WithContext(ctx).Model(&APIKeyServiceModel{}).
		Where("api_key_id IN ? AND model_id = ?", keyIDs, 0).
		Pluck("api_key_id", &ids).Error; err != nil {
		return nil, fmt.Errorf("list all-models binding key ids: %w", err)
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// ListKeyServiceModelBindings 返回密钥绑定的下游模型展示视图（按下游模型 ID 升序）。
// onlyEnabled=true 时只返回已启用的下游名（数据面 /v1/models 与用户面范围校验共用）。
func (s *Store) ListKeyServiceModelBindings(
	ctx context.Context,
	keyID uint,
	onlyEnabled bool,
) ([]ServiceModelBindingInfo, error) {
	q := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_service_models ON api_key_service_models.model_id = ai_model.id AND ai_model.model_type = ? AND api_key_service_models.model_id > 0", AIModelKindDown).
		Where("api_key_service_models.api_key_id = ?", keyID)
	if onlyEnabled {
		q = q.Where("ai_model.enabled = ?", true)
	}
	var infos []ServiceModelBindingInfo
	err := q.Select("ai_model.id AS service_model_id, ai_model.name AS name," +
		" ai_model.name_key AS name_key, ai_model.display_name AS display_name," +
		" ai_model.description AS description, ai_model.enabled AS enabled," +
		" ai_model.context_window AS context_window," +
		" ai_model.max_output_tokens AS max_output_tokens," +
		" ai_model.supports_image AS supports_image, ai_model.effort_levels AS effort_levels").
		Order("ai_model.id ASC").
		Scan(&infos).
		Error
	if err != nil {
		return nil, fmt.Errorf("list key service model bindings: %w", err)
	}
	return infos, nil
}

// ResolveUpstreamByID 按上游模型 ID 实时装配转发目标，不检查密钥绑定。
//
// 只接受 model_type='up' 的行：down 行（或不存在）由 GetProviderModel 返回
// ErrNotUpstreamModel（"not an upstream model"）。
// 凭据只经 credential_id 取首条 header 密钥；凭据不可用时返回包装
// ErrCredentialUnavailable 的错误，供解析链顺延下一个候选。
func (s *Store) ResolveUpstreamByID(ctx context.Context, id uint) (*Resolved, error) {
	m, err := s.GetProviderModel(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get provider model %d: %w", id, err)
	}
	return s.resolvedFromProviderModel(ctx, *m)
}

// LookupServiceModel 按「归一化名 → name_key → 权限 → 分档候选」取出下游模型与候选集。
// 持有 service_model_id = 0 通配绑定的密钥可解析任意已启用的下游名，跳过逐条绑定计数。
//
// 模型层只取数：策略选择与 Resolved 装配在 proxy 层完成（model 不 import proxy）。
func (s *Store) LookupServiceModel(
	ctx context.Context,
	key *APIKey,
	requested string,
) (*AIModel, []Candidate, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return nil, nil, ErrModelRequired
	}
	svc, err := s.GetServiceModelByNameKey(ctx, requested)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrUnknownModel
		}
		return nil, nil, fmt.Errorf("lookup service model %q: %w", requested, err)
	}
	if !svc.Enabled {
		return nil, nil, ErrUnknownModel
	}
	all, err := s.HasAllModelsBinding(ctx, key.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("check all models binding: %w", err)
	}
	if !all {
		var n int64
		if err := s.db.WithContext(ctx).Model(&APIKeyServiceModel{}).
			Where("api_key_id = ? AND model_id = ?", key.ID, svc.ID).
			Count(&n).Error; err != nil {
			return nil, nil, fmt.Errorf("check service model permission: %w", err)
		}
		if n == 0 {
			return nil, nil, ErrModelNotAllowed
		}
	}
	candidates, err := s.MatchTargets(ctx, svc.ID, key)
	if err != nil {
		return nil, nil, err
	}
	return svc, candidates, nil
}

// ListKeyServiceModels 列出密钥绑定的下游模型；onlyEnabled=true 时排除停用的下游名。
func (s *Store) ListKeyServiceModels(ctx context.Context, keyID uint, onlyEnabled bool) ([]AIModel, error) {
	q := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_service_models ON api_key_service_models.model_id = ai_model.id AND ai_model.model_type = ? AND api_key_service_models.model_id > 0", AIModelKindDown).
		Where("api_key_service_models.api_key_id = ?", keyID)
	if onlyEnabled {
		q = q.Where("ai_model.enabled = ?", true)
	}
	var rows []AIModel
	if err := q.Select("ai_model.*").Order("ai_model.id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list key service models: %w", err)
	}
	return rows, nil
}

// resolvedFromProviderModel 把命中的模型装配为转发目标，并实时解析上游鉴权密钥。
// 密钥只经 CredentialID 取凭据首条 header 密钥；绑定行密钥与模型自身 api_key 均不参与。
func (s *Store) resolvedFromProviderModel(ctx context.Context, m AIModel) (*Resolved, error) {
	apiKey, err := ResolveAPIKeyForModel(ctx, s, &m)
	if err != nil {
		return nil, err
	}
	return &Resolved{
		ProviderModelID:   m.ID,
		ModelID:           m.ModelID,
		ModelName:         m.ModelName,
		Provider:          m.Provider,
		ModelType:         m.ProtocolType,
		BillingMode:       m.BillingMode,
		URL:               m.URL,
		APIKey:            apiKey,
		QuotaDay:          m.QuotaDay,
		CustomHTTPHeaders: m.GetCustomHTTPHeaders(),
		RPMLimit:          m.RPMLimit,
		TPMLimit:          m.TPMLimit,
		ContextWindow:     m.ContextWindow,
		MaxOutputTokens:   m.MaxOutputTokens,
		Compat:            m.GetCompatOptions(),
	}, nil
}

// normalizeModelKey 归一化模型名用于兼容匹配（大小写 + '/'、':' 与 '-' 等价）。
func normalizeModelKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, ":", "-")
	return s
}

// ListKeyServiceModelBindingsByKeyIDs 批量返回多个密钥的下游绑定视图
// （keyID → 绑定列表，按下游模型 ID 升序）；列表接口据此避免 N+1。
func (s *Store) ListKeyServiceModelBindingsByKeyIDs(
	ctx context.Context,
	keyIDs []uint,
	onlyEnabled bool,
) (map[uint][]ServiceModelBindingInfo, error) {
	out := make(map[uint][]ServiceModelBindingInfo, len(keyIDs))
	if len(keyIDs) == 0 {
		return out, nil
	}
	q := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_service_models ON api_key_service_models.model_id = ai_model.id AND ai_model.model_type = ? AND api_key_service_models.model_id > 0", AIModelKindDown).
		Where("api_key_service_models.api_key_id IN ?", keyIDs)
	if onlyEnabled {
		q = q.Where("ai_model.enabled = ?", true)
	}
	var rows []struct {
		ServiceModelBindingInfo
		APIKeyID uint `gorm:"column:api_key_id"`
	}
	err := q.Select("api_key_service_models.api_key_id AS api_key_id," +
		" ai_model.id AS service_model_id, ai_model.name AS name," +
		" ai_model.name_key AS name_key, ai_model.display_name AS display_name," +
		" ai_model.description AS description, ai_model.enabled AS enabled," +
		" ai_model.context_window AS context_window," +
		" ai_model.max_output_tokens AS max_output_tokens," +
		" ai_model.supports_image AS supports_image, ai_model.effort_levels AS effort_levels").
		Order("api_key_service_models.api_key_id ASC, ai_model.id ASC").
		Scan(&rows).
		Error
	if err != nil {
		return nil, fmt.Errorf("list key service model bindings by key ids: %w", err)
	}
	for _, r := range rows {
		out[r.APIKeyID] = append(out[r.APIKeyID], r.ServiceModelBindingInfo)
	}
	return out, nil
}

// ListServiceModelIDsByOwner 返回某用户名下所有密钥显式绑定过的下游模型 ID（去重）。
// 通配哨兵 0 不参与用户级范围并集。
func (s *Store) ListServiceModelIDsByOwner(ctx context.Context, ownerID uint) ([]uint, error) {
	var ids []uint
	err := s.db.WithContext(ctx).Model(&APIKeyServiceModel{}).
		Joins("JOIN api_keys ON api_keys.id = api_key_service_models.api_key_id").
		Where("api_keys.user_id = ?", ownerID).
		Where("api_key_service_models.model_id > ?", 0).
		Distinct().
		Pluck("api_key_service_models.model_id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list service model ids by owner %d: %w", ownerID, err)
	}
	return ids, nil
}
