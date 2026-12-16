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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"aigate/internal/protocol"
)

// 模型接口类型。
const (
	ModelTypeOpenAI    = protocol.TypeOpenAICompletions     // OpenAI 兼容端点（URL 含 /v1，转发时拼 /chat/completions）
	ModelTypeAnthropic = protocol.TypeAnthropicMessages     // Anthropic Messages（URL 为 host，转发时拼 /v1/messages）
	ModelTypeResponses = protocol.TypeOpenAIResponses       // OpenAI Responses（URL 含 /v1，转发时拼 /responses）
	ModelTypeDecisions = protocol.TypeOpenAIDecisions       // OpenAI Decisions（URL 含 /v1，转发时拼 /decisions）
	ModelTypeSystemOne = protocol.TypeSystemOne             // TypeSafe System One（URL 含 /v1，转发时拼 /systemone）
	ModelTypeGemini    = protocol.TypeGeminiGenerateContent // Google Gemini（URL 含 /v1beta，转发时拼 /models/{model}:generateContent）
)

// 计费口径（provider_models.billing_mode）。
const (
	// BillingModePerToken 按上游返回的 prompt/completion 如实记账（chat 模型默认）。
	BillingModePerToken = "per_token"
	// BillingModeInputOnly 只按输入计费：completion_tokens 记 0，total_tokens 等于 prompt_tokens。
	// 决策模型的 output_tokens 通常免费，按原值记账会让用量报表与账单不一致。
	BillingModeInputOnly = "input_only"
)

// ValidBillingMode 报告 billing_mode 是否为合法取值。
func ValidBillingMode(m string) bool {
	return m == BillingModePerToken || m == BillingModeInputOnly
}

// ProviderModel 上游模型配置。
type ProviderModel struct {
	ID        uint   `gorm:"primaryKey"`
	Provider  string `gorm:"size:64;not null;default:''"`
	ModelID   string `gorm:"size:191;not null;default:''"` // 透传给上游的原始模型 ID
	ModelName string `gorm:"size:191;not null;default:''"`
	URL       string `gorm:"size:512;not null;default:''"`
	// CredentialID 上游凭据引用；>0 时转发用凭据的首条 header 密钥实时解析。
	// 模型行**不保存**任何密钥：双通道（模型 api_key / 绑定 api_key）已随 BYOK 一并删除。
	CredentialID      uint   `gorm:"not null;default:0;index"`
	ModelType         string `gorm:"size:32;not null;default:'openai-completions'"`
	BillingMode       string `gorm:"size:32;not null;default:'per_token'"`
	CustomHTTPHeaders string `gorm:"type:text;not null"` // JSON 对象字符串
	QuotaDay          int    `gorm:"not null;default:-1"`
	Enabled           bool   `gorm:"not null;default:true"`
	// Currency 模型计价币种（ISO 4217 三位大写）；空串表示未配置，不参与金额记账。
	Currency string `gorm:"size:3;not null;default:''"`
	// EnablePeakPricing 是否启用峰谷定价；关闭时所有请求都按 offpeak_* 三列计价。
	EnablePeakPricing bool `gorm:"not null;default:false"`
	// UseUpstreamCost 是否优先采信上游自报的 usage.cost（>0 时直接采信，不再自算）。
	UseUpstreamCost bool `gorm:"not null;default:true"`
	// ContextWindow 上下文窗口 token 数；0 表示未配置。纯能力声明，不参与转发判定。
	ContextWindow int `gorm:"not null;default:0"`
	// MaxOutputTokens 模型单次最多能产出多少 token；0 表示未配置。
	// 纯能力声明：经 /v1/models 告知调用方，不参与网关的任何强制逻辑（输出上限只由密钥级决定）。
	MaxOutputTokens int `gorm:"not null;default:0"`
	// SupportsImage 是否支持图片输入；纯能力声明，不拦截含图请求。
	SupportsImage bool `gorm:"not null;default:false"`
	// EffortLevels 支持的 reasoning_effort 等级，逗号分隔（如 "low,medium,high"）；空串表示未配置。
	// 纯能力声明，不按等级校验请求。
	EffortLevels string `gorm:"size:128;not null;default:''"`
	// CompatOptions 模型级兼容选项（JSON 对象字符串，见 compat.go）；空串或 "{}" 表示未配置。
	CompatOptions string    `gorm:"type:text;not null"`
	CreatedAt     time.Time `gorm:"not null"`
	UpdatedAt     time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
//
// 不能依赖 GORM 默认复数化：改名后默认值是 provider_models，与裸 SQL 字面量必须逐字一致，
// 显式声明把这条契约钉在类型上（改类型名不会静默改表名）。
func (ProviderModel) TableName() string { return "provider_models" }

// GetCustomHTTPHeaders 解析自定义请求头配置。
func (m ProviderModel) GetCustomHTTPHeaders() map[string]string {
	s := strings.TrimSpace(m.CustomHTTPHeaders)
	if s == "" {
		return nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(s), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

// CreateProviderModel 创建上游模型。
//
// 模型行不含任何密钥列（凭据经 CredentialID 关联），因此创建路径没有任何加密步骤。
func (s *Store) CreateProviderModel(ctx context.Context, m *ProviderModel) error {
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		return fmt.Errorf("create provider model: %w", err)
	}
	return nil
}

// GetProviderModel 按 ID 查询上游模型。
func (s *Store) GetProviderModel(ctx context.Context, id uint) (*ProviderModel, error) {
	var m ProviderModel
	if err := s.db.WithContext(ctx).First(&m, id).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// ListProviderModels 列出全部上游模型（按 ID 升序）。
func (s *Store) ListProviderModels(ctx context.Context) ([]ProviderModel, error) {
	var models []ProviderModel
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&models).Error; err != nil {
		return nil, fmt.Errorf("list provider models: %w", err)
	}
	return models, nil
}

// UpdateProviderModel 按字段更新模型并返回更新后的实体。
func (s *Store) UpdateProviderModel(ctx context.Context, id uint, fields map[string]any) (*ProviderModel, error) {
	if len(fields) > 0 {
		if err := s.db.WithContext(ctx).Model(&ProviderModel{}).Where("id = ?", id).Updates(fields).Error; err != nil {
			return nil, fmt.Errorf("update provider model: %w", err)
		}
	}
	return s.GetProviderModel(ctx, id)
}

// CountProviderModelTargets 返回引用该上游模型的关联边数量（删除前的引用保护）。
//
// 只要有一条 service_model_targets 指向它就必须拒绝删除：被引用的上游是某个下游名的
// 路由候选，删掉会让该下游名在数据面静默变成「无可用上游」。
func (s *Store) CountProviderModelTargets(ctx context.Context, id uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&ServiceModelTarget{}).
		Where("provider_model_id = ?", id).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count provider model targets: %w", err)
	}
	return n, nil
}

