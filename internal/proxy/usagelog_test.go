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

package proxy_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"aigate/internal/billing"
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// TestDecisionCallLogsServiceModelID 钉住决策模型内部调用的记账归属：
// 上游维度记决策模型自己（provider_model_id），归属维度记本次请求命中的下游名
// （service_model_id），且 CountTowardQuota=false 口径不变。
func TestDecisionCallLogsServiceModelID(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	cheap := a.mustCreateChatModel(t, "cheap-model")
	strong := a.mustCreateChatModel(t, "chosen-model")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, cheap.ID, 0)
	a.addTarget(t, svc, strong.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status = %d, want 200", resp.StatusCode)
	}
	_ = readBody(t, resp)
	a.stopUsage()

	db := openReadDB(t, a.dsn)
	var rows []model.LLMUsageLog
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("list usage logs: %v", err)
	}
	var decisionRows []model.LLMUsageLog
	for _, r := range rows {
		if !r.CountsTowardQuota() {
			decisionRows = append(decisionRows, r)
		}
	}
	if len(decisionRows) != 1 {
		t.Fatalf("non-counted rows = %d, want 1 (the decision call)", len(decisionRows))
	}
	row := decisionRows[0]
	if row.ServiceModelID != svc.ID {
		t.Fatalf("decision row service_model_id = %d, want %d (attributed to the downstream name)",
			row.ServiceModelID, svc.ID)
	}
	if row.ProviderModelID != decider.ID {
		t.Fatalf("decision row provider_model_id = %d, want %d (the decision upstream model)",
			row.ProviderModelID, decider.ID)
	}

	// 普通转发行两个维度都在：上游是选中的候选，下游是请求命中的名字。
	var forwarded []model.LLMUsageLog
	for _, r := range rows {
		if r.CountsTowardQuota() {
			forwarded = append(forwarded, r)
		}
	}
	if len(forwarded) != 1 {
		t.Fatalf("counted rows = %d, want 1 (the forwarded request)", len(forwarded))
	}
	if got := forwarded[0]; got.ServiceModelID != svc.ID ||
		(got.ProviderModelID != strong.ID && got.ProviderModelID != cheap.ID) {
		t.Fatalf("forwarded row dimensions = %d/%d, want service=%d provider in {%d,%d}",
			got.ProviderModelID, got.ServiceModelID, svc.ID, cheap.ID, strong.ID)
	}
}

// TestUsageWriter_DroppedCountsOverflow 覆盖有界队列满且无消费者时的丢弃计数：
// buffer=1 时第一条入队，后续两条直接丢弃。
func TestUsageWriter_DroppedCountsOverflow(t *testing.T) {
	store, _ := newTestStore(t)

	w := proxy.NewUsageWriter(store, 1, nil)
	// 故意不调用 Start：没有消费者，队列容量恒为 1。
	for i := 0; i < 3; i++ {
		w.Submit(model.LLMUsageLog{TotalTokens: 1, StatusCode: 200})
	}
	if got := w.Dropped(); got < 2 {
		t.Fatalf("Dropped() = %d, want >= 2", got)
	}
}

