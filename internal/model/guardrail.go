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
	"fmt"
	"time"

	"gorm.io/gorm"
)

// 护栏绑定的作用域。site 为站点级（全站生效，target_id 恒为 0），
// model / key 分别指向 ai_model.id（下游对外模型，裁决 37）与 api_keys.id。
//
// model 作用域刻意绑**下游**维度：护栏治理的是「下游模型访问」，下游名稳定，
// 换候选上游时绑定不变；绑上游会让同一条规则随路由漂移而失效。
const (
	GuardrailScopeSite  = "site"
	GuardrailScopeModel = "model"
	GuardrailScopeKey   = "key"
)

// validGuardrailScope 报告作用域是否合法。
func validGuardrailScope(scope string) bool {
	switch scope {
	case GuardrailScopeSite, GuardrailScopeModel, GuardrailScopeKey:
		return true
	}
	return false
}

// Guardrail 是一条护栏配置。
//
// Kind 决定 Config 的形状（keyword / llm_judge / decision_model / http ...），本层不解释内容；
// EventHooks 是 JSON 字符串数组（pre_call / post_call / logging_only 的子集）。
// FailureMode 刻意不给 default 标签：默认值按类型不同（见设计 §失败策略优先级），
// 由管理面写入时显式落值，避免 MySQL 侧列默认值与类型语义冲突。
type Guardrail struct {
	ID          uint      `gorm:"primaryKey"`
	Name        string    `gorm:"size:128;not null;default:'';uniqueIndex:uk_guardrails_name"`
	Kind        string    `gorm:"size:32;not null;default:''"`
	Enabled     bool      `gorm:"not null"`
	EventHooks  string    `gorm:"size:255;not null;default:''"`
	Action      string    `gorm:"size:16;not null;default:'block'"`
	FailureMode string    `gorm:"size:16;not null"`
	StreamMode  string    `gorm:"size:16;not null;default:'observe'"`
	TimeoutMS   int       `gorm:"not null;default:5000"`
	Config      string    `gorm:"type:text;not null"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

// GuardrailBinding 把一条护栏绑定到站点 / 模型 / 密钥。
// (guardrail_id, scope, target_id) 唯一；scope=site 时 target_id 恒为 0。
type GuardrailBinding struct {
	ID          uint      `gorm:"primaryKey"`
	GuardrailID uint      `gorm:"not null;default:0;uniqueIndex:uk_guardrail_binding,priority:1"`
	Scope       string    `gorm:"size:16;not null;default:'site';uniqueIndex:uk_guardrail_binding,priority:2;index:idx_guardrail_bindings_scope_target,priority:1"`
	TargetID    uint      `gorm:"not null;default:0;uniqueIndex:uk_guardrail_binding,priority:3;index:idx_guardrail_bindings_scope_target,priority:2"`
	Enabled     bool      `gorm:"not null"`
	CreatedAt   time.Time `gorm:"not null"`
}

// GuardrailRun 是一次护栏执行记录（异步写入，见设计 §可观测性与事件）。
// Detail 是结构化细节 JSON，禁止包含原文；Score 可空（keyword 等类型不产生分数）。
type GuardrailRun struct {
	ID            uint   `gorm:"primaryKey"`
	RequestID     string `gorm:"size:64;not null;default:'';index:idx_guardrail_runs_request"`
	APIKeyID      uint   `gorm:"not null;default:0"`
	UserID        uint   `gorm:"not null;default:0"`
	GroupID       uint   `gorm:"not null;default:0"`
	Model         string `gorm:"size:191;not null;default:''"`
	GuardrailID   uint   `gorm:"not null;default:0;index:idx_guardrail_runs_guardrail"`
	GuardrailName string `gorm:"size:128;not null;default:''"`
	Kind          string `gorm:"size:32;not null;default:''"`
	Stage         string `gorm:"size:16;not null;default:''"`
	Action        string `gorm:"size:16;not null;default:''"`
	LatencyMS     int    `gorm:"not null;default:0"`
	// Score 用指针表达「本类型不产生分数」。**刻意不给任何 gorm default 标签**：
	// 带 default 的字段会被 GORM 归入 FieldsWithDefaultDBValue，批量 INSERT 时 nil 元素
	// 被渲染成 SQL 关键字 DEFAULT，混合批次（keyword 无分数 + llm_judge 有分数，异步
	// writer 的必然形态）会直接报 `near "DEFAULT": syntax error`，整批记录丢失。
	// 指针本身就映射 NULL，无需标签。
	Score     *float64
	Detail    string    `gorm:"type:text;not null"`
	CreatedAt time.Time `gorm:"not null;index:idx_guardrail_runs_created"`
}

// GuardrailRunQuery 是运行记录列表的过滤与分页条件；零值字段表示不过滤，
// Start/End 是半开 UTC 区间 [Start, End) 的端点。
type GuardrailRunQuery struct {
	RequestID   string
	GuardrailID uint
	Action      string
	Start, End  time.Time
	Page        int
	PageSize    int
}

// CreateGuardrail 创建护栏（重名返回驱动唯一键冲突，调用方用 IsDuplicated 判定）。
//
// Enabled 字段刻意不给 gorm default 标签：带 default 的零值会被 GORM 的 INSERT 替换成
// 列默认值，显式 enabled=false（模板实例化要求恒停用）会被静默改回 true。
// SQL 侧仍保留 DEFAULT 1 供库外写入使用，本层写入永远显式带值。
func (s *Store) CreateGuardrail(ctx context.Context, g *Guardrail) error {
	if err := s.db.WithContext(ctx).Create(g).Error; err != nil {
		return fmt.Errorf("create guardrail: %w", err)
	}
	return nil
}

// GetGuardrail 按 ID 查询护栏（不存在时返回 gorm.ErrRecordNotFound，可用 IsNotFound 判定）。
func (s *Store) GetGuardrail(ctx context.Context, id uint) (*Guardrail, error) {
	var g Guardrail
	if err := s.db.WithContext(ctx).First(&g, id).Error; err != nil {
		return nil, err
	}
	return &g, nil
}

// GetGuardrailByName 按名字查询护栏（名字唯一）。
func (s *Store) GetGuardrailByName(ctx context.Context, name string) (*Guardrail, error) {
	var g Guardrail
	if err := s.db.WithContext(ctx).Where("name = ?", name).First(&g).Error; err != nil {
		return nil, err
	}
	return &g, nil
}

// ListGuardrails 列出全部护栏（按 ID 升序）；无数据时返回空切片。
func (s *Store) ListGuardrails(ctx context.Context) ([]Guardrail, error) {
	var rows []Guardrail
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list guardrails: %w", err)
	}
	return rows, nil
}

// UpdateGuardrail 按字段局部更新护栏并返回更新后的实体。
// 走 map 更新，显式零值（enabled=false / timeout_ms=0）不会被当作「未设置」。
func (s *Store) UpdateGuardrail(ctx context.Context, id uint, fields map[string]any) (*Guardrail, error) {
	if len(fields) > 0 {
		if err := s.db.WithContext(ctx).Model(&Guardrail{}).Where("id = ?", id).Updates(fields).Error; err != nil {
			return nil, fmt.Errorf("update guardrail: %w", err)
		}
	}
	return s.GetGuardrail(ctx, id)
}

// DeleteGuardrail 删除护栏及其全部绑定（单事务），避免留下悬空绑定。
func (s *Store) DeleteGuardrail(ctx context.Context, id uint) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("guardrail_id = ?", id).Delete(&GuardrailBinding{}).Error; err != nil {
			return fmt.Errorf("delete guardrail bindings: %w", err)
		}
		if err := tx.Delete(&Guardrail{}, id).Error; err != nil {
			return fmt.Errorf("delete guardrail: %w", err)
		}
		return nil
	})
}

// ReplaceGuardrailBindings 整体替换一条护栏的绑定（单事务先删后插）。
//
// 插入前校验（设计 §6.2）：scope ∈ site|model|key；site 的 target_id 必须为 0；
// model/key 的目标必须存在；同一护栏内 (scope,target_id) 不重复。
// 校验失败返回 ValidationError 且不改动已有绑定（事务回滚）。
func (s *Store) ReplaceGuardrailBindings(ctx context.Context, guardrailID uint, bindings []GuardrailBinding) error {
	if err := validateGuardrailBindings(bindings); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for i := range bindings {
			if err := ensureGuardrailTargetExists(tx, bindings[i]); err != nil {
				return err
			}
		}
		if err := tx.Where("guardrail_id = ?", guardrailID).Delete(&GuardrailBinding{}).Error; err != nil {
			return fmt.Errorf("clear guardrail bindings: %w", err)
		}
		for i := range bindings {
			row := bindings[i]
			row.ID = 0
			row.GuardrailID = guardrailID
			if err := tx.Create(&row).Error; err != nil {
				return fmt.Errorf("create guardrail binding: %w", err)
			}
			bindings[i] = row
		}
		return nil
	})
}

// ListGuardrailBindings 列出某条护栏的绑定（按 ID 升序）。
func (s *Store) ListGuardrailBindings(ctx context.Context, guardrailID uint) ([]GuardrailBinding, error) {
	var rows []GuardrailBinding
	if err := s.db.WithContext(ctx).
		Where("guardrail_id = ?", guardrailID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list guardrail bindings: %w", err)
	}
	return rows, nil
}

// ListAllGuardrailBindings 列出全部绑定（引擎快照加载用，一次取回避免 N+1）。
func (s *Store) ListAllGuardrailBindings(ctx context.Context) ([]GuardrailBinding, error) {
	var rows []GuardrailBinding
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list all guardrail bindings: %w", err)
	}
	return rows, nil
}

// guardrailRunInsertBatch 是批量写入运行记录时单条 INSERT 的最大行数：
// 调用方（异步 writer）已按批提交，这里再兜一层，避免一次拼出过长的语句。
const guardrailRunInsertBatch = 100

// CreateGuardrailRun 落一条运行记录（同步路径；CreatedAt 为空时由 GORM 补齐）。
func (s *Store) CreateGuardrailRun(ctx context.Context, r *GuardrailRun) error {
	if err := s.db.WithContext(ctx).Create(r).Error; err != nil {
		return fmt.Errorf("create guardrail run: %w", err)
	}
	return nil
}

// GetGuardrailRun 按自增 ID 查询单条运行记录（不存在时返回 gorm.ErrRecordNotFound，
// 调用方用 IsNotFound 判定）；供管理面运行记录详情接口使用。
func (s *Store) GetGuardrailRun(ctx context.Context, id uint) (*GuardrailRun, error) {
	var r GuardrailRun
	if err := s.db.WithContext(ctx).First(&r, id).Error; err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateGuardrailRuns 批量落运行记录（异步 writer 的刷写路径）；空批次为 no-op。
func (s *Store) CreateGuardrailRuns(ctx context.Context, runs []GuardrailRun) error {
	if len(runs) == 0 {
		return nil
	}
	if err := s.db.WithContext(ctx).CreateInBatches(&runs, guardrailRunInsertBatch).Error; err != nil {
		return fmt.Errorf("create guardrail runs: %w", err)
	}
	return nil
}

// ListGuardrailRuns 按条件分页查询运行记录（按 created_at 倒序，返回总数）。
func (s *Store) ListGuardrailRuns(ctx context.Context, q GuardrailRunQuery) ([]GuardrailRun, int64, error) {
	page, pageSize := q.Page, q.PageSize
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	base := s.db.WithContext(ctx).Model(&GuardrailRun{})
	if q.RequestID != "" {
		base = base.Where("request_id = ?", q.RequestID)
	}
	if q.GuardrailID != 0 {
		base = base.Where("guardrail_id = ?", q.GuardrailID)
	}
	if q.Action != "" {
		base = base.Where("action = ?", q.Action)
	}
	if !q.Start.IsZero() {
		base = base.Where("created_at >= ?", q.Start.UTC())
	}
	if !q.End.IsZero() {
		base = base.Where("created_at < ?", q.End.UTC())
	}
	// Count 走 clone：GORM 的 Count 会改写调用它的那条链的 SELECT 子句，
	// 运行记录是审计表，不让计数污染随后的 Find（也不给将来复用 base 的人留坑）。
	var total int64
	if err := base.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count guardrail runs: %w", err)
	}
	var rows []GuardrailRun
	if err := base.Order("created_at DESC, id DESC").
		Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("list guardrail runs: %w", err)
	}
	return rows, total, nil
}

// DeleteGuardrailRunsBefore 清理 cutoff 之前的运行记录（保留策略由配置驱动，默认不清理）。
func (s *Store) DeleteGuardrailRunsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res := s.db.WithContext(ctx).Where("created_at < ?", cutoff.UTC()).Delete(&GuardrailRun{})
	if res.Error != nil {
		return 0, fmt.Errorf("delete guardrail runs: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// guardrailBindingKey 是 (scope, target_id) 的去重键。
type guardrailBindingKey struct {
	scope    string
	targetID uint
}

// validateGuardrailBindings 校验绑定的静态约束（不查库）：作用域合法、site 的 target_id 为 0、
// model/key 的 target_id 非 0、同一护栏内 (scope,target_id) 不重复。
func validateGuardrailBindings(bindings []GuardrailBinding) error {
	seen := make(map[guardrailBindingKey]struct{}, len(bindings))
	for _, b := range bindings {
		if !validGuardrailScope(b.Scope) {
			return invalidInput("invalid guardrail binding scope %q", b.Scope)
		}
		if b.Scope == GuardrailScopeSite {
			if b.TargetID != 0 {
				return invalidInput("site guardrail binding must not have a target id")
			}
		} else if b.TargetID == 0 {
			return invalidInput("guardrail binding scope %q requires a target id", b.Scope)
		}
		key := guardrailBindingKey{scope: b.Scope, targetID: b.TargetID}
		if _, dup := seen[key]; dup {
			return invalidInput("duplicate guardrail binding: scope %q target %d", b.Scope, b.TargetID)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// ensureGuardrailTargetExists 校验 model/key 绑定的目标行存在（site 无需校验）。
//
// model 作用域的目标是 ai_model 的下游行（model_type='down'），不是上游行。
func ensureGuardrailTargetExists(tx *gorm.DB, b GuardrailBinding) error {
	switch b.Scope {
	case GuardrailScopeModel:
		return ensureServiceModelExists(tx, b.TargetID)
	case GuardrailScopeKey:
		var n int64
		if err := tx.Model(&APIKey{}).Where("id = ?", b.TargetID).Count(&n).Error; err != nil {
			return fmt.Errorf("check api key: %w", err)
		}
		if n == 0 {
			return invalidInput("api key %d not found", b.TargetID)
		}
	}
	return nil
}

// ensureServiceModelExists 校验下游模型存在（scope=model 的绑定目标；
// 也用于密钥绑定与限流的 model_id 校验）。
func ensureServiceModelExists(tx *gorm.DB, id uint) error {
	var n int64
	if err := tx.Model(&AIModel{}).Where("id = ? AND model_type = ?", id, AIModelKindDown).Count(&n).Error; err != nil {
		return fmt.Errorf("check service model: %w", err)
	}
	if n == 0 {
		return invalidInput("service model %d not found", id)
	}
	return nil
}
