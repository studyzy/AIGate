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
	"errors"
	"sync"
	"testing"
	"time"

	"aigate/internal/model"
)

func mustCreatePM(t *testing.T, store *model.Store, provider, modelID string, credID uint, quotaDay int, useUpstreamCost bool) *model.ProviderModel {
	t.Helper()
	m := &model.ProviderModel{
		Provider: provider, ModelID: modelID, ModelName: modelID,
		URL: "https://up.example/v1", CredentialID: credID, ModelType: "openai-completions",
		BillingMode: "per_token", QuotaDay: quotaDay, Enabled: true, UseUpstreamCost: useUpstreamCost,
	}
	if err := store.CreateProviderModel(testCtx(), m); err != nil {
		t.Fatalf("CreateProviderModel: %v", err)
	}
	// GORM 会跳过带 default 标签的零值字段，这里补写回请求的零值以构造真实代表行。
	if quotaDay == 0 || !useUpstreamCost {
		updated, err := store.UpdateProviderModel(testCtx(), m.ID, map[string]any{
			"quota_day": quotaDay, "use_upstream_cost": useUpstreamCost,
		})
		if err != nil {
			t.Fatalf("UpdateProviderModel: %v", err)
		}
		return updated
	}
	return m
}

func TestProviderModelGroup_CreateUpdateDelete(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.ProviderModel{
		{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1, ModelType: "openai-completions", QuotaDay: 0, Enabled: true, UseUpstreamCost: false},
		{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 2, ModelType: "openai-completions", QuotaDay: 0, Enabled: true, UseUpstreamCost: false},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, map[string]any{"quota_day": 0, "use_upstream_cost": false}); err != nil {
		t.Fatalf("CreateProviderModelGroup: %v", err)
	}
	if rows[0].ID == 0 || rows[1].ID == 0 || rows[0].ID == rows[1].ID {
		t.Fatalf("ids not backfilled: %d %d", rows[0].ID, rows[1].ID)
	}
	// 创建组会自动 ensure 自动路由实例与自动候选边；本用例只验证组/价目生命周期，
	// 先移除自动实例，让组删除走无引用路径（自动边清理不在本用例范围）。
	autoSvc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("GetServiceModelByNameKey: %v", err)
	}
	if err := store.DeleteServiceModel(ctx, autoSvc.ID); err != nil {
		t.Fatalf("DeleteServiceModel: %v", err)
	}
	group, err := store.ListProviderModelGroup(ctx, rows[0].ID)
	if err != nil || len(group) != 2 {
		t.Fatalf("ListProviderModelGroup = %v len=%d", err, len(group))
	}
	if group[0].QuotaDay != 0 || group[0].UseUpstreamCost {
		t.Fatalf("zero-value patch not persisted: %+v", group[0])
	}

	updated, err := store.UpdateProviderModelGroup(ctx, rows[0].ID, map[string]any{"model_name": "Renamed", "context_window": 128000})
	if err != nil || len(updated) != 2 {
		t.Fatalf("UpdateProviderModelGroup = %v len=%d", err, len(updated))
	}
	for _, r := range updated {
		if r.ModelName != "Renamed" || r.ContextWindow != 128000 {
			t.Fatalf("group update not applied: %+v", r)
		}
	}

	p := model.AIModelPrice{
		Currency: "USD", EffectiveAt: time.Now().UTC().Add(-time.Hour), PeakHours: "{}",
		BaseOutputNanos: 123,
	}
	rates := []model.AIModelPriceRate{{Component: "output", Period: "peak", ContextMinTokens: 0, AmountNanos: 456}}
	priced, err := store.CreateProviderModelPriceGroup(ctx, rows[0].ID, p, rates)
	if err != nil || len(priced) != 2 {
		t.Fatalf("CreateProviderModelPriceGroup = %v len=%d", err, len(priced))
	}
	priceIDs := make([]uint, 0, len(priced))
	for _, r := range priced {
		snaps, err := store.ListProviderModelPriceSnapshots(ctx, r.ID)
		if err != nil || len(snaps) != 1 || snaps[0].Price.BaseOutputNanos != 123 ||
			len(snaps[0].Rates) != 1 || snaps[0].Rates[0].AmountNanos != 456 {
			t.Fatalf("row %d snapshots = %+v err=%v", r.ID, snaps, err)
		}
		priceIDs = append(priceIDs, snaps[0].Price.ID)
	}
	if _, err := store.DeleteProviderModelPriceGroup(ctx, rows[0].ID, priceIDs[0]); err != nil {
		t.Fatalf("DeleteProviderModelPriceGroup: %v", err)
	}
	for _, pid := range priceIDs {
		if rates, err := store.ListAIModelPriceRates(ctx, pid); err != nil || len(rates) != 0 {
			t.Fatalf("price %d rates after group delete = %+v err=%v", pid, rates, err)
		}
	}
	for _, r := range priced {
		snaps, err := store.ListProviderModelPriceSnapshots(ctx, r.ID)
		if err != nil || len(snaps) != 0 {
			t.Fatalf("row %d price not deleted: %+v err=%v", r.ID, snaps, err)
		}
	}

	deleted, err := store.DeleteProviderModelGroup(ctx, rows[0].ID)
	if err != nil || len(deleted) != 2 {
		t.Fatalf("DeleteProviderModelGroup = %v deleted=%v", err, deleted)
	}
	if _, err := store.GetProviderModel(ctx, rows[0].ID); err == nil {
		t.Fatal("model rows should be deleted")
	}
}

