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

// PriceCorrectionResult 是一次纠错的结果计数：实际重算的自算明细条数、跳过的上游自报条数，
// 以及 peak_hours 是否变化（变化时调用方需在提交后重同步并发补扫并重判时段）。
type PriceCorrectionResult struct {
	AffectedUsageCount   int64
	SkippedUpstreamCount int64
	PeakHoursChanged     bool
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
		EffectiveAt:     h.EffectiveAt.UTC().Format(time.RFC3339Nano),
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

// PriceGroupCorrectionResult 是一次模型组价目纠错的结果：汇总组内同生效时刻各快照的重算计数，
// PriceIDs 为本次纠错的快照 ID（按行 ID 升序），PeakHoursChanged 按快照 ID 标记时段是否变化。
type PriceGroupCorrectionResult struct {
	AffectedUsageCount   int64
	SkippedUpstreamCount int64
	PriceIDs             []uint
	PeakHoursChanged     map[uint]bool
}

// normalizePriceCorrection 校验纠错参数并规范化 peak_hours，返回供事务内复用的模型费率行与新时段计划。
func normalizePriceCorrection(in PriceCorrection) (PriceCorrection, []model.AIModelPriceRate, PeakSchedule, error) {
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
		return PriceCorrection{}, nil, PeakSchedule{}, err
	}
	if in.Base.Input < 0 || in.Base.Output < 0 || in.Base.CacheRead < 0 || in.Base.CacheWrite < 0 {
		return PriceCorrection{}, nil, PeakSchedule{}, model.NewValidationError("base prices must not be negative")
	}
	normalizedPeakHours, err := NormalizePeakHours(in.PeakHours)
	if err != nil {
		return PriceCorrection{}, nil, PeakSchedule{}, model.NewValidationError("invalid peak_hours: %v", err)
	}
	newSchedule, err := ParsePeakSchedule(normalizedPeakHours)
	if err != nil {
		return PriceCorrection{}, nil, PeakSchedule{}, model.NewValidationError("invalid peak_hours: %v", err)
	}
	in.PeakHours = normalizedPeakHours
	return in, modelRates, newSchedule, nil
}

// CorrectPrice 修正一条价目快照并回溯重算引用它的历史自算用量。
//
// 所有 DB 操作经 store.WithTx 的 tx-scoped Store 在同一事务内执行；
// 任一步失败整个事务回滚（包括审计行）。提交后由调用方失效对应模型缓存。
func CorrectPrice(ctx context.Context, store *model.Store, priceID uint, in PriceCorrection) (PriceCorrectionResult, error) {
	in, modelRates, newSchedule, err := normalizePriceCorrection(in)
	if err != nil {
		return PriceCorrectionResult{}, err
	}
	var res PriceCorrectionResult
	err = store.WithTx(ctx, func(tx *model.Store) error {
		var txErr error
		res, txErr = correctPriceInTx(ctx, tx, priceID, in, modelRates, newSchedule)
		return txErr
	})
	if err != nil {
		return PriceCorrectionResult{}, err
	}
	return res, nil
}