// TestUsageWriter_StartStopFlushesQueue 覆盖 Start 消费 + Stop 排空后记录落库：
// 表侧断言 llm_usage_logs 逐条落库、daily_usage_summaries 聚合累计。
func TestUsageWriter_StartStopFlushesQueue(t *testing.T) {
	store, dsn := newTestStore(t)
	read := openReadDB(t, dsn)

	w := proxy.NewUsageWriter(store, 8, nil)
	w.Start()
	for i := 0; i < 3; i++ {
		w.Submit(model.LLMUsageLog{
			APIKeyID:         7,
			UserID:           11,
			GroupID:          3,
			ProviderModelID:  42,
			ServiceModelID:   43,
			Model:            "mock-a",
			Provider:         "mock-provider",
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
			StatusCode:       200,
		})
	}
	w.Stop(context.Background())

	if got := w.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0 (consumer running)", got)
	}

	if n := countRows(t, read, &model.LLMUsageLog{}); n != 3 {
		t.Fatalf("llm_usage_logs rows = %d, want 3", n)
	}
	if n := countRows(t, read, &model.DailyUsageSummary{}); n != 1 {
		t.Fatalf("daily_usage_summaries rows = %d, want 1 (aggregated by date/user/key/model)", n)
	}

	var summary model.DailyUsageSummary
	if err := read.First(&summary).Error; err != nil {
		t.Fatalf("load daily summary: %v", err)
	}
	if summary.UserID != 11 || summary.APIKeyID != 7 ||
		summary.ProviderModelID != 42 || summary.ServiceModelID != 43 {
		t.Fatalf("daily summary identity = %+v, want user=11 key=7 provider=42 service=43", summary)
	}
	if summary.PromptTokens != 30 || summary.CompletionTokens != 15 || summary.TotalTokens != 45 {
		t.Fatalf("daily summary tokens = %+v, want prompt=30 completion=15 total=45", summary)
	}
	if summary.RequestCount != 3 {
		t.Fatalf("daily summary request_count = %d, want 3", summary.RequestCount)
	}
}

// TestUsageWriter_SubmitAfterStopDoesNotPanic 覆盖停机后的 Submit：
// 不得 panic（send on closed channel），并计入丢弃；重复 Stop 也不 panic。
func TestUsageWriter_SubmitAfterStopDoesNotPanic(t *testing.T) {
	store, _ := newTestStore(t)

	w := proxy.NewUsageWriter(store, 4, nil)
	w.Start()
	w.Stop(context.Background())

	before := w.Dropped()
	for i := 0; i < 2; i++ {
		w.Submit(model.LLMUsageLog{TotalTokens: 1})
	}
	if got := w.Dropped() - before; got != 2 {
		t.Fatalf("dropped after stop = %d, want 2", got)
	}
	w.Stop(context.Background()) // 重复 Stop：空操作
}

// ---------------------------------------------------------------------------
// 计价：消费侧把一笔请求折算成两个金额列
// ---------------------------------------------------------------------------

// okSource 让 Engine 计价成功：CNY 模型、一条已生效的空闲价目、同币种无需汇率。
type okSource struct{}

func (okSource) Model(context.Context, uint) (billing.ModelInfo, error) {
	return billing.ModelInfo{Currency: "CNY", UseUpstreamCost: true}, nil
}

func (okSource) Prices(_ context.Context, _ uint) ([]billing.DatedPrice, error) {
	return []billing.DatedPrice{{ID: 1, EffectiveAt: time.Now().Add(-time.Hour), Currency: "CNY",
		Base: billing.BasePrice{Output: 4_000_000_000}}}, nil
}

func (okSource) Rate(context.Context, string, string) ([]billing.DatedRate, error) { return nil, nil }

func (okSource) Calendar(context.Context, time.Time, time.Time) (billing.Calendar, error) {
	return billing.NewCalendar(nil), nil
}

func (okSource) PlatformCurrency(context.Context) (string, error) { return "CNY", nil }

// brokenSource 让 Engine 计价失败：没有任何生效价目。
type brokenSource struct{ okSource }

func (brokenSource) Prices(context.Context, uint) ([]billing.DatedPrice, error) { return nil, nil }

// missingRateSource 只缺汇率：模型币种 USD、平台 CNY 且无汇率，引擎仍返回模型币种金额。
// missingRateSource 让 Engine 在折算时缺汇率：金额币种是 USD，平台结算币种是 CNY，
// 且不提供任何 USD->CNY 汇率。
//
// 金额币种取**价目快照**的币种（不是模型币种），因此这里必须把快照也配成 USD；
// 只改 Model() 的币种不会生效——快照币种优先，模型币种只在快照没带币种时兜底。
type missingRateSource struct{ okSource }

