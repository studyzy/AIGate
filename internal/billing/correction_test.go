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

package billing_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"aigate/internal/billing"
	"aigate/internal/model"
)

// newCorrectionTestStore 创建隔离的临时 SQLite Store，并另开一条原始连接用于
// 触发器与表侧断言（数据层未暴露原始 SQL）。
func newCorrectionTestStore(t *testing.T) (*model.Store, *gorm.DB) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "test.db")
	store, err := model.Open(model.DBTypeSQLite, dsn)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	raw, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	sqlDB, err := raw.DB()
	if err != nil {
		t.Fatalf("raw db handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return store, raw
}

func createCorrectionModel(t *testing.T, store *model.Store, enablePeak bool) *model.AIModel {
	t.Helper()
	m := &model.AIModel{ModelType: model.AIModelKindUp, ModelID: "m1", URL: "https://upstream.example/v1", Currency: "CNY", EnablePeakPricing: enablePeak}
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create provider model: %v", err)
	}
	return m
}

func countRawRows(t *testing.T, raw *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := raw.Table(table).Count(&n).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func findUsageSummary(t *testing.T, store *model.Store, providerModelID, serviceModelID uint) model.UsageSummaryRow {
	t.Helper()
	rows, err := store.QueryUsageSummary(context.Background(), model.UsageFilter{ProviderModelID: providerModelID}, "model")
	if err != nil {
		t.Fatalf("query usage summary: %v", err)
	}
	for _, row := range rows {
		if row.ServiceModelID == serviceModelID {
			return row
		}
	}
	t.Fatalf("usage summary for service model %d not found in %+v", serviceModelID, rows)
	return model.UsageSummaryRow{}
}

// 主流程：重算自算明细、跳过上游自报、按 delta 修正日聚合、写规范化审计行，且重复纠错幂等。
func TestCorrectPrice_RecalculatesUsageDailySummaryAndAudit(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)

	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     at,
		PeakHours:       "{}",
		BaseOutputNanos: 1_000_000,
	}
	rates := []model.AIModelPriceRate{
		{Component: "output", Period: "peak", ContextMinTokens: 0, AmountNanos: 0},
	}
	if err := store.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatalf("create price: %v", err)
	}

	created := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	computed := &model.LLMUsageLog{
		APIKeyID:          2,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    3,
		GroupID:           4,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	computed.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, computed); err != nil {
		t.Fatalf("insert computed usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, computed); err != nil {
		t.Fatalf("upsert computed daily usage: %v", err)
	}

	upstream := &model.LLMUsageLog{
		APIKeyID:          9,
		UserID:            8,
		ProviderModelID:   m.ID,
		ServiceModelID:    7,
		GroupID:           6,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   999999,
		CostPlatformNanos: 999999,
		PriceID:           p.ID,
		PricingPeriod:     "",
		PricingSource:     model.PricingSourceUpstream,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	if err := store.InsertUsageLog(ctx, upstream); err != nil {
		t.Fatalf("insert upstream usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, upstream); err != nil {
		t.Fatalf("upsert upstream daily usage: %v", err)
	}

	correction := billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
		Rates:     nil,
	}
	res, err := billing.CorrectPrice(ctx, store, p.ID, correction)
	if err != nil {
		t.Fatalf("CorrectPrice: %v", err)
	}
	if res.AffectedUsageCount != 1 || res.SkippedUpstreamCount != 1 || res.PeakHoursChanged {
		t.Fatalf("result = %+v, want affected=1 skipped=1 peak_hours_changed=false", res)
	}

	computedRows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(computedRows) != 1 {
		t.Fatalf("computed rows = %+v err=%v", computedRows, err)
	}
	if computedRows[0].CostVendorNanos != 200 || computedRows[0].CostPlatformNanos != 200 {
		t.Fatalf("computed costs = %d/%d, want 200/200", computedRows[0].CostVendorNanos, computedRows[0].CostPlatformNanos)
	}
	if computedRows[0].PricingPeriod != model.PricingPeriodOffpeak {
		t.Fatalf("pricing period = %q, want offpeak", computedRows[0].PricingPeriod)
	}

	upstreamRows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceUpstream, 0, 10)
	if err != nil || len(upstreamRows) != 1 {
		t.Fatalf("upstream rows = %+v err=%v", upstreamRows, err)
	}
	if upstreamRows[0].CostVendorNanos != 999999 || upstreamRows[0].CostPlatformNanos != 999999 {
		t.Fatalf("upstream costs changed: %d/%d", upstreamRows[0].CostVendorNanos, upstreamRows[0].CostPlatformNanos)
	}

	computedSummary := findUsageSummary(t, store, m.ID, 3)
	if computedSummary.CostVendorNanos != 200 || computedSummary.CostPlatformNanos != 200 {
		t.Fatalf("computed daily summary = %d/%d, want 200/200", computedSummary.CostVendorNanos, computedSummary.CostPlatformNanos)
	}
	upstreamSummary := findUsageSummary(t, store, m.ID, 7)
	if upstreamSummary.CostVendorNanos != 999999 || upstreamSummary.CostPlatformNanos != 999999 {
		t.Fatalf("upstream daily summary changed: %d/%d", upstreamSummary.CostVendorNanos, upstreamSummary.CostPlatformNanos)
	}

	var recs []model.AIModelPriceCorrection
	if err := raw.Order("id ASC").Find(&recs).Error; err != nil {
		t.Fatalf("list corrections: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("corrections = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.PriceID != p.ID || rec.ProviderModelID != m.ID ||
		rec.AffectedUsageCount != 1 || rec.SkippedUpstreamCount != 1 {
		t.Fatalf("audit record = %+v", rec)
	}
	if rec.CorrectedAt.IsZero() || time.Since(rec.CorrectedAt) > time.Minute {
		t.Fatalf("corrected_at = %v, want recent UTC time", rec.CorrectedAt)
	}
	if rec.CorrectedAt.Location() != time.UTC {
		t.Fatalf("corrected_at location = %v, want UTC", rec.CorrectedAt.Location())
	}

	var before, after map[string]any
	if err := json.Unmarshal([]byte(rec.BeforeJSON), &before); err != nil {
		t.Fatalf("unmarshal before_json: %v (%s)", err, rec.BeforeJSON)
	}
	if err := json.Unmarshal([]byte(rec.AfterJSON), &after); err != nil {
		t.Fatalf("unmarshal after_json: %v (%s)", err, rec.AfterJSON)
	}
	beforeBase, _ := before["base"].(map[string]any)
	afterBase, _ := after["base"].(map[string]any)
	if beforeBase["output_nanos"] != "1000000" || afterBase["output_nanos"] != "2000000" {
		t.Fatalf("json base = before %v after %v", beforeBase, afterBase)
	}
	beforeRates, _ := before["rates"].([]any)
	if len(beforeRates) != 1 {
		t.Fatalf("before rates = %v, want 1", beforeRates)
	}
	beforeRate, _ := beforeRates[0].(map[string]any)
	if beforeRate["amount_nanos"] != "0" {
		t.Fatalf("before rate = %v, want amount_nanos string 0", beforeRate)
	}
	afterRates, ok := after["rates"].([]any)
	if !ok || len(afterRates) != 0 {
		t.Fatalf("after rates = %v, want empty array", after["rates"])
	}
	if before["effective_at"] != "2026-11-01T00:00:00Z" || after["effective_at"] != "2026-11-01T00:00:00Z" {
		t.Fatalf("effective_at = before %v after %v", before["effective_at"], after["effective_at"])
	}
	if !strings.Contains(rec.BeforeJSON, `"output_nanos":"1000000"`) ||
		!strings.Contains(rec.AfterJSON, `"output_nanos":"2000000"`) {
		t.Fatalf("nanos fields must be JSON strings: before=%s after=%s", rec.BeforeJSON, rec.AfterJSON)
	}

	// 同参数再次纠错：金额与日聚合不再变化，审计追加一条且 before == 上次 after。
	res2, err := billing.CorrectPrice(ctx, store, p.ID, correction)
	if err != nil {
		t.Fatalf("second CorrectPrice: %v", err)
	}
	if res2.AffectedUsageCount != 1 || res2.SkippedUpstreamCount != 1 {
		t.Fatalf("second result = %+v", res2)
	}
	computedRows, _ = store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if computedRows[0].CostVendorNanos != 200 || computedRows[0].CostPlatformNanos != 200 {
		t.Fatalf("second correction changed costs: %d/%d", computedRows[0].CostVendorNanos, computedRows[0].CostPlatformNanos)
	}
	computedSummary = findUsageSummary(t, store, m.ID, 3)
	if computedSummary.CostVendorNanos != 200 || computedSummary.CostPlatformNanos != 200 {
		t.Fatalf("second correction changed daily summary: %d/%d", computedSummary.CostVendorNanos, computedSummary.CostPlatformNanos)
	}
	if err := raw.Order("id ASC").Find(&recs).Error; err != nil {
		t.Fatalf("list corrections: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("corrections after second = %d, want 2", len(recs))
	}
	if recs[1].BeforeJSON != recs[0].AfterJSON {
		t.Fatalf("second before_json = %s, want previous after_json = %s", recs[1].BeforeJSON, recs[0].AfterJSON)
	}
}

// count_toward_quota=false 的自算明细照常更新金额，但不参与日聚合增量（缺日聚合行也不报错）。
func TestCorrectPrice_NonQuotaRowSkipsDailyAggregation(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       "{}",
		BaseOutputNanos: 1_000_000,
	}
	if err := store.CreateProviderModelPrice(ctx, p, nil); err != nil {
		t.Fatalf("create price: %v", err)
	}
	row := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}
	row.SetCountTowardQuota(false)
	if err := store.InsertUsageLog(ctx, row); err != nil {
		t.Fatalf("insert usage: %v", err)
	}

	res, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
	})
	if err != nil {
		t.Fatalf("CorrectPrice: %v", err)
	}
	if res.AffectedUsageCount != 1 {
		t.Fatalf("affected = %d, want 1", res.AffectedUsageCount)
	}
	rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].CostVendorNanos != 200 || rows[0].CostPlatformNanos != 200 {
		t.Fatalf("usage after correction = %+v err=%v", rows, err)
	}
	if n := countRawRows(t, raw, "daily_usage_summaries"); n != 0 {
		t.Fatalf("daily_usage_summaries = %d, want 0 (non-quota row must not create/update)", n)
	}
}

