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
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 绑定角色。
const (
	ModelRolePrimary  = "primary"
	ModelRoleFallback = "fallback"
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
	Enabled          bool       `gorm:"not null;default:true"`
	ExpiresAt        *time.Time `gorm:"default:null"` // 可选有效期（UTC）；NULL = 永不过期
	ExpiredAt        *time.Time `gorm:"default:null"` // 首次因过期被拒绝的观测时间（key.expired 去重用）
	CreatedAt        time.Time  `gorm:"not null"`
	UpdatedAt        time.Time  `gorm:"not null"`
}

// APIKeyModel 密钥与模型的绑定（一个密钥可绑定多个模型，其中一个为 primary）。
type APIKeyModel struct {
	ID        uint   `gorm:"primaryKey"`
	APIKeyID  uint   `gorm:"not null;uniqueIndex:uk_api_key_model"`
	AIModelID uint   `gorm:"not null;uniqueIndex:uk_api_key_model;index:idx_api_key_models_ai_model_id"`
	Role      string `gorm:"size:16;not null;default:'fallback'"`
	SortOrder int    `gorm:"not null;default:0"`
	// APIKey 绑定级上游密钥（仅 user_key_required 模型解析时使用）；落库为 enc:v1: 密文
	// （未配置主密钥时为明文）；列宽为密文膨胀留余量。
	APIKey    string    `gorm:"size:1024;not null;default:''"                                              json:"-"`
	CreatedAt time.Time `gorm:"not null"`
}

// APIKeyServiceModel 密钥与下游模型的绑定：只表达可见性，与上游无关。
type APIKeyServiceModel struct {
	ID             uint      `gorm:"primaryKey"`
	APIKeyID       uint      `gorm:"not null;uniqueIndex:uk_api_key_service_model"`
	ServiceModelID uint      `gorm:"not null;uniqueIndex:uk_api_key_service_model;index:idx_api_key_service_models_service_model_id"`
	CreatedAt      time.Time `gorm:"not null"`
}