func (missingRateSource) Model(context.Context, uint) (billing.ModelInfo, error) {
	return billing.ModelInfo{Currency: "USD", UseUpstreamCost: true}, nil
}

func (missingRateSource) Prices(context.Context, uint) ([]billing.DatedPrice, error) {
	return []billing.DatedPrice{{ID: 1, EffectiveAt: time.Now().Add(-time.Hour), Currency: "USD",
		Base: billing.BasePrice{Output: 4_000_000_000}}}, nil
}

func TestUsageWriter_StoresTwoCostColumns(t *testing.T) {
	store, dsn := newTestStore(t)
	w := proxy.NewUsageWriter(store, 8, billing.NewEngine(okSource{}, time.UTC))
	w.Start()
	// 1000 输出 token × 4 元/百万 = 0.004 元 = 4_000_000 纳元
	w.Submit(model.LLMUsageLog{UserID: 1, ProviderModelID: 7, CompletionTokens: 1000, TotalTokens: 1000, CreatedAt: time.Now().UTC()})
	w.Stop(context.Background())
	logs, _, err := store.ListUsageLogs(context.Background(), model.UsageFilter{}, 1, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %+v err=%v", logs, err)
	}
	row := logs[0]
	if row.CostVendorNanos != 4_000_000 || row.CostPlatformNanos != 4_000_000 {
		t.Fatalf("costs = %+v, want 4000000/4000000", row)
	}
	if row.PricingSource != model.PricingSourceComputed || row.PricingPeriod != "" ||
		row.PriceID != 1 || row.FXRateMicros != billing.SameCurrencyRate {
		t.Fatalf("pricing metadata = %+v, want computed/price=1/period=''/fx=1e6", row)
	}
	// 日聚合与明细同口径累加。
	var summary model.DailyUsageSummary
	read := openReadDB(t, dsn)
	if err := read.First(&summary).Error; err != nil {
		t.Fatalf("load daily summary: %v", err)
	}
	if summary.CostVendorNanos != 4_000_000 || summary.CostPlatformNanos != 4_000_000 || summary.Currency != "CNY" {
		t.Fatalf("daily summary cost = %+v, want 4000000/4000000 CNY", summary)
	}
}

func TestUsageWriter_BillingErrorStillWritesRow(t *testing.T) {
	store, _ := newTestStore(t)
	w := proxy.NewUsageWriter(store, 8, billing.NewEngine(brokenSource{}, time.UTC))
	w.Start()
	w.Submit(model.LLMUsageLog{UserID: 1, ProviderModelID: 7, TotalTokens: 10, CreatedAt: time.Now().UTC()})
	w.Stop(context.Background())
	logs, _, err := store.ListUsageLogs(context.Background(), model.UsageFilter{}, 1, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("row must survive billing failure: %+v err=%v", logs, err)
	}
	if logs[0].CostVendorNanos != 0 || logs[0].CostPlatformNanos != 0 {
		t.Fatalf("costs must be zero on failure: %+v", logs[0])
	}
	if logs[0].PricingSource != "" || logs[0].PriceID != 0 || logs[0].PricingPeriod != "" || logs[0].FXRateMicros != 0 {
		t.Fatalf("pricing metadata must be zero on failure: %+v", logs[0])
	}
}

