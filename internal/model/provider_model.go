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
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"aigate/internal/protocol"
)

// 模型接口类型。
const (
	ModelTypeOpenAI     = protocol.TypeOpenAICompletions     // OpenAI 兼容端点（URL 含 /v1，转发时拼 /chat/completions）
	ModelTypeAnthropic  = protocol.TypeAnthropicMessages     // Anthropic Messages（URL 为 host，转发时拼 /v1/messages）
	ModelTypeResponses  = protocol.TypeOpenAIResponses       // OpenAI Responses（URL 含 /v1，转发时拼 /responses）
	ModelTypeDecisions  = protocol.TypeOpenAIDecisions       // OpenAI Decisions（URL 含 /v1，转发时拼 /decisions）
	ModelTypeSystemOne  = protocol.TypeSystemOne             // TypeSafe System One（URL 含 /v1，转发时拼 /systemone）
	ModelTypeGemini     = protocol.TypeGeminiGenerateContent // Google Gemini（URL 含 /v1beta，转发时拼 /models/{model}:generateContent）
	ModelTypeEmbeddings = protocol.TypeOpenAIEmbeddings      // OpenAI 兼容嵌入（URL 含 /v1，转发时拼 /embeddings）
)

// 计费口径（ai_model.billing_mode，仅 up 行使用）。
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

// CreateProviderModel 创建上游模型。
//
// 模型行不含任何密钥列（凭据经 CredentialID 关联），因此创建路径没有任何加密步骤。
func (s *Store) CreateProviderModel(ctx context.Context, m *AIModel) error {
	// 上游模型在单表里以 model_type='up' 落库；协议列为空时按默认协议补齐，
	// 与 sql/init.sql 的 protocol_type 默认值保持一致（down 行不经过此处）。
	m.ModelType = AIModelKindUp
	m.ProtocolType = defaultUpstreamProtocol(m.ProtocolType)
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		return fmt.Errorf("create provider model: %w", err)
	}
	return nil
}

// ErrNotUpstreamModel 表示命中的 ai_model 行不是上游模型（down 行）。
// 管理面据此把「种类不符」映射成 404（资源不在该视图里），而不是 500。
var ErrNotUpstreamModel = errors.New("not an upstream model")

// GetProviderModel 按 ID 查询上游模型；命中的行不是 up 行时返回 ErrNotUpstreamModel。
func (s *Store) GetProviderModel(ctx context.Context, id uint) (*AIModel, error) {
	var m AIModel
	if err := s.db.WithContext(ctx).First(&m, id).Error; err != nil {
		return nil, err
	}
	if !m.IsUp() {
		return nil, ErrNotUpstreamModel
	}
	return &m, nil
}

