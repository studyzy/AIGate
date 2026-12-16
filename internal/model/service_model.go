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
	"time"
)

// ServiceModel 下游对外模型服务：一个稳定的对外名 + 一份路由策略配置。
//
// Name 只作展示；NameKey 由 Name 归一化生成，是数据面唯一匹配键与唯一性口径。
// 对外能力声明仅供 /v1/models 展示，不参与网关强制。
type ServiceModel struct {
	ID          uint   `gorm:"primaryKey"`
	Name        string `gorm:"size:191;not null;default:''"`
	NameKey     string `gorm:"size:191;not null;default:'';uniqueIndex:uk_service_models_name_key"`
	DisplayName string `gorm:"size:191;not null;default:''"`
	Description string `gorm:"size:512;not null;default:''"`
	// 不带 default 标签：显式 false 必须原样落库（GORM 会跳过带默认值的零值字段）。
	Enabled bool `gorm:"not null"`
	// RoutingStrategy 是策略名，RoutingStrategyArgs 是策略私有配置 JSON。
	RoutingStrategy     string `gorm:"size:32;not null;default:''"`
	RoutingStrategyArgs string `gorm:"type:text;not null"`
	// 以下四项是纯能力声明，不参与任何网关判定。
	ContextWindow   int    `gorm:"not null;default:0"`
	MaxOutputTokens int    `gorm:"not null;default:0"`
	SupportsImage   bool   `gorm:"not null;default:false"`
	EffortLevels    string `gorm:"size:128;not null;default:''"`
	// AutoKey 是自动维护的路由实例归属键（sha256(provider+"\x00"+model_id) 的十六进制）；
	// 手工创建的路由实例为 NULL。唯一索引允许多个 NULL。
	AutoKey   *string   `gorm:"size:64;uniqueIndex:uk_service_models_auto_key"`
	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (ServiceModel) TableName() string { return "service_models" }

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
func (s *Store) CreateServiceModel(ctx context.Context, m *ServiceModel) error {
	m.NameKey = NormalizeServiceModelName(m.Name)
	if m.NameKey == "" {
		return invalidInput("service model name is required")
	}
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
func (s *Store) checkNameKeyUnique(ctx context.Context, selfID uint, nameKey string) error {
	var n int64
	q := s.db.WithContext(ctx).Model(&ServiceModel{}).Where("name_key = ?", nameKey)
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

// GetServiceModel 按 ID 读取下游模型。
func (s *Store) GetServiceModel(ctx context.Context, id uint) (*ServiceModel, error) {
	var m ServiceModel
	if err := s.db.WithContext(ctx).First(&m, id).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// GetServiceModelByNameKey 按归一化后的名字精确匹配下游模型。
func (s *Store) GetServiceModelByNameKey(ctx context.Context, nameKey string) (*ServiceModel, error) {
	var m ServiceModel
	if err := s.db.WithContext(ctx).Where("name_key = ?", NormalizeServiceModelName(nameKey)).First(&m).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// ListServiceModels 列出全部下游模型（按 ID 升序）。
func (s *Store) ListServiceModels(ctx context.Context) ([]ServiceModel, error) {
	var rows []ServiceModel
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list service models: %w", err)
	}
	return rows, nil
}

// UpdateServiceModel 按字段更新下游模型；fields 含 name 时同步重算 name_key 并校验撞名。
func (s *Store) UpdateServiceModel(ctx context.Context, id uint, fields map[string]any) (*ServiceModel, error) {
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
		if err := s.db.WithContext(ctx).Model(&ServiceModel{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			if IsDuplicated(err) {
				return nil, ErrNameKeyTaken
			}
			return nil, fmt.Errorf("update service model: %w", err)
		}
	}
	return s.GetServiceModel(ctx, id)
}
