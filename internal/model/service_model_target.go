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

// ServiceModelTarget 下游模型到上游模型的关联边，承载作用域与顺序元数据。
// 四元组 (service_model_id, provider_model_id, scope, scope_id) 唯一；
// 定序统一按 (priority, provider_model_id)，同一档内 provider_model_id 不重复。
type ServiceModelTarget struct {
	ID              uint   `gorm:"primaryKey"`
	ServiceModelID  uint   `gorm:"not null;uniqueIndex:uk_service_model_targets;index:idx_service_model_targets_service_model_id"`
	ProviderModelID uint   `gorm:"not null;uniqueIndex:uk_service_model_targets;index:idx_service_model_targets_provider_model_id"`
	Scope           string `gorm:"size:16;not null;default:'global';uniqueIndex:uk_service_model_targets"`
	ScopeID         uint   `gorm:"not null;default:0;uniqueIndex:uk_service_model_targets;index:idx_service_model_targets_scope_id"`
	Priority        int    `gorm:"not null;default:0"`
	// 不带 default 标签：显式 false 必须原样落库（GORM 会跳过带默认值的零值字段）。
	Enabled bool `gorm:"not null"`
	// AutoCreated 标记该边由自动创建/维护流程产生；删除上游时只自动清理此类边。
	// 不带 default 标签：显式 false 必须原样落库。
	AutoCreated bool      `gorm:"not null"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (ServiceModelTarget) TableName() string { return "service_model_targets" }

// CreateServiceModelTarget 创建关联边；作用域经 NormalizeRouterScope 规范化，
// 四元组重复时原样返回唯一键冲突（调用方经 IsDuplicated 映射 409）。
func (s *Store) CreateServiceModelTarget(ctx context.Context, t *ServiceModelTarget) error {
	scope, scopeID, err := NormalizeRouterScope(t.Scope, t.ScopeID)
	if err != nil {
		return err
	}
	t.Scope, t.ScopeID = scope, scopeID
	if err := s.db.WithContext(ctx).Create(t).Error; err != nil {
		return fmt.Errorf("create service model target: %w", err)
	}
	return nil
}

// GetServiceModelTarget 按 ID 读取关联边。
func (s *Store) GetServiceModelTarget(ctx context.Context, id uint) (*ServiceModelTarget, error) {
	var t ServiceModelTarget
	if err := s.db.WithContext(ctx).First(&t, id).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdateServiceModelTarget 按字段更新关联边；作用域变更时重新规范化。
func (s *Store) UpdateServiceModelTarget(
	ctx context.Context,
	id uint,
	fields map[string]any,
) (*ServiceModelTarget, error) {
	existing, err := s.GetServiceModelTarget(ctx, id)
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
		if err := s.db.WithContext(ctx).Model(&ServiceModelTarget{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return nil, fmt.Errorf("update service model target: %w", err)
		}
	}
	return s.GetServiceModelTarget(ctx, id)
}

// deleteServiceModelTargetsByScope 删除某作用域下指向 targetID 的全部关联边，返回删除行数。
//
// 仅供删除被引用实体（密钥 / 用户 / 分组）的同一事务内调用：作用域 ID 会随自增回收复用，
// 悬空边会在新实体沿用旧 ID 时被 TargetsMatchScope 命中，劫持路由（Spec §7 / 裁决 34）。
func deleteServiceModelTargetsByScope(db *gorm.DB, scope string, targetID uint) (int64, error) {
	res := db.Where("scope = ? AND scope_id = ?", scope, targetID).Delete(&ServiceModelTarget{})
	if res.Error != nil {
		return 0, fmt.Errorf("delete service model targets for scope %q: %w", scope, res.Error)
	}
	return res.RowsAffected, nil
}

// DeleteServiceModelTarget 删除关联边；不存在时返回 gorm.ErrRecordNotFound。
func (s *Store) DeleteServiceModelTarget(ctx context.Context, id uint) error {
	res := s.db.WithContext(ctx).Where("id = ?", id).Delete(&ServiceModelTarget{})
	if res.Error != nil {
		return fmt.Errorf("delete service model target: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// ListServiceModelTargets 列出某下游模型的全部关联边，按 (priority, provider_model_id) 排序。
func (s *Store) ListServiceModelTargets(ctx context.Context, serviceModelID uint) ([]ServiceModelTarget, error) {
	var rows []ServiceModelTarget
	if err := s.db.WithContext(ctx).Where("service_model_id = ?", serviceModelID).
		Order("priority ASC, provider_model_id ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list service model targets: %w", err)
	}
	return rows, nil
}

// MatchTargets 分档取候选：按 key > user > group > global 找最具体档，只返回该档内
// 全部可用候选（targets.enabled 与上游 enabled 都为真），按 (priority, provider_model_id) 排序。
//
// 「档命中」= 该 scope 存在命中此密钥的边（不论 enabled）；命中即定档，
// 档内无可用候选返回 ErrNoUsableTarget，不再降档。
func (s *Store) MatchTargets(ctx context.Context, serviceModelID uint, key *APIKey) ([]Candidate, error) {
	edges, err := s.ListServiceModelTargets(ctx, serviceModelID)
	if err != nil {
		return nil, err
	}
	for _, scope := range targetScopesBySpecificity() {
		var ids []uint
		for _, t := range edges {
			if t.Scope == scope && TargetsMatchScope(t, key) {
				ids = append(ids, t.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		var out []Candidate
		err := s.db.WithContext(ctx).Model(&ServiceModelTarget{}).
			Joins("JOIN provider_models ON provider_models.id = service_model_targets.provider_model_id").
			Where("service_model_targets.id IN ?", ids).
			Where("service_model_targets.enabled = ? AND provider_models.enabled = ?", true, true).
			Select("service_model_targets.priority AS priority, service_model_targets.scope AS scope," +
				" provider_models.id AS provider_model_id, provider_models.model_id AS model_id," +
				" provider_models.model_name AS model_name, provider_models.provider AS provider," +
				" provider_models.model_type AS model_type, provider_models.currency AS currency," +
				" provider_models.context_window AS context_window," +
				" provider_models.rpm_limit AS rpm_limit, provider_models.tpm_limit AS tpm_limit").
			Order("service_model_targets.priority ASC, service_model_targets.provider_model_id ASC").
			Scan(&out).Error
		if err != nil {
			return nil, fmt.Errorf("match service model targets: %w", err)
		}
		if len(out) == 0 {
			return nil, ErrNoUsableTarget
		}
		return out, nil
	}
	return nil, ErrNoUsableTarget
}