func TestProviderModelGroup_UpdateRejectsIdentityFields(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rep := mustCreatePM(t, store, "p", "m", 1, -1, true)
	for _, fields := range []map[string]any{
		{"provider": "x"},
		{"Provider": "x"},
		{"model_id": "y"},
		{"ModelID": "y"},
		{"provider": "x", "model_name": "Renamed"},
	} {
		if _, err := store.UpdateProviderModelGroup(ctx, rep.ID, fields); !errors.Is(err, model.ErrProviderModelGroupImmutableField) {
			t.Fatalf("UpdateProviderModelGroup(%v) err = %v, want ErrProviderModelGroupImmutableField", fields, err)
		}
	}
	group, err := store.ListProviderModelGroup(ctx, rep.ID)
	if err != nil || len(group) != 1 {
		t.Fatalf("ListProviderModelGroup = %v len=%d", err, len(group))
	}
	if group[0].Provider != "p" || group[0].ModelID != "m" || group[0].ModelName != "m" {
		t.Fatalf("rows changed after rejected update: %+v", group[0])
	}
}

func TestProviderModelGroup_AddVariantCopiesConfigAndPrice(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rep := mustCreatePM(t, store, "p", "m", 1, 0, false)
	oldCreatedAt := time.Now().UTC().Add(-24 * time.Hour)
	if _, err := store.CreateProviderModelPriceGroup(ctx, rep.ID, model.AIModelPrice{
		Currency: "USD", EffectiveAt: time.Now().UTC().Add(-time.Hour), PeakHours: "{}", BaseOutputNanos: 99, CreatedAt: oldCreatedAt,
	}, []model.AIModelPriceRate{{Component: "output", Period: "", AmountNanos: 88}}); err != nil {
		t.Fatalf("create price: %v", err)
	}
	created, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	if created.CredentialID != 2 || created.URL != rep.URL || created.ModelName != rep.ModelName || created.QuotaDay != 0 || created.UseUpstreamCost {
		t.Fatalf("variant copied fields = %+v", created)
	}
	snaps, _ := store.ListProviderModelPriceSnapshots(ctx, created.ID)
	if len(snaps) != 1 || snaps[0].Price.BaseOutputNanos != 99 ||
		len(snaps[0].Rates) != 1 || snaps[0].Rates[0].AmountNanos != 88 {
		t.Fatalf("variant price copy = %+v", snaps)
	}
	if !snaps[0].Price.CreatedAt.After(oldCreatedAt) {
		t.Fatalf("variant price CreatedAt = %v, want fresh after %v", snaps[0].Price.CreatedAt, oldCreatedAt)
	}
	if _, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true); !errors.Is(err, model.ErrProviderModelVariantExists) {
		t.Fatalf("duplicate variant err = %v, want ErrProviderModelVariantExists", err)
	}
}

