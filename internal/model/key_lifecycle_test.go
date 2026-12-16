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

// 密钥生命周期单测：有效期字段、首次过期观测的幂等，以及删除模型时的 fallback 自动提升。

import (
	"testing"
	"time"

	"aigate/internal/model"
)

// TestAPIKey_ExpiryFieldsAndMarkIfFirst 覆盖：
// 有效期可设置与清除；MarkKeyExpiredIfFirst 只在首次返回 true 且保留首次观测时间。
func TestAPIKey_ExpiryFieldsAndMarkIfFirst(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	owner := mustCreateUser(t, store, "owner")
	key, _ := mustCreateAPIKey(t, store, owner.ID)

	past := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	updated, err := store.UpdateAPIKey(ctx, key.ID, map[string]any{"expires_at": past})
	if err != nil {
		t.Fatalf("UpdateAPIKey(set expires_at): %v", err)
	}
	if updated.ExpiresAt == nil || !updated.ExpiresAt.Equal(past) {
		t.Fatalf("ExpiresAt = %v, want %v", updated.ExpiresAt, past)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	first, err := store.MarkKeyExpiredIfFirst(ctx, key.ID, now)
	if err != nil {
		t.Fatalf("MarkKeyExpiredIfFirst(first): %v", err)
	}
	if !first {
		t.Fatal("first call should report first observation")
	}
	second, err := store.MarkKeyExpiredIfFirst(ctx, key.ID, now.Add(time.Second))
	if err != nil {
		t.Fatalf("MarkKeyExpiredIfFirst(second): %v", err)
	}
	if second {
		t.Fatal("second call must not report first observation")
	}

	got, err := store.GetAPIKeyByID(ctx, key.ID)
	if err != nil {
		t.Fatalf("GetAPIKeyByID: %v", err)
	}
	if got.ExpiredAt == nil || !got.ExpiredAt.Equal(now) {
		t.Fatalf("ExpiredAt = %v, want %v（首次观测时间必须保留）", got.ExpiredAt, now)
	}

	cleared, err := store.UpdateAPIKey(ctx, key.ID, map[string]any{"expires_at": nil, "expired_at": nil})
	if err != nil {
		t.Fatalf("UpdateAPIKey(clear): %v", err)
	}
	if cleared.ExpiresAt != nil || cleared.ExpiredAt != nil {
		t.Fatalf("cleared key = %+v, want nil ExpiresAt/ExpiredAt", cleared)
	}
}

// TestDeleteProviderModel_RemovesPriceSnapshots 覆盖删除上游模型的剩余语义：
// 价目快照与费率行随模型在同一事务内删除，密钥的下游模型绑定与关联边都不受影响
// （旧绑定池与 primary 提升已随 Task 12 删除；引用保护由 CountProviderModelTargets 承担）。
func TestDeleteProviderModel_RemovesPriceSnapshots(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	m := mustCreateProviderModel(t, store, "model-with-price")
	other := mustCreateProviderModel(t, store, "model-kept")
	svc := mustCreateServiceModel(t, store, "Price-Downstream")

	if err := store.CreateServiceModelTarget(ctx, &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: m.ID, Enabled: true,
	}); err != nil {
		t.Fatalf("create target: %v", err)
	}

	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	priceIDs := make(map[uint]uint, 2)
	for _, id := range []uint{m.ID, other.ID} {
		p := &model.AIModelPrice{ProviderModelID: id, Currency: "CNY", EffectiveAt: at}
		rates := []model.AIModelPriceRate{
			{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 100},
			{Component: "output", Period: "offpeak", ContextMinTokens: 128000, AmountNanos: 200},
		}
		if err := store.CreateProviderModelPrice(ctx, p, rates); err != nil {
			t.Fatalf("create price for %d: %v", id, err)
		}
		priceIDs[id] = p.ID
	}

	if err := store.DeleteProviderModel(ctx, m.ID); err != nil {
		t.Fatalf("DeleteProviderModel: %v", err)
	}

	if prices, err := store.ListProviderModelPriceSnapshots(ctx, m.ID); err != nil || len(prices) != 0 {
		t.Errorf("prices of the deleted model = %+v err=%v, want none", prices, err)
	}
	if prices, err := store.ListProviderModelPriceSnapshots(ctx, other.ID); err != nil || len(prices) != 1 || len(prices[0].Rates) != 2 {
		t.Errorf("prices of the kept model = %+v err=%v, want 1 with 2 rates", prices, err)
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", priceIDs[m.ID]); n != 0 {
		t.Errorf("rates of the deleted model = %d, want 0", n)
	}
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", priceIDs[other.ID]); n != 2 {
		t.Errorf("rates of the kept model = %d, want 2", n)
	}
	if _, err := store.GetProviderModel(ctx, m.ID); !model.IsNotFound(err) {
		t.Errorf("deleted model still readable: %v", err)
	}
}