// 缺日聚合行导致增量更新未命中时整体回滚：头/rates/明细/日聚合/审计均保持原样。
func TestCorrectPrice_RollbackOnMissingDailySummary(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	origPeak := `{"timezone":"UTC","windows":[{"days":[1],"start":"00:00","end":"01:00"}]}`
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       origPeak,
		BaseInputNanos:  7,
		BaseOutputNanos: 1_000_000,
	}
	origRates := []model.AIModelPriceRate{
		{Component: "input", Period: "", ContextMinTokens: 0, AmountNanos: 7},
	}
	if err := store.CreateProviderModelPrice(ctx, p, origRates); err != nil {
		t.Fatalf("create price: %v", err)
	}
	row := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}
	row.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, row); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	// 故意不建 daily_usage_summaries 行。

	_, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
	})
	if err == nil {
		t.Fatal("CorrectPrice must fail when daily summary row is missing")
	}

	gotHeader, err := store.GetProviderModelPrice(ctx, p.ID)
	if err != nil {
		t.Fatalf("get price: %v", err)
	}
	if gotHeader.PeakHours != origPeak || gotHeader.BaseInputNanos != 7 || gotHeader.BaseOutputNanos != 1_000_000 {
		t.Fatalf("header changed after rollback: %+v", gotHeader)
	}
	gotRates, err := store.ListAIModelPriceRates(ctx, p.ID)
	if err != nil || len(gotRates) != 1 || gotRates[0].Component != "input" || gotRates[0].AmountNanos != 7 {
		t.Fatalf("rates changed after rollback: %+v err=%v", gotRates, err)
	}
	gotRows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(gotRows) != 1 ||
		gotRows[0].CostVendorNanos != 100 || gotRows[0].CostPlatformNanos != 100 ||
		gotRows[0].PricingPeriod != model.PricingPeriodOffpeak {
		t.Fatalf("usage changed after rollback: %+v err=%v", gotRows, err)
	}
	if n := countRawRows(t, raw, "daily_usage_summaries"); n != 0 {
		t.Fatalf("daily_usage_summaries = %d, want 0", n)
	}
	if n := countRawRows(t, raw, "ai_model_price_corrections"); n != 0 {
		t.Fatalf("ai_model_price_corrections = %d, want 0", n)
	}
}

