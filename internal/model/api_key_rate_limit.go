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

// APIKeyModelRateLimit 密钥 × 下游模型的限流配置：以 model_id 关联 ai_model 的 down 行，
// 下游名改名不影响配置；0 = 不限。Go 字段名保留 ServiceModelID 以匹配调用方口径。
type APIKeyModelRateLimit struct {
	ID             uint      `gorm:"primaryKey"`
	APIKeyID       uint      `gorm:"not null;uniqueIndex:uk_api_key_model_rate_limits"`
	ServiceModelID uint      `gorm:"column:model_id;not null;uniqueIndex:uk_api_key_model_rate_limits;index:idx_api_key_model_rate_limits_model_id"`
	RPMLimit       int       `gorm:"not null;default:0"` // 0 = 不限
	TPMLimit       int       `gorm:"not null;default:0"` // 0 = 不限
	CreatedAt      time.Time `gorm:"not null"`
	UpdatedAt      time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (APIKeyModelRateLimit) TableName() string { return "api_key_model_rate_limits" }

// GetAPIKeyModelRateLimit 按密钥与下游模型取配置。数据面热路径：未找到返回 (nil, nil)，
// 由调用方按「该模型未配置限流」处理，避免把 record-not-found 当成故障。
func (s *Store) GetAPIKeyModelRateLimit(
	ctx context.Context,
	keyID, serviceModelID uint,
) (*APIKeyModelRateLimit, error) {
	var row APIKeyModelRateLimit
	err := s.db.WithContext(ctx).
		Where("api_key_id = ? AND model_id = ?", keyID, serviceModelID).
		First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("get api key model rate limit: %w", err)
	}
	return &row, nil
}

// ListAPIKeyModelRateLimits 列出密钥的按模型限流配置（按下游模型 ID 升序）。
func (s *Store) ListAPIKeyModelRateLimits(ctx context.Context, keyID uint) ([]APIKeyModelRateLimit, error) {
	var rows []APIKeyModelRateLimit
	if err := s.db.WithContext(ctx).Where("api_key_id = ?", keyID).
		Order("model_id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list api key model rate limits: %w", err)
	}
	return rows, nil
}

// ListAPIKeyModelRateLimitsByKeyIDs 一次查询批量返回多个密钥的限流配置
// （keyID → 行列表，按下游模型 ID 升序）；列表接口据此避免 N+1。
func (s *Store) ListAPIKeyModelRateLimitsByKeyIDs(
	ctx context.Context,
	keyIDs []uint,
) (map[uint][]APIKeyModelRateLimit, error) {
	out := make(map[uint][]APIKeyModelRateLimit, len(keyIDs))
	if len(keyIDs) == 0 {
		return out, nil
	}
	var rows []APIKeyModelRateLimit
	if err := s.db.WithContext(ctx).Where("api_key_id IN ?", keyIDs).
		Order("api_key_id ASC, model_id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list api key model rate limits by key ids: %w", err)
	}
	for _, row := range rows {
		out[row.APIKeyID] = append(out[row.APIKeyID], row)
	}
	return out, nil
}

// ReplaceAPIKeyModelRateLimits 整体替换密钥的按模型限流配置（含空切片 → 清空）。
// 校验与写入都在同一事务：非法下游模型 ID 会把「删旧」一并回滚。
func (s *Store) ReplaceAPIKeyModelRateLimits(
	ctx context.Context,
	keyID uint,
	rows []APIKeyModelRateLimit,
) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("api_key_id = ?", keyID).Delete(&APIKeyModelRateLimit{}).Error; err != nil {
			return fmt.Errorf("clear api key model rate limits: %w", err)
		}
		now := time.Now()
		for _, row := range rows {
			if err := ensureServiceModelExists(tx, row.ServiceModelID); err != nil {
				return err
			}
			row.APIKeyID = keyID
			row.CreatedAt, row.UpdatedAt = now, now
			if err := tx.Create(&row).Error; err != nil {
				return fmt.Errorf("create api key model rate limit: %w", err)
			}
		}
		return nil
	})
}

// CreateAPIKeyWithServiceModelsAndRateLimits 创建密钥并在同一事务写入下游绑定与限流行。
// 限流行校验失败随密钥行一起回滚（见 createAPIKey）。
func (s *Store) CreateAPIKeyWithServiceModelsAndRateLimits(
	ctx context.Context,
	key *APIKey,
	serviceModelIDs []uint,
	rateLimits []APIKeyModelRateLimit,
) error {
	return s.createAPIKey(ctx, key, serviceModelIDs, rateLimits)
}
