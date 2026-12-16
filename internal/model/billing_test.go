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

// 按金额计费的数据层：价目快照、计费日历、汇率，以及用量表的两个金额列。

import (
	"errors"
	"testing"
	"time"

	"aigate/internal/model"
)

// 价目 4 个基础价列、时段 JSON 与费率行全字段回读。
func TestAIModelPrice_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	p := &model.AIModelPrice{
		ProviderModelID: 1, Currency: "CNY",
		EffectiveAt:         time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeakHours:           `{"timezone":"Asia/Shanghai","windows":[]}`,
		BaseInputNanos:      75_000_000,
		BaseOutputNanos:     300_000_000,
		BaseCacheReadNanos:  15_000_000,
		BaseCacheWriteNanos: 93_750_000,
	}
	if err := s.CreateProviderModelPrice(ctx, p, nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.ListProviderModelPriceSnapshots(ctx, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("list = %+v err=%v", got, err)
	}
	row := got[0].Price
	if row.BaseInputNanos != 75_000_000 || row.BaseOutputNanos != 300_000_000 ||
		row.BaseCacheReadNanos != 15_000_000 || row.BaseCacheWriteNanos != 93_750_000 {
		t.Fatalf("base prices = %+v", row)
	}
	if row.Currency != "CNY" || row.PeakHours != p.PeakHours {
		t.Fatalf("row = %+v, want currency CNY and peak_hours %q", row, p.PeakHours)
	}
	if !row.EffectiveAt.Equal(p.EffectiveAt) {
		t.Fatalf("EffectiveAt = %s, want %s", row.EffectiveAt, p.EffectiveAt)
	}
	if row.CreatedAt.IsZero() {
		t.Fatal("CreatedAt should be filled in")
	}
}

// 价目头与费率行同一事务写入；列表/单快照读取按 (component, period, context_min_tokens) 排序。
func TestCreateProviderModelPrice_WithRates(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	p := &model.AIModelPrice{
		ProviderModelID: 5, Currency: "CNY",
		EffectiveAt:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		BaseOutputNanos: 300_000_000,
	}
	rates := []model.AIModelPriceRate{
		{Component: "output", Period: "offpeak", ContextMinTokens: 128000, AmountNanos: 600_000_000},
		{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 150_000_000},
		{Component: "input", Period: "", ContextMinTokens: 0, AmountNanos: 75_000_000},
	}
	if err := s.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatalf("create: %v", err)
	}
	if p.ID == 0 {
		t.Fatal("price ID should be assigned")
	}
	for i := range rates {
		if rates[i].PriceID != p.ID || rates[i].ID == 0 {
			t.Fatalf("rates[%d] = %+v, want PriceID %d and assigned ID", i, rates[i], p.ID)
		}
	}

	snaps, err := s.ListProviderModelPriceSnapshots(ctx, 5)
	if err != nil || len(snaps) != 1 || len(snaps[0].Rates) != 3 {
		t.Fatalf("snapshots = %+v err=%v, want 1 snapshot with 3 rates", snaps, err)
	}
	wantOrder := []struct {
		component string
		period    string
		context   int64
	}{
		{"input", "", 0},
		{"input", "peak", 0},
		{"output", "offpeak", 128000},
	}
	for i, want := range wantOrder {
		r := snaps[0].Rates[i]
		if r.Component != want.component || r.Period != want.period || r.ContextMinTokens != want.context {
			t.Fatalf("rates[%d] = %+v, want %s/%s/%d", i, r, want.component, want.period, want.context)
		}
	}

	one, err := s.GetProviderModelPriceSnapshot(ctx, p.ID)
	if err != nil || len(one.Rates) != 3 || one.Price.ID != p.ID {
		t.Fatalf("GetProviderModelPriceSnapshot = %+v err=%v", one, err)
	}
	header, err := s.GetProviderModelPrice(ctx, p.ID)
	if err != nil || header.ID != p.ID || header.BaseOutputNanos != 300_000_000 {
		t.Fatalf("GetProviderModelPrice = %+v err=%v", header, err)
	}
	if _, err := s.GetProviderModelPriceSnapshot(ctx, 9999); !model.IsNotFound(err) {
		t.Fatalf("missing snapshot error = %v, want gorm.ErrRecordNotFound wrapped", err)
	}
	empty, err := s.ListProviderModelPriceSnapshots(ctx, 12345)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list = %#v err=%v, want non-nil empty slice", empty, err)
	}
}