// 审计插入被触发器拒绝时整体回滚：头/rates/明细/日聚合/审计均保持原样。
func TestCorrectPrice_RollbackOnAuditInsertFailure(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       "{}",
		BaseOutputNanos: 1_000_000,
	}
	origRates := []model.AIModelPriceRate{
		{Component: "input", Period: "", ContextMinTokens: 0, AmountNanos: 7},
	}
	if err := store.CreateProviderModelPrice(ctx, p, origRates); err != nil {
		t.Fatalf("create price: %v", err)
	}
	row := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}
	row.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, row); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, row); err != nil {
		t.Fatalf("upsert daily usage: %v", err)
	}
	if err := raw.Exec("CREATE TRIGGER fail_corr BEFORE INSERT ON ai_model_price_corrections BEGIN SELECT RAISE(ABORT, 'boom'); END;").Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	_, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
	})
	if err == nil {
		t.Fatal("CorrectPrice must fail when audit insert is rejected")
	}

	gotHeader, err := store.GetProviderModelPrice(ctx, p.ID)
	if err != nil {
		t.Fatalf("get price: %v", err)
	}
	if gotHeader.BaseOutputNanos != 1_000_000 {
		t.Fatalf("header changed after rollback: %+v", gotHeader)
	}
	gotRates, err := store.ListAIModelPriceRates(ctx, p.ID)
	if err != nil || len(gotRates) != 1 || gotRates[0].AmountNanos != 7 {
		t.Fatalf("rates changed after rollback: %+v err=%v", gotRates, err)
	}
	gotRows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(gotRows) != 1 || gotRows[0].CostVendorNanos != 100 || gotRows[0].CostPlatformNanos != 100 {
		t.Fatalf("usage changed after rollback: %+v err=%v", gotRows, err)
	}
	summary := findUsageSummary(t, store, m.ID, 2)
	if summary.CostVendorNanos != 100 || summary.CostPlatformNanos != 100 {
		t.Fatalf("daily summary changed after rollback: %d/%d", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
	if n := countRawRows(t, raw, "ai_model_price_corrections"); n != 0 {
		t.Fatalf("ai_model_price_corrections = %d, want 0", n)
	}
}

// peak_hours 变化：原开启峰谷的行按新调度重判并写回 pricing_period；原关闭峰谷（period=""）保持不变；
// FXRateMicros=0 的行平台金额保持 0。
func TestCorrectPrice_PeakHoursChangeRecomputesPeriod(t *testing.T) {
	store, _ := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, true)
	oldSchedule := `{"timezone":"UTC","windows":[{"days":[1],"start":"00:00","end":"01:00"}]}`
	newSchedule := `{"timezone":"UTC","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC),
		PeakHours:       oldSchedule,
		BaseOutputNanos: 1_000_000,
	}
	origRates := []model.AIModelPriceRate{
		{Component: "output", Period: "peak", ContextMinTokens: 0, AmountNanos: 3_000_000},
	}
	if err := store.CreateProviderModelPrice(ctx, p, origRates); err != nil {
		t.Fatalf("create price: %v", err)
	}

	// 2026-11-02 是周一，UTC 10:00 落在新调度的 peak 窗口。
	created := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	peakRow := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    1,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	peakRow.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, peakRow); err != nil {
		t.Fatalf("insert peak row: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, peakRow); err != nil {
		t.Fatalf("upsert peak daily: %v", err)
	}

	noPeakRow := &model.LLMUsageLog{
		APIKeyID:          2,
		UserID:            2,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 0,
		PriceID:           p.ID,
		PricingPeriod:     "",
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      0,
		CreatedAt:         created,
	}
	noPeakRow.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, noPeakRow); err != nil {
		t.Fatalf("insert no-peak row: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, noPeakRow); err != nil {
		t.Fatalf("upsert no-peak daily: %v", err)
	}

	res, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: newSchedule,
		Base:      billing.BasePrice{Output: 1_000_000},
		Rates:     []billing.Rate{{Component: "output", Period: "peak", ContextMinTokens: 0, AmountNanos: 3_000_000}},
	})
	if err != nil {
		t.Fatalf("CorrectPrice: %v", err)
	}
	if res.AffectedUsageCount != 2 || !res.PeakHoursChanged {
		t.Fatalf("result = %+v, want affected=2 peak_hours_changed=true", res)
	}

	rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
	if rows[0].ID != peakRow.ID || rows[1].ID != noPeakRow.ID {
		t.Fatalf("rows order = %d,%d", rows[0].ID, rows[1].ID)
	}
	if rows[0].PricingPeriod != model.PricingPeriodPeak ||
		rows[0].CostVendorNanos != 300 || rows[0].CostPlatformNanos != 300 {
		t.Fatalf("peak row = period %q costs %d/%d, want peak 300/300",
			rows[0].PricingPeriod, rows[0].CostVendorNanos, rows[0].CostPlatformNanos)
	}
	if rows[1].PricingPeriod != "" || rows[1].CostVendorNanos != 100 || rows[1].CostPlatformNanos != 0 {
		t.Fatalf("no-peak row = period %q costs %d/%d, want empty 100/0",
			rows[1].PricingPeriod, rows[1].CostVendorNanos, rows[1].CostPlatformNanos)
	}

	peakSummary := findUsageSummary(t, store, m.ID, 1)
	if peakSummary.CostVendorNanos != 300 || peakSummary.CostPlatformNanos != 300 {
		t.Fatalf("peak daily summary = %d/%d, want 300/300", peakSummary.CostVendorNanos, peakSummary.CostPlatformNanos)
	}
	noPeakSummary := findUsageSummary(t, store, m.ID, 2)
	if noPeakSummary.CostVendorNanos != 100 || noPeakSummary.CostPlatformNanos != 0 {
		t.Fatalf("no-peak daily summary = %d/%d, want 100/0", noPeakSummary.CostVendorNanos, noPeakSummary.CostPlatformNanos)
	}
}

// 校验失败（重复费率、负基础价、负费率、非法 peak_hours）不产生任何修改。
func TestCorrectPrice_ValidationFailuresMakeNoChanges(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	origPeak := "{}"
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       origPeak,
		BaseOutputNanos: 1_000_000,
	}
	origRates := []model.AIModelPriceRate{
		{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 1_000_000},
	}
	if err := store.CreateProviderModelPrice(ctx, p, origRates); err != nil {
		t.Fatalf("create price: %v", err)
	}
	row := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}
	row.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, row); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, row); err != nil {
		t.Fatalf("upsert daily usage: %v", err)
	}

	cases := []struct {
		name string
		in   billing.PriceCorrection
	}{
		{
			name: "duplicate rates",
			in: billing.PriceCorrection{
				PeakHours: "{}",
				Base:      billing.BasePrice{Output: 2_000_000},
				Rates: []billing.Rate{
					{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 1},
					{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 2},
				},
			},
		},
		{
			name: "negative base",
			in: billing.PriceCorrection{
				PeakHours: "{}",
				Base:      billing.BasePrice{Output: -1},
			},
		},
		{
			name: "negative rate",
			in: billing.PriceCorrection{
				PeakHours: "{}",
				Base:      billing.BasePrice{Output: 2_000_000},
				Rates:     []billing.Rate{{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: -1}},
			},
		},
		{
			name: "invalid peak_hours",
			in: billing.PriceCorrection{
				PeakHours: "{",
				Base:      billing.BasePrice{Output: 2_000_000},
			},
		},
		{
			name: "invalid peak_hours timezone",
			in: billing.PriceCorrection{
				PeakHours: `{"timezone":"Not/AZone","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`,
				Base:      billing.BasePrice{Output: 2_000_000},
			},
		},
		{
			name: "empty peak_hours windows",
			in: billing.PriceCorrection{
				PeakHours: `{"timezone":"UTC","windows":[]}`,
				Base:      billing.BasePrice{Output: 2_000_000},
			},
		},
		{
			name: "invalid peak_hours window days",
			in: billing.PriceCorrection{
				PeakHours: `{"timezone":"UTC","windows":[{"days":[7],"start":"09:00","end":"12:00"}]}`,
				Base:      billing.BasePrice{Output: 2_000_000},
			},
		},
		{
			name: "invalid peak_hours window clock",
			in: billing.PriceCorrection{
				PeakHours: `{"timezone":"UTC","windows":[{"days":[1],"start":"24:01","end":"12:00"}]}`,
				Base:      billing.BasePrice{Output: 2_000_000},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := billing.CorrectPrice(ctx, store, p.ID, tc.in)
			if err == nil || !model.IsValidationError(err) {
				t.Fatalf("err = %v, want ValidationError", err)
			}
			gotHeader, err := store.GetProviderModelPrice(ctx, p.ID)
			if err != nil {
				t.Fatalf("get price: %v", err)
			}
			if gotHeader.BaseOutputNanos != 1_000_000 || gotHeader.PeakHours != origPeak {
				t.Fatalf("header changed: %+v", gotHeader)
			}
			gotRates, err := store.ListAIModelPriceRates(ctx, p.ID)
			if err != nil || len(gotRates) != 1 || gotRates[0].AmountNanos != 1_000_000 {
				t.Fatalf("rates changed: %+v err=%v", gotRates, err)
			}
			gotRows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
			if err != nil || len(gotRows) != 1 || gotRows[0].CostVendorNanos != 100 || gotRows[0].CostPlatformNanos != 100 {
				t.Fatalf("usage changed: %+v err=%v", gotRows, err)
			}
			summary := findUsageSummary(t, store, m.ID, 2)
			if summary.CostVendorNanos != 100 || summary.CostPlatformNanos != 100 {
				t.Fatalf("daily summary changed: %d/%d", summary.CostVendorNanos, summary.CostPlatformNanos)
			}
			if n := countRawRows(t, raw, "ai_model_price_corrections"); n != 0 {
				t.Fatalf("ai_model_price_corrections = %d, want 0", n)
			}
		})
	}
}

