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

package admin_test

// 计费管理面：价目、日历、汇率与平台结算币种的 CRUD、校验与缓存失效。
//
// 「写入后立刻读到新值」的断言一律经 newTestBillingServer 返回的**同一个** StoreSource 实例
// 完成：缓存没有自动失效钩子，漏调 Invalidate* 时新数据要等进程重启才对数据面可见，
// 那类回归只有共享同一实例的读回能发现。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 请求/响应结构（仅测试使用）
// ---------------------------------------------------------------------------

type priceBaseResp struct {
	InputNanos      int64 `json:"input_nanos,string"`
	OutputNanos     int64 `json:"output_nanos,string"`
	CacheReadNanos  int64 `json:"cache_read_nanos,string"`
	CacheWriteNanos int64 `json:"cache_write_nanos,string"`
}

type priceRateResp struct {
	ID               uint   `json:"id"`
	Component        string `json:"component"`
	Period           string `json:"period"`
	ContextMinTokens int64  `json:"context_min_tokens"`
	AmountNanos      int64  `json:"amount_nanos,string"`
}

type priceResp struct {
	ID              uint            `json:"id"`
	ProviderModelID uint            `json:"provider_model_id"`
	Currency        string          `json:"currency"`
	EffectiveAt     string          `json:"effective_at"`
	PeakHours       string          `json:"peak_hours"`
	Base            priceBaseResp   `json:"base"`
	Rates           []priceRateResp `json:"rates"`
	UsageCount      int64           `json:"usage_count"`
	CreatedAt       string          `json:"created_at"`
}

type priceCorrectionResp struct {
	Price                priceResp `json:"price"`
	AffectedUsageCount   int64     `json:"affected_usage_count"`
	SkippedUpstreamCount int64     `json:"skipped_upstream_count"`
	ResyncedUsageCount   int64     `json:"resynced_usage_count"`
}

type priceListResp struct {
	Prices []priceResp `json:"prices"`
}

type calendarResp struct {
	Days []struct {
		Date      string `json:"date"`
		IsWorkday bool   `json:"is_workday"`
		Note      string `json:"note"`
	} `json:"days"`
}

type rateResp struct {
	ID           uint   `json:"id"`
	FromCurrency string `json:"from_currency"`
	ToCurrency   string `json:"to_currency"`
	EffectiveAt  string `json:"effective_at"`
	RateMicros   int64  `json:"rate_micros"`
}

type rateListResp struct {
	Rates []rateResp `json:"rates"`
}

type billingModelResp struct {
	ID                uint       `json:"id"`
	Currency          string     `json:"currency"`
	EnablePeakPricing bool       `json:"enable_peak_pricing"`
	UseUpstreamCost   bool       `json:"use_upstream_cost"`
	ContextWindow     int        `json:"context_window"`
	MaxOutputTokens   int        `json:"max_output_tokens"`
	SupportsImage     bool       `json:"supports_image"`
	EffortLevels      []string   `json:"effort_levels"`
	CurrentPrice      *priceResp `json:"current_price"`
}

// ---------------------------------------------------------------------------
// 辅助
// ---------------------------------------------------------------------------

// createBillingModel 经管理面创建模型并返回其 ID；extra 覆盖请求体字段。
func createBillingModel(t *testing.T, srv *httptest.Server, adminToken string, extra map[string]any) uint {
	t.Helper()
	body := map[string]any{
		"provider":   "mock",
		"model_id":   "m",
		"model_name": "m",
		"url":        "https://upstream.example/v1",
		"api_key":    "sk-upstream-secret",
		"model_type": "openai-completions",
	}
	for k, v := range extra {
		body[k] = v
	}
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, body)
	assertStatus(t, status, http.StatusCreated, raw)
	return mustDecode[billingModelResp](t, raw).ID
}

// newPriceBody 构造一份最小价目请求体；extra 覆盖/追加字段。
func newPriceBody(extra map[string]any) map[string]any {
	body := map[string]any{
		"effective_at": "2026-11-01T00:00:00Z",
		"peak_hours":   "{}",
		"base": map[string]any{
			"input_nanos":       "0",
			"output_nanos":      "4000000",
			"cache_read_nanos":  "0",
			"cache_write_nanos": "0",
		},
		"rates": []map[string]any{
			{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "4000000"},
		},
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// ---------------------------------------------------------------------------
// 价目
// ---------------------------------------------------------------------------

// TestAdminBilling_PriceCRUD 覆盖价目增删查与重复生效时刻的 409。
func TestAdminBilling_PriceCRUD(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

	body := newPriceBody(map[string]any{
		"peak_hours": `{"timezone":"Asia/Shanghai","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`,
	})
	status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, body)
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[priceResp](t, raw)
	if created.ID == 0 || created.ProviderModelID != modelID {
		t.Fatalf("created = %+v", created)
	}
	// 币种缺省取模型当前币种。
	if created.Currency != "CNY" {
		t.Fatalf("currency = %q, want CNY (inherited from the model)", created.Currency)
	}
	if created.Base.OutputNanos != 4_000_000 || len(created.Rates) != 1 ||
		created.Rates[0].AmountNanos != 4_000_000 || created.Rates[0].Component != "output" {
		t.Fatalf("prices not echoed: %+v", created)
	}
	// 原始 JSON 中金额字段必须是字符串（不能是数字），避免前端精度丢失。
	rawObj := mustDecode[map[string]any](t, raw)
	baseObj, ok := rawObj["base"].(map[string]any)
	if !ok {
		t.Fatalf("base = %#v, want object", rawObj["base"])
	}
	for _, key := range []string{"input_nanos", "output_nanos", "cache_read_nanos", "cache_write_nanos"} {
		if _, ok := baseObj[key].(string); !ok {
			t.Fatalf("base.%s = %#v, want JSON string", key, baseObj[key])
		}
	}
	ratesArr, ok := rawObj["rates"].([]any)
	if !ok || len(ratesArr) != 1 {
		t.Fatalf("rates = %#v, want 1-element array", rawObj["rates"])
	}
	rateObj, ok := ratesArr[0].(map[string]any)
	if !ok {
		t.Fatalf("rates[0] = %#v, want object", ratesArr[0])
	}
	if _, ok := rateObj["amount_nanos"].(string); !ok {
		t.Fatalf("rates[0].amount_nanos = %#v, want JSON string", rateObj["amount_nanos"])
	}

	t.Run("duplicate effective_at is 409", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, body)
		assertStatus(t, status, http.StatusConflict, raw)
	})

	t.Run("list newest first", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
			newPriceBody(map[string]any{"effective_at": "2026-12-01T00:00:00Z"}))
		assertStatus(t, status, http.StatusCreated, raw)

		status, raw = doRequest(t, srv, http.MethodGet, pricesPath, adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
		got := mustDecode[priceListResp](t, raw)
		if len(got.Prices) != 2 {
			t.Fatalf("prices = %+v", got.Prices)
		}
		if got.Prices[0].EffectiveAt != "2026-12-01T00:00:00Z" {
			t.Fatalf("prices[0].EffectiveAt = %q, want the newest snapshot first", got.Prices[0].EffectiveAt)
		}
	})

	t.Run("delete", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodDelete,
			fmt.Sprintf("/admin/model-prices/%d", created.ID), adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)

		status, raw = doRequest(t, srv, http.MethodGet, pricesPath, adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
		if got := mustDecode[priceListResp](t, raw); len(got.Prices) != 1 {
			t.Fatalf("prices after delete = %+v", got.Prices)
		}
		// 未知 id 删除仍是 404。
		status, raw = doRequest(t, srv, http.MethodDelete,
			fmt.Sprintf("/admin/model-prices/%d", created.ID), adminToken, nil)
		assertStatus(t, status, http.StatusNotFound, raw)
	})

	t.Run("unknown model is 404", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodGet, "/admin/provider-models/999/prices", adminToken, nil)
		assertStatus(t, status, http.StatusNotFound, raw)
	})

	t.Run("unknown model create is 404", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost,
			"/admin/provider-models/999999/prices", adminToken, newPriceBody(nil))
		assertStatus(t, status, http.StatusNotFound, raw)
	})

	// 写路径全程都在共享实例上，这里只确认实例可用（真正的失效断言在下面的专项测试里）。
	if _, err := src.Prices(context.Background(), modelID); err != nil {
		t.Fatalf("shared source prices: %v", err)
	}
}