// correctPriceInTx 在既有事务内纠正单条价目快照、重算历史自算用量并写审计行。
func correctPriceInTx(ctx context.Context, tx *model.Store, priceID uint, in PriceCorrection, modelRates []model.AIModelPriceRate, newSchedule PeakSchedule) (PriceCorrectionResult, error) {
	var res PriceCorrectionResult
	oldHeader, err := tx.GetProviderModelPriceForUpdate(ctx, priceID)
	if err != nil {
		return res, err
	}
	oldRates, err := tx.ListAIModelPriceRates(ctx, priceID)
	if err != nil {
		return res, err
	}
	beforeJSON, err := buildPriceCorrectionSnapshot(oldHeader, BasePrice{
		Input:      oldHeader.BaseInputNanos,
		Output:     oldHeader.BaseOutputNanos,
		CacheRead:  oldHeader.BaseCacheReadNanos,
		CacheWrite: oldHeader.BaseCacheWriteNanos,
	}, convertRates(oldRates))
	if err != nil {
		return res, err
	}

	unexpected, err := tx.CountUnexpectedPricingSource(ctx, priceID)
	if err != nil {
		return res, err
	}
	if unexpected > 0 {
		return res, fmt.Errorf("price %d is referenced by %d usage logs with unexpected pricing_source", priceID, unexpected)
	}
	skippedUpstream, err := tx.CountUsageLogsByPriceSource(ctx, priceID, model.PricingSourceUpstream)
	if err != nil {
		return res, err
	}

	if err := tx.UpdateAIModelPriceForCorrection(ctx, priceID, in.PeakHours,
		in.Base.Input, in.Base.Output, in.Base.CacheRead, in.Base.CacheWrite); err != nil {
		return res, err
	}
	if err := tx.ReplaceAIModelPriceRates(ctx, priceID, modelRates); err != nil {
		return res, err
	}

	peakChanged := oldHeader.PeakHours != in.PeakHours
	res.PeakHoursChanged = peakChanged
	var cal Calendar
	if peakChanged {
		cal, err = loadCorrectionCalendar(ctx, tx, priceID)
		if err != nil {
			return res, err
		}
	}
	affected, err := recomputeComputedUsage(ctx, tx, priceID, usageRecalcConfig{
		base:            in.Base,
		rates:           in.Rates,
		recheckPeak:     peakChanged,
		schedule:        newSchedule,
		calendar:        cal,
		updateUnchanged: true,
	})
	if err != nil {
		return res, err
	}
	res.AffectedUsageCount = affected
	res.SkippedUpstreamCount = skippedUpstream

	afterHeader := oldHeader
	afterHeader.PeakHours = in.PeakHours
	afterJSON, err := buildPriceCorrectionSnapshot(afterHeader, in.Base, in.Rates)
	if err != nil {
		return res, err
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
	if err := tx.InsertAIModelPriceCorrection(ctx, rec); err != nil {
		return res, err
	}
	return res, nil
}

// CorrectPriceGroup 在同一事务内纠正模型组内与 priceID 同一生效时刻的全部价目快照，
// 逐变体重算历史自算用量并写各自审计行；任一变体失败则整体回滚（all-or-nothing）。
func CorrectPriceGroup(ctx context.Context, store *model.Store, groupID, priceID uint, in PriceCorrection) (PriceGroupCorrectionResult, error) {
	in, modelRates, newSchedule, err := normalizePriceCorrection(in)
	if err != nil {
		return PriceGroupCorrectionResult{}, err
	}
	var out PriceGroupCorrectionResult
	err = store.WithTx(ctx, func(tx *model.Store) error {
		prices, err := tx.ListProviderModelPriceGroupAt(ctx, groupID, priceID)
		if err != nil {
			return err
		}
		out.PriceIDs = make([]uint, 0, len(prices))
		out.PeakHoursChanged = make(map[uint]bool, len(prices))
		for i := range prices {
			pid := prices[i].ID
			res, err := correctPriceInTx(ctx, tx, pid, in, modelRates, newSchedule)
			if err != nil {
				return err
			}
			out.PriceIDs = append(out.PriceIDs, pid)
			out.PeakHoursChanged[pid] = res.PeakHoursChanged
			out.AffectedUsageCount += res.AffectedUsageCount
			out.SkippedUpstreamCount += res.SkippedUpstreamCount
		}
		return nil
	})
	if err != nil {
		return PriceGroupCorrectionResult{}, err
	}
	return out, nil
}

// usageRecalcConfig 描述一次按当前价目快照重算自算用量的参数。
type usageRecalcConfig struct {
	base            BasePrice
	rates           []Rate
	recheckPeak     bool
	schedule        PeakSchedule
	calendar        Calendar
	updateUnchanged bool
}

// loadCorrectionCalendar 读取与某价目快照历史自算用量时间范围匹配的计费日历。
func loadCorrectionCalendar(ctx context.Context, tx *model.Store, priceID uint) (Calendar, error) {
	minAt, maxAt, ok, err := tx.UsageLogCreatedRangeByPriceID(ctx, priceID, model.PricingSourceComputed)
	if err != nil {
		return nil, err
	}
	overrides := map[string]bool{}
	if ok {
		days, err := tx.ListBillingCalendarDays(ctx, minAt.Add(-48*time.Hour), maxAt)
		if err != nil {
			return nil, err
		}
		for i := range days {
			overrides[days[i].Date.Format(calendarDateLayout)] = days[i].IsWorkday
		}
	}
	return NewCalendar(overrides), nil
}

// recomputeComputedUsage 分批重算某价目快照下 pricing_source='computed' 的用量明细并增量更新日聚合。
// updateUnchanged=true 时更新所有自算行并全部计数（纠错语义）；false 时只更新金额或时段
// 实际发生变化的行并只计数这些行（提交后补扫语义）。
func recomputeComputedUsage(ctx context.Context, tx *model.Store, priceID uint, cfg usageRecalcConfig) (int64, error) {
	deltas := make(map[dailyDeltaKey]model.DailyUsageCostDelta)
	var affected int64
	afterID := uint(0)
	for {
		rows, err := tx.ListUsageLogsByPriceSource(ctx, priceID, model.PricingSourceComputed, afterID, correctionBatchSize)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 {
			break
		}
		for i := range rows {
			row := rows[i]
			tok := ToTokens(row.PromptCacheReadTokens, row.PromptCacheWriteTokens, row.PromptTokens, row.CompletionTokens)
			period := row.PricingPeriod
			if cfg.recheckPeak && period != "" {
				// 不可评估时保持 peak：与数据面一致 fail-closed 取高峰价。
				period = model.PricingPeriodPeak
				if peak, evaluable := IsPeak(row.CreatedAt, cfg.schedule, cfg.calendar); evaluable && !peak {
					period = model.PricingPeriodOffpeak
				}
			}
			vendor := CostNanos(tok, cfg.base, cfg.rates, period)
			platform := int64(0)
			if row.FXRateMicros > 0 {
				platform = ConvertNanos(vendor, row.FXRateMicros)
			}
			changed := vendor != row.CostVendorNanos || platform != row.CostPlatformNanos || period != row.PricingPeriod
			if cfg.updateUnchanged || changed {
				if err := tx.UpdateUsageLogCosts(ctx, row.ID, priceID, vendor, platform, period); err != nil {
					return 0, err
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
			}
			afterID = row.ID
		}
	}
	orderedDeltas := make([]model.DailyUsageCostDelta, 0, len(deltas))
	for _, d := range deltas {
		orderedDeltas = append(orderedDeltas, d)
	}
	// 排序统一由 ApplyDailyUsageCostDeltas 按聚合键完成。
	if err := tx.ApplyDailyUsageCostDeltas(ctx, orderedDeltas); err != nil {
		return 0, err
	}
	return affected, nil
}

// ResyncPriceUsage 在独立事务里按当前价目快照重算该价目下 pricing_source='computed' 的历史
// 用量明细，仅更新金额或时段实际发生变化的行并增量修正日聚合；不写纠错审计行。
// 用于纠错提交后的并发补扫：纠错事务期间新落库的自算行也能按新价目修正。
// recheckPeak 为 true 时，对记录时段非空的行按当前 peak_hours 与当前计费日历重新判定峰谷。
func ResyncPriceUsage(ctx context.Context, store *model.Store, priceID uint, recheckPeak bool) (int64, error) {
	var resynced int64
	err := store.WithTx(ctx, func(tx *model.Store) error {
		header, err := tx.GetProviderModelPriceForUpdate(ctx, priceID)
		if err != nil {
			return err
		}
		rateRows, err := tx.ListAIModelPriceRates(ctx, priceID)
		if err != nil {
			return err
		}
		var schedule PeakSchedule
		var cal Calendar
		if recheckPeak {
			normalized, err := NormalizePeakHours(header.PeakHours)
			if err != nil {
				return fmt.Errorf("invalid stored peak_hours for price %d: %w", priceID, err)
			}
			schedule, err = ParsePeakSchedule(normalized)
			if err != nil {
				return fmt.Errorf("parse stored peak_hours for price %d: %w", priceID, err)
			}
			cal, err = loadCorrectionCalendar(ctx, tx, priceID)
			if err != nil {
				return err
			}
		}
		resynced, err = recomputeComputedUsage(ctx, tx, priceID, usageRecalcConfig{
			base: BasePrice{
				Input:      header.BaseInputNanos,
				Output:     header.BaseOutputNanos,
				CacheRead:  header.BaseCacheReadNanos,
				CacheWrite: header.BaseCacheWriteNanos,
			},
			rates:           convertRates(rateRows),
			recheckPeak:     recheckPeak,
			schedule:        schedule,
			calendar:        cal,
			updateUnchanged: false,
		})
		return err
	})
	if err != nil {
		return 0, err
	}
	return resynced, nil
}