// 规范化后相同的 peak_hours（仅格式不同或 "null" 对 "{}"）不触发历史时段重判：
// 落库与审计使用规范化文本，明细保留原有 pricing_period。
func TestCorrectPrice_CanonicalPeakHoursNoReevaluation(t *testing.T) {
	const canonicalSchedule = `{"timezone":"UTC","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`
	cases := []struct {
		name      string
		oldPeak   string
		newPeak   string
		rowPeriod string
	}{
		{
			name:      "formatting only",
			oldPeak:   canonicalSchedule,
			newPeak:   "{\n  \"windows\": [{\"end\": \"12:00\", \"start\": \"09:00\", \"days\": [1]}],\n  \"timezone\": \"UTC\"\n}",
			rowPeriod: model.PricingPeriodOffpeak,
		},
		{
			name:      "null to empty object",
			oldPeak:   "{}",
			newPeak:   "null",
			rowPeriod: model.PricingPeriodOffpeak,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, raw := newCorrectionTestStore(t)
			ctx := context.Background()
			m := createCorrectionModel(t, store, true)
			p := &model.AIModelPrice{
				ProviderModelID: m.ID,
				Currency:        "CNY",
				EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
				PeakHours:       tc.oldPeak,
				BaseOutputNanos: 1_000_000,
			}
			rates := []model.AIModelPriceRate{
				{Component: "output", Period: model.PricingPeriodPeak, ContextMinTokens: 0, AmountNanos: 3_000_000},
			}
			if err := store.CreateProviderModelPrice(ctx, p, rates); err != nil {
				t.Fatalf("create price: %v", err)
			}
			// 2026-11-02 周一 10:00 UTC 落在旧调度高峰窗内；故意记为 offpeak，
			// 若错误触发时段重判会改成 peak 并把金额从 100 改成 300。
			row := &model.LLMUsageLog{
				APIKeyID:          1,
				UserID:            1,
				ProviderModelID:   m.ID,
				ServiceModelID:    2,
				CompletionTokens:  100,
				TotalTokens:       100,
				CostVendorNanos:   100,
				CostPlatformNanos: 100,
				PriceID:           p.ID,
				PricingPeriod:     tc.rowPeriod,
				PricingSource:     model.PricingSourceComputed,
				FXRateMicros:      1_000_000,
				CreatedAt:         time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC),
			}
			row.SetCountTowardQuota(true)
			if err := store.InsertUsageLog(ctx, row); err != nil {
				t.Fatalf("insert usage: %v", err)
			}
			if err := store.UpsertDailyUsage(ctx, row); err != nil {
				t.Fatalf("upsert daily usage: %v", err)
			}

			res, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
				PeakHours: tc.newPeak,
				Base:      billing.BasePrice{Output: 1_000_000},
				Rates:     []billing.Rate{{Component: "output", Period: model.PricingPeriodPeak, ContextMinTokens: 0, AmountNanos: 3_000_000}},
			})
			if err != nil {
				t.Fatalf("CorrectPrice: %v", err)
			}
			if res.AffectedUsageCount != 1 {
				t.Fatalf("affected = %d, want 1", res.AffectedUsageCount)
			}
			rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows = %+v err=%v", rows, err)
			}
			if rows[0].PricingPeriod != model.PricingPeriodOffpeak ||
				rows[0].CostVendorNanos != 100 || rows[0].CostPlatformNanos != 100 {
				t.Fatalf("row after canonical-equal correction = period %q costs %d/%d, want offpeak 100/100",
					rows[0].PricingPeriod, rows[0].CostVendorNanos, rows[0].CostPlatformNanos)
			}
			summary := findUsageSummary(t, store, m.ID, 2)
			if summary.CostVendorNanos != 100 || summary.CostPlatformNanos != 100 {
				t.Fatalf("summary = %d/%d, want 100/100", summary.CostVendorNanos, summary.CostPlatformNanos)
			}

			gotHeader, err := store.GetProviderModelPrice(ctx, p.ID)
			if err != nil {
				t.Fatalf("get price: %v", err)
			}
			if gotHeader.PeakHours != tc.oldPeak {
				t.Fatalf("stored peak_hours = %q, want canonical %q", gotHeader.PeakHours, tc.oldPeak)
			}
			var recs []model.AIModelPriceCorrection
			if err := raw.Order("id ASC").Find(&recs).Error; err != nil || len(recs) != 1 {
				t.Fatalf("corrections = %+v err=%v", recs, err)
			}
			var before, after map[string]any
			if err := json.Unmarshal([]byte(recs[0].BeforeJSON), &before); err != nil {
				t.Fatalf("unmarshal before: %v", err)
			}
			if err := json.Unmarshal([]byte(recs[0].AfterJSON), &after); err != nil {
				t.Fatalf("unmarshal after: %v", err)
			}
			if before["peak_hours"] != tc.oldPeak || after["peak_hours"] != tc.oldPeak {
				t.Fatalf("audit peak_hours = before %v after %v, want %q", before["peak_hours"], after["peak_hours"], tc.oldPeak)
			}
		})
	}
}

