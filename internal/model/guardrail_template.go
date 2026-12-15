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

	"gorm.io/gorm"
)

// CreateGuardrails 在单个事务里批量创建护栏（模板实例化用）。
//
// 调用方必须显式给出每个字段（尤其 Enabled=false）：Guardrail.Enabled 已无
// gorm default 标签，显式零值才不会被列默认值覆盖。事务中任意一条失败
// （含唯一键冲突）都会回滚此前插入的全部行，保证「要么全建、要么全不建」。
func (s *Store) CreateGuardrails(ctx context.Context, rows []Guardrail) error {
	if len(rows) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for i := range rows {
			if err := tx.Create(&rows[i]).Error; err != nil {
				return fmt.Errorf("create guardrail %q: %w", rows[i].Name, err)
			}
		}
		return nil
	})
}