// ErrServiceModelNotFound 表示下游模型不存在。
var ErrServiceModelNotFound = errors.New("service model not found")

// DeleteServiceModel 删除下游模型并在**同一事务**内级联清理它引用的三类关联行：
// service_model_targets、api_key_service_models 与 guardrail_bindings（scope=model）。
//
// 为什么级联而不是拒绝：这三类行都是「从属于该下游名」的附属数据（候选边、可见性、
// 护栏作用域），下游名消失后它们没有任何独立意义，留着只会变成幽灵引用。
// 反过来，上游模型（provider model）被删除时必须拒绝（见 CountProviderModelTargets），
// 因为上游是独立实体、可能同时服务多个下游名。
//
// 历史用量行（llm_usage_logs / daily_usage_summaries）刻意保留：它们是账，不随配置删除。
func (s *Store) DeleteServiceModel(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("service_model_id = ?", id).Delete(&ServiceModelTarget{}).Error; err != nil {
			return fmt.Errorf("delete service model targets: %w", err)
		}
		if err := tx.Where("service_model_id = ?", id).Delete(&APIKeyServiceModel{}).Error; err != nil {
			return fmt.Errorf("delete key service model bindings: %w", err)
		}
		// scope=model 的 target_id 指下游模型 ID（裁决 37）。
		if err := tx.Where("scope = ? AND target_id = ?", GuardrailScopeModel, id).
			Delete(&GuardrailBinding{}).Error; err != nil {
			return fmt.Errorf("delete guardrail bindings: %w", err)
		}
		res := tx.Delete(&ServiceModel{}, id)
		if res.Error != nil {
			return fmt.Errorf("delete service model: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return ErrServiceModelNotFound
		}
		return nil
	})
}