// TestAdminBilling_PriceEffectiveAtNormalizedToUTC 覆盖同一生效时刻的不同时区写法按 UTC
// 归一化：首次以 +08:00 写入并回显 UTC，第二次以 Z 写入同一时刻返回 409。单模型与分组创建都覆盖。
func TestAdminBilling_PriceEffectiveAtNormalizedToUTC(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)

	t.Run("single model", func(t *testing.T) {
		modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
		pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
			newPriceBody(map[string]any{"effective_at": "2026-12-01T08:00:00+08:00"}))
		assertStatus(t, status, http.StatusCreated, raw)
		created := mustDecode[priceResp](t, raw)
		if created.EffectiveAt != "2026-12-01T00:00:00Z" {
			t.Fatalf("effective_at = %q, want UTC 2026-12-01T00:00:00Z", created.EffectiveAt)
		}

		status, raw = doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
			newPriceBody(map[string]any{"effective_at": "2026-12-01T00:00:00Z"}))
		assertStatus(t, status, http.StatusConflict, raw)
	})

	t.Run("model group", func(t *testing.T) {
		c1 := createCredential(t, srv, adminToken, "utc-c1", []map[string]any{headerSecret("api_key", "sk-utc-1")}, nil)
		c2 := createCredential(t, srv, adminToken, "utc-c2", []map[string]any{headerSecret("api_key", "sk-utc-2")}, nil)
		groupReq := createGroupReqForModel("gpt-utc-normalize", []uint{c1.ID, c2.ID})
		groupReq["currency"] = "CNY"
		status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, groupReq)
		assertStatus(t, status, http.StatusCreated, raw)
		group := mustDecode[modelGroupResp](t, raw).Models
		groupPricesPath := "/admin/provider-model-groups/" + itoa(group[0].ID) + "/prices"

		status, raw = doRequest(t, srv, http.MethodPost, groupPricesPath, adminToken,
			newPriceBody(map[string]any{"effective_at": "2026-12-01T08:00:00+08:00"}))
		assertStatus(t, status, http.StatusCreated, raw)
		priced := mustDecode[modelGroupResp](t, raw).Models
		if len(priced) != 2 {
			t.Fatalf("priced models = %+v, want 2", priced)
		}
		for i, m := range priced {
			if m.CurrentPrice == nil || m.CurrentPrice.EffectiveAt != "2026-12-01T00:00:00Z" {
				t.Fatalf("variant %d current_price = %+v, want effective_at UTC", i, m.CurrentPrice)
			}
		}

		status, raw = doRequest(t, srv, http.MethodPost, groupPricesPath, adminToken,
			newPriceBody(map[string]any{"effective_at": "2026-12-01T00:00:00Z"}))
		assertStatus(t, status, http.StatusConflict, raw)
	})
}

// TestAdminBilling_RejectsBadPeakHours 覆盖时段与币种的写入校验：不可评估的时段必须 400。
func TestAdminBilling_RejectsBadPeakHours(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

	cases := []struct {
		name      string
		peakHours string
	}{
		{"bad clock", `{"timezone":"Asia/Shanghai","windows":[{"days":[1],"start":"9am","end":"12:00"}]}`},
		{"minute out of range", `{"timezone":"Asia/Shanghai","windows":[{"days":[1],"start":"09:00","end":"12:60"}]}`},
		{"all days out of range", `{"timezone":"Asia/Shanghai","windows":[{"days":[7,-1],"start":"09:00","end":"12:00"}]}`},
		{"empty days", `{"timezone":"Asia/Shanghai","windows":[{"days":[],"start":"09:00","end":"12:00"}]}`},
		{"unknown timezone", `{"timezone":"Mars/Olympus","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`},
		{"missing timezone", `{"windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`},
		{"empty windows", `{"timezone":"Asia/Shanghai","windows":[]}`},
		{"not json", `peak`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
				newPriceBody(map[string]any{"peak_hours": tc.peakHours}))
			assertStatus(t, status, http.StatusBadRequest, raw)
			if msg := decodeError(t, raw).Error.Message; msg == "" {
				t.Fatal("400 response must carry an English error message")
			}
		})
	}

	t.Run("cross-midnight window accepted", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, newPriceBody(map[string]any{
			"peak_hours": `{"timezone":"Asia/Shanghai","windows":[{"days":[1,2],"start":"22:00","end":"02:00"}]}`,
		}))
		assertStatus(t, status, http.StatusCreated, raw)
	})

	t.Run("24:00 is a legal end clock", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, newPriceBody(map[string]any{
			"effective_at": "2026-12-01T00:00:00Z",
			"peak_hours":   `{"timezone":"Asia/Shanghai","windows":[{"days":[5],"start":"09:00","end":"24:00"}]}`,
		}))
		assertStatus(t, status, http.StatusCreated, raw)
	})

	t.Run("bad effective_at", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
			newPriceBody(map[string]any{"effective_at": "2026-11-01"}))
		assertStatus(t, status, http.StatusBadRequest, raw)
	})

	t.Run("bad currency", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
			newPriceBody(map[string]any{"currency": "RMB1"}))
		assertStatus(t, status, http.StatusBadRequest, raw)
	})

	t.Run("model without currency requires one", func(t *testing.T) {
		bare := createBillingModel(t, srv, adminToken, nil)
		status, raw := doRequest(t, srv, http.MethodPost,
			fmt.Sprintf("/admin/provider-models/%d/prices", bare), adminToken, newPriceBody(nil))
		assertStatus(t, status, http.StatusBadRequest, raw)
		// 显式给出币种即可写入。
		status, raw = doRequest(t, srv, http.MethodPost,
			fmt.Sprintf("/admin/provider-models/%d/prices", bare), adminToken,
			newPriceBody(map[string]any{"currency": "usd"}))
		assertStatus(t, status, http.StatusCreated, raw)
		if got := mustDecode[priceResp](t, raw); got.Currency != "USD" {
			t.Fatalf("currency = %q, want normalized USD", got.Currency)
		}
	})
}