// GetAIModelByID 按 ID 读取任意 ai_model 行（up 或 down 都返回），不校验种类。
// 递归路由据此加载 down 候选行；up 行的转发目标装配仍走 ResolveUpstreamByID。
func (s *Store) GetAIModelByID(ctx context.Context, id uint) (*AIModel, error) {
	var m AIModel
	if err := s.db.WithContext(ctx).First(&m, id).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// ListProviderModels 列出全部上游模型（按 ID 升序）。
func (s *Store) ListProviderModels(ctx context.Context) ([]AIModel, error) {
	var models []AIModel
	if err := s.db.WithContext(ctx).Where("model_type = ?", AIModelKindUp).
		Order("id ASC").Find(&models).Error; err != nil {
		return nil, fmt.Errorf("list provider models: %w", err)
	}
	return models, nil
}

// predictModelIdentity 根据更新字段预测更新后的 (provider, model_id)；字段值不是字符串时返回 ok=false。
func predictModelIdentity(before AIModel, fields map[string]any) (provider, modelID string, ok bool) {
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
func (s *Store) UpdateProviderModel(ctx context.Context, id uint, fields map[string]any) (*AIModel, error) {
	var out AIModel
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		out = AIModel{}
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			renamesIdentity := false
			for _, key := range []string{"provider", "Provider", "model_id", "ModelID"} {
				if _, ok := fields[key]; ok {
					renamesIdentity = true
					break
				}
			}
			var before AIModel
			var predictedProvider, predictedModelID string
			predictedIdentity := false
			lockedPairs := map[[2]string]bool{}
			if renamesIdentity {
				// 先普通读旧身份用于定位旧组（不先锁行，避免与组创建/变体路径形成锁顺序反转）。
				if err := tx.First(&before, id).Error; err != nil {
					return err
				}
				if !before.IsUp() {
					return ErrNotUpstreamModel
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
				if err := tx.Model(&AIModel{}).Where("id = ? AND model_type = ?", id, AIModelKindUp).
					Updates(fields).Error; err != nil {
					return fmt.Errorf("update provider model: %w", err)
				}
			}
			if err := currentRead(tx).First(&out, id).Error; err != nil {
				return err
			}
			if !out.IsUp() {
				return ErrNotUpstreamModel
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
	if err := s.db.WithContext(ctx).Model(&AIModelTarget{}).
		Where("upstream_id = ? AND auto_created = ?", id, false).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count manual provider model targets: %w", err)
	}
	return n, nil
}

// ErrServiceModelNotFound 表示下游模型不存在。
var ErrServiceModelNotFound = errors.New("service model not found")

// DeleteServiceModel 删除下游模型并在**同一事务**内级联清理它引用的四类关联行：
// ai_model_targets（该行为 router 的边）、api_key_service_models、api_key_model_rate_limits
// 与 guardrail_bindings（scope=model）。只删除 model_type='down' 的行。
//
// 为什么级联而不是拒绝：这些行都是「从属于该下游名」的附属数据（候选边、可见性、限流、
// 护栏作用域），下游名消失后它们没有任何独立意义，留着只会变成幽灵引用。
// 反过来，该下游行若作为其他路由的候选目标（incoming 边，即「下游当上游」），删除必须拒绝
// （见 ServiceModelTargetRefsError）：这些边属于别的路由的配置，静默删掉等于改了别人的路由，
// 悬空边还会在 ID 复用后指向无关的行。与 DeleteProviderModel 的引用保护同一口径。
//
// 历史用量行（llm_usage_logs / daily_usage_summaries）刻意保留：它们是账，不随配置删除。
func (s *Store) DeleteServiceModel(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 指向该行的 upstream 边（「下游当上游」）属于其他路由的配置：有则拒绝删除，
		// 由管理员先 detach（拒绝时事务回滚，该行引用的出边等也不会被改动）。
		// 只对 down 行做此保护：up 行有自己的自动服务模型边（upstream_id 指向它），
		// 传错 kind 的 up id 必须仍按「不是下游模型」返回 not found。
		var rows []AIModel
		if err := tx.Where("id = ? AND model_type = ?", id, AIModelKindDown).Limit(1).Find(&rows).Error; err != nil {
			return fmt.Errorf("load service model: %w", err)
		}
		if len(rows) > 0 {
			var refs int64
			if err := tx.Model(&AIModelTarget{}).Where("upstream_id = ?", id).Count(&refs).Error; err != nil {
				return fmt.Errorf("count service model targets: %w", err)
			}
			if refs > 0 {
				return &ServiceModelTargetRefsError{Count: refs}
			}
		}
		if err := tx.Where("router_id = ?", id).Delete(&AIModelTarget{}).Error; err != nil {
			return fmt.Errorf("delete service model targets: %w", err)
		}
		if err := tx.Where("model_id = ?", id).Delete(&APIKeyServiceModel{}).Error; err != nil {
			return fmt.Errorf("delete key service model bindings: %w", err)
		}
		if err := tx.Where("model_id = ?", id).Delete(&APIKeyModelRateLimit{}).Error; err != nil {
			return fmt.Errorf("delete api key model rate limits: %w", err)
		}
		// scope=model 的 target_id 指下游模型 ID（裁决 37）。
		if err := tx.Where("scope = ? AND target_id = ?", GuardrailScopeModel, id).
			Delete(&GuardrailBinding{}).Error; err != nil {
			return fmt.Errorf("delete guardrail bindings: %w", err)
		}
		res := tx.Where("id = ? AND model_type = ?", id, AIModelKindDown).Delete(&AIModel{})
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
// **up 行自身不清理 guardrail_bindings**：scope=model 的绑定挂在 ai_model 的 down 行上
// （裁决 37），本方法只删除 up 行（model_type='up' 过滤），不会改动任意 down 行的绑定本身。
// 但若删除后某个自动创建的服务模型（auto_key 非空）候选边归零且无入边，同一事务内会级联
// 删除该 down 行（连同其 scope=model 绑定，口径与 DeleteServiceModel 一致）。
func (s *Store) DeleteProviderModel(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var affected []uint
		if err := tx.Model(&AIModelTarget{}).
			Where("upstream_id = ? AND auto_created = ?", id, true).
			Distinct("router_id").Pluck("router_id", &affected).Error; err != nil {
			return fmt.Errorf("collect auto service model targets: %w", err)
		}
		if err := tx.Where("upstream_id = ? AND auto_created = ?", id, true).
			Delete(&AIModelTarget{}).Error; err != nil {
			return fmt.Errorf("delete auto service model targets: %w", err)
		}
		var refs int64
		if err := tx.Model(&AIModelTarget{}).Where("upstream_id = ?", id).Count(&refs).Error; err != nil {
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
		// 只删 up 行：down 行有自己的一套级联（DeleteServiceModel），按 ID 误删会留下
		// 悬空的密钥绑定/限流/护栏绑定与候选边。
		res := tx.Where("id = ? AND model_type = ?", id, AIModelKindUp).Delete(&AIModel{})
		if res.Error != nil {
			return fmt.Errorf("delete provider model: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return ErrNotUpstreamModel
		}
		if _, err := deleteEmptyAutoServiceModelTx(tx, affected); err != nil {
			return err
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
