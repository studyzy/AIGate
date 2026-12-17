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
	"sort"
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
	// RPMLimit / TPMLimit 上游模型每分钟请求数 / token 上限；0 = 不限。
	RPMLimit int  `gorm:"not null;default:0"`
	TPMLimit int  `gorm:"not null;default:0"`
	Enabled  bool `gorm:"not null;default:true"`
	// Currency 模型计价币种（ISO 4217 三位大写）；空串表示未配置，不参与金额记账。
	Currency string `gorm:"size:3;not null;default:''"`
	// EnablePeakPricing 是否启用峰谷定价；关闭时仅使用基础价与 period='' 的通配费率行。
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

// predictModelIdentity 根据更新字段预测更新后的 (provider, model_id)；字段值不是字符串时返回 ok=false。
func predictModelIdentity(before ProviderModel, fields map[string]any) (provider, modelID string, ok bool) {
	provider, modelID = before.Provider, before.ModelID
	for _, key := range []string{"provider", "Provider"} {
		if v, exists := fields[key]; exists {
			s, isString := v.(string)
			if !isString {
				return "", "", false
			}
			provider = s
		}
	}
	for _, key := range []string{"model_id", "ModelID"} {
		if v, exists := fields[key]; exists {
			s, isString := v.(string)
			if !isString {
				return "", "", false
			}
			modelID = s
		}
	}
	return provider, modelID, true
}

// UpdateProviderModel 按字段更新模型并返回更新后的实体。
//
// 若本次改动包含上游身份字段 provider/model_id，同一事务内按
// syncAutoServiceModelAfterRenameTx 的语义维护自动路由实例归属与候选边（见该函数注释）。
func (s *Store) UpdateProviderModel(ctx context.Context, id uint, fields map[string]any) (*ProviderModel, error) {
	var out ProviderModel
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		out = ProviderModel{}
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			renamesIdentity := false
			for _, key := range []string{"provider", "Provider", "model_id", "ModelID"} {
				if _, ok := fields[key]; ok {
					renamesIdentity = true
					break
				}
			}
			var before ProviderModel
			var predictedProvider, predictedModelID string
			predictedIdentity := false
			lockedPairs := map[[2]string]bool{}
			if renamesIdentity {
				// 先普通读旧身份用于定位旧组（不先锁行，避免与组创建/变体路径形成锁顺序反转）。
				if err := tx.First(&before, id).Error; err != nil {
					return err
				}
				// 锁定旧身份与（可预测的）新身份所在模型组，与组创建/变体写路径串行化；
				// 两组按 (provider, model_id) 排序加锁，避免交叉重命名互相等待。
				pairs := [][2]string{{before.Provider, before.ModelID}}
				if np, nm, predictable := predictModelIdentity(before, fields); predictable &&
					(np != before.Provider || nm != before.ModelID) {
					pairs = append(pairs, [2]string{np, nm})
				}
				sort.Slice(pairs, func(i, j int) bool {
					if pairs[i][0] != pairs[j][0] {
						return pairs[i][0] < pairs[j][0]
					}
					return pairs[i][1] < pairs[j][1]
				})
				for _, pair := range pairs {
					if lockedPairs[pair] {
						continue
					}
					if err := lockProviderModelGroupTx(tx, pair[0], pair[1]); err != nil {
						return err
					}
					lockedPairs[pair] = true
				}
				// 取得组锁后用当前读刷新旧身份（MySQL 可重复读快照可能早于并发已提交的重命名）。
				if err := currentRead(tx).First(&before, id).Error; err != nil {
					return err
				}
				if np, nm, predictable := predictModelIdentity(before, fields); predictable &&
					(np != before.Provider || nm != before.ModelID) {
					predictedProvider, predictedModelID, predictedIdentity = np, nm, true
				}
			}
			if len(fields) > 0 {
				if err := tx.Model(&ProviderModel{}).Where("id = ?", id).Updates(fields).Error; err != nil {
					return fmt.Errorf("update provider model: %w", err)
				}
			}
			if err := currentRead(tx).First(&out, id).Error; err != nil {
				return err
			}
			if renamesIdentity {
				if before.Provider != out.Provider || before.ModelID != out.ModelID {
					newPairLocked := predictedIdentity &&
						out.Provider == predictedProvider && out.ModelID == predictedModelID &&
						lockedPairs[[2]string{out.Provider, out.ModelID}]
					if !newPairLocked {
						// 无法在更新前预测新身份时的兜底：更新后再锁目的地模型组。
						if err := lockProviderModelGroupTx(tx, out.Provider, out.ModelID); err != nil {
							return err
						}
					}
				}
				if err := syncAutoServiceModelAfterRenameTx(
					tx, id, before.Provider, before.ModelID, out.Provider, out.ModelID,
				); err != nil {
					return err
				}
			}
			return nil
		})
		if err == nil || !isSQLiteBusyError(err) || ctx.Err() != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CountManualProviderModelTargets 返回引用该上游模型的手工候选边（auto_created=false）数量。
