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

package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"aigate/internal/model"
)

// PriceCorrection 是一次价目纠错的新值：仅 peak_hours、基础价与扩展费率可变，
// provider_model_id / currency / effective_at 由原快照保持不可变。
type PriceCorrection struct {
	PeakHours string
	Base      BasePrice
	Rates     []Rate
}

// PriceCorrectionResult 是一次纠错的结果计数：实际重算的自算明细条数与跳过的上游自报条数。
type PriceCorrectionResult struct {
	AffectedUsageCount   int64
	SkippedUpstreamCount int64
}

// correctionBatchSize 是回溯扫描/更新历史用量明细的分批大小（按 id 升序游标）。
const correctionBatchSize = 500

// 规范化快照 JSON 结构：与 API 同形状、纳秒十进制字符串、rates 按组合键排序。
type priceCorrectionSnapshotJSON struct {
	ID              uint                      `json:"id"`
	ProviderModelID uint                      `json:"provider_model_id"`
	Currency        string                    `json:"currency"`
	EffectiveAt     string                    `json:"effective_at"`
	PeakHours       string                    `json:"peak_hours"`
	Base            priceCorrectionBaseJSON   `json:"base"`
	Rates           []priceCorrectionRateJSON `json:"rates"`
}

type priceCorrectionBaseJSON struct {
	InputNanos      int64 `json:"input_nanos,string"`
	OutputNanos     int64 `json:"output_nanos,string"`
	CacheReadNanos  int64 `json:"cache_read_nanos,string"`
	CacheWriteNanos int64 `json:"cache_write_nanos,string"`
}

type priceCorrectionRateJSON struct {
	Component        string `json:"component"`
	Period           string `json:"period"`
	ContextMinTokens int64  `json:"context_min_tokens"`
	AmountNanos      int64  `json:"amount_nanos,string"`
}

type dailyDeltaKey struct {
	Date            time.Time
	UserID          uint
	APIKeyID        uint
	ProviderModelID uint
	ServiceModelID  uint
}

// buildPriceCorrectionSnapshot 把价目头与基础价/费率序列化为规范化快照 JSON。
func buildPriceCorrectionSnapshot(h model.AIModelPrice, base BasePrice, rates []Rate) (string, error) {
	normalizedRates := make([]priceCorrectionRateJSON, 0, len(rates))
	for _, r := range rates {
		normalizedRates = append(normalizedRates, priceCorrectionRateJSON{
			Component:        r.Component,
			Period:           r.Period,
			ContextMinTokens: r.ContextMinTokens,
			AmountNanos:      r.AmountNanos,
		})
	}
	sort.Slice(normalizedRates, func(i, j int) bool {
		a, b := normalizedRates[i], normalizedRates[j]
		if a.Component != b.Component {
			return a.Component < b.Component
		}
		if a.Period != b.Period {
			return a.Period < b.Period
		}
		return a.ContextMinTokens < b.ContextMinTokens
	})
	peakHours := strings.TrimSpace(h.PeakHours)
	if peakHours == "" {
		peakHours = "{}"
	}
	snap := priceCorrectionSnapshotJSON{
		ID:              h.ID,
		ProviderModelID: h.ProviderModelID,
		Currency:        h.Currency,
		EffectiveAt:     h.EffectiveAt.UTC().Format(time.RFC3339),
		PeakHours:       peakHours,
		Base: priceCorrectionBaseJSON{
			InputNanos:      base.Input,
			OutputNanos:     base.Output,
			CacheReadNanos:  base.CacheRead,
			CacheWriteNanos: base.CacheWrite,
		},
		Rates: normalizedRates,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return "", fmt.Errorf("marshal price correction snapshot: %w", err)
	}
	return string(raw), nil
}