// TestAdminBilling_PriceValidation 覆盖价目创建的入场校验：负数、非数字字符串、非法费率行等一律 400。
func TestAdminBilling_PriceValidation(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

	negativeBase := map[string]any{
		"input_nanos": "0", "output_nanos": "-1", "cache_read_nanos": "0", "cache_write_nanos": "0",
	}
	nonNumericBase := map[string]any{
		"input_nanos": "0", "output_nanos": "abc", "cache_read_nanos": "0", "cache_write_nanos": "0",
	}
	numericBase := map[string]any{
		"input_nanos": 0, "output_nanos": 4000000, "cache_read_nanos": 0, "cache_write_nanos": 0,
	}
	missingBaseField := map[string]any{
		"input_nanos": "0", "output_nanos": "4000000", "cache_read_nanos": "0",
	}
	missingBaseBody := newPriceBody(nil)
	delete(missingBaseBody, "base")

	cases := []struct {
		name string
		body map[string]any
	}{
		{"negative base string", newPriceBody(map[string]any{"base": negativeBase})},
		{"non-numeric base string", newPriceBody(map[string]any{"base": nonNumericBase})},
		{"numeric JSON base rejected", newPriceBody(map[string]any{"base": numericBase})},
		{"empty base object", newPriceBody(map[string]any{"base": map[string]any{}})},
		{"null base", newPriceBody(map[string]any{"base": nil})},
		{"missing base", missingBaseBody},
		{"missing base field", newPriceBody(map[string]any{"base": missingBaseField})},
		{"rate row missing amount_nanos", newPriceBody(map[string]any{
			"rates": []map[string]any{
				{"component": "output", "period": "", "context_min_tokens": 0},
			},
		})},
		{"numeric JSON rate amount rejected", newPriceBody(map[string]any{
			"rates": []map[string]any{
				{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": 4000000},
			},
		})},
		{"invalid component", newPriceBody(map[string]any{
			"rates": []map[string]any{
				{"component": "bogus", "period": "", "context_min_tokens": 0, "amount_nanos": "1000"},
			},
		})},
		{"invalid period", newPriceBody(map[string]any{
			"rates": []map[string]any{
				{"component": "output", "period": "night", "context_min_tokens": 0, "amount_nanos": "1000"},
			},
		})},
		{"duplicate rates", newPriceBody(map[string]any{
			"rates": []map[string]any{
				{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "1000"},
				{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "2000"},
			},
		})},
		{"negative rate amount", newPriceBody(map[string]any{
			"rates": []map[string]any{
				{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "-1"},
			},
		})},
		{"invalid peak_hours", newPriceBody(map[string]any{"peak_hours": "not json"})},
		{"invalid currency", newPriceBody(map[string]any{"currency": "RMB1"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, tc.body)
			assertStatus(t, status, http.StatusBadRequest, raw)
			if msg := decodeError(t, raw).Error.Message; msg == "" {
				t.Fatal("400 response must carry an English error message")
			}
		})
	}
}

// TestAdminBilling_PriceCorrection 覆盖纠错接口：重算历史自算用量、拒绝不可变字段、
// 未知价目 404、非法 rates 400，以及纠错后数据面缓存立刻看到新价目。
func TestAdminBilling_PriceCorrection(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	modelID := createBillingModel(t, srv, adminToken, map[string]any{
		"currency":            "CNY",
		"enable_peak_pricing": false,
		"use_upstream_cost":   false,
	})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)
	status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, newPriceBody(map[string]any{
		"base": map[string]any{
			"input_nanos": "0", "output_nanos": "1000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
	}))
	assertStatus(t, status, http.StatusCreated, raw)
	priceID := mustDecode[priceResp](t, raw).ID

	entry := &model.LLMUsageLog{
		ProviderModelID:   modelID,
		PromptTokens:      10,
		CompletionTokens:  100,
		TotalTokens:       110,
		PriceID:           priceID,
		PricingPeriod:     "",
		PricingSource:     model.PricingSourceComputed,
		FXRateMicros:      1_000_000,
		CostVendorNanos:   100,
		CostPlatformNanos: 100,
	}
	entry.SetCountTowardQuota(false)
	if err := store.InsertUsageLog(ctx, entry); err != nil {
		t.Fatalf("insert usage log: %v", err)
	}

	// 预热缓存：数据面此时看到旧基础价 1_000_000。
	if _, err := src.Prices(ctx, modelID); err != nil {
		t.Fatalf("warm price cache: %v", err)
	}

	correctPath := fmt.Sprintf("/admin/model-prices/%d/correct", priceID)
	correctBody := map[string]any{
		"peak_hours": "{}",
		"base": map[string]any{
			"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
	}
	status, raw = doRequest(t, srv, http.MethodPost, correctPath, adminToken, correctBody)
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[priceCorrectionResp](t, raw)
	if got.AffectedUsageCount != 1 || got.SkippedUpstreamCount != 0 || got.ResyncedUsageCount != 0 {
		t.Fatalf("correction counts = %+v, want affected=1 skipped=0 resynced=0", got)
	}
	if got.Price.Base.OutputNanos != 2_000_000 {
		t.Fatalf("corrected price = %+v", got.Price)
	}

	rows, err := store.ListUsageLogsByPriceSource(ctx, priceID, model.PricingSourceComputed, 0, 10)
	if err != nil {
		t.Fatalf("list usage logs: %v", err)
	}
	if len(rows) != 1 || rows[0].CostVendorNanos != 200 || rows[0].CostPlatformNanos != 200 {
		t.Fatalf("usage rows after correction = %+v, want vendor/platform 200", rows)
	}

	prices, err := src.Prices(ctx, modelID)
	if err != nil {
		t.Fatalf("prices after correction: %v", err)
	}
	if len(prices) != 1 || prices[0].Base.Output != 2_000_000 || len(prices[0].Rates) != 0 {
		t.Fatalf("prices after correction = %+v, want new base/rates visible immediately", prices)
	}

	t.Run("required fields must be explicit", func(t *testing.T) {
		baseBody := func() map[string]any {
			return map[string]any{
				"peak_hours": "{}",
				"base": map[string]any{
					"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
				},
				"rates": []map[string]any{},
			}
		}
		for _, tc := range []struct {
			name  string
			field string
			null  bool
		}{
			{"omitted peak_hours", "peak_hours", false},
			{"omitted base", "base", false},
			{"omitted rates", "rates", false},
			{"null peak_hours", "peak_hours", true},
			{"null base", "base", true},
			{"null rates", "rates", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := baseBody()
				if tc.null {
					body[tc.field] = nil
				} else {
					delete(body, tc.field)
				}
				status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, body)
				assertStatus(t, status, http.StatusBadRequest, raw)
				if msg := decodeError(t, raw).Error.Message; msg == "" {
					t.Fatal("400 response must carry an English error message")
				}
			})
		}
	})

	t.Run("partial base is 400", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0",
			},
			"rates": []map[string]any{},
		})
		assertStatus(t, status, http.StatusBadRequest, raw)
		if msg := decodeError(t, raw).Error.Message; msg == "" {
			t.Fatal("400 response must carry an English error message")
		}
	})

	t.Run("empty base object is 400", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "{}",
			"base":       map[string]any{},
			"rates":      []map[string]any{},
		})
		assertStatus(t, status, http.StatusBadRequest, raw)
		if msg := decodeError(t, raw).Error.Message; msg == "" {
			t.Fatal("400 response must carry an English error message")
		}
	})

	t.Run("rate row missing amount_nanos is 400", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
			},
			"rates": []map[string]any{
				{"component": "output", "period": "", "context_min_tokens": 0},
			},
		})
		assertStatus(t, status, http.StatusBadRequest, raw)
		if msg := decodeError(t, raw).Error.Message; msg == "" {
			t.Fatal("400 response must carry an English error message")
		}
	})

	t.Run("valid full base works", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos": "1000", "output_nanos": "2000000", "cache_read_nanos": "300", "cache_write_nanos": "400",
			},
			"rates": []map[string]any{},
		})
		assertStatus(t, status, http.StatusOK, raw)
		got := mustDecode[priceCorrectionResp](t, raw)
		if got.Price.Base.InputNanos != 1000 || got.Price.Base.OutputNanos != 2_000_000 ||
			got.Price.Base.CacheReadNanos != 300 || got.Price.Base.CacheWriteNanos != 400 {
			t.Fatalf("corrected base = %+v", got.Price.Base)
		}
	})

	t.Run("rates round-trip and map fields", func(t *testing.T) {
		body := map[string]any{
			"peak_hours": `{"timezone":"Asia/Shanghai","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`,
			"base": map[string]any{
				"input_nanos": "1000000", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
			},
			"rates": []map[string]any{
				{"component": "output", "period": "peak", "context_min_tokens": 128000, "amount_nanos": "5000000"},
				{"component": "input", "period": "offpeak", "context_min_tokens": 0, "amount_nanos": "100"},
			},
		}
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, body)
		assertStatus(t, status, http.StatusOK, raw)
		got := mustDecode[priceCorrectionResp](t, raw)
		if got.Price.PeakHours != body["peak_hours"] {
			t.Fatalf("peak_hours = %q, want %q", got.Price.PeakHours, body["peak_hours"])
		}
		if len(got.Price.Rates) != 2 {
			t.Fatalf("rates = %+v, want 2 rows", got.Price.Rates)
		}
		wantRates := []struct {
			component string
			period    string
			context   int64
			amount    int64
		}{
			{"input", "offpeak", 0, 100},
			{"output", "peak", 128000, 5_000_000},
		}
		for i, want := range wantRates {
			r := got.Price.Rates[i]
			if r.Component != want.component || r.Period != want.period ||
				r.ContextMinTokens != want.context || r.AmountNanos != want.amount {
				t.Fatalf("rates[%d] = %+v, want %+v", i, r, want)
			}
		}
		// 原始 JSON 中 amount_nanos 必须是十进制字符串，避免前端精度丢失。
		rawObj := mustDecode[map[string]any](t, raw)
		priceObj, ok := rawObj["price"].(map[string]any)
		if !ok {
			t.Fatalf("price = %#v, want object", rawObj["price"])
		}
		ratesArr, ok := priceObj["rates"].([]any)
		if !ok || len(ratesArr) != 2 {
			t.Fatalf("rates = %#v, want 2-element array", priceObj["rates"])
		}
		rateObj, ok := ratesArr[1].(map[string]any)
		if !ok {
			t.Fatalf("rates[1] = %#v, want object", ratesArr[1])
		}
		if amount, ok := rateObj["amount_nanos"].(string); !ok || amount != "5000000" {
			t.Fatalf("rates[1].amount_nanos = %#v, want JSON string \"5000000\"", rateObj["amount_nanos"])
		}
	})

	t.Run("negative base is 400", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos": "0", "output_nanos": "-1", "cache_read_nanos": "0", "cache_write_nanos": "0",
			},
			"rates": []map[string]any{},
		})
		assertStatus(t, status, http.StatusBadRequest, raw)
		if msg := decodeError(t, raw).Error.Message; msg == "" {
			t.Fatal("400 response must carry an English error message")
		}
	})

	t.Run("invalid peak_hours is 400", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "not json",
			"base": map[string]any{
				"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
			},
			"rates": []map[string]any{},
		})
		assertStatus(t, status, http.StatusBadRequest, raw)
		if msg := decodeError(t, raw).Error.Message; msg == "" {
			t.Fatal("400 response must carry an English error message")
		}
	})

	t.Run("immutable fields rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			field string
			value any
		}{
			{"currency", "currency", "USD"},
			{"effective_at", "effective_at", "2026-12-01T00:00:00Z"},
			{"provider_model_id", "provider_model_id", modelID + 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := map[string]any{
					"peak_hours": "{}",
					"base": map[string]any{
						"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
					},
					"rates": []map[string]any{},
				}
				body[tc.field] = tc.value
				status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, body)
				assertStatus(t, status, http.StatusBadRequest, raw)
			})
		}
	})

	t.Run("unknown price is 404", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost,
			"/admin/model-prices/999999/correct", adminToken, correctBody)
		assertStatus(t, status, http.StatusNotFound, raw)
	})

	t.Run("invalid rates is 400", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
			},
			"rates": []map[string]any{
				{"component": "bogus", "period": "", "context_min_tokens": 0, "amount_nanos": "1000"},
			},
		})
		assertStatus(t, status, http.StatusBadRequest, raw)
	})
}

