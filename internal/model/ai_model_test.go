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

// 白盒单测：ai_model 单表的列形状。
//
// 合并后上下游两张旧表不复存在，全部列收敛到 ai_model：
// model_type 区分上下游（up/down），协议列叫 protocol_type。
// 直接用 PRAGMA 读 SQLite 侧的真实表/列，避免「模型改了、init.sql 没改」静默漏过。

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// modelTableColumns 返回 AutoMigrate 建出的某张表的列集合（表不存在时返回空集合）。
func modelTableColumns(t *testing.T, store *Store, table string) map[string]bool {
	t.Helper()
	return modelTables(t, store)[table]
}

// modelTableExists 报告 AutoMigrate 是否建出了某张表。
func modelTableExists(t *testing.T, store *Store, table string) bool {
	t.Helper()
	_, ok := modelTables(t, store)[table]
	return ok
}

// TestAIModelTableShape 钉住合并后的表形状：新列都在、旧表都不在。
func TestAIModelTableShape(t *testing.T) {
	store, err := Open(DBTypeSQLite, "file:"+filepath.Join(t.TempDir(), "shape.db")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	cols := modelTableColumns(t, store, "ai_model")
	for _, col := range []string{
		"model_type", "protocol_type", "name_key", "routing_strategy", "url", "credential_id",
	} {
		if !cols[col] {
			t.Errorf("ai_model lacks column %s", col)
		}
	}
	for _, old := range []string{"provider_models", "service_models"} { // renamed:asserts-absence
		if modelTableExists(t, store, old) {
			t.Errorf("legacy table %s still exists", old)
		}
	}
}

// TestAIModelDownRowKeepsEmptyProtocolType 钉住递归解析的判定依据：
// down 行的 protocol_type 必须落库为空串，不能被零值默认写成 openai-completions。
// 这是模型层 tag 的契约（去掉 gorm default 标签），而不是写入路径的约定。
func TestAIModelDownRowKeepsEmptyProtocolType(t *testing.T) {
	store, err := Open(DBTypeSQLite, "file:"+filepath.Join(t.TempDir(), "kind.db")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	down := AIModel{
		ModelType: AIModelKindDown, Name: "svc", NameKey: "svc", Enabled: true,
		RoutingStrategy: "simple-shuffle", RoutingStrategyArgs: "{}",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := store.db.Create(&down).Error; err != nil {
		t.Fatalf("create down: %v", err)
	}
	var downProtocol string
	if err := store.db.Raw("SELECT protocol_type FROM ai_model WHERE id = ?", down.ID).
		Scan(&downProtocol).Error; err != nil {
		t.Fatalf("read down protocol_type: %v", err)
	}
	if downProtocol != "" {
		t.Errorf("down row protocol_type = %q, want empty string", downProtocol)
	}
}

// TestAIModelMultipleUpRowsAllowed 钉住合并表的关键约束取舍：
// up 行的 name_key 恒为空串，库级唯一索引会挡住第二条 up 行，因此 name_key 不做库级唯一；
// 唯一性由 store 层 checkNameKeyUnique 只按 down 行校验（见 ai_model.go 的 NameKey 注释）。
func TestAIModelMultipleUpRowsAllowed(t *testing.T) {
	store, err := Open(DBTypeSQLite, "file:"+filepath.Join(t.TempDir(), "up.db")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	for _, modelID := range []string{"m1", "m2"} {
		up := AIModel{
			ModelType: AIModelKindUp, Provider: "p", ModelID: modelID, ModelName: modelID,
			Enabled: true, ProtocolType: ModelTypeOpenAI,
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
		if err := store.CreateProviderModel(context.Background(), &up); err != nil {
			t.Fatalf("create up row %q: %v", modelID, err)
		}
	}
}