func TestProviderModelGroup_AddVariantConcurrentDifferentRows(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rep := mustCreatePM(t, store, "p", "m", 1, -1, true)
	second, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true)
	if err != nil {
		t.Fatalf("seed variant: %v", err)
	}
	rowIDs := []uint{rep.ID, second.ID}
	start := make(chan struct{})
	errs := make([]error, len(rowIDs))
	var wg sync.WaitGroup
	for i, rowID := range rowIDs {
		wg.Add(1)
		go func(i int, rowID uint) {
			defer wg.Done()
			<-start
			_, errs[i] = store.AddProviderModelVariant(ctx, rowID, 3, "", true)
		}(i, rowID)
	}
	close(start)
	wg.Wait()
	success, duplicate := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, model.ErrProviderModelVariantExists):
			duplicate++
		default:
			t.Fatalf("unexpected concurrent variant error: %v", err)
		}
	}
	if success != 1 || duplicate != 1 {
		t.Fatalf("concurrent add variant: success=%d duplicate=%d errs=%v, want 1/1", success, duplicate, errs)
	}
	group, err := store.ListProviderModelGroup(ctx, rep.ID)
	if err != nil || len(group) != 3 {
		t.Fatalf("ListProviderModelGroup = %v len=%d, want 3", err, len(group))
	}
}

func TestProviderModelGroup_DeleteRefusesReferenced(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rep := mustCreatePM(t, store, "p", "m", 1, -1, true)
	variant, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true)
	if err != nil {
		t.Fatalf("add variant: %v", err)
	}
	// 变体创建会自动 ensure 自动实例与自动边；移除自动实例，只保留手工引用断言计数。
	autoSvc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("GetServiceModelByNameKey: %v", err)
	}
	if err := store.DeleteServiceModel(ctx, autoSvc.ID); err != nil {
		t.Fatalf("DeleteServiceModel: %v", err)
	}
	svc := &model.ServiceModel{Name: "svc", NameKey: "svc", RoutingStrategy: "decision", Enabled: true}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	if err := store.CreateServiceModelTarget(ctx, &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: variant.ID, Scope: model.RouterScopeGlobal, Enabled: true,
	}); err != nil {
		t.Fatalf("create target: %v", err)
	}
	_, err = store.DeleteProviderModelGroup(ctx, rep.ID)
	var refErr *model.ProviderModelGroupTargetRefsError
	if !errors.As(err, &refErr) || refErr.Count != 1 {
		t.Fatalf("delete referenced group err = %v", err)
	}
	if _, err := store.GetProviderModel(ctx, rep.ID); err != nil {
		t.Fatalf("group row should survive refused delete: %v", err)
	}
}

func TestProviderModelGroup_CurrentPrices(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	a := mustCreatePM(t, store, "p", "a", 1, -1, true)
	b := mustCreatePM(t, store, "p", "b", 1, -1, true)
	now := time.Now().UTC()
	if _, err := store.CreateProviderModelPriceGroup(ctx, a.ID, model.AIModelPrice{
		Currency: "USD", EffectiveAt: now.Add(-time.Hour), PeakHours: "{}", BaseOutputNanos: 10,
	}, []model.AIModelPriceRate{{Component: "output", Period: "", AmountNanos: 101}}); err != nil {
		t.Fatalf("price a: %v", err)
	}
	if _, err := store.CreateProviderModelPriceGroup(ctx, b.ID, model.AIModelPrice{
		Currency: "USD", EffectiveAt: now.Add(time.Hour), PeakHours: "{}", BaseOutputNanos: 20,
	}, nil); err != nil {
		t.Fatalf("price b: %v", err)
	}
	got, err := store.ListProviderModelCurrentPrices(ctx, []uint{a.ID, b.ID}, now)
	if err != nil {
		t.Fatalf("ListProviderModelCurrentPrices: %v", err)
	}
	if len(got) != 1 || got[a.ID].Price.BaseOutputNanos != 10 ||
		len(got[a.ID].Rates) != 1 || got[a.ID].Rates[0].AmountNanos != 101 {
		t.Fatalf("current prices = %+v", got)
	}
}