// 校验拒绝重复的 (component, period, context_min_tokens) 组合。
func TestValidatePriceRates_RejectsDuplicates(t *testing.T) {
	rates := []model.AIModelPriceRate{
		{Component: "input", Period: "peak", ContextMinTokens: 128000, AmountNanos: 1},
		{Component: "input", Period: "peak", ContextMinTokens: 128000, AmountNanos: 2},
	}
	err := model.ValidatePriceRates(rates)
	if err == nil || !model.IsValidationError(err) {
		t.Fatalf("ValidatePriceRates = %v, want ValidationError", err)
	}
	if err := model.ValidatePriceRates(rates[:1]); err != nil {
		t.Fatalf("unique rate rejected: %v", err)
	}
	// 空串通配与 peak 是不同组合。
	if err := model.ValidatePriceRates([]model.AIModelPriceRate{
		{Component: "input", Period: "", ContextMinTokens: 128000, AmountNanos: 1},
		{Component: "input", Period: "peak", ContextMinTokens: 128000, AmountNanos: 2},
	}); err != nil {
		t.Fatalf("distinct period rates rejected: %v", err)
	}
}

// 非法费率字段逐项拒绝，且都是 ValidationError。
func TestValidatePriceRates_RejectsInvalidFields(t *testing.T) {
	cases := []struct {
		name  string
		rates []model.AIModelPriceRate
	}{
		{
			name:  "invalid component",
			rates: []model.AIModelPriceRate{{Component: "bogus", Period: "", AmountNanos: 1}},
		},
		{
			name:  "invalid period",
			rates: []model.AIModelPriceRate{{Component: "input", Period: "midnight", AmountNanos: 1}},
		},
		{
			name:  "negative context_min_tokens",
			rates: []model.AIModelPriceRate{{Component: "input", Period: "", ContextMinTokens: -1, AmountNanos: 1}},
		},
		{
			name:  "negative amount_nanos",
			rates: []model.AIModelPriceRate{{Component: "input", Period: "", AmountNanos: -1}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := model.ValidatePriceRates(tc.rates)
			if err == nil || !model.IsValidationError(err) {
				t.Fatalf("ValidatePriceRates = %v, want ValidationError", err)
			}
		})
	}
}

// 创建价目时任一基础价为负都返回 ValidationError，且不落库。
func TestCreateProviderModelPrice_RejectsNegativeBase(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		apply func(*model.AIModelPrice)
	}{
		{"base_input_nanos", func(p *model.AIModelPrice) { p.BaseInputNanos = -1 }},
		{"base_output_nanos", func(p *model.AIModelPrice) { p.BaseOutputNanos = -1 }},
		{"base_cache_read_nanos", func(p *model.AIModelPrice) { p.BaseCacheReadNanos = -1 }},
		{"base_cache_write_nanos", func(p *model.AIModelPrice) { p.BaseCacheWriteNanos = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: at}
			tc.apply(p)
			err := s.CreateProviderModelPrice(ctx, p, nil)
			if err == nil || !model.IsValidationError(err) {
				t.Fatalf("CreateProviderModelPrice = %v, want ValidationError", err)
			}
			if p.ID != 0 {
				t.Fatalf("rejected price got ID %d, want 0", p.ID)
			}
		})
	}
	if got, err := s.ListProviderModelPriceSnapshots(ctx, 1); err != nil || len(got) != 0 {
		t.Fatalf("rejected prices left rows: %+v err=%v", got, err)
	}
}

// 同一模型同一生效时刻只允许一条价目（uk_ai_model_prices_effective）。
func TestAIModelPrice_UniqueEffectiveAt(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := s.CreateProviderModelPrice(ctx, &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: at}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProviderModelPrice(ctx, &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: at}, nil); err == nil {
		t.Fatal("duplicate effective_at must be rejected")
	}
	// 另一个模型同生效时刻是不同快照，允许。
	if err := s.CreateProviderModelPrice(ctx, &model.AIModelPrice{ProviderModelID: 2, Currency: "CNY", EffectiveAt: at}, nil); err != nil {
		t.Fatalf("same effective_at on another model: %v", err)
	}
}

