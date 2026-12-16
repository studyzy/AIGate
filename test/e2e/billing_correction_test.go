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

//go:build e2e

package e2e

// 价目纠错端到端链路：POST /admin/model-prices/{id}/correct 改写价目快照后，
// 引用该价目的历史自算用量被回溯重算，明细表、日聚合表与纠错审计行同步更新，
// 上游自报行保持原值并被计入 skipped_upstream_count，缓存随即失效使后续请求按新价计价。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestE2E_BillingPriceCorrection 覆盖价目纠错的完整闭环：
//  1. 建模型 + 基础价目（output=4 元/百万）并发一次请求，按全价落库；
//  2. 纠错接口把 output 改为半价（2 元/百万），回溯重算历史自算用量与日聚合；
//  3. 写入一条 upstream 来源行，纠错不改它且计数体现 skipped_upstream_count；
//  4. 再发一次新请求，立刻按修正后的半价计价。
func TestE2E_BillingPriceCorrection(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	mock := newUpstreamMock(kindOpenAI)
	mock.setNonStreamBody(`{"id":"chatcmpl-correction","object":"chat.completion","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":"hello from mock"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":0,"completion_tokens":500,"total_tokens":500}}`)
	t.Cleanup(mock.Close)

	gw := startGateway(t, bin, dsn)
	db := openE2EDB(t, dsn)
	waitFor(t, "database reachable", usagePollTimeout, db.Ping)

	// 平台结算币种与模型币种同为 CNY：折算为恒等汇率，断言聚焦纠错重算本身。
	setPlatformCurrency(t, gw.baseURL, "CNY")

	effectiveAt := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	modelID, serviceModelID, downstreamName := newBillingDownstream(
		t, gw.baseURL, mock.URL(), "billing-price-correction", map[string]any{
			"enable_peak_pricing": false,
			"use_upstream_cost":   false,
		})

	const (
		initialOutputNanos   int64 = 4_000_000_000
		correctedOutputNanos int64 = 2_000_000_000
		// 500 输出 token × 4 元/百万 = 2_000_000 纳元；半价后为 1_000_000 纳元。
		wantInitialNanos   int64 = 2_000_000
		wantCorrectedNanos int64 = 1_000_000
	)
	priceID := createPrice(t, gw.baseURL, modelID, map[string]any{
		"effective_at": effectiveAt,
		"peak_hours":   "{}",
		"base": map[string]any{
			"input_nanos":       "0",
			"output_nanos":      fmt.Sprintf("%d", initialOutputNanos),
			"cache_read_nanos":  "0",
			"cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
	})

	key := createKey(t, gw.baseURL, map[string]any{
		"name": "billing-price-correction", "user_id": 1, "group_id": 0,
		"bindings": []map[string]any{{"service_model_id": serviceModelID}},
	})
	if key.Token == "" {
		t.Fatal("keys create response is missing the one-time plaintext token")
	}
	chat := func(content string) {
		t.Helper()
		status, body := postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": content}},
		})
		if status != http.StatusOK {
			t.Fatalf("chat completion expected 200, got %d, response: %s", status, body)
		}
	}

	chat("before correction")
	rows := waitForKeyUsageCosts(t, db, key.ID, 1)
	if row := rows[0]; row.CostVendorNanos != wantInitialNanos || row.CostPlatformNanos != wantInitialNanos {
		t.Fatalf("initial llm_usage_logs row = %+v, want vendor/platform %d", row, wantInitialNanos)
	}

	var (
		storedPriceID int64
		pricingSource string
		pricingPeriod string
	)
	if err := db.QueryRow(
		`SELECT price_id, pricing_source, pricing_period FROM llm_usage_logs
		   WHERE api_key_id = ? ORDER BY id DESC LIMIT 1`, key.ID,
	).Scan(&storedPriceID, &pricingSource, &pricingPeriod); err != nil {
		t.Fatalf("read the initial usage row pricing context: %v", err)
	}
	if storedPriceID != priceID || pricingSource != "computed" || pricingPeriod != "" {
		t.Fatalf("initial pricing context = price_id %d / source %q / period %q, want %d / computed / empty",
			storedPriceID, pricingSource, pricingPeriod, priceID)
	}

	// 纠错会按聚合键给日聚合表累加差额，必须先等异步写入器建好日聚合行。
	waitFor(t, "daily_usage_summaries row for the first request", usagePollTimeout, func() error {
		var vendor, platform int64
		if err := db.QueryRow(
			`SELECT cost_vendor_nanos, cost_platform_nanos FROM daily_usage_summaries
			   WHERE api_key_id = ? AND provider_model_id = ?`, key.ID, modelID,
		).Scan(&vendor, &platform); err != nil {
			return err
		}
		if vendor != wantInitialNanos || platform != wantInitialNanos {
			return fmt.Errorf("daily summary is %d/%d, want %d/%d", vendor, platform, wantInitialNanos, wantInitialNanos)
		}
		return nil
	})

	// 一条上游自报来源的历史行：纠错必须跳过它并保持金额不变。
	const upstreamVendorNanos int64 = 7_777_777
	insertRes, err := db.Exec(
		`INSERT INTO llm_usage_logs
		   (api_key_id, user_id, provider_model_id, service_model_id, model, provider,
		    prompt_tokens, completion_tokens, total_tokens, cost_vendor_nanos, cost_platform_nanos,
		    price_id, pricing_period, pricing_source, fx_rate_micros, count_toward_quota, created_at)
		 VALUES (0, 0, ?, ?, ?, 'mock', 0, 100, 100, ?, ?, ?, '', 'upstream', 1000000, 0, ?)`,
		modelID, serviceModelID, downstreamName, upstreamVendorNanos, upstreamVendorNanos, priceID, time.Now().UTC(),
	)
	if err != nil {
		t.Fatalf("insert an upstream-sourced usage row: %v", err)
	}
	upstreamRowID, err := insertRes.LastInsertId()
	if err != nil {
		t.Fatalf("read the inserted upstream usage row id: %v", err)
	}

	status, raw := adminJSON(t, gw.baseURL, http.MethodPost,
		fmt.Sprintf("/admin/model-prices/%d/correct", priceID),
		map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos":       "0",
				"output_nanos":      fmt.Sprintf("%d", correctedOutputNanos),
				"cache_read_nanos":  "0",
				"cache_write_nanos": "0",
			},
			"rates": []map[string]any{},
		})
	if status != http.StatusOK {
		t.Fatalf("POST /admin/model-prices/%d/correct expected 200, got %d, response: %s", priceID, status, raw)
	}
	var corr struct {
		Price struct {
			ID   int64 `json:"id"`
			Base struct {
				OutputNanos int64 `json:"output_nanos,string"`
			} `json:"base"`
		} `json:"price"`
		AffectedUsageCount   int64 `json:"affected_usage_count"`
		SkippedUpstreamCount int64 `json:"skipped_upstream_count"`
	}
	if err := json.Unmarshal(raw, &corr); err != nil {
		t.Fatalf("decode the correction response: %v, response: %s", err, raw)
	}
	if corr.Price.ID != priceID || corr.Price.Base.OutputNanos != correctedOutputNanos {
		t.Fatalf("corrected price = %+v, want id %d base output %d", corr.Price, priceID, correctedOutputNanos)
	}
	if corr.AffectedUsageCount != 1 {
		t.Fatalf("affected_usage_count = %d, want 1", corr.AffectedUsageCount)
	}
	if corr.SkippedUpstreamCount != 1 {
		t.Fatalf("skipped_upstream_count = %d, want 1", corr.SkippedUpstreamCount)
	}

	// 纠错在事务内同步完成：响应返回后历史自算行已按半价重算（同币种下两列相等），直接断言。
	var vendor, platform int64
	if err := db.QueryRow(
		`SELECT cost_vendor_nanos, cost_platform_nanos FROM llm_usage_logs
			   WHERE api_key_id = ? AND price_id = ? ORDER BY id DESC LIMIT 1`, key.ID, priceID,
	).Scan(&vendor, &platform); err != nil {
		t.Fatalf("read the recalculated usage row: %v", err)
	}
	if vendor != wantCorrectedNanos || platform != wantCorrectedNanos {
		t.Fatalf("recalculated row is %d/%d, want %d/%d", vendor, platform, wantCorrectedNanos, wantCorrectedNanos)
	}

	// 日聚合表同步更新。
	var dailyVendor, dailyPlatform int64
	if err := db.QueryRow(
		`SELECT cost_vendor_nanos, cost_platform_nanos FROM daily_usage_summaries
		   WHERE api_key_id = ? AND provider_model_id = ? AND service_model_id = ?`,
		key.ID, modelID, serviceModelID,
	).Scan(&dailyVendor, &dailyPlatform); err != nil {
		t.Fatalf("read daily_usage_summaries after correction: %v", err)
	}
	if dailyVendor != wantCorrectedNanos || dailyPlatform != wantCorrectedNanos {
		t.Fatalf("daily_usage_summaries after correction = vendor %d / platform %d, want %d / %d",
			dailyVendor, dailyPlatform, wantCorrectedNanos, wantCorrectedNanos)
	}

	// 审计表新增一行，前后快照包含新旧单价。
	var (
		beforeJSON, afterJSON       string
		auditAffected, auditSkipped int64
	)
	if err := db.QueryRow(
		`SELECT before_json, after_json, affected_usage_count, skipped_upstream_count
		   FROM ai_model_price_corrections WHERE price_id = ? ORDER BY id DESC LIMIT 1`, priceID,
	).Scan(&beforeJSON, &afterJSON, &auditAffected, &auditSkipped); err != nil {
		t.Fatalf("read ai_model_price_corrections: %v", err)
	}
	if auditAffected != corr.AffectedUsageCount || auditSkipped != corr.SkippedUpstreamCount {
		t.Fatalf("audit counts = affected %d / skipped %d, want %d / %d",
			auditAffected, auditSkipped, corr.AffectedUsageCount, corr.SkippedUpstreamCount)
	}
	var beforeSnap, afterSnap struct {
		Base struct {
			OutputNanos int64 `json:"output_nanos,string"`
		} `json:"base"`
	}
	if err := json.Unmarshal([]byte(beforeJSON), &beforeSnap); err != nil {
		t.Fatalf("decode before_json: %v, raw: %s", err, beforeJSON)
	}
	if err := json.Unmarshal([]byte(afterJSON), &afterSnap); err != nil {
		t.Fatalf("decode after_json: %v, raw: %s", err, afterJSON)
	}
	if beforeSnap.Base.OutputNanos != initialOutputNanos || afterSnap.Base.OutputNanos != correctedOutputNanos {
		t.Fatalf("audit snapshots base.output_nanos = before %d / after %d, want %d / %d",
			beforeSnap.Base.OutputNanos, afterSnap.Base.OutputNanos, initialOutputNanos, correctedOutputNanos)
	}

	// 上游自报行保持不变。
	var upstreamVendor, upstreamPlatform int64
	var upstreamSource string
	if err := db.QueryRow(
		`SELECT cost_vendor_nanos, cost_platform_nanos, pricing_source FROM llm_usage_logs WHERE id = ?`,
		upstreamRowID,
	).Scan(&upstreamVendor, &upstreamPlatform, &upstreamSource); err != nil {
		t.Fatalf("read the upstream-sourced row after correction: %v", err)
	}
	if upstreamSource != "upstream" || upstreamVendor != upstreamVendorNanos || upstreamPlatform != upstreamVendorNanos {
		t.Fatalf("upstream row after correction = source %q vendor %d / platform %d, want unchanged %d",
			upstreamSource, upstreamVendor, upstreamPlatform, upstreamVendorNanos)
	}

	// 缓存已失效：下一笔请求立刻按修正后的半价计价。
	chat("after correction")
	rows = waitForKeyUsageCosts(t, db, key.ID, 2)
	if row := rows[0]; row.CostVendorNanos != wantCorrectedNanos || row.CostPlatformNanos != wantCorrectedNanos {
		t.Fatalf("post-correction llm_usage_logs row = %+v, want vendor/platform %d", row, wantCorrectedNanos)
	}
}
