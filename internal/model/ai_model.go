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

	"aigate/internal/crypto"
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

// 计费口径（ai_models.billing_mode）。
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

// AIModel 上游模型配置。
type AIModel struct {
	ID        uint   `gorm:"primaryKey"`
	Provider  string `gorm:"size:64;not null;default:''"`
	ModelID   string `gorm:"size:191;not null;default:''"` // 透传给上游的原始模型 ID
	ModelName string `gorm:"size:191;not null;default:''"`
	URL       string `gorm:"size:512;not null;default:''"`
	// APIKey 落库为 enc:v1: 密文（未配置主密钥时为明文）；列宽为密文膨胀留余量。
	APIKey            string `gorm:"size:1024;not null;default:''"                 json:"-"`
	CredentialID      uint   `gorm:"not null;default:0;index"` // >0 时引用凭据，转发时实时解析
	ModelType         string `gorm:"size:32;not null;default:'openai-completions'"`
	BillingMode       string `gorm:"size:32;not null;default:'per_token'"`
	CustomHTTPHeaders string `gorm:"type:text;not null"` // JSON 对象字符串
	QuotaDay          int    `gorm:"not null;default:-1"`
	Enabled           bool   `gorm:"not null;default:true"`
	// UserKeyRequired 标记「用户自备 Key」模式（对齐上游平台 AIModel.UserKeyRequired）：
	//   - false：使用模型共享密钥（credential 引用或 api_key），绑定行密钥被忽略；
	//   - true：不保存共享密钥，转发密钥只取密钥绑定行（api_key_models.api_key），缺则不可解析。
	// 创建时确定，不允许变更。
	UserKeyRequired bool `gorm:"not null;default:false"`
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

// GetCustomHTTPHeaders 解析自定义请求头配置。
func (m AIModel) GetCustomHTTPHeaders() map[string]string {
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

// sealIfPresent 加密非空密钥类字段：空串表示「未配置」，原样落空串。
// 与重加密迁移（ReencryptSecrets 跳过空行）口径一致，避免把空值加密成密文，
// 使「模型是否自带 api_key」在列上可直观判断（读路径保持不变：空串解密仍为空串）。
func sealIfPresent(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	return crypto.Seal(raw)
}

// CreateAIModel 创建模型（APIKey 按主密钥策略加密后落库）。
// 调用后实体上的 APIKey 即落库值：配置主密钥时为密文，未配置时保持明文。
func (s *Store) CreateAIModel(ctx context.Context, m *AIModel) error {
	sealed, err := sealIfPresent(m.APIKey)
	if err != nil {
		return fmt.Errorf("seal ai model api key: %w", err)
	}
	m.APIKey = sealed
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		return fmt.Errorf("create ai model: %w", err)
	}
	return nil
}

// GetAIModel 按 ID 查询模型并解密 api_key（解密失败返回错误，不静默降级）。
func (s *Store) GetAIModel(ctx context.Context, id uint) (*AIModel, error) {
	var m AIModel
	if err := s.db.WithContext(ctx).First(&m, id).Error; err != nil {
		return nil, err
	}
	if err := m.decryptAPIKey(); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListAIModels 列出全部模型并解密 api_key；任一行的密文无法解密即返回错误。
func (s *Store) ListAIModels(ctx context.Context) ([]AIModel, error) {
	var models []AIModel
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&models).Error; err != nil {
		return nil, fmt.Errorf("list ai models: %w", err)
	}
	for i := range models {
		if err := models[i].decryptAPIKey(); err != nil {
			return nil, err
		}
	}
	return models, nil
}

// UpdateAIModel 按字段更新模型并返回更新后的实体；fields 含 api_key 时先加密再落库。
func (s *Store) UpdateAIModel(ctx context.Context, id uint, fields map[string]any) (*AIModel, error) {
	if raw, ok := fields["api_key"].(string); ok {
		sealed, err := sealIfPresent(raw)
		if err != nil {
			return nil, fmt.Errorf("seal ai model api key: %w", err)
		}
		fields["api_key"] = sealed
	}
	if len(fields) > 0 {
		if err := s.db.WithContext(ctx).Model(&AIModel{}).Where("id = ?", id).Updates(fields).Error; err != nil {
			return nil, fmt.Errorf("update ai model: %w", err)
		}
	}
	return s.GetAIModel(ctx, id)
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

// DeleteAIModel 删除模型并清理其密钥绑定与价目快照（单事务）。
// 与来源仓库语义一致：若被删模型是某密钥的 primary 且该密钥仍绑定其他模型，
// 先把剩余绑定中 sort_order 最小（并列取 id 最小）者提升为 primary，再清理绑定。
//
// **不清理 guardrail_bindings**：scope=model 的 target_id 指下游 service_models.id
// （裁决 37），与上游模型 ID 是两个独立自增空间；按 ID 删除会误删同 ID 的下游绑定。
// 下游模型删除时的绑定清理属 DeleteServiceModel（Task 8）。
func (s *Store) DeleteAIModel(ctx context.Context, id uint) error {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := promoteFallbackForDeletedModel(tx, id); err != nil {
			return err
		}
		if err := tx.Where("ai_model_id = ?", id).Delete(&APIKeyModel{}).Error; err != nil {
			return fmt.Errorf("delete model bindings: %w", err)
		}
		// 价目快照随模型一起删除，避免留下无人引用、也不会再被计价读取的历史行。
		if err := tx.Where("provider_model_id = ?", id).Delete(&AIModelPrice{}).Error; err != nil {
			return fmt.Errorf("delete model prices: %w", err)
		}
		if err := tx.Delete(&AIModel{}, id).Error; err != nil {
			return fmt.Errorf("delete ai model: %w", err)
		}
		return nil
	})
	return err
}

// promoteFallbackForDeletedModel 为「primary 正是被删模型」的密钥提升新的 primary。
// 无剩余绑定时保持无 primary（数据面按「无可解析模型」拒绝，不制造残留绑定）。
func promoteFallbackForDeletedModel(tx *gorm.DB, aiModelID uint) error {
	var keyIDs []uint
	if err := tx.Model(&APIKeyModel{}).
		Where("ai_model_id = ? AND role = ?", aiModelID, ModelRolePrimary).
		Pluck("DISTINCT api_key_id", &keyIDs).Error; err != nil {
		return fmt.Errorf("scan keys with deleted primary: %w", err)
	}
	for _, keyID := range keyIDs {
		var next APIKeyModel
		err := tx.Where("api_key_id = ? AND ai_model_id != ?", keyID, aiModelID).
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

// decryptAPIKey 就地解密 api_key 字段（列内为密文时）。
func (m *AIModel) decryptAPIKey() error {
	plain, err := crypto.Open(m.APIKey)
	if err != nil {
		return fmt.Errorf("decrypt ai model %d api key: %w", m.ID, err)
	}
	m.APIKey = plain
	return nil
}

// CountAIModelBindings 返回引用该模型的密钥绑定数量。
func (s *Store) CountAIModelBindings(ctx context.Context, id uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&APIKeyModel{}).Where("ai_model_id = ?", id).Count(&n).Error; err != nil {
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