// TestUsageWriter_MissingRateKeepsVendorCost 覆盖「仅缺汇率」：模型币种金额照常落库，
// 平台币种金额记 0，绝不因为折算失败就把整行金额清零。
func TestUsageWriter_MissingRateKeepsVendorCost(t *testing.T) {
	store, _ := newTestStore(t)
	w := proxy.NewUsageWriter(store, 8, billing.NewEngine(missingRateSource{}, time.UTC))
	w.Start()
	w.Submit(model.LLMUsageLog{UserID: 1, ProviderModelID: 7, CompletionTokens: 1000, TotalTokens: 1000, CreatedAt: time.Now().UTC()})
	w.Stop(context.Background())
	logs, _, err := store.ListUsageLogs(context.Background(), model.UsageFilter{}, 1, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %+v err=%v", logs, err)
	}
	if logs[0].CostVendorNanos != 4_000_000 || logs[0].CostPlatformNanos != 0 {
		t.Fatalf("costs = %+v, want vendor=4000000 platform=0", logs[0])
	}
	if logs[0].PricingSource != model.PricingSourceComputed || logs[0].PriceID != 1 ||
		logs[0].FXRateMicros != 0 || logs[0].PricingPeriod != "" {
		t.Fatalf("pricing metadata = %+v, want computed/price=1/fx=0/period=''", logs[0])
	}
}

// TestUsageWriter_ReportedCostPreferred 覆盖上游自报优先：自报 0.5 单位 = 500000000 纳元，
// 不得被空闲价目自算的 4000 覆盖。
func TestUsageWriter_ReportedCostPreferred(t *testing.T) {
	store, _ := newTestStore(t)
	w := proxy.NewUsageWriter(store, 8, billing.NewEngine(okSource{}, time.UTC))
	w.Start()
	reported := 0.5
	w.Submit(model.LLMUsageLog{UserID: 1, ProviderModelID: 7, CompletionTokens: 1000, TotalTokens: 1000,
		ReportedCost: &reported, CreatedAt: time.Now().UTC()})
	w.Stop(context.Background())
	logs, _, err := store.ListUsageLogs(context.Background(), model.UsageFilter{}, 1, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %+v err=%v", logs, err)
	}
	if logs[0].CostVendorNanos != 500_000_000 || logs[0].CostPlatformNanos != 500_000_000 {
		t.Fatalf("costs = %+v, want 500000000/500000000 from upstream report", logs[0])
	}
	if logs[0].PricingSource != model.PricingSourceUpstream || logs[0].PricingPeriod != "" ||
		logs[0].PriceID != 1 || logs[0].FXRateMicros != billing.SameCurrencyRate {
		t.Fatalf("pricing metadata = %+v, want upstream/price=1/period=''/fx=1e6", logs[0])
	}
}

// TestUsageWriter_NilBillerSkipsPricing 覆盖未装配计价：行照常落库、金额保持 0。
func TestUsageWriter_NilBillerSkipsPricing(t *testing.T) {
	store, _ := newTestStore(t)
	w := proxy.NewUsageWriter(store, 8, nil)
	w.Start()
	w.Submit(model.LLMUsageLog{UserID: 1, ProviderModelID: 7, TotalTokens: 10, CreatedAt: time.Now().UTC()})
	w.Stop(context.Background())
	logs, _, err := store.ListUsageLogs(context.Background(), model.UsageFilter{}, 1, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %+v err=%v", logs, err)
	}
	if logs[0].CostVendorNanos != 0 || logs[0].CostPlatformNanos != 0 || logs[0].Currency != "" {
		t.Fatalf("costs = %+v, want all zero without biller", logs[0])
	}
	if logs[0].PricingSource != "" || logs[0].PriceID != 0 || logs[0].FXRateMicros != 0 {
		t.Fatalf("pricing metadata must stay zero without biller: %+v", logs[0])
	}
}

// peakSource 启用峰谷定价：工作日 09:00–12:00（UTC）为高峰，其余为空闲。
type peakSource struct{}

func (peakSource) Model(context.Context, uint) (billing.ModelInfo, error) {
	return billing.ModelInfo{Currency: "CNY", EnablePeak: true}, nil
}

func (peakSource) Prices(context.Context, uint) ([]billing.DatedPrice, error) {
	sched, _ := billing.ParsePeakSchedule(
		`{"timezone":"UTC","windows":[{"days":[1,2,3,4,5],"start":"09:00","end":"12:00"}]}`)
	return []billing.DatedPrice{{ID: 9, EffectiveAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Currency: "CNY",
		Schedule: sched,
		Base:     billing.BasePrice{Output: 4_000_000_000},
		Rates: []billing.Rate{{
			Component: billing.ComponentOutput, Period: "peak", AmountNanos: 8_000_000_000,
		}}}}, nil
}