// 价目列表按 effective_at 倒序（新快照在前）。
func TestListProviderModelPriceSnapshots_NewestFirst(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{base, base.Add(2 * time.Hour), base.Add(time.Hour)} {
		if err := s.CreateProviderModelPrice(ctx, &model.AIModelPrice{ProviderModelID: 7, Currency: "CNY", EffectiveAt: at}, nil); err != nil {
			t.Fatalf("create %s: %v", at, err)
		}
	}
	got, err := s.ListProviderModelPriceSnapshots(ctx, 7)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("prices = %d, want 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		if !got[i-1].Price.EffectiveAt.After(got[i].Price.EffectiveAt) {
			t.Fatalf("prices not in effective_at DESC order: %s before %s",
				got[i-1].Price.EffectiveAt, got[i].Price.EffectiveAt)
		}
	}
}

// 删除价目与费率行后不再出现在列表里。
func TestDeleteProviderModelPrice(t *testing.T) {
	s, dsn := newTestStoreAt(t)
	ctx := testCtx()
	p := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	rates := []model.AIModelPriceRate{{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 100}}
	if err := s.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProviderModelPrice(ctx, p.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got, _ := s.ListProviderModelPriceSnapshots(ctx, 1); len(got) != 0 {
		t.Fatalf("prices left after delete: %+v", got)
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", p.ID); n != 0 {
		t.Fatalf("rates left after delete: %d", n)
	}
}

// 删除 id==0 是 no-op：不查不删，已有价目与费率行保持原样。
func TestDeleteProviderModelPrice_ZeroIDIsNoOp(t *testing.T) {
	s, dsn := newTestStoreAt(t)
	ctx := testCtx()
	p := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	rates := []model.AIModelPriceRate{{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 100}}
	if err := s.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProviderModelPrice(ctx, 0); err != nil {
		t.Fatalf("DeleteProviderModelPrice(0) = %v, want nil", err)
	}
	snaps, err := s.ListProviderModelPriceSnapshots(ctx, 1)
	if err != nil || len(snaps) != 1 || len(snaps[0].Rates) != 1 {
		t.Fatalf("snapshots after zero-id delete = %+v err=%v, want 1 snapshot with 1 rate", snaps, err)
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", p.ID); n != 1 {
		t.Fatalf("rates left after zero-id delete = %d, want 1", n)
	}
}

// 没有费率行的快照在 List/Get 返回非 nil 空切片，而不是 nil。
func TestProviderModelPriceSnapshot_EmptyRatesNonNil(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	p := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	if err := s.CreateProviderModelPrice(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	snaps, err := s.ListProviderModelPriceSnapshots(ctx, 1)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %+v err=%v, want 1", snaps, err)
	}
	if snaps[0].Rates == nil || len(snaps[0].Rates) != 0 {
		t.Fatalf("list snapshot rates = %#v, want non-nil empty slice", snaps[0].Rates)
	}
	one, err := s.GetProviderModelPriceSnapshot(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetProviderModelPriceSnapshot: %v", err)
	}
	if one.Rates == nil || len(one.Rates) != 0 {
		t.Fatalf("get snapshot rates = %#v, want non-nil empty slice", one.Rates)
	}
}

// 复用同一费率结构体切片追加新快照时，旧主键被清零，不会撞 PK。
func TestCreateProviderModelPrice_ReusesRateStructs(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	rates := []model.AIModelPriceRate{
		{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 100},
		{Component: "output", Period: "offpeak", ContextMinTokens: 128000, AmountNanos: 200},
	}
	first := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: base}
	if err := s.CreateProviderModelPrice(ctx, first, rates); err != nil {
		t.Fatalf("first create: %v", err)
	}
	firstIDs := []uint{rates[0].ID, rates[1].ID}
	for _, id := range firstIDs {
		if id == 0 {
			t.Fatal("first create should assign rate IDs")
		}
	}
	second := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: base.Add(time.Hour)}
	if err := s.CreateProviderModelPrice(ctx, second, rates); err != nil {
		t.Fatalf("second create reusing rate structs: %v", err)
	}
	if rates[0].ID == firstIDs[0] || rates[1].ID == firstIDs[1] {
		t.Fatalf("rate IDs were not refreshed: %d/%d vs first %d/%d", rates[0].ID, rates[1].ID, firstIDs[0], firstIDs[1])
	}
	snaps, err := s.ListProviderModelPriceSnapshots(ctx, 1)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("snapshots = %+v err=%v, want 2", snaps, err)
	}
	for i, snap := range snaps {
		if len(snap.Rates) != 2 || snap.Rates[0].PriceID != snap.Price.ID || snap.Rates[1].PriceID != snap.Price.ID {
			t.Fatalf("snapshots[%d] = %+v, want 2 rates owned by price %d", i, snap, snap.Price.ID)
		}
	}
}

