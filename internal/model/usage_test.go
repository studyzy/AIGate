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
	"testing"
	"time"

	"aigate/internal/model"
)

// InsertUsageLog 全字段落库。
func TestInsertUsageLog_PersistsAllFields(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	ctx := testCtx()

	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	entry := &model.LLMUsageLog{
		APIKeyID:               11,
		UserID:                 22,
		GroupID:                33,
		ProviderModelID:        44,
		ServiceModelID:         45,
		Model:                  "gpt-x",
		Provider:               "openai",
		PromptTokens:           10,
		CompletionTokens:       20,
		TotalTokens:            30,
		PromptCacheReadTokens:  1,
		PromptCacheWriteTokens: 2,
		StatusCode:             200,
		Latency:                123,
		CreatedAt:              created,
	}
	if err := store.InsertUsageLog(ctx, entry); err != nil {
		t.Fatalf("InsertUsageLog: %v", err)
	}
	if entry.ID == 0 {
		t.Fatal("InsertUsageLog should assign ID")
	}

	var got model.LLMUsageLog
	if err := db.First(&got, entry.ID).Error; err != nil {
		t.Fatalf("read back usage log: %v", err)
	}
	if got.ID != entry.ID {
		t.Fatalf("ID = %d, want %d", got.ID, entry.ID)
	}
	if got.APIKeyID != 11 || got.UserID != 22 || got.GroupID != 33 {
		t.Fatalf("foreign keys = %d/%d/%d, want 11/22/33", got.APIKeyID, got.UserID, got.GroupID)
	}
	if got.ProviderModelID != 44 || got.ServiceModelID != 45 {
		t.Fatalf("model dimensions = %d/%d, want 44/45", got.ProviderModelID, got.ServiceModelID)
	}
	if got.Model != "gpt-x" || got.Provider != "openai" {
		t.Fatalf("model/provider = %q/%q, want gpt-x/openai", got.Model, got.Provider)
	}
	if got.PromptTokens != 10 || got.CompletionTokens != 20 || got.TotalTokens != 30 {
		t.Fatalf("tokens = %d/%d/%d, want 10/20/30", got.PromptTokens, got.CompletionTokens, got.TotalTokens)
	}
	if got.PromptCacheReadTokens != 1 || got.PromptCacheWriteTokens != 2 {
		t.Fatalf("cache tokens = %d/%d, want 1/2", got.PromptCacheReadTokens, got.PromptCacheWriteTokens)
	}
	if got.StatusCode != 200 || got.Latency != 123 {
		t.Fatalf("status/latency = %d/%d, want 200/123", got.StatusCode, got.Latency)
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("CreatedAt = %s, want %s", got.CreatedAt, created)
	}
}

// CreatedAt 为空时按当前时间补齐（不落零值时间）。
func TestInsertUsageLog_DefaultsCreatedAt(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	ctx := testCtx()

	before := time.Now().UTC()
	entry := &model.LLMUsageLog{UserID: 1, TotalTokens: 5}
	if err := store.InsertUsageLog(ctx, entry); err != nil {
		t.Fatalf("InsertUsageLog: %v", err)
	}

	var got model.LLMUsageLog
	if err := db.First(&got, entry.ID).Error; err != nil {
		t.Fatalf("read back usage log: %v", err)
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("CreatedAt should be filled in")
	}
	if got.CreatedAt.Before(before.Add(-time.Minute)) || got.CreatedAt.After(time.Now().UTC().Add(time.Minute)) {
		t.Fatalf("CreatedAt = %s, want around now (%s)", got.CreatedAt, before)
	}
}

