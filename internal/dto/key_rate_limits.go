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

package dto

import (
	"context"
	"fmt"

	"aigate/internal/model"
)

// serviceModelNames 一次取回下游名目录（ID → 展示名），供按模型限流回显补名。
func serviceModelNames(ctx context.Context, store *model.Store) (map[uint]string, error) {
	rows, err := store.ListServiceModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("list service models: %w", err)
	}
	out := make(map[uint]string, len(rows))
	for i := range rows {
		out[rows[i].ID] = rows[i].Name
	}
	return out, nil
}

// keyModelRateLimitMaps 把限流行转成「下游名 → 上限」两张映射：只输出非零项，
// 名缺失的 ID 跳过；返回值恒非 nil（未配置时序列化成 {} 而不是 null）。
func keyModelRateLimitMaps(
	rows []model.APIKeyModelRateLimit,
	names map[uint]string,
) (map[string]int, map[string]int) {
	rpm := make(map[string]int)
	tpm := make(map[string]int)
	for _, row := range rows {
		name, ok := names[row.ServiceModelID]
		if !ok {
			continue
		}
		if row.RPMLimit != 0 {
			rpm[name] = row.RPMLimit
		}
		if row.TPMLimit != 0 {
			tpm[name] = row.TPMLimit
		}
	}
	return rpm, tpm
}