// 已被用量明细引用的价目快照不可删除，返回 ErrPriceInUse 且快照与费率行保持不变。
func TestDeleteProviderModelPrice_RejectsWhenUsed(t *testing.T) {
	s, dsn := newTestStoreAt(t)
	ctx := testCtx()
	p := &model.AIModelPrice{ProviderModelID: 1, Currency: "CNY", EffectiveAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	rates := []model.AIModelPriceRate{{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 100}}
	if err := s.CreateProviderModelPrice(ctx, p, rates); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertUsageLog(ctx, &model.LLMUsageLog{UserID: 1, TotalTokens: 1, PriceID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProviderModelPrice(ctx, p.ID); !errors.Is(err, model.ErrPriceInUse) {
		t.Fatalf("delete = %v, want ErrPriceInUse", err)
	}
	snaps, err := s.ListProviderModelPriceSnapshots(ctx, 1)
	if err != nil || len(snaps) != 1 || len(snaps[0].Rates) != 1 {
		t.Fatalf("snapshot changed after rejected delete: %+v err=%v", snaps, err)
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", p.ID); n != 1 {
		t.Fatalf("rates after rejected delete = %d, want 1", n)
	}
}

// 删除模型时其价目在同一事务内级联删除。
func TestDeleteProviderModel_CascadesPrices(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	m := &model.ProviderModel{ModelID: "m", URL: "https://x", Currency: "CNY"}
	if err := s.CreateProviderModel(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProviderModelPrice(ctx, &model.AIModelPrice{ProviderModelID: m.ID, Currency: "CNY", EffectiveAt: time.Now().UTC()}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProviderModel(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListProviderModelPriceSnapshots(ctx, m.ID); len(got) != 0 {
		t.Fatalf("prices must be deleted with the model: %d left", len(got))
	}
}

// 删除上游模型遵循明确的级联契约：即使历史用量引用其价目快照，也连同快照与费率行一起删除；
// 用量明细与纠错审计行保留（与直接 DELETE /admin/model-prices/{id} 的 409 保护不同）。
func TestDeleteProviderModel_CascadesPricesWithReferencingUsage(t *testing.T) {
	s, dsn := newTestStoreAt(t)
	ctx := testCtx()
	m := &model.ProviderModel{ModelID: "m", URL: "https://x", Currency: "CNY"}
	if err := s.CreateProviderModel(ctx, m); err != nil {
		t.Fatal(err)
	}
	p := &model.AIModelPrice{ProviderModelID: m.ID, Currency: "CNY", EffectiveAt: time.Now().UTC()}
	if err := s.CreateProviderModelPrice(ctx, p,
		[]model.AIModelPriceRate{{Component: "input", Period: "", ContextMinTokens: 0, AmountNanos: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertUsageLog(ctx, &model.LLMUsageLog{UserID: 1, TotalTokens: 1, PriceID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertAIModelPriceCorrection(ctx, &model.AIModelPriceCorrection{
		PriceID: p.ID, ProviderModelID: m.ID, BeforeJSON: "{}", AfterJSON: "{}",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProviderModel(ctx, m.ID); err != nil {
		t.Fatalf("DeleteProviderModel with referencing usage: %v", err)
	}
	if snaps, err := s.ListProviderModelPriceSnapshots(ctx, m.ID); err != nil || len(snaps) != 0 {
		t.Fatalf("price snapshots after model delete = %+v err=%v, want 0", snaps, err)
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", p.ID); n != 0 {
		t.Fatalf("rates after model delete = %d, want 0", n)
	}
	if n := countRows(t, db, &model.LLMUsageLog{}, "price_id = ?", p.ID); n != 1 {
		t.Fatalf("usage rows after model delete = %d, want 1 (retained)", n)
	}
	if n := countRows(t, db, &model.AIModelPriceCorrection{}, "price_id = ?", p.ID); n != 1 {
		t.Fatalf("correction audit rows after model delete = %d, want 1 (retained)", n)
	}
}

// 删除模型时级联清理其价目费率行（含多个快照），且不影响其他模型的价目与费率。
func TestDeleteProviderModel_CascadesRates(t *testing.T) {
	s, dsn := newTestStoreAt(t)
	ctx := testCtx()
	m := &model.ProviderModel{ModelID: "m", URL: "https://x", Currency: "CNY"}
	if err := s.CreateProviderModel(ctx, m); err != nil {
		t.Fatal(err)
	}
	other := &model.ProviderModel{ModelID: "other", URL: "https://x", Currency: "CNY"}
	if err := s.CreateProviderModel(ctx, other); err != nil {
		t.Fatal(err)
	}
	makePrice := func(modelID uint, at time.Time) *model.AIModelPrice {
		p := &model.AIModelPrice{ProviderModelID: modelID, Currency: "CNY", EffectiveAt: at}
		rates := []model.AIModelPriceRate{
			{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 100},
			{Component: "output", Period: "offpeak", ContextMinTokens: 128000, AmountNanos: 200},
		}
		if err := s.CreateProviderModelPrice(ctx, p, rates); err != nil {
			t.Fatalf("create price: %v", err)
		}
		return p
	}
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	first := makePrice(m.ID, at)
	makePrice(m.ID, at.Add(time.Hour))
	otherPrice := makePrice(other.ID, at)

	if err := s.DeleteProviderModel(ctx, m.ID); err != nil {
		t.Fatalf("DeleteProviderModel: %v", err)
	}
	if got, _ := s.ListProviderModelPriceSnapshots(ctx, m.ID); len(got) != 0 {
		t.Fatalf("prices left for deleted model: %d", len(got))
	}
	if got, err := s.ListProviderModelPriceSnapshots(ctx, other.ID); err != nil || len(got) != 1 || len(got[0].Rates) != 2 {
		t.Fatalf("other model snapshots = %+v err=%v, want 1 with 2 rates", got, err)
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", first.ID); n != 0 {
		t.Fatalf("rates left for deleted model price: %d", n)
	}
	if n := countRows(t, db, &model.AIModelPriceRate{}, "price_id = ?", otherPrice.ID); n != 2 {
		t.Fatalf("other model rates = %d, want 2", n)
	}
}

// 日历按日期主键覆盖写：同一日期先登记节假日、再改为工作日，只留一行。
func TestBillingCalendar_UpsertOverrides(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := s.UpsertBillingCalendarDays(ctx, []model.BillingCalendarDay{{Date: day, IsWorkday: false, Note: "国庆"}}); err != nil {
		t.Fatal(err)
	}
	// 再改回工作日：覆盖写，行数仍为 1。
	if err := s.UpsertBillingCalendarDays(ctx, []model.BillingCalendarDay{{Date: day, IsWorkday: true}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListBillingCalendarDays(ctx, day, day)
	if err != nil || len(got) != 1 || !got[0].IsWorkday {
		t.Fatalf("calendar = %+v err=%v", got, err)
	}
	if got[0].Note != "" {
		t.Fatalf("Note = %q, want overwritten to empty", got[0].Note)
	}
	if got[0].UpdatedAt.IsZero() {
		t.Fatal("UpdatedAt should be filled in")
	}
	// 反向再覆盖一次：节假日（false 是零值）也必须真的写进去。
	if err := s.UpsertBillingCalendarDays(ctx, []model.BillingCalendarDay{{Date: day, IsWorkday: false, Note: "补登"}}); err != nil {
		t.Fatal(err)
	}
	got, err = s.ListBillingCalendarDays(ctx, day, day)
	if err != nil || len(got) != 1 || got[0].IsWorkday || got[0].Note != "补登" {
		t.Fatalf("calendar = %+v err=%v, want single holiday row with note", got, err)
	}
}

// 日历区间含首含尾，区间外的日期不返回。
func TestListBillingCalendarDays_RangeInclusive(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	days := make([]model.BillingCalendarDay, 0, 5)
	for i := 0; i < 5; i++ {
		days = append(days, model.BillingCalendarDay{Date: base.AddDate(0, 0, i), IsWorkday: i%2 == 0})
	}
	if err := s.UpsertBillingCalendarDays(ctx, days); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListBillingCalendarDays(ctx, base.AddDate(0, 0, 1), base.AddDate(0, 0, 3))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("days = %d, want 3 (%+v)", len(got), got)
	}
	for i, want := range []time.Time{base.AddDate(0, 0, 1), base.AddDate(0, 0, 2), base.AddDate(0, 0, 3)} {
		if !got[i].Date.Equal(want) {
			t.Fatalf("days[%d].Date = %s, want %s (按日期升序)", i, got[i].Date, want)
		}
	}
}

// 单个日期登记可被删除。
func TestDeleteBillingCalendarDay(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := s.UpsertBillingCalendarDays(ctx, []model.BillingCalendarDay{{Date: day, IsWorkday: false}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBillingCalendarDay(ctx, day); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got, _ := s.ListBillingCalendarDays(ctx, day, day); len(got) != 0 {
		t.Fatalf("days left after delete: %+v", got)
	}
}

// 汇率往返；同一币种对同一生效时刻只允许一条。
func TestCurrencyRate_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	r := &model.CurrencyRate{FromCurrency: "USD", ToCurrency: "CNY", EffectiveAt: at, RateMicros: 7_100_000}
	if err := s.CreateCurrencyRate(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListCurrencyRates(ctx, "USD", "CNY")
	if err != nil || len(got) != 1 || got[0].RateMicros != 7_100_000 {
		t.Fatalf("rates = %+v err=%v", got, err)
	}
	if got[0].CreatedAt.IsZero() {
		t.Fatal("CreatedAt should be filled in")
	}
	if err := s.CreateCurrencyRate(ctx, &model.CurrencyRate{FromCurrency: "USD", ToCurrency: "CNY", EffectiveAt: at, RateMicros: 7_200_000}); err == nil {
		t.Fatal("duplicate (from, to, effective_at) must be rejected")
	}
}

// 汇率按币种对过滤且按 effective_at 倒序；删除后不再返回。
func TestListCurrencyRates_FiltersAndOrders(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, row := range []model.CurrencyRate{
		{FromCurrency: "USD", ToCurrency: "CNY", EffectiveAt: base, RateMicros: 7_000_000},
		{FromCurrency: "USD", ToCurrency: "CNY", EffectiveAt: base.Add(time.Hour), RateMicros: 7_100_000},
		{FromCurrency: "EUR", ToCurrency: "CNY", EffectiveAt: base, RateMicros: 7_800_000},
	} {
		row := row
		if err := s.CreateCurrencyRate(ctx, &row); err != nil {
			t.Fatalf("create %s/%s: %v", row.FromCurrency, row.ToCurrency, err)
		}
	}
	got, err := s.ListCurrencyRates(ctx, "USD", "CNY")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 || got[0].RateMicros != 7_100_000 || got[1].RateMicros != 7_000_000 {
		t.Fatalf("rates = %+v, want USD/CNY newest first", got)
	}
	if err := s.DeleteCurrencyRate(ctx, got[0].ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if left, _ := s.ListCurrencyRates(ctx, "USD", "CNY"); len(left) != 1 || left[0].RateMicros != 7_000_000 {
		t.Fatalf("rates after delete = %+v", left)
	}
}

// 消息记录表只有两列金额：累加正确，且不引入分项列。
func TestUpsertDailyUsage_AccumulatesTwoCostColumns(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	db := openReadDB(t, dsn)
	ctx := testCtx()
	for _, c := range [][2]int64{{150, 1050}, {250, 1750}} {
		if err := store.UpsertDailyUsage(ctx, &model.LLMUsageLog{UserID: 1, TotalTokens: 10, Currency: "CNY",
			CostVendorNanos: c[0], CostPlatformNanos: c[1]}); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}
	var row model.DailyUsageSummary
	if err := db.Where("user_id = 1").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.CostVendorNanos != 400 || row.CostPlatformNanos != 2800 || row.Currency != "CNY" {
		t.Fatalf("daily = %+v", row)
	}
	// 币种首写即定：后续写入的新币种不覆盖已有行（currency 不在 DoUpdates 中）。
	if err := store.UpsertDailyUsage(ctx, &model.LLMUsageLog{UserID: 1, TotalTokens: 10, Currency: "USD"}); err != nil {
		t.Fatalf("upsert with other currency: %v", err)
	}
	if err := db.Where("user_id = 1").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Currency != "CNY" {
		t.Fatalf("Currency = %q, want CNY (currency must not be overwritten)", row.Currency)
	}
}

// 结算币种默认 CNY：首建默认行即带值，后续可更新。
func TestGetSettings_PlatformCurrencyDefaultsToCNY(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	st, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if st.PlatformCurrency != "CNY" {
		t.Fatalf("PlatformCurrency = %q, want CNY", st.PlatformCurrency)
	}
	updated, err := s.UpdateSettings(ctx, map[string]any{"platform_currency": "USD"})
	if err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	if updated.PlatformCurrency != "USD" {
		t.Fatalf("PlatformCurrency = %q, want USD", updated.PlatformCurrency)
	}
}

// 窗口内金额求和：按用户过滤，左闭右开；未配置金额的旧行仍计入 0。
func TestSumUsageCostNanosInWindow(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	base := time.Now().UTC().Add(-time.Hour)
	for i, c := range []int64{100, 200, 400} {
		entry := &model.LLMUsageLog{
			UserID: 1, TotalTokens: 1, CostPlatformNanos: c,
			CostVendorNanos: c / 2, CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}
		if err := s.InsertUsageLog(ctx, entry); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	// 另一个用户的金额不计入。
	if err := s.InsertUsageLog(ctx, &model.LLMUsageLog{UserID: 2, TotalTokens: 1, CostPlatformNanos: 9999, CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SumUsageCostNanosInWindow(ctx, model.UsageFilter{UserID: 1}, base.Add(-time.Minute), nil)
	if err != nil || got != 700 {
		t.Fatalf("sum = %d err=%v, want 700", got, err)
	}
	// to 为开区间上界：只计入前两条。
	to := base.Add(2 * time.Minute)
	got, err = s.SumUsageCostNanosInWindow(ctx, model.UsageFilter{UserID: 1}, base, &to)
	if err != nil || got != 300 {
		t.Fatalf("sum with upper bound = %d err=%v, want 300", got, err)
	}
	if got, err := s.SumUsageCostNanosInWindow(ctx, model.UsageFilter{UserID: 3}, base, nil); err != nil || got != 0 {
		t.Fatalf("sum for unknown user = %d err=%v, want 0", got, err)
	}
}

// count_toward_quota=false 的用量（网关内部开销，如 auto 路由的决策调用）必须：
//   - 排除出四类 token 求和与 cost 求和（这些规则读 llm_usage_logs 明细表）；
//   - 不进入日聚合表（模型日配额读 daily_usage_summaries）。
//
// 这是 design §7.7 方案 a 的核心不变量，也是这次改动最大的回归面（§9）。
func TestCountTowardQuota_ExcludedFromAllQuotaSums(t *testing.T) {
	s, dsn := newTestStoreAt(t)
	ctx := testCtx()
	base := time.Now().UTC().Add(-time.Hour)

	const (
		userID  = 7
		keyID   = 11
		groupID = 13
		modelID = 17
	)
	// 两条用量：一条普通请求（计入），一条网关内部开销（不计入）。
	counted := &model.LLMUsageLog{
		UserID: userID, APIKeyID: keyID, GroupID: groupID, ProviderModelID: modelID,
		TotalTokens: 100, PromptTokens: 100,
		CostPlatformNanos: 500, CostVendorNanos: 400,
		CreatedAt: base,
	}
	counted.SetCountTowardQuota(true)
	internal := &model.LLMUsageLog{
		UserID: userID, APIKeyID: keyID, GroupID: groupID, ProviderModelID: modelID,
		TotalTokens: 900, PromptTokens: 900,
		CostPlatformNanos: 5000, CostVendorNanos: 4000,
		CreatedAt: base.Add(time.Minute),
	}
	internal.SetCountTowardQuota(false)

	for _, e := range []*model.LLMUsageLog{counted, internal} {
		if err := s.InsertUsageLog(ctx, e); err != nil {
			t.Fatalf("insert usage: %v", err)
		}
		// 与 UsageWriter 的消费行为一致：不计配额的行跳过日聚合。
		if e.CountsTowardQuota() {
			if err := s.UpsertDailyUsage(ctx, e); err != nil {
				t.Fatalf("upsert daily: %v", err)
			}
		}
	}

	from := base.Add(-time.Minute)
	cases := []struct {
		name string
		run  func() (int64, error)
		want int64
	}{
		{"user tokens", func() (int64, error) { return s.SumUserTokensInWindow(ctx, userID, 0, from, nil) }, 100},
		{"key tokens", func() (int64, error) { return s.SumKeyTokensInWindow(ctx, keyID, from, nil) }, 100},
		{"group tokens", func() (int64, error) { return s.SumGroupTokensInWindow(ctx, groupID, from, nil) }, 100},
		{"global tokens", func() (int64, error) { return s.SumGlobalTokensInWindow(ctx, from, nil) }, 100},
		{"cost nanos", func() (int64, error) {
			return s.SumUsageCostNanosInWindow(ctx, model.UsageFilter{UserID: userID}, from, nil)
		}, 500},
		{"model daily tokens", func() (int64, error) { return s.SumModelDailyTokens(ctx, modelID) }, 100},
	}
	for _, tc := range cases {
		got, err := tc.run()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s = %d, want %d (gateway-internal usage must not be counted)", tc.name, got, tc.want)
		}
	}

	// 明细表仍保留两行：成本可查，只是不计配额。
	db := openReadDB(t, dsn)
	if got := countRows(t, db, &model.LLMUsageLog{}, ""); got != 2 {
		t.Fatalf("usage detail rows = %d, want 2 (both rows must remain auditable)", got)
	}
	if got := countRows(t, db, &model.DailyUsageSummary{}, ""); got != 1 {
		t.Fatalf("daily summary rows = %d, want 1 (uncounted rows skip the rollup)", got)
	}
}

// UpdateUsageLogCosts 按 (id, price_id) 守卫：值未变化重复写入成功（MySQL RowsAffected=0 语义），
// 错误 price_id 或未知 id 返回错误且不改行。
func TestUpdateUsageLogCosts_PriceGuardAndUnchangedValues(t *testing.T) {
	s := newTestStore(t)
	ctx := testCtx()
	const priceID = 42
	entry := &model.LLMUsageLog{
		ProviderModelID:   1,
		PriceID:           priceID,
		PricingSource:     model.PricingSourceComputed,
		PricingPeriod:     model.PricingPeriodOffpeak,
		CostVendorNanos:   100,
		CostPlatformNanos: 200,
		CreatedAt:         time.Now().UTC(),
	}
	if err := s.InsertUsageLog(ctx, entry); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if err := s.UpdateUsageLogCosts(ctx, entry.ID, priceID, 300, 400, model.PricingPeriodPeak); err != nil {
		t.Fatalf("update: %v", err)
	}
	// 相同值再写一次：即使驱动返回 RowsAffected=0 也必须成功。
	if err := s.UpdateUsageLogCosts(ctx, entry.ID, priceID, 300, 400, model.PricingPeriodPeak); err != nil {
		t.Fatalf("update with unchanged values: %v", err)
	}
	// price_id 不匹配：不得命中改行。
	if err := s.UpdateUsageLogCosts(ctx, entry.ID, priceID+1, 999, 999, model.PricingPeriodOffpeak); err == nil {
		t.Fatal("update with mismatched price_id must fail")
	}
	if err := s.UpdateUsageLogCosts(ctx, entry.ID+999, priceID, 1, 1, ""); err == nil {
		t.Fatal("update with unknown usage id must fail")
	}
	rows, err := s.ListUsageLogsByPriceSource(ctx, priceID, model.PricingSourceComputed, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
	if rows[0].CostVendorNanos != 300 || rows[0].CostPlatformNanos != 400 ||
		rows[0].PricingPeriod != model.PricingPeriodPeak {
		t.Fatalf("row after rejected updates = %+v", rows[0])
	}
}