// TestAdminBilling_PriceDeleteProtection 覆盖删除保护：被用量引用的快照 409，未引用的仍可删除。
func TestAdminBilling_PriceDeleteProtection(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

	status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken, newPriceBody(nil))
	assertStatus(t, status, http.StatusCreated, raw)
	usedPriceID := mustDecode[priceResp](t, raw).ID

	status, raw = doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
		newPriceBody(map[string]any{"effective_at": "2026-12-01T00:00:00Z"}))
	assertStatus(t, status, http.StatusCreated, raw)
	unusedPriceID := mustDecode[priceResp](t, raw).ID

	entry := &model.LLMUsageLog{ProviderModelID: modelID, PriceID: usedPriceID, PricingSource: model.PricingSourceComputed}
	entry.SetCountTowardQuota(false)
	if err := store.InsertUsageLog(ctx, entry); err != nil {
		t.Fatalf("insert usage log: %v", err)
	}

	status, raw = doRequest(t, srv, http.MethodDelete,
		fmt.Sprintf("/admin/model-prices/%d", usedPriceID), adminToken, nil)
	assertStatus(t, status, http.StatusConflict, raw)
	if msg := decodeError(t, raw).Error.Message; msg != "price snapshot has billed usage; correct it instead of deleting" {
		t.Fatalf("409 message = %q", msg)
	}

	status, raw = doRequest(t, srv, http.MethodDelete,
		fmt.Sprintf("/admin/model-prices/%d", unusedPriceID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
}

// TestAdminBilling_PriceUsageCountAndCurrentPrice 覆盖 current_price 的 base+rates 形态
// 与列表接口的 usage_count 统计。
func TestAdminBilling_PriceUsageCountAndCurrentPrice(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

	status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
		newPriceBody(map[string]any{"effective_at": "2020-01-01T00:00:00Z"}))
	assertStatus(t, status, http.StatusCreated, raw)
	priceID := mustDecode[priceResp](t, raw).ID

	for i := 0; i < 2; i++ {
		entry := &model.LLMUsageLog{ProviderModelID: modelID, PriceID: priceID, PricingSource: model.PricingSourceComputed}
		entry.SetCountTowardQuota(false)
		if err := store.InsertUsageLog(ctx, entry); err != nil {
			t.Fatalf("insert usage log: %v", err)
		}
	}

	status, raw = doRequest(t, srv, http.MethodGet,
		fmt.Sprintf("/admin/provider-models/%d", modelID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	detail := mustDecode[billingModelResp](t, raw)
	if detail.CurrentPrice == nil || detail.CurrentPrice.Base.OutputNanos != 4_000_000 || len(detail.CurrentPrice.Rates) != 1 {
		t.Fatalf("current_price = %+v, want base.output_nanos=4000000 with rates", detail.CurrentPrice)
	}

	status, raw = doRequest(t, srv, http.MethodGet, pricesPath, adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[priceListResp](t, raw)
	if len(list.Prices) != 1 || list.Prices[0].UsageCount != 2 {
		t.Fatalf("prices = %+v, want usage_count=2", list.Prices)
	}
}

// TestAdminBilling_ModelCarriesPricingFields 覆盖模型创建/更新对计价字段的透传与 current_price 回显。
func TestAdminBilling_ModelCarriesPricingFields(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)

	body := map[string]any{
		"provider":   "mock",
		"model_id":   "m",
		"url":        "https://x",
		"model_type": "openai-completions",
		"currency":   "cny",
		// 显式关闭「采信上游成本」：零值必须真的落库（列默认 true）。
		"use_upstream_cost":   false,
		"enable_peak_pricing": true,
	}
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, body)
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[billingModelResp](t, raw)
	if created.Currency != "CNY" || !created.EnablePeakPricing || created.UseUpstreamCost {
		t.Fatalf("created = %+v", created)
	}
	if created.CurrentPrice != nil {
		t.Fatalf("current_price = %+v, want null without prices", created.CurrentPrice)
	}
	modelPath := fmt.Sprintf("/admin/provider-models/%d", created.ID)

	// 默认值口径：不传时时 currency 为空、峰谷关闭、采信上游成本开启。
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
		"provider": "mock", "model_id": "d", "url": "https://x", "model_type": "openai-completions",
	})
	assertStatus(t, status, http.StatusCreated, raw)
	if def := mustDecode[billingModelResp](t, raw); def.Currency != "" || def.EnablePeakPricing || !def.UseUpstreamCost {
		t.Fatalf("defaults = %+v", def)
	}

	status, raw = doRequest(t, srv, http.MethodPost,
		fmt.Sprintf("/admin/provider-models/%d/prices", created.ID), adminToken,
		newPriceBody(map[string]any{"effective_at": "2020-01-01T00:00:00Z"}))
	assertStatus(t, status, http.StatusCreated, raw)

	status, raw = doRequest(t, srv, http.MethodGet, modelPath, adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[billingModelResp](t, raw)
	if got.CurrentPrice == nil || got.CurrentPrice.Base.OutputNanos != 4_000_000 || len(got.CurrentPrice.Rates) != 1 {
		t.Fatalf("current_price = %+v, want the effective snapshot with base and rates", got.CurrentPrice)
	}

	// 局部更新：只改币种与两个开关，其余字段保持。
	status, raw = doRequest(t, srv, http.MethodPut, modelPath, adminToken, map[string]any{
		"currency": "usd", "enable_peak_pricing": false, "use_upstream_cost": true,
	})
	assertStatus(t, status, http.StatusOK, raw)
	updated := mustDecode[billingModelResp](t, raw)
	if updated.Currency != "USD" || updated.EnablePeakPricing || !updated.UseUpstreamCost {
		t.Fatalf("updated = %+v", updated)
	}
	if updated.CurrentPrice == nil {
		t.Fatal("current_price must survive a partial update")
	}

	status, raw = doRequest(t, srv, http.MethodPut, modelPath, adminToken, map[string]any{"currency": "RMB1"})
	assertStatus(t, status, http.StatusBadRequest, raw)
}

