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

package model_test

import (
	"reflect"
	"testing"

	"aigate/internal/model"
)

// TestProviderModelTableName 钉住上游模型的表名：GORM 默认按类型名复数化得到
// provider_models，但显式 TableName 才是契约（sql/init.sql 与裸 SQL 都按它写）。
func TestProviderModelTableName(t *testing.T) {
	if got := (model.ProviderModel{}).TableName(); got != "provider_models" {
		t.Fatalf("ProviderModel.TableName() = %q, want provider_models", got)
	}
}

// TestProviderModelHasNoSecretColumns 断言上游模型实体不再携带密钥类字段。
//
// 模型自带的 api_key 与「按上游自备密钥」开关在双通道删除后已无读写者：上游密钥只经
// credential_id 实时解析。两个字段与 sql/init.sql 的同名列必须一起消失，否则会留下列级
// 技术债并让「模型行不保存密钥」这一不变量在 schema 上不成立（列名见
// schema_parity_internal_test.go 的 TestInitSQLRenameIsComplete）。
func TestProviderModelHasNoSecretColumns(t *testing.T) {
	typ := reflect.TypeOf(model.ProviderModel{})
	for _, gone := range []string{"APIKey", "UserKeyRequired"} {
		if _, ok := typ.FieldByName(gone); ok {
			t.Errorf("ProviderModel still declares the removed field %q", gone)
		}
	}
}

// TestSchemaHasNoLegacyBindingTable 断言旧绑定表实体已不存在：密钥与模型的绑定只剩
// api_key_service_models（可见性）与 service_model_targets（路由边）。
func TestSchemaHasNoLegacyBindingTable(t *testing.T) {
	_, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	for _, gone := range []string{"api_key_" + "models", "model_" + "routers"} {
		var n int64
		if err := db.Raw(
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", gone,
		).Scan(&n).Error; err != nil {
			t.Fatalf("read sqlite_master: %v", err)
		}
		if n != 0 {
			t.Errorf("AutoMigrate still creates the removed table %q", gone)
		}
	}
}

func TestJoinEffortLevels(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"empty", nil, ""},
		{"sorted by ladder, not input order", []string{"high", "low", "medium"}, "low,medium,high"},
		{"case and spaces normalized", []string{" HIGH ", "Low"}, "low,high"},
		{"none sorts first", []string{"low", "none"}, "none,low"},
		{"blank entries dropped", []string{"", "low", "  "}, "low"},
		{"duplicates collapse", []string{"low", "low"}, "low"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := model.JoinEffortLevels(c.in); got != c.want {
				t.Fatalf("JoinEffortLevels(%v) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestSplitEffortLevels(t *testing.T) {
	if got := model.SplitEffortLevels(""); got == nil || len(got) != 0 {
		t.Fatalf("empty stored value must yield an empty non-nil slice, got %#v", got)
	}
	got := model.SplitEffortLevels("low, medium ,high")
	if len(got) != 3 || got[0] != "low" || got[1] != "medium" || got[2] != "high" {
		t.Fatalf("SplitEffortLevels = %#v", got)
	}
}

func TestValidateEffortLevels(t *testing.T) {
	if msg := model.ValidateEffortLevels([]string{"low", "medium", "high"}); msg != "" {
		t.Fatalf("valid levels rejected: %q", msg)
	}
	if msg := model.ValidateEffortLevels([]string{"LOW"}); msg != "" {
		t.Fatalf("uppercase level must be accepted: %q", msg)
	}
	if msg := model.ValidateEffortLevels(nil); msg != "" {
		t.Fatalf("empty list must be accepted: %q", msg)
	}
	if msg := model.ValidateEffortLevels([]string{"extreme"}); msg == "" {
		t.Fatal("unknown level must be rejected")
	}
	if msg := model.ValidateEffortLevels([]string{"low", "low"}); msg == "" {
		t.Fatal("duplicate level must be rejected")
	}
}