//
// 用于跨族（chat ↔ 决策）变更前的引用保护：只有管理员手工建立的候选边表示「这个上游被
// 明确当作该族的候选」；自动边由自动维护流程产生，会随模型族变更被数据面入口过滤，不应
// 阻塞管理员改 model_type。删除上游的引用保护不走这里，而是由 DeleteProviderModel 在同一
// 事务内先清理自动边、再用剩余手工边返回 ProviderModelTargetRefsError。
func (s *Store) CountManualProviderModelTargets(ctx context.Context, id uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&ServiceModelTarget{}).
		Where("provider_model_id = ? AND auto_created = ?", id, false).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count manual provider model targets: %w", err)
	}
	return n, nil
}

// ErrServiceModelNotFound 表示下游模型不存在。
var ErrServiceModelNotFound = errors.New("service model not found")

// DeleteServiceModel 删除下游模型并在**同一事务**内级联清理它引用的四类关联行：
// service_model_targets、api_key_service_models、api_key_model_rate_limits
// 与 guardrail_bindings（scope=model）。
//
// 为什么级联而不是拒绝：这些行都是「从属于该下游名」的附属数据（候选边、可见性、限流、
// 护栏作用域），下游名消失后它们没有任何独立意义，留着只会变成幽灵引用。
// 反过来，上游模型（provider model）仍被手工候选边引用时删除必须拒绝（见
// DeleteProviderModel / ProviderModelTargetRefsError），因为上游是独立实体、可能同时服务多个下游名。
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
		if err := tx.Where("service_model_id = ?", id).Delete(&APIKeyModelRateLimit{}).Error; err != nil {
			return fmt.Errorf("delete api key model rate limits: %w", err)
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

// DeleteProviderModel 删除模型并清理其价目快照与费率行（单事务）。
//
// 先按价目 id 删除 ai_model_price_rates（子查询必须在删除 ai_model_prices 之前执行，
// 否则会留下孤儿费率行），再删价目与模型。级联删除是明确契约：即使历史
// llm_usage_logs.price_id 引用了该模型的价目快照，也连同快照与费率行一起删除；
// 用量明细行保留，**不删除 ai_model_price_corrections**（纠错审计是 append-only 的
// 历史记录，前后 JSON 自包含）。直接删除单份价目的 DeleteProviderModelPrice 在存在
// 被引用用量时仍返回 ErrPriceInUse。
//
// 仍被手工候选边（auto_created=false）引用的上游不允许删除：同一事务先清理自动边，
// 再统计剩余手工边并返回 ProviderModelTargetRefsError（admin 映射 409）；拒绝时事务回滚，
// 自动边也不会被改动。这属于引用保护而不是级联。
//
// **不清理 guardrail_bindings**：scope=model 的 target_id 指下游 service_models.id
// （裁决 37），与上游模型 ID 是两个独立自增空间；按 ID 删除会误删同 ID 的下游绑定。
// 下游模型删除时的绑定清理属 DeleteServiceModel。
func (s *Store) DeleteProviderModel(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("provider_model_id = ? AND auto_created = ?", id, true).
			Delete(&ServiceModelTarget{}).Error; err != nil {
			return fmt.Errorf("delete auto service model targets: %w", err)
		}
		var refs int64
		if err := tx.Model(&ServiceModelTarget{}).Where("provider_model_id = ?", id).Count(&refs).Error; err != nil {
			return fmt.Errorf("count provider model targets: %w", err)
		}
		if refs > 0 {
			return &ProviderModelTargetRefsError{Count: refs}
		}
		if err := tx.Where("price_id IN (SELECT id FROM ai_model_prices WHERE provider_model_id = ?)", id).
			Delete(&AIModelPriceRate{}).Error; err != nil {
			return fmt.Errorf("delete model price rates: %w", err)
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
