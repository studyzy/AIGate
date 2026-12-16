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
		OffpeakOutputMicros: 123,
	}
	priced, err := store.CreateProviderModelPriceGroup(ctx, rows[0].ID, p)
	if err != nil || len(priced) != 2 {
		t.Fatalf("CreateProviderModelPriceGroup = %v len=%d", err, len(priced))
	}
	for _, r := range priced {
		prices, err := store.ListProviderModelPrices(ctx, r.ID)
		if err != nil || len(prices) != 1 || prices[0].OffpeakOutputMicros != 123 {
			t.Fatalf("row %d prices = %v err=%v", r.ID, prices, err)
		}
	}
	firstPrices, _ := store.ListProviderModelPrices(ctx, rows[0].ID)
	if _, err := store.DeleteProviderModelPriceGroup(ctx, rows[0].ID, firstPrices[0].ID); err != nil {
		t.Fatalf("DeleteProviderModelPriceGroup: %v", err)
	}
	for _, r := range priced {
		prices, _ := store.ListProviderModelPrices(ctx, r.ID)
		if len(prices) != 0 {
			t.Fatalf("row %d price not deleted: %v", r.ID, prices)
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
		Currency: "USD", EffectiveAt: time.Now().UTC().Add(-time.Hour), PeakHours: "{}", OffpeakOutputMicros: 99, CreatedAt: oldCreatedAt,
	}); err != nil {
		t.Fatalf("create price: %v", err)
	}
	created, err := store.AddProviderModelVariant(ctx, rep.ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	if created.CredentialID != 2 || created.URL != rep.URL || created.ModelName != rep.ModelName || created.QuotaDay != 0 || created.UseUpstreamCost {
		t.Fatalf("variant copied fields = %+v", created)
	}
	prices, _ := store.ListProviderModelPrices(ctx, created.ID)
	if len(prices) != 1 || prices[0].OffpeakOutputMicros != 99 {
		t.Fatalf("variant price copy = %+v", prices)
	}
	if !prices[0].CreatedAt.After(oldCreatedAt) {
		t.Fatalf("variant price CreatedAt = %v, want fresh after %v", prices[0].CreatedAt, oldCreatedAt)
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
		Currency: "USD", EffectiveAt: now.Add(-time.Hour), PeakHours: "{}", OffpeakOutputMicros: 10,
	}); err != nil {
		t.Fatalf("price a: %v", err)
	}
	if _, err := store.CreateProviderModelPriceGroup(ctx, b.ID, model.AIModelPrice{
		Currency: "USD", EffectiveAt: now.Add(time.Hour), PeakHours: "{}", OffpeakOutputMicros: 20,
	}); err != nil {
		t.Fatalf("price b: %v", err)
	}
	got, err := store.ListProviderModelCurrentPrices(ctx, []uint{a.ID, b.ID}, now)
	if err != nil {
		t.Fatalf("ListProviderModelCurrentPrices: %v", err)
	}
	if len(got) != 1 || got[a.ID].OffpeakOutputMicros != 10 {
		t.Fatalf("current prices = %+v", got)
	}
}