// CorrectPrice 修正一条价目快照并回溯重算引用它的历史自算用量。
//
// 所有 DB 操作经 store.WithTx 的 tx-scoped Store 在同一事务内执行；
// 任一步失败整个事务回滚（包括审计行）。提交后由调用方失效对应模型缓存。
func CorrectPrice(ctx context.Context, store *model.Store, priceID uint, in PriceCorrection) (PriceCorrectionResult, error) {
	modelRates := make([]model.AIModelPriceRate, 0, len(in.Rates))
	for _, r := range in.Rates {
		modelRates = append(modelRates, model.AIModelPriceRate{
			Component:        r.Component,
			Period:           r.Period,
			ContextMinTokens: r.ContextMinTokens,
			AmountNanos:      r.AmountNanos,
		})
	}
	if err := model.ValidatePriceRates(modelRates); err != nil {
		return PriceCorrectionResult{}, err
	}
	if in.Base.Input < 0 || in.Base.Output < 0 || in.Base.CacheRead < 0 || in.Base.CacheWrite < 0 {
		return PriceCorrectionResult{}, model.NewValidationError("base prices must not be negative")
	}
	newSchedule, err := ParsePeakSchedule(in.PeakHours)
	if err != nil {
		return PriceCorrectionResult{}, model.NewValidationError("invalid peak_hours: %v", err)
	}

	var res PriceCorrectionResult
	err = store.WithTx(ctx, func(tx *model.Store) error {
		oldHeader, err := tx.GetProviderModelPriceForUpdate(ctx, priceID)
		if err != nil {
			return err
		}
		oldRates, err := tx.ListAIModelPriceRates(ctx, priceID)
		if err != nil {
			return err
		}
		beforeJSON, err := buildPriceCorrectionSnapshot(oldHeader, BasePrice{
			Input:      oldHeader.BaseInputNanos,
			Output:     oldHeader.BaseOutputNanos,
			CacheRead:  oldHeader.BaseCacheReadNanos,
			CacheWrite: oldHeader.BaseCacheWriteNanos,
		}, convertRates(oldRates))
		if err != nil {
			return err
		}

		unexpected, err := tx.CountUnexpectedPricingSource(ctx, priceID)
		if err != nil {
			return err
		}
		if unexpected > 0 {
			return fmt.Errorf("price %d is referenced by %d usage logs with unexpected pricing_source", priceID, unexpected)
		}
		skippedUpstream, err := tx.CountUsageLogsByPriceSource(ctx, priceID, model.PricingSourceUpstream)
		if err != nil {
			return err
		}

		if err := tx.UpdateAIModelPriceForCorrection(ctx, priceID, in.PeakHours,
			in.Base.Input, in.Base.Output, in.Base.CacheRead, in.Base.CacheWrite); err != nil {
			return err
		}
		if err := tx.ReplaceAIModelPriceRates(ctx, priceID, modelRates); err != nil {
			return err
		}

		peakChanged := oldHeader.PeakHours != in.PeakHours
		var cal Calendar
		if peakChanged {
			minAt, maxAt, ok, err := tx.UsageLogCreatedRangeByPriceID(ctx, priceID, model.PricingSourceComputed)
			if err != nil {
				return err
			}
			overrides := map[string]bool{}
			if ok {
				days, err := tx.ListBillingCalendarDays(ctx, minAt.Add(-48*time.Hour), maxAt)
				if err != nil {
					return err
				}
				for i := range days {
					overrides[days[i].Date.Format(calendarDateLayout)] = days[i].IsWorkday
				}
			}
			cal = NewCalendar(overrides)
		}

		deltas := make(map[dailyDeltaKey]model.DailyUsageCostDelta)
		var affected int64
		afterID := uint(0)
		for {
			rows, err := tx.ListUsageLogsByPriceSource(ctx, priceID, model.PricingSourceComputed, afterID, correctionBatchSize)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for i := range rows {
				row := rows[i]
				tok := ToTokens(row.PromptCacheReadTokens, row.PromptCacheWriteTokens, row.PromptTokens, row.CompletionTokens)
				period := row.PricingPeriod
				if peakChanged && period != "" {
					period = model.PricingPeriodPeak
					if peak, evaluable := IsPeak(row.CreatedAt, newSchedule, cal); evaluable {
						if peak {
							period = model.PricingPeriodPeak
						} else {
							period = model.PricingPeriodOffpeak
						}
					}
				}
				vendor := CostNanos(tok, in.Base, in.Rates, period)
				platform := int64(0)
				if row.FXRateMicros > 0 {
					platform = ConvertNanos(vendor, row.FXRateMicros)
				}
				if err := tx.UpdateUsageLogCosts(ctx, row.ID, vendor, platform, period); err != nil {
					return err
				}
				if row.CountsTowardQuota() && row.TotalTokens > 0 {
					key := dailyDeltaKey{
						Date:            model.LocalDate(row.CreatedAt),
						UserID:          row.UserID,
						APIKeyID:        row.APIKeyID,
						ProviderModelID: row.ProviderModelID,
						ServiceModelID:  row.ServiceModelID,
					}
					d := deltas[key]
					d.Date = key.Date
					d.UserID = key.UserID
					d.APIKeyID = key.APIKeyID
					d.ProviderModelID = key.ProviderModelID
					d.ServiceModelID = key.ServiceModelID
					d.VendorNanos += vendor - row.CostVendorNanos
					d.PlatformNanos += platform - row.CostPlatformNanos
					deltas[key] = d
				}
				affected++
				afterID = row.ID
			}
		}
		res.AffectedUsageCount = affected
		res.SkippedUpstreamCount = skippedUpstream

		keys := make([]dailyDeltaKey, 0, len(deltas))
		for k := range deltas {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			a, b := keys[i], keys[j]
			if !a.Date.Equal(b.Date) {
				return a.Date.Before(b.Date)
			}
			if a.UserID != b.UserID {
				return a.UserID < b.UserID
			}
			if a.APIKeyID != b.APIKeyID {
				return a.APIKeyID < b.APIKeyID
			}
			if a.ProviderModelID != b.ProviderModelID {
				return a.ProviderModelID < b.ProviderModelID
			}
			return a.ServiceModelID < b.ServiceModelID
		})
		orderedDeltas := make([]model.DailyUsageCostDelta, 0, len(keys))
		for _, k := range keys {
			orderedDeltas = append(orderedDeltas, deltas[k])
		}
		if err := tx.ApplyDailyUsageCostDeltas(ctx, orderedDeltas); err != nil {
			return err
		}

		afterHeader := oldHeader
		afterHeader.PeakHours = in.PeakHours
		afterJSON, err := buildPriceCorrectionSnapshot(afterHeader, in.Base, in.Rates)
		if err != nil {
			return err
		}
		rec := &model.AIModelPriceCorrection{
			PriceID:              priceID,
			ProviderModelID:      oldHeader.ProviderModelID,
			BeforeJSON:           beforeJSON,
			AfterJSON:            afterJSON,
			AffectedUsageCount:   res.AffectedUsageCount,
			SkippedUpstreamCount: res.SkippedUpstreamCount,
			CorrectedAt:          time.Now().UTC(),
		}
		return tx.InsertAIModelPriceCorrection(ctx, rec)
	})
	if err != nil {
		return PriceCorrectionResult{}, err
	}
	return res, nil
}