// TestProviderModelGroup_CurrentPricesNonUTCAndHistory 覆盖非 UTC 的 now 不误选未来价目，
// 且多条历史价目中取最新生效的一条。
func TestProviderModelGroup_CurrentPricesNonUTCAndHistory(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	a := mustCreatePM(t, store, "p", "cst", 1, -1, true)
	now := time.Now().UTC()
	for _, p := range []model.AIModelPrice{
		{Currency: "USD", EffectiveAt: now.Add(-2 * time.Hour), PeakHours: "{}", BaseOutputNanos: 10},
		{Currency: "USD", EffectiveAt: now.Add(-time.Hour), PeakHours: "{}", BaseOutputNanos: 20},
		{Currency: "USD", EffectiveAt: now.Add(time.Hour), PeakHours: "{}", BaseOutputNanos: 30},
	} {
		p.ProviderModelID = a.ID
		if err := store.CreateProviderModelPrice(ctx, &p, nil); err != nil {
			t.Fatalf("create price: %v", err)
		}
	}
	cstNow := time.Now().In(time.FixedZone("CST", 8*3600))
	got, err := store.ListProviderModelCurrentPrices(ctx, []uint{a.ID}, cstNow)
	if err != nil {
		t.Fatalf("ListProviderModelCurrentPrices: %v", err)
	}
	if len(got) != 1 || got[a.ID].Price.BaseOutputNanos != 20 {
		t.Fatalf("current prices with non-UTC now = %+v, want latest past snapshot (20)", got)
	}
}

