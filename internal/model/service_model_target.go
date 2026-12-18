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
	"time"

	"gorm.io/gorm"
)

// ErrNoUsableTarget 表示最具体档已命中，但档内没有可用候选（不降档到更宽作用域）。
var ErrNoUsableTarget = errors.New("no usable target in most specific scope")

// AIModelTarget 是 ai_model 的自关联边：router_id（下游模型）到 upstream_id（任意模型）。
// 四元组 (router_id, upstream_id, scope, scope_id) 唯一；
// 定序统一按 (priority, upstream_id)，同一档内 upstream_id 不重复。
//
// router_id 必须指向 model_type='down' 的行（CreateAIModelTarget 校验）；
// upstream_id 可以是 up 或 down 行（down 行参与递归路由，由数据面解析）。
type AIModelTarget struct {
	ID         uint   `gorm:"primaryKey"`
	RouterID   uint   `gorm:"not null;uniqueIndex:uk_ai_model_targets;index:idx_ai_model_targets_router_id"`
	UpstreamID uint   `gorm:"not null;uniqueIndex:uk_ai_model_targets;index:idx_ai_model_targets_upstream_id"`
	Scope      string `gorm:"size:16;not null;default:'global';uniqueIndex:uk_ai_model_targets"`
	ScopeID    uint   `gorm:"not null;default:0;uniqueIndex:uk_ai_model_targets;index:idx_ai_model_targets_scope_id"`
	Priority   int    `gorm:"not null;default:0"`
	// 不带 default 标签：显式 false 必须原样落库（GORM 会跳过带默认值的零值字段）。
	Enabled bool `gorm:"not null"`
	// AutoCreated 标记该边由自动创建/维护流程产生；删除上游时只自动清理此类边。
	// 不带 default 标签：显式 false 必须原样落库。
	AutoCreated bool      `gorm:"not null"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (AIModelTarget) TableName() string { return "ai_model_targets" }

// CreateAIModelTarget 创建关联边；router_id 必须是 down 行，upstream_id 必须指向存在的
// ai_model 行，作用域经 NormalizeRouterScope 规范化，四元组重复时原样返回唯一键冲突
// （调用方经 IsDuplicated 映射 409）。
//
// 存在性校验与插入在**同一事务**内：router 与 upstream 指向的行可能在并发删除，
// 分开查会让插入绕过校验（同 CreateServiceModel 的写法）。
func (s *Store) CreateAIModelTarget(ctx context.Context, t *AIModelTarget) error {
	scope, scopeID, err := NormalizeRouterScope(t.Scope, t.ScopeID)
	if err != nil {
		return err
	}
	t.Scope, t.ScopeID = scope, scopeID
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := ensureDownRouterExistsTx(tx, t.RouterID); err != nil {
			return err
		}
		if err := ensureUpstreamExistsTx(tx, t.UpstreamID); err != nil {
			return err
		}
		if err := tx.Create(t).Error; err != nil {
			return fmt.Errorf("create ai model target: %w", err)
		}
		return nil
	})
}

// ensureDownRouterExistsTx 校验 router_id 指向一条 down 行（up 行或不存在都拒绝为参数错误）。
func ensureDownRouterExistsTx(tx *gorm.DB, routerID uint) error {
	var n int64
	if err := tx.Model(&AIModel{}).
		Where("id = ? AND model_type = ?", routerID, AIModelKindDown).Count(&n).Error; err != nil {
		return fmt.Errorf("check ai model router: %w", err)
	}
	if n == 0 {
		return invalidInput("router must be a downstream model")
	}
	return nil
}

// ensureUpstreamExistsTx 校验 upstream_id 指向存在的 ai_model 行（up 或 down 均可）。
func ensureUpstreamExistsTx(tx *gorm.DB, upstreamID uint) error {
	var n int64
	if err := tx.Model(&AIModel{}).Where("id = ?", upstreamID).Count(&n).Error; err != nil {
		return fmt.Errorf("check ai model upstream: %w", err)
	}
	if n == 0 {
		return invalidInput("upstream model %d not found", upstreamID)
	}
	return nil
}

// GetAIModelTarget 按 ID 读取关联边。
func (s *Store) GetAIModelTarget(ctx context.Context, id uint) (*AIModelTarget, error) {
	var t AIModelTarget
	if err := s.db.WithContext(ctx).First(&t, id).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdateAIModelTarget 按字段更新关联边；作用域变更时重新规范化。
func (s *Store) UpdateAIModelTarget(
	ctx context.Context,
	id uint,
	fields map[string]any,
) (*AIModelTarget, error) {
	existing, err := s.GetAIModelTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	updates := copyUpdateFields(fields)
	merged := *existing
	if v, ok := updates["scope"]; ok {
		scope, err := fieldsString(v, "scope")
		if err != nil {
			return nil, err
		}
		merged.Scope, updates["scope"] = scope, scope
	}
	if v, ok := updates["scope_id"]; ok {
		scopeID, err := fieldsUint(v, "scope_id")
		if err != nil {
			return nil, err
		}
		merged.ScopeID, updates["scope_id"] = scopeID, scopeID
	}
	scope, scopeID, err := NormalizeRouterScope(merged.Scope, merged.ScopeID)
	if err != nil {
		return nil, err
	}
	updates["scope"], updates["scope_id"] = scope, scopeID
	if len(updates) > 0 {
		if err := s.db.WithContext(ctx).Model(&AIModelTarget{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return nil, fmt.Errorf("update ai model target: %w", err)
		}
	}
	return s.GetAIModelTarget(ctx, id)
}

// deleteAIModelTargetsByScope 删除某作用域下指向 targetID 的全部关联边，返回删除行数。
//
// 仅供删除被引用实体（密钥 / 用户 / 分组）的同一事务内调用：作用域 ID 会随自增回收复用，
// 悬空边会在新实体沿用旧 ID 时被 TargetsMatchScope 命中，劫持路由（Spec §7 / 裁决 34）。
func deleteAIModelTargetsByScope(db *gorm.DB, scope string, targetID uint) (int64, error) {
	res := db.Where("scope = ? AND scope_id = ?", scope, targetID).Delete(&AIModelTarget{})
	if res.Error != nil {
		return 0, fmt.Errorf("delete ai model targets for scope %q: %w", scope, res.Error)
	}
	return res.RowsAffected, nil
}

// DeleteAIModelTarget 删除关联边；不存在时返回 gorm.ErrRecordNotFound。
// 删除成功后若 router 是自动创建的下游模型且候选边归零，在同一事务内级联删除该下游模型。
// 返回被级联删除的自动下游模型 ID（未被删除时为 0）。
func (s *Store) DeleteAIModelTarget(ctx context.Context, id uint) (deletedServiceModelID uint, err error) {
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var edge AIModelTarget
		if err := tx.First(&edge, id).Error; err != nil {
			return err
		}
		res := tx.Where("id = ?", id).Delete(&AIModelTarget{})
		if res.Error != nil {
			return fmt.Errorf("delete ai model target: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		ids, err := deleteEmptyAutoServiceModelTx(tx, []uint{edge.RouterID})
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			deletedServiceModelID = ids[0]
		}
		return nil
	})
	return deletedServiceModelID, err
}

// ListAIModelTargets 列出某路由（down 行）的全部关联边，按 (priority, upstream_id) 排序。
func (s *Store) ListAIModelTargets(ctx context.Context, routerID uint) ([]AIModelTarget, error) {
	var rows []AIModelTarget
	if err := s.db.WithContext(ctx).Where("router_id = ?", routerID).
		Order("priority ASC, upstream_id ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list ai model targets: %w", err)
	}
	return rows, nil
}

// ServiceModelProtocols 批量返回每个下游服务模型（down 行）候选上游的 protocol_type 列表
// （去重，键为下游模型 ID，值为协议名）。
//
// 只沿 ai_model_targets 的一条边取 up 行的 protocol_type：down 候选（递归路由）不承载协议族，
// 不计入；没有候选边或候选全部为 down 行的下游模型对应空切片（调用方按 chat 兜底）。
// 一次查询完成，不按行 N+1。
func (s *Store) ServiceModelProtocols(ctx context.Context, serviceModelIDs []uint) (map[uint][]string, error) {
	out := make(map[uint][]string, len(serviceModelIDs))
	if len(serviceModelIDs) == 0 {
		return out, nil
	}
	type row struct {
		RouterID     uint
		ProtocolType string
	}
	var rows []row
	if err := s.db.WithContext(ctx).
		Table("ai_model_targets").
		Joins("JOIN ai_model ON ai_model.id = ai_model_targets.upstream_id").
		Where("ai_model_targets.router_id IN ? AND ai_model.model_type = ?", serviceModelIDs, AIModelKindUp).
		Distinct("ai_model_targets.router_id", "ai_model.protocol_type").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list service model protocols: %w", err)
	}
	for _, r := range rows {
		out[r.RouterID] = append(out[r.RouterID], r.ProtocolType)
	}
	return out, nil
}

// matchTargetsSelect 是 MatchTargets 的候选字段投影：
// down 行的 protocol_type 为空串，不能让候选 ModelType 变空；用 CASE 只在 up 行取协议值。
const matchTargetsSelect = "ai_model_targets.priority AS priority, ai_model_targets.scope AS scope," +
	" ai_model.id AS provider_model_id," +
	" CASE WHEN ai_model.model_type = 'down' THEN ai_model.id ELSE 0 END AS downstream_id," +
	" ai_model.model_id AS model_id," +
	" ai_model.model_name AS model_name, ai_model.provider AS provider," +
	" CASE WHEN ai_model.model_type = 'up' THEN ai_model.protocol_type ELSE '' END AS model_type," +
	" CASE WHEN ai_model.model_type = 'down' THEN 1 ELSE 0 END AS is_downstream," +
	" ai_model.currency AS currency, ai_model.context_window AS context_window," +
	" ai_model.rpm_limit AS rpm_limit, ai_model.tpm_limit AS tpm_limit"

// MatchTargets 分档取候选：按 key > user > group > global 找最具体档，只返回该档内
// 全部可用候选（targets.enabled 与上游行 enabled 都为真），按 (priority, upstream_id) 排序。
//
// 候选可指向 down 行（递归路由，由数据面解析，见 IsDownstream/DownstreamID）。
//
// 「档命中」= 该 scope 存在命中此密钥的边（不论 enabled）；命中即定档，
// 档内无可用候选返回 ErrNoUsableTarget，不再降档。
func (s *Store) MatchTargets(ctx context.Context, routerID uint, key *APIKey) ([]Candidate, error) {
	return s.matchTargets(ctx, routerID, key, false)
}

// MatchGlobalTargets 是递归路由（down 候选）用到的候选查询：只考虑 global 作用域，
// 不按请求密钥匹配 key/user/group 级边。
//
// 递归到的 down 候选不经过密钥绑定校验；若仍按请求密钥匹配 key/user 级边，等于把
// 「未绑定该下游的密钥也能命中其 key 级路由」的权限漏洞打开（Spec：递归到的 down
// 候选不再查密钥权限）。因此递归跳转固定只看 global 档。
func (s *Store) MatchGlobalTargets(ctx context.Context, routerID uint) ([]Candidate, error) {
	return s.matchTargets(ctx, routerID, nil, true)
}

// matchTargets 是 MatchTargets / MatchGlobalTargets 的公共实现；globalOnly=true 时
// 跳过 key/user/group 档，只在 global 档里取候选。
func (s *Store) matchTargets(ctx context.Context, routerID uint, key *APIKey, globalOnly bool) ([]Candidate, error) {
	edges, err := s.ListAIModelTargets(ctx, routerID)
	if err != nil {
		return nil, err
	}
	for _, scope := range targetScopesBySpecificity() {
		if globalOnly && scope != RouterScopeGlobal {
			continue
		}
		var ids []uint
		for _, t := range edges {
			if t.Scope == scope && (globalOnly || TargetsMatchScope(t, key)) {
				ids = append(ids, t.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		var out []Candidate
		err := s.db.WithContext(ctx).Model(&AIModelTarget{}).
			Joins("JOIN ai_model ON ai_model.id = ai_model_targets.upstream_id").
			Where("ai_model_targets.id IN ?", ids).
			Where("ai_model_targets.enabled = ? AND ai_model.enabled = ?", true, true).
			Select(matchTargetsSelect).
			Order("ai_model_targets.priority ASC, ai_model_targets.upstream_id ASC").
			Scan(&out).Error
		if err != nil {
			return nil, fmt.Errorf("match ai model targets: %w", err)
		}
		if len(out) == 0 {
			return nil, ErrNoUsableTarget
		}
		return out, nil
	}
	return nil, ErrNoUsableTarget
}