// UpsertDailyUsage：同（日期,用户,密钥,模型）两次 → 单行、token 累加、request_count=2；
// total_tokens<=0 跳过；不同模型分属不同聚合行。
func TestUpsertDailyUsage_AccumulatesGroupsAndSkips(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	ctx := testCtx()

	first := &model.LLMUsageLog{
		UserID: 1, APIKeyID: 2, ProviderModelID: 3, GroupID: 4,
		PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30,
		PromptCacheReadTokens: 1, PromptCacheWriteTokens: 2,
	}
	second := &model.LLMUsageLog{
		UserID: 1, APIKeyID: 2, ProviderModelID: 3, GroupID: 4,
		PromptTokens: 5, CompletionTokens: 7, TotalTokens: 12,
	}
	if err := store.UpsertDailyUsage(ctx, first); err != nil {
		t.Fatalf("UpsertDailyUsage(first): %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, second); err != nil {
		t.Fatalf("UpsertDailyUsage(second): %v", err)
	}

	// 另一模型 → 新聚合行。
	other := &model.LLMUsageLog{UserID: 1, APIKeyID: 2, ProviderModelID: 99, GroupID: 4, TotalTokens: 100}
	if err := store.UpsertDailyUsage(ctx, other); err != nil {
		t.Fatalf("UpsertDailyUsage(other model): %v", err)
	}

	// total_tokens<=0 跳过（0 与负数均不产生新行、不累加）。
	skipped := []*model.LLMUsageLog{
		{UserID: 7, APIKeyID: 8, ProviderModelID: 9, TotalTokens: 0},
		{UserID: 7, APIKeyID: 8, ProviderModelID: 9, TotalTokens: -5},
		{UserID: 1, APIKeyID: 2, ProviderModelID: 3, PromptTokens: 999, TotalTokens: 0},
	}
	for i, e := range skipped {
		if err := store.UpsertDailyUsage(ctx, e); err != nil {
			t.Fatalf("UpsertDailyUsage(skipped[%d]): %v", i, err)
		}
	}

	var rows []model.DailyUsageSummary
	if err := db.Order("provider_model_id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("read daily summaries: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("daily summary rows = %d, want 2 (%+v)", len(rows), rows)
	}

	agg := rows[0]
	if agg.ProviderModelID != 3 {
		t.Fatalf("rows[0].ProviderModelID = %d, want 3", agg.ProviderModelID)
	}
	if agg.RequestCount != 2 {
		t.Fatalf("RequestCount = %d, want 2", agg.RequestCount)
	}
	if agg.PromptTokens != 15 || agg.CompletionTokens != 27 || agg.TotalTokens != 42 {
		t.Fatalf("aggregated tokens = %d/%d/%d, want 15/27/42", agg.PromptTokens, agg.CompletionTokens, agg.TotalTokens)
	}
	if agg.PromptCacheReadTokens != 1 || agg.PromptCacheWriteTokens != 2 {
		t.Fatalf("aggregated cache tokens = %d/%d, want 1/2", agg.PromptCacheReadTokens, agg.PromptCacheWriteTokens)
	}
	if rows[1].ProviderModelID != 99 || rows[1].TotalTokens != 100 || rows[1].RequestCount != 1 {
		t.Fatalf("rows[1] = %+v, want model 99 total 100 request_count 1", rows[1])
	}

	if n := countRows(t, db, &model.DailyUsageSummary{}, "user_id = ?", 7); n != 0 {
		t.Fatalf("skipped entries created %d rows, want 0", n)
	}
}

// 日聚合的日期标签取业务时区「当日 00:00 的 UTC 时刻」。
func TestUpsertDailyUsage_DateUsesBusinessTimezone(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	ctx := testCtx()

	loc := time.FixedZone("UTC+12", 12*60*60)
	model.SetLocation(loc)
	t.Cleanup(func() { model.SetLocation(time.UTC) })

	// 非零 CreatedAt 必须驱动聚合日期：UTC 仍是 03-01，业务时区（UTC+12）已是 03-02。
	created := time.Date(2026, 3, 1, 23, 30, 0, 0, time.UTC)
	if err := store.UpsertDailyUsage(
		ctx,
		&model.LLMUsageLog{
			UserID: 1, APIKeyID: 2, ProviderModelID: 3, TotalTokens: 5, CreatedAt: created,
		},
	); err != nil {
		t.Fatalf("UpsertDailyUsage(created_at): %v", err)
	}

	var got model.DailyUsageSummary
	if err := db.Where("user_id = ? AND api_key_id = ? AND provider_model_id = ?", 1, 2, 3).
		First(&got).Error; err != nil {
		t.Fatalf("read daily summary: %v", err)
	}

	want := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	if !got.Date.Equal(want) {
		t.Fatalf("Date = %s, want business-tz date label %s (derived from CreatedAt %s)", got.Date, want, created)
	}
	if _, offset := got.Date.Zone(); offset != 0 {
		t.Fatalf("Date zone offset = %d, want 0 (date-only label stored in UTC)", offset)
	}

	// 零值 CreatedAt 回落当前时刻，落业务时区今天。
	if err := store.UpsertDailyUsage(
		ctx,
		&model.LLMUsageLog{UserID: 10, APIKeyID: 20, ProviderModelID: 30, TotalTokens: 5},
	); err != nil {
		t.Fatalf("UpsertDailyUsage(zero created_at): %v", err)
	}
	var fallback model.DailyUsageSummary
	if err := db.Where("user_id = ? AND api_key_id = ? AND provider_model_id = ?", 10, 20, 30).
		First(&fallback).Error; err != nil {
		t.Fatalf("read fallback daily summary: %v", err)
	}
	if !fallback.Date.Equal(model.LocalToday()) {
		t.Fatalf("fallback Date = %s, want model.LocalToday() = %s", fallback.Date, model.LocalToday())
	}
	if _, offset := fallback.Date.Zone(); offset != 0 {
		t.Fatalf("fallback Date zone offset = %d, want 0 (date-only label stored in UTC)", offset)
	}
}

// TestDailyUsageKeepsServiceModelDimension 钉住本任务最重要的行为：
// 同一上游（provider_model_id）经两个下游名（service_model_id）产生的用量必须落两行，
// 不得合并——否则按下游名做配额与报表时会把两个下游的用量混在一起。
func TestDailyUsageKeepsServiceModelDimension(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	ctx := testCtx()

	const providerModelID = 10
	entry := func(serviceModelID uint, total int) *model.LLMUsageLog {
		return &model.LLMUsageLog{
			UserID: 1, APIKeyID: 2, GroupID: 4,
			ProviderModelID: providerModelID, ServiceModelID: serviceModelID,
			PromptTokens: total, TotalTokens: total,
		}
	}
	for _, e := range []*model.LLMUsageLog{entry(1, 30), entry(2, 45)} {
		if err := store.UpsertDailyUsage(ctx, e); err != nil {
			t.Fatalf("UpsertDailyUsage: %v", err)
		}
	}

	var rows []model.DailyUsageSummary
	if err := db.Order("service_model_id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("read daily summaries: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("daily summary rows = %d, want 2 (same provider model, different service models)", len(rows))
	}
	for i, wantService := range []uint{1, 2} {
		row := rows[i]
		if row.ProviderModelID != providerModelID || row.ServiceModelID != wantService {
			t.Fatalf("rows[%d] dimensions = %d/%d, want %d/%d",
				i, row.ProviderModelID, row.ServiceModelID, providerModelID, wantService)
		}
		if row.RequestCount != 1 {
			t.Fatalf("rows[%d].RequestCount = %d, want 1 (must not merge across service models)", i, row.RequestCount)
		}
	}
	if rows[0].TotalTokens != 30 || rows[1].TotalTokens != 45 {
		t.Fatalf("row totals = %d/%d, want 30/45", rows[0].TotalTokens, rows[1].TotalTokens)
	}

	// 同一 (provider, service) 再记一笔才累加到同一行。
	if err := store.UpsertDailyUsage(ctx, entry(1, 5)); err != nil {
		t.Fatalf("UpsertDailyUsage(second for same pair): %v", err)
	}
	if err := db.Order("service_model_id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("read daily summaries: %v", err)
	}
	if len(rows) != 2 || rows[0].RequestCount != 2 || rows[0].TotalTokens != 35 {
		t.Fatalf("rows after third write = %+v, want 2 rows with (service=1) request_count=2 total=35", rows)
	}
}

// TestUsageLogStoresBothDimensions 钉住明细行同时落 provider_model_id 与 service_model_id，
// 且两者各自可作为过滤条件命中同一行。
func TestUsageLogStoresBothDimensions(t *testing.T) {
	store, _ := newTestStoreAt(t)
	ctx := testCtx()

	entry := &model.LLMUsageLog{
		UserID: 1, APIKeyID: 2, GroupID: 3,
		ProviderModelID: 7, ServiceModelID: 9,
		Model: "upstream-model", Provider: "mock",
		TotalTokens: 11, CreatedAt: time.Now().UTC(),
	}
	if err := store.InsertUsageLog(ctx, entry); err != nil {
		t.Fatalf("InsertUsageLog: %v", err)
	}

	for _, tc := range []struct {
		name string
		f    model.UsageFilter
	}{
		{name: "provider only", f: model.UsageFilter{ProviderModelID: 7}},
		{name: "service only", f: model.UsageFilter{ServiceModelID: 9}},
		{name: "both", f: model.UsageFilter{ProviderModelID: 7, ServiceModelID: 9}},
	} {
		logs, total, err := store.ListUsageLogs(ctx, tc.f, 1, 10)
		if err != nil {
			t.Fatalf("%s filter: %v", tc.name, err)
		}
		if total != 1 || len(logs) != 1 {
			t.Fatalf("%s filter: total=%d rows=%d, want 1/1", tc.name, total, len(logs))
		}
		if logs[0].ProviderModelID != 7 || logs[0].ServiceModelID != 9 {
			t.Fatalf("%s filter: dimensions = %d/%d, want 7/9",
				tc.name, logs[0].ProviderModelID, logs[0].ServiceModelID)
		}
	}

	// 不匹配的维度组合查不到行。
	if logs, _, err := store.ListUsageLogs(ctx,
		model.UsageFilter{ProviderModelID: 7, ServiceModelID: 8}, 1, 10); err != nil || len(logs) != 0 {
		t.Fatalf("mismatched pair: rows=%d err=%v, want 0", len(logs), err)
	}
}

// TestSumModelDailyTokensStillProviderScoped 钉住模型日配额口径：
// 配额挂在**上游模型**上，日聚合键虽含 service_model_id，求和必须跨下游名合并。
func TestSumModelDailyTokensStillProviderScoped(t *testing.T) {
	store, _ := newTestStoreAt(t)
	ctx := testCtx()

	seed := []*model.LLMUsageLog{
		{UserID: 1, ProviderModelID: 10, ServiceModelID: 1, TotalTokens: 30},
		{UserID: 2, ProviderModelID: 10, ServiceModelID: 2, TotalTokens: 45},
		{UserID: 1, ProviderModelID: 11, ServiceModelID: 1, TotalTokens: 7},
	}
	for i, e := range seed {
		if err := store.UpsertDailyUsage(ctx, e); err != nil {
			t.Fatalf("upsert seed[%d]: %v", i, err)
		}
	}

	got, err := store.SumModelDailyTokens(ctx, 10)
	if err != nil {
		t.Fatalf("SumModelDailyTokens: %v", err)
	}
	if got != 75 {
		t.Fatalf("SumModelDailyTokens(10) = %d, want 75 (sum across service models)", got)
	}
	if got, err := store.SumModelDailyTokens(ctx, 11); err != nil || got != 7 {
		t.Fatalf("SumModelDailyTokens(11) = %d err=%v, want 7", got, err)
	}
}

// 聚合查询的金额口径：
//   - group_by=model 时行内币种唯一，cost_vendor_nanos 有意义且保留；
//   - 其余维度可能跨币种，cost_vendor_nanos 一律置 0 并由 MixedCurrency 提示；
//   - cost_platform_nanos 已统一到结算币种，任何维度都可相加。
func TestQueryUsageSummary_CostColumnsAndMixedCurrency(t *testing.T) {
	store, _ := newTestStoreAt(t)
	ctx := testCtx()

	seed := []*model.LLMUsageLog{
		{UserID: 1, ProviderModelID: 1, TotalTokens: 10, Currency: "CNY", CostVendorNanos: 500_000, CostPlatformNanos: 500_000},
		{UserID: 1, ProviderModelID: 2, TotalTokens: 10, Currency: "USD", CostVendorNanos: 100_000, CostPlatformNanos: 710_000},
	}
	for i, e := range seed {
		if err := store.UpsertDailyUsage(ctx, e); err != nil {
			t.Fatalf("upsert seed[%d]: %v", i, err)
		}
	}

	t.Run("group_by_model_keeps_vendor_cost_per_currency", func(t *testing.T) {
		rows, err := store.QueryUsageSummary(ctx, model.UsageFilter{}, "model")
		if err != nil {
			t.Fatalf("QueryUsageSummary: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("rows = %d, want 2 (%+v)", len(rows), rows)
		}
		want := map[uint]struct {
			currency     string
			vendor, plat int64
		}{
			1: {"CNY", 500_000, 500_000},
			2: {"USD", 100_000, 710_000},
		}
		for _, row := range rows {
			w := want[row.ProviderModelID]
			if row.Currency != w.currency || row.CostVendorNanos != w.vendor ||
				row.CostPlatformNanos != w.plat || row.MixedCurrency {
				t.Fatalf("model %d row = %+v, want %+v with mixed_currency=false", row.ProviderModelID, row, w)
			}
		}
	})

	t.Run("other_dimensions_zero_vendor_cost_and_flag_mixed", func(t *testing.T) {
		for _, groupBy := range []string{"date", "user", "key", "group"} {
			rows, err := store.QueryUsageSummary(ctx, model.UsageFilter{}, groupBy)
			if err != nil {
				t.Fatalf("QueryUsageSummary(%s): %v", groupBy, err)
			}
			if len(rows) == 0 {
				t.Fatalf("%s rows empty", groupBy)
			}
			for _, row := range rows {
				if row.CostVendorNanos != 0 {
					t.Fatalf("%s row vendor cost = %d, want 0", groupBy, row.CostVendorNanos)
				}
				if !row.MixedCurrency {
					t.Fatalf("%s row mixed_currency = false, want true (%+v)", groupBy, row)
				}
			}
		}
		rows, err := store.QueryUsageSummary(ctx, model.UsageFilter{}, "user")
		if err != nil {
			t.Fatalf("QueryUsageSummary(user): %v", err)
		}
		if rows[0].CostPlatformNanos != 1_210_000 {
			t.Fatalf("platform cost = %d, want 1210000", rows[0].CostPlatformNanos)
		}
	})

	t.Run("single_currency_group_is_not_mixed", func(t *testing.T) {
		f := model.UsageFilter{ProviderModelID: 2}
		rows, err := store.QueryUsageSummary(ctx, f, "date")
		if err != nil {
			t.Fatalf("QueryUsageSummary: %v", err)
		}
		if len(rows) != 1 || rows[0].MixedCurrency || rows[0].CostPlatformNanos != 710_000 {
			t.Fatalf("rows = %+v, want one non-mixed CNY row", rows)
		}
	})
}