// TestProviderModelGroup_AddVariantCopiesAllPriceSnapshots 覆盖添加变体复制代表行的全部
// 价目快照（含尚未生效的未来快照及各自费率行），避免组级纠错/删除在变体上漏掉快照。
func TestProviderModelGroup_AddVariantCopiesAllPriceSnapshots(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	now := time.Now().UTC()

	rep := mustCreatePM(t, store, "p", "future-only", 1, 0, false)
	future := model.AIModelPrice{
		ProviderModelID: rep.ID, Currency: "USD", EffectiveAt: now.Add(time.Hour), PeakHours: "{}", BaseOutputNanos: 50,
	}
	if err := store.CreateProviderModelPrice(ctx, &future,
		[]model.AIModelPriceRate{{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 51}}); err != nil {
		t.Fatalf("create future price: %v", err)
	}
	variant, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	snaps, err := store.ListProviderModelPriceSnapshots(ctx, variant.ID)
	if err != nil {
		t.Fatalf("ListProviderModelPriceSnapshots: %v", err)
	}
	if len(snaps) != 1 || snaps[0].Price.BaseOutputNanos != 50 ||
		len(snaps[0].Rates) != 1 || snaps[0].Rates[0].AmountNanos != 51 {
		t.Fatalf("variant did not copy future snapshot with rates: %+v", snaps)
	}

	rep2 := mustCreatePM(t, store, "p", "past-and-future", 1, 0, false)
	for _, p := range []model.AIModelPrice{
		{ProviderModelID: rep2.ID, Currency: "USD", EffectiveAt: now.Add(-time.Hour), PeakHours: "{}", BaseOutputNanos: 10},
		{ProviderModelID: rep2.ID, Currency: "USD", EffectiveAt: now.Add(time.Hour), PeakHours: "{}", BaseOutputNanos: 50},
	} {
		p := p
		if err := store.CreateProviderModelPrice(ctx, &p, nil); err != nil {
			t.Fatalf("create price: %v", err)
		}
	}
	variant2, err := store.AddProviderModelVariant(ctx, rep2.ID, 3, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	snaps2, err := store.ListProviderModelPriceSnapshots(ctx, variant2.ID)
	if err != nil {
		t.Fatalf("ListProviderModelPriceSnapshots: %v", err)
	}
	if len(snaps2) != 2 {
		t.Fatalf("variant copied snapshots = %+v, want both past and future", snaps2)
	}
	got := map[int64]bool{}
	for _, s := range snaps2 {
		got[s.Price.BaseOutputNanos] = true
	}
	if !got[10] || !got[50] {
		t.Fatalf("variant copied snapshots = %+v, want past (10) and future (50)", snaps2)
	}
}

// TestProviderModelGroup_DeleteCascadesPricesWithReferencingUsage 覆盖删除模型组同样显式级联
// 价目快照与费率行（即使历史用量引用 price_id），用量明细与纠错审计行保留。
func TestProviderModelGroup_DeleteCascadesPricesWithReferencingUsage(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	rows := []model.ProviderModel{
		{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1, ModelType: "openai-completions", QuotaDay: -1, Enabled: true, UseUpstreamCost: true},
		{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 2, ModelType: "openai-completions", QuotaDay: -1, Enabled: true, UseUpstreamCost: true},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("CreateProviderModelGroup: %v", err)
	}
	// 创建组会自动 ensure 自动实例与自动边；先移除自动实例，验证组删除的价目级联。
	autoSvc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("GetServiceModelByNameKey: %v", err)
	}
	if err := store.DeleteServiceModel(ctx, autoSvc.ID); err != nil {
		t.Fatalf("DeleteServiceModel: %v", err)
	}
	priced, err := store.CreateProviderModelPriceGroup(ctx, rows[0].ID, model.AIModelPrice{
		Currency: "CNY", EffectiveAt: time.Now().UTC(), PeakHours: "{}", BaseOutputNanos: 123,
	}, []model.AIModelPriceRate{{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 456}})
	if err != nil || len(priced) != 2 {
		t.Fatalf("CreateProviderModelPriceGroup = %v len=%d", err, len(priced))
	}
	priceIDs := make([]uint, 0, len(priced))
	for _, r := range priced {
		snaps, err := store.ListProviderModelPriceSnapshots(ctx, r.ID)
		if err != nil || len(snaps) != 1 {
			t.Fatalf("row %d snapshots = %+v err=%v", r.ID, snaps, err)
		}
		priceIDs = append(priceIDs, snaps[0].Price.ID)
	}
	if err := store.InsertUsageLog(ctx, &model.LLMUsageLog{
		UserID: 1, ProviderModelID: priced[0].ID, TotalTokens: 1, PriceID: priceIDs[0],
	}); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := store.InsertAIModelPriceCorrection(ctx, &model.AIModelPriceCorrection{
		PriceID: priceIDs[0], ProviderModelID: priced[0].ID, BeforeJSON: "{}", AfterJSON: "{}",
	}); err != nil {
		t.Fatalf("insert correction audit: %v", err)
	}

	deleted, err := store.DeleteProviderModelGroup(ctx, rows[0].ID)
	if err != nil || len(deleted) != 2 {
		t.Fatalf("DeleteProviderModelGroup with referencing usage = %v deleted=%v", err, deleted)
	}
	for _, r := range priced {
		if snaps, err := store.ListProviderModelPriceSnapshots(ctx, r.ID); err != nil || len(snaps) != 0 {
			t.Fatalf("row %d snapshots after group delete = %+v err=%v, want 0", r.ID, snaps, err)
		}
	}
	db := openReadDB(t, dsn)
	for _, pid := range priceIDs {
		if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", pid); n != 0 {
			t.Fatalf("price %d rates after group delete = %d, want 0", pid, n)
		}
	}
	if n := countRows(t, db, &model.LLMUsageLog{}, "price_id = ?", priceIDs[0]); n != 1 {
		t.Fatalf("usage rows after group delete = %d, want 1 (retained)", n)
	}
	if n := countRows(t, db, &model.AIModelPriceCorrection{}, "price_id = ?", priceIDs[0]); n != 1 {
		t.Fatalf("correction audit rows after group delete = %d, want 1 (retained)", n)
	}
}