func (peakSource) Rate(context.Context, string, string) ([]billing.DatedRate, error) { return nil, nil }

func (peakSource) Calendar(context.Context, time.Time, time.Time) (billing.Calendar, error) {
	return billing.NewCalendar(nil), nil
}

func (peakSource) PlatformCurrency(context.Context) (string, error) { return "CNY", nil }

// TestUsageWriter_PricingPeriodPersisted 覆盖启用峰谷时把实际时段（peak/offpeak）落库。
func TestUsageWriter_PricingPeriodPersisted(t *testing.T) {
	store, _ := newTestStore(t)
	w := proxy.NewUsageWriter(store, 8, billing.NewEngine(peakSource{}, time.UTC))
	w.Start()
	// 2026-11-23 周一 10:00 UTC → 高峰；2026-11-21 周六 03:00 UTC → 空闲。
	peakAt := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	offAt := time.Date(2026, 11, 21, 3, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{peakAt, offAt} {
		w.Submit(model.LLMUsageLog{UserID: 1, ProviderModelID: 7, CompletionTokens: 1000, TotalTokens: 1000, CreatedAt: at})
	}
	w.Stop(context.Background())
	logs, _, err := store.ListUsageLogs(context.Background(), model.UsageFilter{}, 1, 10)
	if err != nil || len(logs) != 2 {
		t.Fatalf("logs = %+v err=%v", logs, err)
	}
	byPeriod := map[string]model.LLMUsageLog{}
	for _, row := range logs {
		byPeriod[row.PricingPeriod] = row
	}
	peak, ok := byPeriod[model.PricingPeriodPeak]
	if !ok || peak.CostVendorNanos != 8_000_000 || peak.PriceID != 9 ||
		peak.PricingSource != model.PricingSourceComputed || peak.FXRateMicros != billing.SameCurrencyRate {
		t.Fatalf("peak row = %+v, want period=peak cost=8000000 price=9 computed fx=1e6", peak)
	}
	offpeak, ok := byPeriod[model.PricingPeriodOffpeak]
	if !ok || offpeak.CostVendorNanos != 4_000_000 || offpeak.PriceID != 9 ||
		offpeak.PricingSource != model.PricingSourceComputed || offpeak.FXRateMicros != billing.SameCurrencyRate {
		t.Fatalf("offpeak row = %+v, want period=offpeak cost=4000000 price=9 computed fx=1e6", offpeak)
	}
}

// TestUsageLog_TransportFieldsNotPersisted 覆盖 gorm:"-" 传输字段不进库：
// 落库后回读，ReportedCost 必须为空（否则上游自报成本会随每次读行重现）。
func TestUsageLog_TransportFieldsNotPersisted(t *testing.T) {
	store, dsn := newTestStore(t)
	reported := 1.25
	entry := model.LLMUsageLog{UserID: 1, ProviderModelID: 7, TotalTokens: 1, CreatedAt: time.Now().UTC(),
		ReportedCost: &reported, Currency: "CNY"}
	if err := store.InsertUsageLog(context.Background(), &entry); err != nil {
		t.Fatalf("insert usage log: %v", err)
	}
	read := openReadDB(t, dsn)
	var row model.LLMUsageLog
	if err := read.Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("load usage log: %v", err)
	}
	if row.ReportedCost != nil || row.Currency != "" {
		t.Fatalf("transport fields leaked into database: %+v", row)
	}
	// 表结构里也不得出现这两列。
	if read.Migrator().HasColumn(&model.LLMUsageLog{}, "reported_cost") ||
		read.Migrator().HasColumn(&model.LLMUsageLog{}, "currency") {
		t.Fatalf("transport fields must not be columns of llm_usage_logs")
	}
}