// 计费日历覆盖参与纠错时的时段重判：登记为节假日后，新调度下的工作日高峰时段改判 offpeak。
func TestCorrectPrice_CalendarOverrideAffectsPeriodReevaluation(t *testing.T) {
	store, _ := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, true)
	oldSchedule := `{"timezone":"UTC","windows":[{"days":[1],"start":"08:00","end":"12:00"}]}`
	newSchedule := `{"timezone":"UTC","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC),
		PeakHours:       oldSchedule,
		BaseOutputNanos: 1_000_000,
	}
	rates := []model.AIModelPriceRate{
		{Component: "output", Period: model.PricingPeriodPeak, ContextMinTokens: 0, AmountNanos: 3_000_000},
	}
	if err := store.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatalf("create price: %v", err)
	}
	// 2026-11-02 周一 10:00 UTC：新调度本来判 peak。
	created := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	row := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		CompletionTokens:  100,
		TotalTokens:       100,
		CostVendorNanos:   300,
		CostPlatformNanos: 300,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodPeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	row.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, row); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, row); err != nil {
		t.Fatalf("upsert daily usage: %v", err)
	}
	day := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if err := store.UpsertBillingCalendarDays(ctx, []model.BillingCalendarDay{
		{Date: day, IsWorkday: false, Note: "holiday"},
	}); err != nil {
		t.Fatalf("upsert calendar: %v", err)
	}

	res, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: newSchedule,
		Base:      billing.BasePrice{Output: 1_000_000},
		Rates:     []billing.Rate{{Component: "output", Period: model.PricingPeriodPeak, ContextMinTokens: 0, AmountNanos: 3_000_000}},
	})
	if err != nil {
		t.Fatalf("CorrectPrice: %v", err)
	}
	if res.AffectedUsageCount != 1 {
		t.Fatalf("affected = %d, want 1", res.AffectedUsageCount)
	}
	rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
	if rows[0].PricingPeriod != model.PricingPeriodOffpeak ||
		rows[0].CostVendorNanos != 100 || rows[0].CostPlatformNanos != 100 {
		t.Fatalf("row after holiday override = period %q costs %d/%d, want offpeak 100/100",
			rows[0].PricingPeriod, rows[0].CostVendorNanos, rows[0].CostPlatformNanos)
	}
	summary := findUsageSummary(t, store, m.ID, 2)
	if summary.CostVendorNanos != 100 || summary.CostPlatformNanos != 100 {
		t.Fatalf("summary = %d/%d, want 100/100", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
}

// 未知价目返回 not found 错误。
func TestCorrectPrice_UnknownPriceNotFound(t *testing.T) {
	store, _ := newCorrectionTestStore(t)
	_, err := billing.CorrectPrice(context.Background(), store, 987654, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 1},
	})
	if err == nil || !model.IsNotFound(err) {
		t.Fatalf("err = %v, want model.IsNotFound", err)
	}
}

// 存在非 computed/upstream 的计价来源时整体失败且不产生任何修改。
func TestCorrectPrice_RollbackOnUnexpectedPricingSource(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       "{}",
		BaseOutputNanos: 1_000_000,
	}
	origRates := []model.AIModelPriceRate{
		{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 1_000_000},
	}
	if err := store.CreateProviderModelPrice(ctx, p, origRates); err != nil {
		t.Fatalf("create price: %v", err)
	}
	bad := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		CompletionTokens:  100,
		TotalTokens:       100,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     "legacy",
		FXRateMicros:      1_000_000,
		CreatedAt:         time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}
	bad.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, bad); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, bad); err != nil {
		t.Fatalf("upsert daily usage: %v", err)
	}

	_, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
	})
	if err == nil || !strings.Contains(err.Error(), "unexpected pricing_source") {
		t.Fatalf("err = %v, want unexpected pricing_source", err)
	}
	gotHeader, err := store.GetProviderModelPrice(ctx, p.ID)
	if err != nil {
		t.Fatalf("get price: %v", err)
	}
	if gotHeader.BaseOutputNanos != 1_000_000 || gotHeader.PeakHours != "{}" {
		t.Fatalf("header changed after rollback: %+v", gotHeader)
	}
	gotRates, err := store.ListAIModelPriceRates(ctx, p.ID)
	if err != nil || len(gotRates) != 1 || gotRates[0].AmountNanos != 1_000_000 {
		t.Fatalf("rates changed after rollback: %+v err=%v", gotRates, err)
	}
	gotRows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, "legacy", 0, 10)
	if err != nil || len(gotRows) != 1 ||
		gotRows[0].CostVendorNanos != 100 || gotRows[0].CostPlatformNanos != 100 ||
		gotRows[0].PricingPeriod != model.PricingPeriodOffpeak {
		t.Fatalf("usage changed after rollback: %+v err=%v", gotRows, err)
	}
	summary := findUsageSummary(t, store, m.ID, 2)
	if summary.CostVendorNanos != 100 || summary.CostPlatformNanos != 100 {
		t.Fatalf("daily summary changed after rollback: %d/%d", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
	if n := countRawRows(t, raw, "ai_model_price_corrections"); n != 0 {
		t.Fatalf("ai_model_price_corrections = %d, want 0", n)
	}
}

// 纠错提交后并发落入的自算行由 ResyncPriceUsage 补扫：仅更新发生变化的行并修正日聚合，
// 不写审计行；再次调用无变化返回 0。
func TestResyncPriceUsage_UpdatesStragglerAndDailySummary(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       "{}",
		BaseOutputNanos: 1_000_000,
	}
	if err := store.CreateProviderModelPrice(ctx, p, nil); err != nil {
		t.Fatalf("create price: %v", err)
	}
	created := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	initial := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		GroupID:           3,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	initial.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, initial); err != nil {
		t.Fatalf("insert initial usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, initial); err != nil {
		t.Fatalf("upsert initial daily: %v", err)
	}

	res, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
	})
	if err != nil {
		t.Fatalf("CorrectPrice: %v", err)
	}
	if res.AffectedUsageCount != 1 || res.PeakHoursChanged {
		t.Fatalf("correct result = %+v, want affected=1 peak_hours_changed=false", res)
	}

	// 模拟纠错事务提交后才落库的自算行（仍按旧价记账与聚合）。
	straggler := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		GroupID:           3,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	straggler.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, straggler); err != nil {
		t.Fatalf("insert straggler usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, straggler); err != nil {
		t.Fatalf("upsert straggler daily: %v", err)
	}
	if summary := findUsageSummary(t, store, m.ID, 2); summary.CostVendorNanos != 300 || summary.CostPlatformNanos != 300 {
		t.Fatalf("daily summary before resync = %d/%d, want 300/300", summary.CostVendorNanos, summary.CostPlatformNanos)
	}

	resynced, err := billing.ResyncPriceUsage(ctx, store, p.ID, false)
	if err != nil {
		t.Fatalf("ResyncPriceUsage: %v", err)
	}
	if resynced != 1 {
		t.Fatalf("resynced = %d, want 1", resynced)
	}
	rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v err=%v, want 2", rows, err)
	}
	for i := range rows {
		if rows[i].CostVendorNanos != 200 || rows[i].CostPlatformNanos != 200 || rows[i].PricingPeriod != model.PricingPeriodOffpeak {
			t.Fatalf("row %d after resync = %+v, want 200/200 offpeak", i, rows[i])
		}
	}
	if summary := findUsageSummary(t, store, m.ID, 2); summary.CostVendorNanos != 400 || summary.CostPlatformNanos != 400 {
		t.Fatalf("daily summary after resync = %d/%d, want 400/400", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
	if n := countRawRows(t, raw, "ai_model_price_corrections"); n != 1 {
		t.Fatalf("ai_model_price_corrections = %d, want 1 (resync must not write audit)", n)
	}

	resynced, err = billing.ResyncPriceUsage(ctx, store, p.ID, false)
	if err != nil {
		t.Fatalf("second ResyncPriceUsage: %v", err)
	}
	if resynced != 0 {
		t.Fatalf("second resynced = %d, want 0", resynced)
	}
	if summary := findUsageSummary(t, store, m.ID, 2); summary.CostVendorNanos != 400 || summary.CostPlatformNanos != 400 {
		t.Fatalf("daily summary after second resync = %d/%d, want 400/400", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
}

// recheckPeak=true 时按当前快照的 peak_hours 与当前日历重判时段并重算金额。
func TestResyncPriceUsage_RecheckPeak(t *testing.T) {
	store, _ := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, true)
	schedule := `{"timezone":"UTC","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC),
		PeakHours:       schedule,
		BaseOutputNanos: 1_000_000,
	}
	rates := []model.AIModelPriceRate{
		{Component: "output", Period: "peak", ContextMinTokens: 0, AmountNanos: 3_000_000},
		{Component: "output", Period: "offpeak", ContextMinTokens: 0, AmountNanos: 1_000_000},
	}
	if err := store.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatalf("create price: %v", err)
	}
	// 2026-11-02 是周一，UTC 10:00 命中 peak 窗口。
	created := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	row := &model.LLMUsageLog{
		APIKeyID:          1,
		UserID:            1,
		ProviderModelID:   m.ID,
		ServiceModelID:    2,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
		PriceID:           p.ID,
		PricingPeriod:     model.PricingPeriodOffpeak,
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	row.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, row); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, row); err != nil {
		t.Fatalf("upsert daily: %v", err)
	}

	resynced, err := billing.ResyncPriceUsage(ctx, store, p.ID, false)
	if err != nil {
		t.Fatalf("ResyncPriceUsage without recheck: %v", err)
	}
	if resynced != 0 {
		t.Fatalf("resynced without recheck = %d, want 0", resynced)
	}
	resynced, err = billing.ResyncPriceUsage(ctx, store, p.ID, true)
	if err != nil {
		t.Fatalf("ResyncPriceUsage with recheck: %v", err)
	}
	if resynced != 1 {
		t.Fatalf("resynced with recheck = %d, want 1", resynced)
	}
	rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
	if rows[0].PricingPeriod != model.PricingPeriodPeak ||
		rows[0].CostVendorNanos != 300 || rows[0].CostPlatformNanos != 300 {
		t.Fatalf("row after recheck = period %q costs %d/%d, want peak 300/300",
			rows[0].PricingPeriod, rows[0].CostVendorNanos, rows[0].CostPlatformNanos)
	}
	if summary := findUsageSummary(t, store, m.ID, 2); summary.CostVendorNanos != 300 || summary.CostPlatformNanos != 300 {
		t.Fatalf("daily summary after recheck = %d/%d, want 300/300", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
}

// 超过单批 500 条的自算明细按游标分批全部重算；同一日聚合键的多行增量合并为一次更新。
func TestCorrectPrice_BatchesBeyond500AndAggregatesSameDailyKey(t *testing.T) {
	store, _ := newCorrectionTestStore(t)
	ctx := context.Background()
	m := createCorrectionModel(t, store, false)
	p := &model.AIModelPrice{
		ProviderModelID: m.ID,
		Currency:        "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:       "{}",
		BaseOutputNanos: 1_000_000,
	}
	if err := store.CreateProviderModelPrice(ctx, p, nil); err != nil {
		t.Fatalf("create price: %v", err)
	}
	const totalRows = 505
	created := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	err := store.WithTx(ctx, func(tx *model.Store) error {
		for i := 0; i < totalRows; i++ {
			entry := &model.LLMUsageLog{
				APIKeyID:          1,
				UserID:            1,
				ProviderModelID:   m.ID,
				ServiceModelID:    2,
				CompletionTokens:  10,
				TotalTokens:       10,
				CostVendorNanos:   10,
				CostPlatformNanos: 10,
				PriceID:           p.ID,
				PricingPeriod:     model.PricingPeriodOffpeak,
				PricingSource:     model.PricingSourceComputed,
				FXRateMicros:      1_000_000,
				Currency:          "CNY",
				CreatedAt:         created,
			}
			entry.SetCountTowardQuota(true)
			if err := tx.InsertUsageLog(ctx, entry); err != nil {
				return err
			}
			if err := tx.UpsertDailyUsage(ctx, entry); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed usage rows: %v", err)
	}

	res, err := billing.CorrectPrice(ctx, store, p.ID, billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
	})
	if err != nil {
		t.Fatalf("CorrectPrice: %v", err)
	}
	if res.AffectedUsageCount != totalRows {
		t.Fatalf("affected = %d, want %d", res.AffectedUsageCount, totalRows)
	}
	rows, err := store.ListUsageLogsByPriceSource(ctx, p.ID, model.PricingSourceComputed, 0, 0)
	if err != nil || len(rows) != totalRows {
		t.Fatalf("rows = %d err=%v, want %d", len(rows), err, totalRows)
	}
	for i := range rows {
		if rows[i].CostVendorNanos != 20 || rows[i].CostPlatformNanos != 20 {
			t.Fatalf("row %d costs = %d/%d, want 20/20", i, rows[i].CostVendorNanos, rows[i].CostPlatformNanos)
		}
	}
	summary := findUsageSummary(t, store, m.ID, 2)
	if summary.CostVendorNanos != 10100 || summary.CostPlatformNanos != 10100 {
		t.Fatalf("daily summary = %d/%d, want 10100/10100", summary.CostVendorNanos, summary.CostPlatformNanos)
	}
}

// TestCorrectPriceGroup_CorrectsAllVariantsAtomically 覆盖模型组纠错：同一事务内按生效时刻
// 找到全组快照，逐变体重算历史自算用量/日聚合、各写一条审计，并汇总计数。
func TestCorrectPriceGroup_CorrectsAllVariantsAtomically(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	rows := []model.AIModel{
		{Provider: "p", ModelID: "group-correct", ModelName: "m", URL: "https://up.example/v1", CredentialID: 1, ModelType: model.AIModelKindUp, ProtocolType: "openai-completions", QuotaDay: -1, Enabled: true},
		{Provider: "p", ModelID: "group-correct", ModelName: "m", URL: "https://up.example/v1", CredentialID: 2, ModelType: model.AIModelKindUp, ProtocolType: "openai-completions", QuotaDay: -1, Enabled: true},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("CreateProviderModelGroup: %v", err)
	}
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if _, err := store.CreateProviderModelPriceGroup(ctx, rows[0].ID, model.AIModelPrice{
		Currency: "CNY", EffectiveAt: at, PeakHours: "{}", BaseOutputNanos: 1_000_000,
	}, []model.AIModelPriceRate{{Component: "output", Period: "", AmountNanos: 0}}); err != nil {
		t.Fatalf("CreateProviderModelPriceGroup: %v", err)
	}
	priceIDs := make([]uint, len(rows))
	for i, row := range rows {
		snaps, err := store.ListProviderModelPriceSnapshots(ctx, row.ID)
		if err != nil || len(snaps) != 1 {
			t.Fatalf("row %d snapshots = %+v err=%v", row.ID, snaps, err)
		}
		priceIDs[i] = snaps[0].Price.ID
	}

	created := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	for i, pid := range priceIDs {
		row := &model.LLMUsageLog{
			APIKeyID:          uint(10 + i),
			UserID:            uint(1 + i),
			ProviderModelID:   rows[i].ID,
			ServiceModelID:    uint(20 + i),
			GroupID:           0,
			PromptTokens:      10,
			CompletionTokens:  100,
			TotalTokens:       110,
			CostVendorNanos:   100,
			CostPlatformNanos: 100,
			PriceID:           pid,
			PricingPeriod:     model.PricingPeriodOffpeak,
			PricingSource:     model.PricingSourceComputed,
			FXRateMicros:      1_000_000,
			CreatedAt:         created,
		}
		row.SetCountTowardQuota(true)
		if err := store.InsertUsageLog(ctx, row); err != nil {
			t.Fatalf("insert computed usage %d: %v", i, err)
		}
		if err := store.UpsertDailyUsage(ctx, row); err != nil {
			t.Fatalf("upsert computed summary %d: %v", i, err)
		}
	}
	upstream := &model.LLMUsageLog{
		APIKeyID:          99,
		UserID:            9,
		ProviderModelID:   rows[1].ID,
		ServiceModelID:    29,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		CostVendorNanos:   999999,
		CostPlatformNanos: 999999,
		PriceID:           priceIDs[1],
		PricingPeriod:     "",
		PricingSource:     model.PricingSourceUpstream,
		FXRateMicros:      1_000_000,
		CreatedAt:         created,
	}
	if err := store.InsertUsageLog(ctx, upstream); err != nil {
		t.Fatalf("insert upstream usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, upstream); err != nil {
		t.Fatalf("upsert upstream summary: %v", err)
	}

	res, err := billing.CorrectPriceGroup(ctx, store, rows[0].ID, priceIDs[0], billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 1_000_000},
		Rates:     []billing.Rate{{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 3_000_000}},
	})
	if err != nil {
		t.Fatalf("CorrectPriceGroup: %v", err)
	}
	if res.AffectedUsageCount != 2 || res.SkippedUpstreamCount != 1 || len(res.PriceIDs) != 2 {
		t.Fatalf("group result = %+v, want affected=2 skipped=1 price_ids=2", res)
	}
	for _, pid := range priceIDs {
		if res.PeakHoursChanged[pid] {
			t.Fatalf("peak_hours changed for price %d, want false", pid)
		}
		snaps, err := store.GetProviderModelPriceSnapshot(ctx, pid)
		if err != nil {
			t.Fatalf("reload snapshot %d: %v", pid, err)
		}
		if len(snaps.Rates) != 1 || snaps.Rates[0].AmountNanos != 3_000_000 {
			t.Fatalf("price %d rates after group correction = %+v", pid, snaps.Rates)
		}
	}
	for i, pid := range priceIDs {
		computedRows, err := store.ListUsageLogsByPriceSource(ctx, pid, model.PricingSourceComputed, 0, 10)
		if err != nil || len(computedRows) != 1 || computedRows[0].CostVendorNanos != 300 || computedRows[0].CostPlatformNanos != 300 {
			t.Fatalf("variant %d computed rows = %+v err=%v, want cost 300/300", i, computedRows, err)
		}
		summary := findUsageSummary(t, store, rows[i].ID, uint(20+i))
		if summary.CostVendorNanos != 300 || summary.CostPlatformNanos != 300 {
			t.Fatalf("variant %d summary = %d/%d, want 300/300", i, summary.CostVendorNanos, summary.CostPlatformNanos)
		}
	}
	upstreamRows, err := store.ListUsageLogsByPriceSource(ctx, priceIDs[1], model.PricingSourceUpstream, 0, 10)
	if err != nil || len(upstreamRows) != 1 || upstreamRows[0].CostVendorNanos != 999999 {
		t.Fatalf("upstream rows = %+v err=%v", upstreamRows, err)
	}
	var recs []model.AIModelPriceCorrection
	if err := raw.Order("id ASC").Find(&recs).Error; err != nil {
		t.Fatalf("list corrections: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("audit rows = %d, want 2 (one per variant)", len(recs))
	}
	seen := map[uint]model.AIModelPriceCorrection{}
	for _, rec := range recs {
		seen[rec.PriceID] = rec
	}
	for i, pid := range priceIDs {
		rec, ok := seen[pid]
		if !ok || rec.ProviderModelID != rows[i].ID || rec.AffectedUsageCount != 1 {
			t.Fatalf("audit for price %d = %+v (present=%v)", pid, rec, ok)
		}
		if i == 1 && rec.SkippedUpstreamCount != 1 {
			t.Fatalf("audit for price %d skipped = %d, want 1", pid, rec.SkippedUpstreamCount)
		}
	}
}

// TestCorrectPriceGroup_RollsBackAllVariantsOnFailure 覆盖组纠错全有或全无：后一个变体失败时
// 前一个变体的价目、费率、用量与审计行全部回滚。
func TestCorrectPriceGroup_RollsBackAllVariantsOnFailure(t *testing.T) {
	store, raw := newCorrectionTestStore(t)
	ctx := context.Background()
	rows := []model.AIModel{
		{Provider: "p", ModelID: "group-rollback", ModelName: "m", URL: "https://up.example/v1", CredentialID: 1, ModelType: model.AIModelKindUp, ProtocolType: "openai-completions", QuotaDay: -1, Enabled: true},
		{Provider: "p", ModelID: "group-rollback", ModelName: "m", URL: "https://up.example/v1", CredentialID: 2, ModelType: model.AIModelKindUp, ProtocolType: "openai-completions", QuotaDay: -1, Enabled: true},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("CreateProviderModelGroup: %v", err)
	}
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if _, err := store.CreateProviderModelPriceGroup(ctx, rows[0].ID, model.AIModelPrice{
		Currency: "CNY", EffectiveAt: at, PeakHours: "{}", BaseOutputNanos: 1_000_000,
	}, []model.AIModelPriceRate{{Component: "output", Period: "", AmountNanos: 111}}); err != nil {
		t.Fatalf("CreateProviderModelPriceGroup: %v", err)
	}
	priceIDs := make([]uint, len(rows))
	for i, row := range rows {
		snaps, err := store.ListProviderModelPriceSnapshots(ctx, row.ID)
		if err != nil || len(snaps) != 1 {
			t.Fatalf("row %d snapshots = %+v err=%v", row.ID, snaps, err)
		}
		priceIDs[i] = snaps[0].Price.ID
	}

	computed := &model.LLMUsageLog{
		APIKeyID: 1, UserID: 1, ProviderModelID: rows[0].ID, ServiceModelID: 30,
		PromptTokens: 10, CompletionTokens: 100, TotalTokens: 110,
		CostVendorNanos: 10, CostPlatformNanos: 10, PriceID: priceIDs[0],
		PricingPeriod: "", PricingSource: model.PricingSourceComputed, FXRateMicros: 1_000_000,
		CreatedAt: time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC),
	}
	computed.SetCountTowardQuota(true)
	if err := store.InsertUsageLog(ctx, computed); err != nil {
		t.Fatalf("insert computed usage: %v", err)
	}
	if err := store.UpsertDailyUsage(ctx, computed); err != nil {
		t.Fatalf("upsert computed summary: %v", err)
	}
	bad := &model.LLMUsageLog{
		APIKeyID: 2, UserID: 2, ProviderModelID: rows[1].ID, ServiceModelID: 31,
		PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2,
		CostVendorNanos: 1, CostPlatformNanos: 1, PriceID: priceIDs[1],
		PricingPeriod: "", PricingSource: "unexpected-source", FXRateMicros: 1_000_000,
		CreatedAt: time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC),
	}
	if err := store.InsertUsageLog(ctx, bad); err != nil {
		t.Fatalf("insert unexpected usage: %v", err)
	}

	_, err := billing.CorrectPriceGroup(ctx, store, rows[0].ID, priceIDs[0], billing.PriceCorrection{
		PeakHours: "{}",
		Base:      billing.BasePrice{Output: 2_000_000},
		Rates:     []billing.Rate{{Component: "output", Period: "", ContextMinTokens: 0, AmountNanos: 222}},
	})
	if err == nil || !strings.Contains(err.Error(), "unexpected pricing_source") {
		t.Fatalf("CorrectPriceGroup err = %v, want unexpected pricing_source", err)
	}
	for i, pid := range priceIDs {
		snaps, err := store.GetProviderModelPriceSnapshot(ctx, pid)
		if err != nil {
			t.Fatalf("reload snapshot %d: %v", pid, err)
		}
		if snaps.Price.BaseOutputNanos != 1_000_000 || len(snaps.Rates) != 1 || snaps.Rates[0].AmountNanos != 111 {
			t.Fatalf("variant %d not rolled back: %+v", i, snaps)
		}
	}
	rowsOut, err := store.ListUsageLogsByPriceSource(ctx, priceIDs[0], model.PricingSourceComputed, 0, 10)
	if err != nil || len(rowsOut) != 1 || rowsOut[0].CostVendorNanos != 10 {
		t.Fatalf("computed usage changed after rollback: %+v err=%v", rowsOut, err)
	}
	summary := findUsageSummary(t, store, rows[0].ID, 30)
	if summary.CostVendorNanos != 10 {
		t.Fatalf("summary changed after rollback: %+v", summary)
	}
	if n := countRawRows(t, raw, "ai_model_price_corrections"); n != 0 {
		t.Fatalf("audit rows after rollback = %d, want 0", n)
	}
}