// TestAdminBilling_PriceWritesInvalidateCache 是「漏调 InvalidateModel」的回归测试：
// 经管理面写入后，用**同一个** StoreSource 实例必须立刻读到新价目与新的模型计价配置。
func TestAdminBilling_PriceWritesInvalidateCache(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	pricesPath := fmt.Sprintf("/admin/provider-models/%d/prices", modelID)

	// 预热缓存：此时数据面已知的是「1 条价目、币种 CNY、峰谷关闭」。
	if _, err := src.Model(ctx, modelID); err != nil {
		t.Fatalf("warm model cache: %v", err)
	}
	if _, err := src.Prices(ctx, modelID); err != nil {
		t.Fatalf("warm price cache: %v", err)
	}

	// 1) 追加价目 → 立刻可见。
	status, raw := doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
		newPriceBody(map[string]any{"effective_at": "2020-01-01T00:00:00Z"}))
	assertStatus(t, status, http.StatusCreated, raw)
	prices, err := src.Prices(ctx, modelID)
	if err != nil {
		t.Fatalf("prices after create: %v", err)
	}
	if len(prices) != 1 || prices[0].Base.Output != 4_000_000 {
		t.Fatalf("prices after create = %+v, want the new snapshot visible immediately", prices)
	}

	// 2) 改模型行的币种与峰谷开关 → 立刻可见。
	status, raw = doRequest(t, srv, http.MethodPut, fmt.Sprintf("/admin/provider-models/%d", modelID), adminToken,
		map[string]any{"currency": "USD", "enable_peak_pricing": true, "use_upstream_cost": false})
	assertStatus(t, status, http.StatusOK, raw)
	info, err := src.Model(ctx, modelID)
	if err != nil {
		t.Fatalf("model after update: %v", err)
	}
	if info.Currency != "USD" || !info.EnablePeak || info.UseUpstreamCost {
		t.Fatalf("model info after update = %+v, want USD/peak on/upstream off", info)
	}

	// 3) 删价目 → 立刻可见（含删除时按价目定位模型的路径）。
	status, raw = doRequest(t, srv, http.MethodPost, pricesPath, adminToken,
		newPriceBody(map[string]any{"effective_at": "2026-06-01T00:00:00Z"}))
	assertStatus(t, status, http.StatusCreated, raw)
	if got, _ := src.Prices(ctx, modelID); len(got) != 2 {
		t.Fatalf("prices after second create = %d, want 2", len(got))
	}
	status, raw = doRequest(t, srv, http.MethodDelete,
		fmt.Sprintf("/admin/model-prices/%d", mustDecode[priceResp](t, raw).ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got, _ := src.Prices(ctx, modelID); len(got) != 1 {
		t.Fatalf("prices after delete = %d, want 1", len(got))
	}
}

// TestAdminBilling_DeleteModelInvalidatesCache：删除模型（连同价目快照）后，共享实例
// 必须立刻停止服务它的计价配置与价目缓存，而不是等到进程重启。
func TestAdminBilling_DeleteModelInvalidatesCache(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	modelID := createBillingModel(t, srv, adminToken, map[string]any{"currency": "CNY"})
	status, raw := doRequest(t, srv, http.MethodPost,
		fmt.Sprintf("/admin/provider-models/%d/prices", modelID), adminToken,
		newPriceBody(map[string]any{"effective_at": "2020-01-01T00:00:00Z"}))
	assertStatus(t, status, http.StatusCreated, raw)

	// 预热缓存：此时数据面已知该模型的计价配置与一条价目。
	if _, err := src.Model(ctx, modelID); err != nil {
		t.Fatalf("warm model cache: %v", err)
	}
	if prices, err := src.Prices(ctx, modelID); err != nil || len(prices) != 1 {
		t.Fatalf("warm price cache = %v, err=%v, want 1 price", prices, err)
	}

	status, raw = doRequest(t, srv, http.MethodDelete,
		fmt.Sprintf("/admin/provider-models/%d", modelID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)

	if _, err := src.Model(ctx, modelID); err == nil {
		t.Fatalf("src.Model(%d) still served after delete: billing cache was not invalidated", modelID)
	}
	if prices, err := src.Prices(ctx, modelID); err != nil || len(prices) != 0 {
		t.Fatalf("src.Prices(%d) after delete = %v, err=%v, want empty (cache invalidated)", modelID, prices, err)
	}
}

// ---------------------------------------------------------------------------
// 计费日历
// ---------------------------------------------------------------------------

// TestAdminBilling_CalendarUpsertAndRead 覆盖登记、读取、删除与 is_workday 显式性。
func TestAdminBilling_CalendarUpsertAndRead(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	body := map[string]any{"days": []map[string]any{
		{"date": "2026-10-01", "is_workday": false, "note": "国庆"},
		{"date": "2026-10-10", "is_workday": true, "note": "调休"},
	}}
	status, raw := doRequest(t, srv, http.MethodPut, "/admin/billing-calendar", adminToken, body)
	assertStatus(t, status, http.StatusOK, raw)

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/billing-calendar?year=2026", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[calendarResp](t, raw)
	if len(got.Days) != 2 {
		t.Fatalf("days = %+v", got.Days)
	}
	if got.Days[0].Date != "2026-10-01" || got.Days[0].IsWorkday || got.Days[0].Note != "国庆" {
		t.Fatalf("days[0] = %+v", got.Days[0])
	}

	// 只取某月。
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/billing-calendar?year=2026&month=11", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if month := mustDecode[calendarResp](t, raw); len(month.Days) != 0 {
		t.Fatalf("november days = %+v, want none", month.Days)
	}

	// 同日期覆盖写：改为工作日并清空备注。
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/billing-calendar", adminToken, map[string]any{
		"days": []map[string]any{{"date": "2026-10-01", "is_workday": true}},
	})
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/billing-calendar?year=2026", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	got = mustDecode[calendarResp](t, raw)
	if len(got.Days) != 2 || !got.Days[0].IsWorkday {
		t.Fatalf("days after upsert = %+v", got.Days)
	}

	// 删除某天。
	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/billing-calendar/2026-10-01", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/billing-calendar?year=2026", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if left := mustDecode[calendarResp](t, raw); len(left.Days) != 1 || left.Days[0].Date != "2026-10-10" {
		t.Fatalf("days after delete = %+v", left.Days)
	}
}