// DeleteProviderModel 删除模型并清理其密钥绑定与价目快照（单事务）。
// 与来源仓库语义一致：若被删模型是某密钥的 primary 且该密钥仍绑定其他模型，
// 先把剩余绑定中 sort_order 最小（并列取 id 最小）者提升为 primary，再清理绑定。
//
// **不清理 guardrail_bindings**：scope=model 的 target_id 指下游 service_models.id
// （裁决 37），与上游模型 ID 是两个独立自增空间；按 ID 删除会误删同 ID 的下游绑定。
// 下游模型删除时的绑定清理属 DeleteServiceModel（Task 8）。
func (s *Store) DeleteProviderModel(ctx context.Context, id uint) error {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := promoteFallbackForDeletedModel(tx, id); err != nil {
			return err
		}
		if err := tx.Where("provider_model_id = ?", id).Delete(&APIKeyModel{}).Error; err != nil {
			return fmt.Errorf("delete model bindings: %w", err)
		}
		// 价目快照随模型一起删除，避免留下无人引用、也不会再被计价读取的历史行。
		if err := tx.Where("provider_model_id = ?", id).Delete(&AIModelPrice{}).Error; err != nil {
			return fmt.Errorf("delete model prices: %w", err)
		}
		if err := tx.Delete(&ProviderModel{}, id).Error; err != nil {
			return fmt.Errorf("delete provider model: %w", err)
		}
		return nil
	})
	return err
}

// promoteFallbackForDeletedModel 为「primary 正是被删模型」的密钥提升新的 primary。
// 无剩余绑定时保持无 primary（数据面按「无可解析模型」拒绝，不制造残留绑定）。
func promoteFallbackForDeletedModel(tx *gorm.DB, providerModelID uint) error {
	var keyIDs []uint
	if err := tx.Model(&APIKeyModel{}).
		Where("provider_model_id = ? AND role = ?", providerModelID, ModelRolePrimary).
		Pluck("DISTINCT api_key_id", &keyIDs).Error; err != nil {
		return fmt.Errorf("scan keys with deleted primary: %w", err)
	}
	for _, keyID := range keyIDs {
		var next APIKeyModel
		err := tx.Where("api_key_id = ? AND provider_model_id != ?", keyID, providerModelID).
			Order("sort_order ASC, id ASC").First(&next).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("find promoted binding for key %d: %w", keyID, err)
		}
		if err := tx.Model(&APIKeyModel{}).Where("id = ?", next.ID).
			Update("role", ModelRolePrimary).Error; err != nil {
			return fmt.Errorf("promote binding for key %d: %w", keyID, err)
		}
	}
	return nil
}

// CountProviderModelBindings 返回引用该模型的密钥绑定数量。
// CountProviderModelBindings 返回引用该模型的密钥绑定数量。
func (s *Store) CountProviderModelBindings(ctx context.Context, id uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&APIKeyModel{}).Where("provider_model_id = ?", id).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count model bindings: %w", err)
	}
	return n, nil
}

// effortLevelLadder 是 reasoning_effort 的合法等级，升序；用于校验与归一化顺序。
// 参考 OpenAI / DeepSeek 的公开取值；"none" 表示关闭推理，同样是合法取值。
var effortLevelLadder = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// effortLevelOrder 固定归一化后的输出顺序（与 effortLevelLadder 一致），避免「配的顺序」影响展示。
var effortLevelOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// ValidateEffortLevels 校验 effort 等级列表：每个值必须是合法等级且不重复；空列表表示未配置。
// 返回错误消息（英文，供对外 API 使用），空串表示通过。
func ValidateEffortLevels(levels []string) string {
	seen := make(map[string]bool, len(levels))
	for _, raw := range levels {
		level := strings.ToLower(strings.TrimSpace(raw))
		if level == "" {
			continue
		}
		if !effortLevelLadder[level] {
			return "effort_levels contains an unknown level: " + level
		}
		if seen[level] {
			return "effort_levels contains a duplicate level: " + level
		}
		seen[level] = true
	}
	return ""
}

// JoinEffortLevels 把等级列表归一化为存储用的逗号分隔串（小写、按阶梯升序、去空值）。
// 入参应先经 ValidateEffortLevels 校验；非法值在此被丢弃而不是落库。
func JoinEffortLevels(levels []string) string {
	seen := make(map[string]bool, len(levels))
	for _, raw := range levels {
		seen[strings.ToLower(strings.TrimSpace(raw))] = true
	}
	out := make([]string, 0, len(seen))
	for _, level := range effortLevelOrder {
		if seen[level] {
			out = append(out, level)
		}
	}
	return strings.Join(out, ",")
}

// SplitEffortLevels 把存储串拆成等级列表；未配置时返回空切片（非 nil，便于 JSON 序列化为 []）。
func SplitEffortLevels(stored string) []string {
	out := []string{}
	for _, part := range strings.Split(stored, ",") {
		if level := strings.TrimSpace(part); level != "" {
			out = append(out, level)
		}
	}
	return out
}