// BindingInfo 是上游模型绑定关系的展示视图（旧口径，仅保留给尚未迁移的调用方；
// 管理面与用户面的密钥绑定视图已改走 ServiceModelBindingInfo / service_models）。
type BindingInfo struct {
	AIModelID uint   `json:"ai_model_id"`
	ModelID   string `json:"model_id"`
	ModelName string `json:"model_name"`
	Provider  string `json:"provider"`
	Role      string `json:"role"`
	SortOrder int    `json:"sort_order"`
	HasKey    bool   `json:"has_key"`

	ContextWindow   int    `json:"context_window"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	SupportsImage   bool   `json:"supports_image"`
	EffortLevels    string `json:"effort_levels"`
}

// ServiceModelBindingInfo 是密钥绑定的下游模型展示视图：只表达可见性。
//
// 能力声明取自下游名（service_models）——它们是「对外承诺」的口径，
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

// Candidate 是路由候选：auto 路由沿用密钥绑定池，新解析链由关联边 JOIN 上游构造。
// 与 BindingInfo 分开定义，是因为候选池需要 ModelType（排除决策协议）与 Currency（比价），
// 而 BindingInfo 是对外展示视图，不应因路由需求而膨胀。
// AIModelID 与 SortOrder 是过渡字段，旧解析链删除时一并清理。
type Candidate struct {
	AIModelID       uint
	ProviderModelID uint
	ModelID         string
	ModelName       string
	Provider        string
	ModelType       string
	Currency        string
	Priority        int
	Scope           string
	ContextWindow   int
	SortOrder       int
}

// Resolved 是一次数据面请求解析出的目标模型。
type Resolved struct {
	AIModelID       uint
	ProviderModelID uint
	ServiceModelID  uint
	// ServiceModelName 是下游对外模型名（service_models.name）：响应体与 /v1/models 回显它，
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
	// ContextWindow 模型上下文窗口（token，0 表示未配置）：用于把 max_output_tokens
	// 压到「输入估算 + 输出 ≤ 窗口」的安全范围内。
	ContextWindow int
	// MaxOutputTokens 模型单次输出上限（0 表示未配置）。
	MaxOutputTokens int
	// Compat 模型级兼容选项（零值表示不做适配）。
	Compat CompatOptions
	// Candidates 是本次请求的候选集（按 (priority, provider_model_id) 排序），
	// 由解析链装配后交给候选集内 fallback 链使用。
	Candidates []Candidate
}

var (
	// ErrNoResolvableModel 表示密钥没有任何可用的主模型。
	ErrNoResolvableModel = errors.New("no resolvable model for this key")
	// ErrModelNotBound 表示请求显式指定了模型，但该模型未绑定到此密钥。
	ErrModelNotBound = errors.New("requested model is not bound to this key")
	// ErrBindingKeyMissing 表示命中的绑定属于 user_key_required 模型，但绑定行未配置上游密钥
	//（对齐上游平台 语义：不回退模型共享密钥，视为不可解析）。
	ErrBindingKeyMissing = errors.New("binding has no user-provided key")
	// ErrModelRequired 表示请求未指定下游模型名（不再有 primary 兜底）。
	ErrModelRequired = errors.New("model is required")
	// ErrUnknownModel 表示归一化后的下游名未命中，或该下游名已停用。
	ErrUnknownModel = errors.New("unknown model")
	// ErrModelNotAllowed 表示下游名存在，但未绑定到该密钥。
	ErrModelNotAllowed = errors.New("model not allowed for this key")
)

// CreateAPIKey 创建密钥（调用方负责生成 token 哈希与前缀）。
// bindings 非空时必须恰好包含一个 primary，且引用的模型必须存在。
func (s *Store) CreateAPIKey(ctx context.Context, key *APIKey, bindings []APIKeyModel) error {
	if err := validateBindings(bindings); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(key).Error; err != nil {
			return fmt.Errorf("create api key: %w", err)
		}
		for i := range bindings {
			if err := ensureAIModelExists(tx, bindings[i].AIModelID); err != nil {
				return err
			}
			sealed, err := sealIfPresent(bindings[i].APIKey)
			if err != nil {
				return fmt.Errorf("seal binding key: %w", err)
			}
			bindings[i].APIKey = sealed
			bindings[i].ID = 0
			bindings[i].APIKeyID = key.ID
			if err := tx.Create(&bindings[i]).Error; err != nil {
				return fmt.Errorf("create key binding: %w", err)
			}
		}
		return nil
	})
}

// CreateAPIKeyWithServiceModels 创建密钥并在同一事务内写入其下游模型可见性绑定。
//
// 单事务的理由：绑定校验失败（未知/重复/零值 ID）必须连同密钥行一起回滚，
// 否则会留下「没有任何可见模型」的孤儿密钥——它既不能解析任何请求，
// 又占用用户的密钥名额。
func (s *Store) CreateAPIKeyWithServiceModels(
	ctx context.Context,
	key *APIKey,
	serviceModelIDs []uint,
) error {
	if err := validateKeyServiceModelIDs(serviceModelIDs); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(key).Error; err != nil {
			return fmt.Errorf("create api key: %w", err)
		}
		for _, id := range serviceModelIDs {
			if err := ensureServiceModelExists(tx, id); err != nil {
				return err
			}
			row := &APIKeyServiceModel{APIKeyID: key.ID, ServiceModelID: id}
			if err := tx.Create(row).Error; err != nil {
				return fmt.Errorf("create key service model: %w", err)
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

// DeleteAPIKey 删除密钥并清理模型绑定与护栏绑定。
func (s *Store) DeleteAPIKey(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("api_key_id = ?", id).Delete(&APIKeyModel{}).Error; err != nil {
			return fmt.Errorf("delete key bindings: %w", err)
		}
		if err := tx.Where("scope = ? AND target_id = ?", GuardrailScopeKey, id).
			Delete(&GuardrailBinding{}).Error; err != nil {
			return fmt.Errorf("delete guardrail bindings: %w", err)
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

// ReplaceBindings 整体替换密钥的模型绑定。
func (s *Store) ReplaceBindings(ctx context.Context, keyID uint, bindings []APIKeyModel) error {
	if err := validateBindings(bindings); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("api_key_id = ?", keyID).Delete(&APIKeyModel{}).Error; err != nil {
			return fmt.Errorf("clear key bindings: %w", err)
		}
		for i := range bindings {
			if err := ensureAIModelExists(tx, bindings[i].AIModelID); err != nil {
				return err
			}
			sealed, err := sealIfPresent(bindings[i].APIKey)
			if err != nil {
				return fmt.Errorf("seal binding key: %w", err)
			}
			bindings[i].APIKey = sealed
			bindings[i].ID = 0
			bindings[i].APIKeyID = keyID
			if err := tx.Create(&bindings[i]).Error; err != nil {
				return fmt.Errorf("create key binding: %w", err)
			}
		}
		return nil
	})
}

// validateKeyServiceModelIDs 校验下游模型绑定集合：ID 必须 > 0 且不重复。
// 创建与整体替换共用同一口径，避免两条写路径的规则漂移。
func validateKeyServiceModelIDs(serviceModelIDs []uint) error {
	seen := make(map[uint]struct{}, len(serviceModelIDs))
	for _, id := range serviceModelIDs {
		if id == 0 {
			return invalidInput("service_model_id must be > 0")
		}
		if _, dup := seen[id]; dup {
			return invalidInput("duplicate service model binding: service_model_id %d", id)
		}
		seen[id] = struct{}{}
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
			if err := ensureServiceModelExists(tx, id); err != nil {
				return err
			}
			if err := tx.Create(&APIKeyServiceModel{APIKeyID: keyID, ServiceModelID: id}).Error; err != nil {
				return fmt.Errorf("create key service model: %w", err)
			}
		}
		return nil
	})
}

// ListKeyModels 返回密钥的上游模型绑定视图；onlyEnabled=true 时只返回已启用模型的绑定。
// 旧结构的一部分，随 Task 12 一并删除。
func (s *Store) ListKeyModels(ctx context.Context, keyID uint, onlyEnabled bool) ([]BindingInfo, error) {
	q := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_models ON api_key_models.ai_model_id = ai_models.id").
		Where("api_key_models.api_key_id = ?", keyID)
	if onlyEnabled {
		q = q.Where("ai_models.enabled = ?", true).
			// 旧口径保留：跳过 user_key_required 且缺绑定密钥的模型（不可解析）。
			Where("ai_models.user_key_required = ? OR api_key_models.api_key <> ?", false, "")
	}
	var infos []BindingInfo
	err := q.Select("ai_models.id AS ai_model_id, ai_models.model_id AS model_id, ai_models.model_name AS model_name," +
		" ai_models.provider AS provider, api_key_models.role AS role, api_key_models.sort_order AS sort_order," +
		" (api_key_models.api_key <> '') AS has_key," +
		" ai_models.context_window AS context_window, ai_models.max_output_tokens AS max_output_tokens," +
		" ai_models.supports_image AS supports_image, ai_models.effort_levels AS effort_levels").
		Order("api_key_models.sort_order ASC").
		Scan(&infos).
		Error
	if err != nil {
		return nil, fmt.Errorf("list key models: %w", err)
	}
	return infos, nil
}

// ListKeyServiceModelBindings 返回密钥绑定的下游模型展示视图（按下游模型 ID 升序）。
// onlyEnabled=true 时只返回已启用的下游名（数据面 /v1/models 与用户面范围校验共用）。
func (s *Store) ListKeyServiceModelBindings(
	ctx context.Context,
	keyID uint,
	onlyEnabled bool,
) ([]ServiceModelBindingInfo, error) {
	q := s.db.WithContext(ctx).Model(&ServiceModel{}).
		Joins("JOIN api_key_service_models ON api_key_service_models.service_model_id = service_models.id").
		Where("api_key_service_models.api_key_id = ?", keyID)
	if onlyEnabled {
		q = q.Where("service_models.enabled = ?", true)
	}
	var infos []ServiceModelBindingInfo
	err := q.Select("service_models.id AS service_model_id, service_models.name AS name," +
		" service_models.name_key AS name_key, service_models.display_name AS display_name," +
		" service_models.description AS description, service_models.enabled AS enabled," +
		" service_models.context_window AS context_window," +
		" service_models.max_output_tokens AS max_output_tokens," +
		" service_models.supports_image AS supports_image, service_models.effort_levels AS effort_levels").
		Order("service_models.id ASC").
		Scan(&infos).
		Error
	if err != nil {
		return nil, fmt.Errorf("list key service model bindings: %w", err)
	}
	return infos, nil
}

// ListKeyCandidates 返回 auto 路由的候选池：该密钥绑定、且当前可解析的模型，按 sort_order 升序。
//
// 口径刻意对齐 /v1/models 的可见集（ListKeyModels 的 onlyEnabled 分支）：
// 跳过 user_key_required 但绑定行缺密钥的模型。这类模型 ResolveModelForKey 能匹配到、
// 却会在 resolvedFromAIModel 处以 ErrBindingKeyMissing 失败——若放进候选池，决策模型
// 可能选中它，用户发出一条正常请求却因网关内部选择而报错。
//
// 决策协议模型由调用方（proxy）按 ModelType 排除，不在本层过滤：model 包不 import provider。
func (s *Store) ListKeyCandidates(ctx context.Context, keyID uint) ([]Candidate, error) {
	var out []Candidate
	err := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_models ON api_key_models.ai_model_id = ai_models.id").
		Where("api_key_models.api_key_id = ?", keyID).
		Where("ai_models.enabled = ?", true).
		Where("ai_models.user_key_required = ? OR api_key_models.api_key <> ?", false, "").
		Select("ai_models.id AS ai_model_id, ai_models.model_id AS model_id, ai_models.model_name AS model_name," +
			" ai_models.provider AS provider, ai_models.model_type AS model_type, ai_models.currency AS currency," +
			" api_key_models.sort_order AS sort_order").
		Order("api_key_models.sort_order ASC").
		Scan(&out).Error
	if err != nil {
		return nil, fmt.Errorf("list key candidates: %w", err)
	}
	return out, nil
}

// ResolvePrimaryForKey 解析密钥的主模型（primary 角色），用于 auto 路由失败时兜底。
//
// 不能复用 ResolveModelForKey(ctx, key, <请求的模型名>)：显式名未命中时它会返回
// ErrModelNotBound（"auto" 正是未命中），兜底必须显式表达"给我 primary"。
func (s *Store) ResolvePrimaryForKey(ctx context.Context, key *APIKey) (*Resolved, error) {
	return s.ResolveModelForKey(ctx, key, "")
}

// ResolveAIModelByID 是 ResolveProviderModelByID 的过渡别名（护栏内部直连仍按旧名调用）。
func (s *Store) ResolveAIModelByID(ctx context.Context, id uint) (*Resolved, error) {
	return s.ResolveProviderModelByID(ctx, id)
}

// ResolveProviderModelByID 按上游模型 ID 实时装配转发目标，不检查密钥绑定。
//
// 凭据只经 credential_id 取首条 header 密钥；凭据不可用时返回包装
// ErrCredentialUnavailable 的错误，供解析链顺延下一个候选。
func (s *Store) ResolveProviderModelByID(ctx context.Context, id uint) (*Resolved, error) {
	m, err := s.GetAIModel(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get provider model %d: %w", id, err)
	}
	return s.resolvedFromAIModel(ctx, *m)
}

// LookupServiceModel 按「归一化名 → name_key → 权限 → 分档候选」取出下游模型与候选集。
//
// 模型层只取数：策略选择与 Resolved 装配在 proxy 层完成（model 不 import proxy）。
func (s *Store) LookupServiceModel(
	ctx context.Context,
	key *APIKey,
	requested string,
) (*ServiceModel, []Candidate, error) {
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
	var n int64
	if err := s.db.WithContext(ctx).Model(&APIKeyServiceModel{}).
		Where("api_key_id = ? AND service_model_id = ?", key.ID, svc.ID).
		Count(&n).Error; err != nil {
		return nil, nil, fmt.Errorf("check service model permission: %w", err)
	}
	if n == 0 {
		return nil, nil, ErrModelNotAllowed
	}
	candidates, err := s.MatchTargets(ctx, svc.ID, key)
	if err != nil {
		return nil, nil, err
	}
	return svc, candidates, nil
}

// ListKeyServiceModels 列出密钥绑定的下游模型；onlyEnabled=true 时排除停用的下游名。
func (s *Store) ListKeyServiceModels(ctx context.Context, keyID uint, onlyEnabled bool) ([]ServiceModel, error) {
	q := s.db.WithContext(ctx).Model(&ServiceModel{}).
		Joins("JOIN api_key_service_models ON api_key_service_models.service_model_id = service_models.id").
		Where("api_key_service_models.api_key_id = ?", keyID)
	if onlyEnabled {
		q = q.Where("service_models.enabled = ?", true)
	}
	var rows []ServiceModel
	if err := q.Select("service_models.*").Order("service_models.id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list key service models: %w", err)
	}
	return rows, nil
}

// ResolveModelForKey 解析请求命中的目标模型：
//   - 请求显式指定模型：按 model_id 大小写不敏感匹配（含 '/'、':' → '-' 的 slug 兼容），
//     未命中返回 ErrModelNotBound（不回退 primary，避免静默路由到非请求模型）；
//   - 未指定模型：回退到绑定的 primary；无 primary 返回 ErrNoResolvableModel。
func (s *Store) ResolveModelForKey(ctx context.Context, key *APIKey, requested string) (*Resolved, error) {
	type bindingRow struct {
		AIModel
		Role      string
		SortOrder int
	}
	var rows []bindingRow
	err := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_models ON api_key_models.ai_model_id = ai_models.id").
		Where("api_key_models.api_key_id = ? AND ai_models.enabled = ?", key.ID, true).
		Select("ai_models.*, api_key_models.role AS role, api_key_models.sort_order AS sort_order").
		Order("api_key_models.sort_order ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("resolve key bindings: %w", err)
	}

	req := strings.TrimSpace(requested)
	if req != "" {
		// 第一轮：模型名完整匹配（大小写不敏感 + slug 归一化；兼容含 "/" 的原始模型名）。
		reqLower := strings.ToLower(req)
		reqSlug := normalizeModelKey(req)
		for _, r := range rows {
			if strings.ToLower(r.ModelID) == reqLower || normalizeModelKey(r.ModelID) == reqSlug {
				return s.resolvedFromAIModel(ctx, r.AIModel)
			}
		}
		// 第二轮：provider/model_id 前缀匹配（OpenRouter 风格），用于区分"不同来源的同名模型"。
		// 前缀接受模型的 provider 名（如 qcloudlkeap/deepseek-v3.2），或保存绑定时生成的拼接形态
		// {provider}-{model_id}（如 example-glm-4-plus/glm-4-plus，与上游平台 ref 格式一致）。
		// 显式指定了来源而前缀未命中时不做回退：避免路由到与调用方指定不符的来源。
		if prefix, rest, ok := splitModelRef(req); ok {
			restLower := strings.ToLower(rest)
			restSlug := normalizeModelKey(rest)
			for _, r := range rows {
				if modelRefMatchesProvider(r.AIModel, prefix) &&
					(strings.ToLower(r.ModelID) == restLower || normalizeModelKey(r.ModelID) == restSlug) {
					return s.resolvedFromAIModel(ctx, r.AIModel)
				}
			}
		}
		return nil, ErrModelNotBound
	}
	for _, r := range rows {
		if r.Role == ModelRolePrimary {
			return s.resolvedFromAIModel(ctx, r.AIModel)
		}
	}
	return nil, ErrNoResolvableModel
}

// ResolveFallbacksForKey 返回该密钥的 fallback 候选（role=fallback，按 sort_order 升序）。
//
// 口径与 ListKeyCandidates 一致：只取已启用的模型；引用凭据不可用的模型在解析时跳过
// （不可解析，放进候选链只会让请求在网关内部报错）。单个候选解析失败不影响其余候选。
//
// 刻意**不含 primary**：调用方已解析出 primary，fallback 链只负责「primary 之外的顺序」。
func (s *Store) ResolveFallbacksForKey(ctx context.Context, key *APIKey) ([]*Resolved, error) {
	type bindingRow struct {
		AIModel
	}
	var rows []bindingRow
	err := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_models ON api_key_models.ai_model_id = ai_models.id").
		Where("api_key_models.api_key_id = ? AND ai_models.enabled = ?", key.ID, true).
		Where("api_key_models.role = ?", ModelRoleFallback).
		Select("ai_models.*").
		Order("api_key_models.sort_order ASC, ai_models.id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("resolve fallback bindings: %w", err)
	}
	out := make([]*Resolved, 0, len(rows))
	for _, r := range rows {
		resolved, rerr := s.resolvedFromAIModel(ctx, r.AIModel)
		if rerr != nil {
			// 凭据不可用等不可解析情形：跳过该候选，而不是让整条 fallback 链失败。
			continue
		}
		out = append(out, resolved)
	}
	return out, nil
}

// splitModelRef 拆分「provider/model_id」形式的模型引用（按第一个 "/" 切分）；
// 任一侧为空（或没有 "/"）时返回 ok=false。
func splitModelRef(ref string) (prefix, rest string, ok bool) {
	i := strings.Index(ref, "/")
	if i <= 0 || i >= len(ref)-1 {
		return "", "", false
	}
	return ref[:i], ref[i+1:], true
}

// slugifyModelRef 按上游（上游平台 providerKey）的 slug 规则归一化：
// 小写、保留 [a-z0-9._-]、其余字符替换为 "-"、合并连续 "-"、去除首尾 "-"。
// 与 上游平台 SlugifyModelID 规则保持一致，用于 providerKey 形态的前缀匹配。
func slugifyModelRef(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var buf strings.Builder
	buf.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' {
			buf.WriteRune(r)
		} else {
			buf.WriteByte('-')
		}
	}
	return strings.Trim(dashesRE.ReplaceAllString(buf.String(), "-"), "-")
}

// dashesRE 合并连续 "-"（slug 归一化用）。
var dashesRE = regexp.MustCompile(`-+`)

// modelRefMatchesProvider 判断请求前缀是否指向该模型的来源：
// 接受模型的 provider 名（如 qcloudlkeap），或保存绑定时生成的拼接形态
// （provider 与 model_id 的 slug 拼接，如 example-glm-4-plus）。
func modelRefMatchesProvider(m AIModel, prefix string) bool {
	p := slugifyModelRef(prefix)
	if p == "" {
		return false
	}
	if p == slugifyModelRef(m.Provider) {
		return true
	}
	return p == slugifyModelRef(m.Provider)+"-"+slugifyModelRef(m.ModelID)
}

// resolvedFromAIModel 把命中的模型装配为转发目标，并实时解析上游鉴权密钥。
// 密钥只经 CredentialID 取凭据首条 header 密钥；绑定行密钥与模型自身 api_key 均不参与。
func (s *Store) resolvedFromAIModel(ctx context.Context, m AIModel) (*Resolved, error) {
	apiKey, err := ResolveAPIKeyForModel(ctx, s, &m)
	if err != nil {
		return nil, err
	}
	return &Resolved{
		AIModelID:         m.ID,
		ProviderModelID:   m.ID,
		ModelID:           m.ModelID,
		ModelName:         m.ModelName,
		Provider:          m.Provider,
		ModelType:         m.ModelType,
		BillingMode:       m.BillingMode,
		URL:               m.URL,
		APIKey:            apiKey,
		QuotaDay:          m.QuotaDay,
		CustomHTTPHeaders: m.GetCustomHTTPHeaders(),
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

func validateBindings(bindings []APIKeyModel) error {
	if len(bindings) == 0 {
		return nil
	}
	primaries := 0
	seen := make(map[uint]struct{}, len(bindings))
	for _, b := range bindings {
		switch b.Role {
		case ModelRolePrimary:
			primaries++
		case ModelRoleFallback:
		default:
			return invalidInput("invalid binding role %q", b.Role)
		}
		if b.AIModelID == 0 {
			return invalidInput("binding ai_model_id must be > 0")
		}
		if _, dup := seen[b.AIModelID]; dup {
			return invalidInput("duplicate model binding: ai_model_id %d", b.AIModelID)
		}
		seen[b.AIModelID] = struct{}{}
	}
	if primaries != 1 {
		return invalidInput("bindings must contain exactly one primary model")
	}
	return nil
}

func ensureAIModelExists(tx *gorm.DB, id uint) error {
	var n int64
	if err := tx.Model(&AIModel{}).Where("id = ?", id).Count(&n).Error; err != nil {
		return fmt.Errorf("check ai model: %w", err)
	}
	if n == 0 {
		return invalidInput("ai model %d not found", id)
	}
	return nil
}

// ListKeyModelsByKeyIDs 批量返回多个密钥的上游绑定视图（旧结构，随 Task 12 删除）。
func (s *Store) ListKeyModelsByKeyIDs(
	ctx context.Context,
	keyIDs []uint,
	onlyEnabled bool,
) (map[uint][]BindingInfo, error) {
	out := make(map[uint][]BindingInfo, len(keyIDs))
	if len(keyIDs) == 0 {
		return out, nil
	}
	q := s.db.WithContext(ctx).Model(&AIModel{}).
		Joins("JOIN api_key_models ON api_key_models.ai_model_id = ai_models.id").
		Where("api_key_models.api_key_id IN ?", keyIDs)
	if onlyEnabled {
		q = q.Where("ai_models.enabled = ?", true)
	}
	var rows []struct {
		BindingInfo
		APIKeyID uint `gorm:"column:api_key_id"`
	}
	err := q.Select("api_key_models.api_key_id AS api_key_id, ai_models.id AS ai_model_id," +
		" ai_models.model_id AS model_id, ai_models.model_name AS model_name, ai_models.provider AS provider," +
		" api_key_models.role AS role, api_key_models.sort_order AS sort_order," +
		" (api_key_models.api_key <> '') AS has_key").
		Order("api_key_models.api_key_id ASC, api_key_models.sort_order ASC").
		Scan(&rows).
		Error
	if err != nil {
		return nil, fmt.Errorf("list key models by key ids: %w", err)
	}
	for _, r := range rows {
		out[r.APIKeyID] = append(out[r.APIKeyID], r.BindingInfo)
	}
	return out, nil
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
	q := s.db.WithContext(ctx).Model(&ServiceModel{}).
		Joins("JOIN api_key_service_models ON api_key_service_models.service_model_id = service_models.id").
		Where("api_key_service_models.api_key_id IN ?", keyIDs)
	if onlyEnabled {
		q = q.Where("service_models.enabled = ?", true)
	}
	var rows []struct {
		ServiceModelBindingInfo
		APIKeyID uint `gorm:"column:api_key_id"`
	}
	err := q.Select("api_key_service_models.api_key_id AS api_key_id," +
		" service_models.id AS service_model_id, service_models.name AS name," +
		" service_models.name_key AS name_key, service_models.display_name AS display_name," +
		" service_models.description AS description, service_models.enabled AS enabled," +
		" service_models.context_window AS context_window," +
		" service_models.max_output_tokens AS max_output_tokens," +
		" service_models.supports_image AS supports_image, service_models.effort_levels AS effort_levels").
		Order("api_key_service_models.api_key_id ASC, service_models.id ASC").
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

// ListModelIDsByOwner 返回某用户名下所有密钥绑定过的上游模型 ID（去重）。随 Task 12 删除。
func (s *Store) ListModelIDsByOwner(ctx context.Context, ownerID uint) ([]uint, error) {
	var ids []uint
	err := s.db.WithContext(ctx).Model(&APIKeyModel{}).
		Joins("JOIN api_keys ON api_keys.id = api_key_models.api_key_id").
		Where("api_keys.user_id = ?", ownerID).
		Distinct().
		Pluck("api_key_models.ai_model_id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list model ids by owner %d: %w", ownerID, err)
	}
	return ids, nil
}

// ListServiceModelIDsByOwner 返回某用户名下所有密钥绑定过的下游模型 ID（去重）。
func (s *Store) ListServiceModelIDsByOwner(ctx context.Context, ownerID uint) ([]uint, error) {
	var ids []uint
	err := s.db.WithContext(ctx).Model(&APIKeyServiceModel{}).
		Joins("JOIN api_keys ON api_keys.id = api_key_service_models.api_key_id").
		Where("api_keys.user_id = ?", ownerID).
		Distinct().
		Pluck("api_key_service_models.service_model_id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list service model ids by owner %d: %w", ownerID, err)
	}
	return ids, nil
}
