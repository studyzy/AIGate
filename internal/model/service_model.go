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
	"math"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// ErrNameKeyTaken 表示归一化后的下游名已被占用。
var ErrNameKeyTaken = errors.New("service model name already taken")

// NormalizeServiceModelName 归一化下游名：小写、trim、'/' 与 ':' 等价 '-'。
// 与 name_key 的唯一性口径、数据面匹配口径完全一致。
func NormalizeServiceModelName(name string) string {
	return normalizeModelKey(name)
}

// copyUpdateFields 复制更新字段，避免把派生列写回调用方的 map。
func copyUpdateFields(fields map[string]any) map[string]any {
	out := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		out[k] = v
	}
	return out
}

// fieldsString 读取更新字段里的字符串；非字符串明确报错，不静默丢弃。
func fieldsString(v any, key string) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", invalidInput("invalid %s: expected string, got %T", key, v)
	}
	return s, nil
}

// fieldsUint 读取更新字段里的非负整数，兼容 JSON 解码常见的 float64/int 与数字字符串；
// 非法类型、负数、非整数与越界值明确报错。
func fieldsUint(v any, key string) (uint, error) {
	var n uint64
	switch x := v.(type) {
	case uint:
		n = uint64(x)
	case uint64:
		n = x
	case int:
		if x < 0 {
			return 0, invalidInput("%s must be >= 0", key)
		}
		n = uint64(x)
	case int64:
		if x < 0 {
			return 0, invalidInput("%s must be >= 0", key)
		}
		n = uint64(x)
	case float64:
		if x < 0 || x != math.Trunc(x) || x >= float64(^uint64(0)) {
			return 0, invalidInput("invalid %s: expected a non-negative integer, got %v", key, x)
		}
		n = uint64(x)
	case string:
		u, err := strconv.ParseUint(strings.TrimSpace(x), 10, strconv.IntSize)
		if err != nil {
			return 0, invalidInput("invalid %s %q", key, x)
		}
		return uint(u), nil
	default:
		return 0, invalidInput("invalid %s: expected unsigned integer, got %T", key, v)
	}
	if uint64(uint(n)) != n {
		return 0, invalidInput("%s is out of range", key)
	}
	return uint(n), nil
}

// CreateServiceModel 创建下游模型并生成 name_key；归一化撞名返回 ErrNameKeyTaken。
func (s *Store) CreateServiceModel(ctx context.Context, m *AIModel) error {
	m.NameKey = NormalizeServiceModelName(m.Name)
	if m.NameKey == "" {
		return invalidInput("service model name is required")
	}
	// 下游模型在单表里以 model_type='down' 落库：这是 checkNameKeyUnique 的过滤依据，
	// 也是数据面区分 up/down 的唯一判据。
	m.ModelType = AIModelKindDown
	if err := s.checkNameKeyUnique(ctx, 0, m.NameKey); err != nil {
		return err
	}
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		if IsDuplicated(err) {
			return ErrNameKeyTaken
		}
		return fmt.Errorf("create service model: %w", err)
	}
	return nil
}

// checkNameKeyUnique 校验 name_key 未被其他下游模型占用（自身除外）。
//
// 只比较 down 行：合并后 up 行的 name_key 恒为空串，不加 model_type 过滤会把所有 up 行
// 算成「同名占用」，任何创建都会撞名。库级唯一索引已移除（见 AIModel.NameKey 注释），
// 这条检查是 name_key 唯一性的唯一守卫，所有写 down 行的路径都必须经过它。
func (s *Store) checkNameKeyUnique(ctx context.Context, selfID uint, nameKey string) error {
	return checkNameKeyUniqueTx(s.db.WithContext(ctx), selfID, nameKey)
}

// checkNameKeyUniqueTx 与 checkNameKeyUnique 同口径，但跑在调用方的事务里：
// 自动路由实例的写入路径需要与同一事务内的其他写操作共享锁与快照。
func checkNameKeyUniqueTx(tx *gorm.DB, selfID uint, nameKey string) error {
	var n int64
	q := tx.Model(&AIModel{}).
		Where("name_key = ? AND model_type = ?", nameKey, AIModelKindDown)
	if selfID != 0 {
		q = q.Where("id <> ?", selfID)
	}
	if err := q.Count(&n).Error; err != nil {
		return fmt.Errorf("check service model name: %w", err)
	}
	if n > 0 {
		return ErrNameKeyTaken
	}
	return nil
}

// ErrNotDownstreamModel 表示命中的 ai_model 行不是下游模型（up 行）。
// 管理面据此把「种类不符」映射成 404（资源不在该视图里），而不是 500。
var ErrNotDownstreamModel = errors.New("not a downstream model")

// GetServiceModel 按 ID 读取下游模型；命中的行不是 down 行时返回 ErrNotDownstreamModel。
func (s *Store) GetServiceModel(ctx context.Context, id uint) (*AIModel, error) {
	var m AIModel
	if err := s.db.WithContext(ctx).First(&m, id).Error; err != nil {
		return nil, err
	}
	if !m.IsDown() {
		return nil, ErrNotDownstreamModel
	}
	return &m, nil
}

// GetServiceModelByNameKey 按归一化后的名字精确匹配下游模型（只匹配 down 行：
// up 行的 name_key 恒为空串，不过滤会把任意空名请求命中到 up 行）。
func (s *Store) GetServiceModelByNameKey(ctx context.Context, nameKey string) (*AIModel, error) {
	var m AIModel
	if err := s.db.WithContext(ctx).
		Where("name_key = ? AND model_type = ?", NormalizeServiceModelName(nameKey), AIModelKindDown).
		First(&m).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// ListServiceModels 列出全部下游模型（按 ID 升序）。
func (s *Store) ListServiceModels(ctx context.Context) ([]AIModel, error) {
	var rows []AIModel
	if err := s.db.WithContext(ctx).Where("model_type = ?", AIModelKindDown).
		Order("id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list service models: %w", err)
	}
	return rows, nil
}

// UpdateServiceModel 按字段更新下游模型；fields 含 name 时同步重算 name_key 并校验撞名。
func (s *Store) UpdateServiceModel(ctx context.Context, id uint, fields map[string]any) (*AIModel, error) {
	updates := copyUpdateFields(fields)
	// name_key 是只读派生列，只允许随 name 一起重算。
	delete(updates, "name_key")
	if v, ok := updates["name"]; ok {
		name, err := fieldsString(v, "name")
		if err != nil {
			return nil, err
		}
		nameKey := NormalizeServiceModelName(name)
		if nameKey == "" {
			return nil, invalidInput("service model name is required")
		}
		if err := s.checkNameKeyUnique(ctx, id, nameKey); err != nil {
			return nil, err
		}
		updates["name_key"] = nameKey
	}
	if len(updates) > 0 {
		if err := s.db.WithContext(ctx).Model(&AIModel{}).
			Where("id = ? AND model_type = ?", id, AIModelKindDown).
			Updates(updates).Error; err != nil {
			if IsDuplicated(err) {
				return nil, ErrNameKeyTaken
			}
			return nil, fmt.Errorf("update service model: %w", err)
		}
	}
	return s.GetServiceModel(ctx, id)
}