// TestAdminBilling_CalendarRejectsBadInput 覆盖日历写入的入场校验。
func TestAdminBilling_CalendarRejectsBadInput(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)

	cases := []struct {
		name string
		body any
	}{
		{"missing is_workday", map[string]any{"days": []map[string]any{{"date": "2026-10-01"}}}},
		{"bad date", map[string]any{"days": []map[string]any{{"date": "2026/10/01", "is_workday": false}}}},
		{"duplicate date", map[string]any{"days": []map[string]any{
			{"date": "2026-10-01", "is_workday": false},
			{"date": "2026-10-01", "is_workday": true},
		}}},
		{"empty days", map[string]any{"days": []map[string]any{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := doRequest(t, srv, http.MethodPut, "/admin/billing-calendar", adminToken, tc.body)
			assertStatus(t, status, http.StatusBadRequest, raw)
		})
	}

	t.Run("bad year query", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodGet, "/admin/billing-calendar?year=abc", adminToken, nil)
		assertStatus(t, status, http.StatusBadRequest, raw)
	})
	t.Run("bad delete date", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodDelete, "/admin/billing-calendar/2026-13-01", adminToken, nil)
		assertStatus(t, status, http.StatusBadRequest, raw)
	})
}

// TestAdminBilling_CalendarWritesInvalidateCache 证明日历写入/删除后共享实例立刻可见。
func TestAdminBilling_CalendarWritesInvalidateCache(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	// 2026-10-02 是周五：未登记时按星期几推断为工作日。
	day := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	from, to := day.AddDate(0, 0, -1), day.AddDate(0, 0, 1)
	if cal, err := src.Calendar(ctx, from, to); err != nil || !cal.IsWorkday(day) {
		t.Fatalf("warm calendar workday=%v err=%v", cal.IsWorkday(day), err)
	}

	status, raw := doRequest(t, srv, http.MethodPut, "/admin/billing-calendar", adminToken, map[string]any{
		"days": []map[string]any{{"date": "2026-10-02", "is_workday": false, "note": "假日"}},
	})
	assertStatus(t, status, http.StatusOK, raw)
	cal, err := src.Calendar(ctx, from, to)
	if err != nil {
		t.Fatalf("calendar after upsert: %v", err)
	}
	if cal.IsWorkday(day) {
		t.Fatal("holiday override must be visible immediately after PUT")
	}

	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/billing-calendar/2026-10-02", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	cal, err = src.Calendar(ctx, from, to)
	if err != nil {
		t.Fatalf("calendar after delete: %v", err)
	}
	if !cal.IsWorkday(day) {
		t.Fatal("calendar entry removal must be visible immediately after DELETE")
	}
}