// TestProviderModelGroup_CreateConcurrentDuplicate 覆盖并发创建同一 (provider, model_id) 组：
// 仅一个成功，另一个返回 ErrProviderModelGroupExists，库里只落一组两行。
func TestProviderModelGroup_CreateConcurrentDuplicate(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	makeRows := func(credA, credB uint) []model.ProviderModel {
		return []model.ProviderModel{
			{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: credA, ModelType: "openai-completions", QuotaDay: -1, Enabled: true, UseUpstreamCost: true},
			{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: credB, ModelType: "openai-completions", QuotaDay: -1, Enabled: true, UseUpstreamCost: true},
		}
	}
	groups := [][]model.ProviderModel{makeRows(1, 2), makeRows(3, 4)}
	errs := make([]error, len(groups))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range groups {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = store.CreateProviderModelGroup(ctx, groups[i], nil)
		}(i)
	}
	close(start)
	wg.Wait()
	success, duplicate, winner := 0, 0, -1
	for i, err := range errs {
		switch {
		case err == nil:
			success++
			winner = i
		case errors.Is(err, model.ErrProviderModelGroupExists):
			duplicate++
		default:
			t.Fatalf("unexpected concurrent create error: %v", err)
		}
	}
	if success != 1 || duplicate != 1 {
		t.Fatalf("concurrent create group: success=%d duplicate=%d errs=%v, want 1/1", success, duplicate, errs)
	}
	group, err := store.ListProviderModelGroup(ctx, groups[winner][0].ID)
	if err != nil || len(group) != 2 {
		t.Fatalf("ListProviderModelGroup = %v len=%d, want one group of 2 rows", err, len(group))
	}
}

// TestProviderModelGroup_PriceConflictSameInstant 覆盖同一生效时刻的不同时区写法按
// time.Time.Equal 判定冲突，不依赖 SQLite 唯一索引的字符串比较。
func TestProviderModelGroup_PriceConflictSameInstant(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rep := mustCreatePM(t, store, "p", "price-conflict", 1, -1, true)
	if _, err := store.CreateProviderModelPriceGroup(ctx, rep.ID, model.AIModelPrice{
		Currency: "USD", EffectiveAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), PeakHours: "{}", BaseOutputNanos: 10,
	}, nil); err != nil {
		t.Fatalf("seed price: %v", err)
	}
	zoned := time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if _, err := store.CreateProviderModelPriceGroup(ctx, rep.ID, model.AIModelPrice{
		Currency: "USD", EffectiveAt: zoned, PeakHours: "{}", BaseOutputNanos: 20,
	}, nil); !errors.Is(err, model.ErrProviderModelPriceConflict) {
		t.Fatalf("duplicate instant price err = %v, want ErrProviderModelPriceConflict", err)
	}
	snaps, err := store.ListProviderModelPriceSnapshots(ctx, rep.ID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %v err=%v, want 1", snaps, err)
	}
}

// TestProviderModelGroup_DeletePricesAcrossOffsets 覆盖组内历史价目以不同时区偏移存储时，
// 删除仍按 time.Time.Equal 命中同一生效时刻的全部行。
func TestProviderModelGroup_DeletePricesAcrossOffsets(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rep := mustCreatePM(t, store, "p", "offsets", 1, -1, true)
	variant, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	atUTC := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	p0 := model.AIModelPrice{ProviderModelID: rep.ID, Currency: "CNY", EffectiveAt: atUTC, PeakHours: "{}", BaseOutputNanos: 10}
	p1 := model.AIModelPrice{ProviderModelID: variant.ID, Currency: "CNY", EffectiveAt: atUTC.In(time.FixedZone("CST", 8*3600)), PeakHours: "{}", BaseOutputNanos: 10}
	if err := store.CreateProviderModelPrice(ctx, &p0, []model.AIModelPriceRate{{Component: "output", Period: "", AmountNanos: 1}}); err != nil {
		t.Fatalf("create price 0: %v", err)
	}
	if err := store.CreateProviderModelPrice(ctx, &p1, []model.AIModelPriceRate{{Component: "output", Period: "", AmountNanos: 2}}); err != nil {
		t.Fatalf("create price 1: %v", err)
	}
	if _, err := store.DeleteProviderModelPriceGroup(ctx, rep.ID, p0.ID); err != nil {
		t.Fatalf("DeleteProviderModelPriceGroup: %v", err)
	}
	for _, rowID := range []uint{rep.ID, variant.ID} {
		snaps, err := store.ListProviderModelPriceSnapshots(ctx, rowID)
		if err != nil || len(snaps) != 0 {
			t.Fatalf("row %d snapshots after delete = %v err=%v, want 0", rowID, snaps, err)
		}
	}
	for _, pid := range []uint{p0.ID, p1.ID} {
		if rates, err := store.ListAIModelPriceRates(ctx, pid); err != nil || len(rates) != 0 {
			t.Fatalf("price %d rates after delete = %+v err=%v", pid, rates, err)
		}
	}
}
