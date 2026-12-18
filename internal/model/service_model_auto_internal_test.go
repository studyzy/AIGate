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

// 白盒单测：deleteEmptyAutoServiceModelTx 在同一事务内级联删除候选边归零的自动下游模型。
//
// 必须断内部实现而非黑盒断言的理由：助手是 unexported 的事务内函数，其调用方
// （DeleteProviderModel / DeleteProviderModelGroup / DeleteAIModelTarget）的事务边界
// 与「先删自动边、再按剩余边判定」的判定只有在事务内直接调用才能钉住。

import (
	"context"
	"testing"

	"gorm.io/gorm"
)

func TestDeleteEmptyAutoServiceModelTx(t *testing.T) {
	ctx := context.Background()

	t.Run("auto service model with zero edges is deleted", func(t *testing.T) {
		store := newInternalTestStore(t)
		m := &AIModel{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1",
			ProtocolType: ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
		if err := store.CreateProviderModelWithAutoServiceModel(ctx, m, nil); err != nil {
			t.Fatalf("create provider model: %v", err)
		}
		svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
		if err != nil {
			t.Fatalf("get auto service: %v", err)
		}
		if err := store.db.Where("router_id = ?", svc.ID).Delete(&AIModelTarget{}).Error; err != nil {
			t.Fatalf("clear targets: %v", err)
		}
		var ids []uint
		if err := store.db.Transaction(func(tx *gorm.DB) error {
			var e error
			ids, e = deleteEmptyAutoServiceModelTx(tx, []uint{svc.ID})
			return e
		}); err != nil {
			t.Fatalf("deleteEmptyAutoServiceModelTx: %v", err)
		}
		if len(ids) != 1 || ids[0] != svc.ID {
			t.Fatalf("deleted ids = %v, want [%d]", ids, svc.ID)
		}
		if _, err := store.GetServiceModel(ctx, svc.ID); err == nil {
			t.Fatal("auto service model should be deleted")
		}
	})

	t.Run("manual service model is kept", func(t *testing.T) {
		store := newInternalTestStore(t)
		svc := &AIModel{Name: "manual", NameKey: "manual", Enabled: true}
		if err := store.CreateServiceModel(ctx, svc); err != nil {
			t.Fatalf("create manual service model: %v", err)
		}
		var ids []uint
		if err := store.db.Transaction(func(tx *gorm.DB) error {
			var e error
			ids, e = deleteEmptyAutoServiceModelTx(tx, []uint{svc.ID})
			return e
		}); err != nil {
			t.Fatalf("deleteEmptyAutoServiceModelTx: %v", err)
		}
		if len(ids) != 0 {
			t.Fatalf("manual service model should not be deleted, got %v", ids)
		}
		if _, err := store.GetServiceModel(ctx, svc.ID); err != nil {
			t.Fatalf("manual service model should remain: %v", err)
		}
	})

	t.Run("service model with incoming edge is kept", func(t *testing.T) {
		store := newInternalTestStore(t)
		m := &AIModel{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1",
			ProtocolType: ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
		if err := store.CreateProviderModelWithAutoServiceModel(ctx, m, nil); err != nil {
			t.Fatalf("create provider model: %v", err)
		}
		svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
		if err != nil {
			t.Fatalf("get auto service: %v", err)
		}
		other := &AIModel{Name: "other", NameKey: "other", Enabled: true}
		if err := store.CreateServiceModel(ctx, other); err != nil {
			t.Fatalf("create other service model: %v", err)
		}
		if err := store.CreateAIModelTarget(ctx, &AIModelTarget{
			RouterID: other.ID, UpstreamID: svc.ID, Scope: RouterScopeGlobal, Enabled: true,
		}); err != nil {
			t.Fatalf("create incoming target: %v", err)
		}
		if err := store.db.Where("router_id = ?", svc.ID).Delete(&AIModelTarget{}).Error; err != nil {
			t.Fatalf("clear targets: %v", err)
		}
		var ids []uint
		if err := store.db.Transaction(func(tx *gorm.DB) error {
			var e error
			ids, e = deleteEmptyAutoServiceModelTx(tx, []uint{svc.ID})
			return e
		}); err != nil {
			t.Fatalf("deleteEmptyAutoServiceModelTx: %v", err)
		}
		if len(ids) != 0 {
			t.Fatalf("service model with incoming edge should be kept, got %v", ids)
		}
		if _, err := store.GetServiceModel(ctx, svc.ID); err != nil {
			t.Fatalf("service model should remain: %v", err)
		}
	})
}