// ---------------------------------------------------------------------------
// 汇率
// ---------------------------------------------------------------------------

// TestAdminBilling_RateCRUD 覆盖汇率增删查、409 与入场校验。
func TestAdminBilling_RateCRUD(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	body := map[string]any{"from_currency": "USD", "to_currency": "CNY",
		"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 7_100_000}

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/currency-rates", adminToken, body)
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[rateResp](t, raw)
	if created.RateMicros != 7_100_000 || created.FromCurrency != "USD" {
		t.Fatalf("created = %+v", created)
	}

	status, raw = doRequest(t, srv, http.MethodPost, "/admin/currency-rates", adminToken, body)
	assertStatus(t, status, http.StatusConflict, raw)

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/currency-rates?from=usd&to=cny", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[rateListResp](t, raw); len(got.Rates) != 1 || got.Rates[0].ID != created.ID {
		t.Fatalf("rates = %+v", got.Rates)
	}

	status, raw = doRequest(t, srv, http.MethodDelete,
		fmt.Sprintf("/admin/currency-rates/%d", created.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/currency-rates?from=USD&to=CNY", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[rateListResp](t, raw); len(got.Rates) != 0 {
		t.Fatalf("rates after delete = %+v", got.Rates)
	}
}

// TestAdminBilling_RateValidation 覆盖汇率写入的入场校验。
func TestAdminBilling_RateValidation(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"same currency", map[string]any{"from_currency": "CNY", "to_currency": "CNY",
			"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 1000000}},
		{"zero rate", map[string]any{"from_currency": "USD", "to_currency": "CNY",
			"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 0}},
		{"negative rate", map[string]any{"from_currency": "USD", "to_currency": "CNY",
			"effective_at": "2026-11-01T00:00:00Z", "rate_micros": -1}},
		{"rate over 1e9", map[string]any{"from_currency": "USD", "to_currency": "CNY",
			"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 1_000_000_001}},
		{"bad effective_at", map[string]any{"from_currency": "USD", "to_currency": "CNY",
			"effective_at": "2026-11-01", "rate_micros": 7_100_000}},
		{"bad from currency", map[string]any{"from_currency": "US", "to_currency": "CNY",
			"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 7_100_000}},
		{"missing to currency", map[string]any{"from_currency": "USD", "to_currency": "",
			"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 7_100_000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := doRequest(t, srv, http.MethodPost, "/admin/currency-rates", adminToken, tc.body)
			assertStatus(t, status, http.StatusBadRequest, raw)
		})
	}

	t.Run("list without pair", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodGet, "/admin/currency-rates", adminToken, nil)
		assertStatus(t, status, http.StatusBadRequest, raw)
	})
}

// TestAdminBilling_RateWritesInvalidateCache 证明汇率写入/删除后共享实例立刻可见。
func TestAdminBilling_RateWritesInvalidateCache(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	if got, err := src.Rate(ctx, "USD", "CNY"); err != nil || len(got) != 0 {
		t.Fatalf("warm rate cache = %+v err=%v", got, err)
	}

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/currency-rates", adminToken, map[string]any{
		"from_currency": "USD", "to_currency": "CNY",
		"effective_at": "2026-11-01T00:00:00Z", "rate_micros": 7_100_000,
	})
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[rateResp](t, raw)

	rates, err := src.Rate(ctx, "USD", "CNY")
	if err != nil {
		t.Fatalf("rate after create: %v", err)
	}
	if len(rates) != 1 || rates[0].RateMicros != 7_100_000 {
		t.Fatalf("rates after create = %+v, want the new rate visible immediately", rates)
	}

	status, raw = doRequest(t, srv, http.MethodDelete,
		fmt.Sprintf("/admin/currency-rates/%d", created.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if left, err := src.Rate(ctx, "USD", "CNY"); err != nil || len(left) != 0 {
		t.Fatalf("rates after delete = %+v err=%v, want empty", left, err)
	}
}

// ---------------------------------------------------------------------------
// 平台结算币种
// ---------------------------------------------------------------------------

// TestAdminSettings_PlatformCurrencyNormalized 覆盖结算币种的读取、大写归一、校验与缓存失效。
func TestAdminSettings_PlatformCurrencyNormalized(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()

	status, raw := doRequest(t, srv, http.MethodGet, "/admin/settings", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[struct {
		PlatformCurrency string `json:"platform_currency"`
	}](t, raw); got.PlatformCurrency != model.DefaultPlatformCurrency {
		t.Fatalf("platform_currency default = %q, want %q", got.PlatformCurrency, model.DefaultPlatformCurrency)
	}

	// 预热缓存：数据面当前看到的是默认结算币种。
	if cur, err := src.PlatformCurrency(ctx); err != nil || cur != model.DefaultPlatformCurrency {
		t.Fatalf("warm platform currency = %q err=%v", cur, err)
	}

	status, raw = doRequest(t, srv, http.MethodPut, "/admin/settings", adminToken,
		map[string]any{"platform_currency": "usd"})
	assertStatus(t, status, http.StatusOK, raw)
	var got struct {
		PlatformCurrency string `json:"platform_currency"`
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/settings", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	got = mustDecode[struct {
		PlatformCurrency string `json:"platform_currency"`
	}](t, raw)
	if got.PlatformCurrency != "USD" {
		t.Fatalf("platform_currency = %q, want USD", got.PlatformCurrency)
	}
	if cur, err := src.PlatformCurrency(ctx); err != nil || cur != "USD" {
		t.Fatalf("platform currency after update = %q err=%v, want USD immediately", cur, err)
	}

	t.Run("rejects invalid code", func(t *testing.T) {
		for _, bad := range []string{"", "US", "USDX", "U5D"} {
			status, raw := doRequest(t, srv, http.MethodPut, "/admin/settings", adminToken,
				map[string]any{"platform_currency": bad})
			assertStatus(t, status, http.StatusBadRequest, raw)
		}
	})

	t.Run("partial update keeps currency", func(t *testing.T) {
		status, raw := doRequest(t, srv, http.MethodPut, "/admin/settings", adminToken,
			map[string]any{"user_key_limit": 3})
		assertStatus(t, status, http.StatusOK, raw)
		status, raw = doRequest(t, srv, http.MethodGet, "/admin/settings", adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
		if got := mustDecode[struct {
			PlatformCurrency string `json:"platform_currency"`
		}](t, raw); got.PlatformCurrency != "USD" {
			t.Fatalf("platform_currency after unrelated update = %q, want USD", got.PlatformCurrency)
		}
	})
}

// TestAdminBilling_ModelCapabilityFields 覆盖模型能力字段的创建、回显与局部更新：
// 未配置时 effort_levels 必须是 []（不是 null），配置后按阶梯升序归一化。
func TestAdminBilling_ModelCapabilityFields(t *testing.T) {
	srv, store, _ := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
		"provider": "mock", "model_id": "m", "url": "https://x", "model_type": "openai-completions",
	})
	assertStatus(t, status, http.StatusCreated, raw)
	def := mustDecode[billingModelResp](t, raw)
	if def.ContextWindow != 0 || def.MaxOutputTokens != 0 || def.SupportsImage || def.EffortLevels == nil || len(def.EffortLevels) != 0 {
		t.Fatalf("defaults = %+v", def)
	}

	id := createBillingModel(t, srv, adminToken, map[string]any{
		"context_window":    128000,
		"max_output_tokens": 8192,
		"supports_image":    true,
		// 故意乱序 + 大写：落库前按阶梯归一化，而不是照抄入参顺序。
		"effort_levels": []string{"HIGH", "low", "medium"},
	})
	modelPath := fmt.Sprintf("/admin/provider-models/%d", id)

	status, raw = doRequest(t, srv, http.MethodGet, modelPath, adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[billingModelResp](t, raw)
	if got.ContextWindow != 128000 || got.MaxOutputTokens != 8192 || !got.SupportsImage {
		t.Fatalf("created = %+v", got)
	}
	want := []string{"low", "medium", "high"}
	if len(got.EffortLevels) != len(want) {
		t.Fatalf("effort_levels = %v, want %v", got.EffortLevels, want)
	}
	for i := range want {
		if got.EffortLevels[i] != want[i] {
			t.Fatalf("effort_levels = %v, want %v", got.EffortLevels, want)
		}
	}

	// 局部更新：只改输出上限，其余能力字段保持。
	status, raw = doRequest(t, srv, http.MethodPut, modelPath, adminToken, map[string]any{"max_output_tokens": 4096})
	assertStatus(t, status, http.StatusOK, raw)
	updated := mustDecode[billingModelResp](t, raw)
	if updated.MaxOutputTokens != 4096 || updated.ContextWindow != 128000 || !updated.SupportsImage {
		t.Fatalf("updated = %+v", updated)
	}

	// 清空 effort 等级：显式传空数组应回到「未配置」。
	status, raw = doRequest(t, srv, http.MethodPut, modelPath, adminToken, map[string]any{"effort_levels": []string{}})
	assertStatus(t, status, http.StatusOK, raw)
	if cleared := mustDecode[billingModelResp](t, raw); cleared.EffortLevels == nil || len(cleared.EffortLevels) != 0 {
		t.Fatalf("cleared effort_levels = %#v", cleared.EffortLevels)
	}

	// 非法取值必须 400，而不是静默落库。
	for _, bad := range []map[string]any{
		{"effort_levels": []string{"extreme"}},
		{"context_window": -1},
		{"max_output_tokens": -1},
	} {
		status, raw = doRequest(t, srv, http.MethodPut, modelPath, adminToken, bad)
		assertStatus(t, status, http.StatusBadRequest, raw)
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
		"provider": "mock", "model_id": "bad", "url": "https://x", "model_type": "openai-completions",
		"effort_levels": []string{"extreme"},
	})
	assertStatus(t, status, http.StatusBadRequest, raw)
}
