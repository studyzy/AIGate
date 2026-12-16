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

package model

// 按金额计费的快照表：价目（ai_model_prices + ai_model_price_rates）、计费日历（billing_calendar）、
// 汇率（currency_rates）与价目纠错审计（ai_model_price_corrections）。
//
// 价目与汇率都是「按 effective_at 追加」的写法：正常改价、改汇率、改日历不就地改写历史行，
// 每笔请求的金额在记账时刻定死。快照默认不可变，唯一例外是显式价目纠错——纠错会改写
// 目标快照本身并重算受影响的历史用量（同时写 ai_model_price_corrections 审计行）。
// 金额一律为整数纳元（1 纳元 = 1e-9 个币种单位），不出现浮点；
// 汇率为微元比率（rate_micros / 1e6），与金额刻度区分。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AIModelPrice 是一份上游模型价目快照的规则头：4 个基础价列（输入/输出/缓存读/缓存写）+ 峰谷时段，
// 扩展费率行见 AIModelPriceRate。
//
// 单价语义为「每百万 token 的纳元数」，计价时 token × 单价 / 1_000_000 即得纳元；
// 峰谷时段以 JSON 存在 PeakHours，空对象表示该价目没有时段配置。
// 表名保持 ai_model_prices：价目与成本只按上游模型归属。
type AIModelPrice struct {
	ID                  uint      `gorm:"primaryKey"`
	ProviderModelID     uint      `gorm:"not null;default:0;index;uniqueIndex:uk_ai_model_prices_effective,priority:1"`
	Currency            string    `gorm:"size:3;not null;default:''"` // 冗余快照：改模型币种不影响历史价目
	EffectiveAt         time.Time `gorm:"not null;uniqueIndex:uk_ai_model_prices_effective,priority:2"`
	PeakHours           string    `gorm:"type:text;not null"`
	BaseInputNanos      int64     `gorm:"not null;default:0"`
	BaseOutputNanos     int64     `gorm:"not null;default:0"`
	BaseCacheReadNanos  int64     `gorm:"not null;default:0"`
	BaseCacheWriteNanos int64     `gorm:"not null;default:0"`
	CreatedAt           time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (AIModelPrice) TableName() string { return "ai_model_prices" }

// AIModelPriceRate 是一行扩展费率：按（组件、时段、上下文最小 token 档位）覆盖基础价。
type AIModelPriceRate struct {
	ID               uint   `gorm:"primaryKey"`
	PriceID          uint   `gorm:"not null;default:0;index;uniqueIndex:uk_ai_model_price_rates_combo,priority:1"`
	Component        string `gorm:"size:16;not null;uniqueIndex:uk_ai_model_price_rates_combo,priority:2"`
	Period           string `gorm:"size:16;not null;default:'';uniqueIndex:uk_ai_model_price_rates_combo,priority:3"`
	ContextMinTokens int64  `gorm:"not null;default:0;uniqueIndex:uk_ai_model_price_rates_combo,priority:4"`
	AmountNanos      int64  `gorm:"not null;default:0"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (AIModelPriceRate) TableName() string { return "ai_model_price_rates" }

// AIModelPriceCorrection 是一条价目纠错审计行（append-only，随价目/模型删除保留）。
type AIModelPriceCorrection struct {
	ID                   uint      `gorm:"primaryKey"`
	PriceID              uint      `gorm:"not null;default:0;index"`
	ProviderModelID      uint      `gorm:"not null;default:0"`
	BeforeJSON           string    `gorm:"type:text;not null"`
	AfterJSON            string    `gorm:"type:text;not null"`
	AffectedUsageCount   int64     `gorm:"not null;default:0"`
	SkippedUpstreamCount int64     `gorm:"not null;default:0"`
	CorrectedAt          time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (AIModelPriceCorrection) TableName() string { return "ai_model_price_corrections" }

var (
	// ErrPriceInUse 表示价目快照已被用量明细引用，不能删除。
	ErrPriceInUse = errors.New("price snapshot has billed usage")
)

// PriceSnapshot 是价目快照的读取视图：规则头 + 按（组件、时段、档位）排序的全量费率行。
type PriceSnapshot struct {
	Price AIModelPrice
	Rates []AIModelPriceRate
}

var validRateComponents = map[string]bool{"input": true, "output": true, "cache_read": true, "cache_write": true}
var validRatePeriods = map[string]bool{"": true, "peak": true, "offpeak": true}

// NewValidationError 构造参数校验错误，供其他包（如 billing 纠错服务）复用同一 400 语义。
func NewValidationError(format string, args ...any) error {
	return invalidInput(format, args...)
}

// ValidatePriceRates 校验收费率行：枚举、非负、组合不重复。
func ValidatePriceRates(rates []AIModelPriceRate) error {
	seen := make(map[string]bool, len(rates))
	for i := range rates {
		r := &rates[i]
		if !validRateComponents[r.Component] {
			return invalidInput("rates[%d].component is invalid", i)
		}
		if !validRatePeriods[r.Period] {
			return invalidInput("rates[%d].period is invalid", i)
		}
		if r.ContextMinTokens < 0 {
			return invalidInput("rates[%d].context_min_tokens must not be negative", i)
		}
		if r.AmountNanos < 0 {
			return invalidInput("rates[%d].amount_nanos must not be negative", i)
		}
		key := r.Component + "|" + r.Period + "|" + strconv.FormatInt(r.ContextMinTokens, 10)
		if seen[key] {
			return invalidInput("rates[%d] duplicates component/period/context_min_tokens", i)
		}
		seen[key] = true
	}
	return nil
}

// BillingCalendarDay 是计费日历的一天：未登记的日期按星期几推断，登记后以 is_workday 为准。
// Date 为业务时区日期标签（与 localDate / LocalToday 同口径），作为主键。
type BillingCalendarDay struct {
	Date      time.Time `gorm:"type:date;primaryKey"`
	IsWorkday bool      `gorm:"not null;default:true"` // 节假日 false，调休上班 true
	Note      string    `gorm:"size:128;not null;default:''"`
	UpdatedAt time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (BillingCalendarDay) TableName() string { return "billing_calendar" }

// CurrencyRate 是一条汇率快照：1 单位 FromCurrency = RateMicros/1e6 单位 ToCurrency。
type CurrencyRate struct {
	ID           uint      `gorm:"primaryKey"`
	FromCurrency string    `gorm:"size:3;not null;uniqueIndex:uk_currency_rates_effective,priority:1"`
	ToCurrency   string    `gorm:"size:3;not null;uniqueIndex:uk_currency_rates_effective,priority:2"`
	EffectiveAt  time.Time `gorm:"not null;uniqueIndex:uk_currency_rates_effective,priority:3"`
	RateMicros   int64     `gorm:"not null"`
	CreatedAt    time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
func (CurrencyRate) TableName() string { return "currency_rates" }

// calendarDate 把任意时刻归一为日历表的日期标签（业务时区当日 00:00 的 UTC 表示）。
// 只取日期部分，时刻被丢弃：日历是「按天」的数据。
func calendarDate(t time.Time) time.Time {
	return localDate(t)
}

// validatePriceBase 校验规则头的 4 个基础价非负。
func validatePriceBase(p *AIModelPrice) error {
	switch {
	case p.BaseInputNanos < 0:
		return invalidInput("base_input_nanos must not be negative")
	case p.BaseOutputNanos < 0:
		return invalidInput("base_output_nanos must not be negative")
	case p.BaseCacheReadNanos < 0:
		return invalidInput("base_cache_read_nanos must not be negative")
	case p.BaseCacheWriteNanos < 0:
		return invalidInput("base_cache_write_nanos must not be negative")
	}
	return nil
}

// sortPriceRates 按（组件、时段、上下文最小 token）排序费率行。
func sortPriceRates(rates []AIModelPriceRate) {
	sort.Slice(rates, func(i, j int) bool {
		if rates[i].Component != rates[j].Component {
			return rates[i].Component < rates[j].Component
		}
		if rates[i].Period != rates[j].Period {
			return rates[i].Period < rates[j].Period
		}
		return rates[i].ContextMinTokens < rates[j].ContextMinTokens
	})
}

// CreateProviderModelPrice 追加一份价目快照与扩展费率行（同一事务；同一模型同一 effective_at 唯一）。
func (s *Store) CreateProviderModelPrice(ctx context.Context, p *AIModelPrice, rates []AIModelPriceRate) error {
	if p == nil {
		return invalidInput("price must not be nil")
	}
	if err := validatePriceBase(p); err != nil {
		return err
	}
	if err := ValidatePriceRates(rates); err != nil {
		return err
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(p).Error; err != nil {
			return fmt.Errorf("create provider model price: %w", err)
		}
		if len(rates) == 0 {
			return nil
		}
		for i := range rates {
			// 清空主键：复用同一费率结构体切片追加新快照时避免主键冲突。
			rates[i].ID = 0
			rates[i].PriceID = p.ID
		}
		if err := tx.Create(&rates).Error; err != nil {
			return fmt.Errorf("create provider model price rates: %w", err)
		}
		return nil
	})
}

// ListProviderModelPriceSnapshots 列出某上游模型的全部价目快照（头 + 全量费率行），
// 按 effective_at 倒序（新快照在前）。没有快照时返回空切片。
func (s *Store) ListProviderModelPriceSnapshots(ctx context.Context, providerModelID uint) ([]PriceSnapshot, error) {
	var prices []AIModelPrice
	if err := s.db.WithContext(ctx).
		Where("provider_model_id = ?", providerModelID).
		Order("effective_at DESC").Find(&prices).Error; err != nil {
		return nil, fmt.Errorf("list provider model prices: %w", err)
	}
	snapshots := make([]PriceSnapshot, 0, len(prices))
	if len(prices) == 0 {
		return snapshots, nil
	}
	ids := make([]uint, 0, len(prices))
	for i := range prices {
		ids = append(ids, prices[i].ID)
	}
	var rates []AIModelPriceRate
	if err := s.db.WithContext(ctx).
		Where("price_id IN ?", ids).
		Order("component ASC, period ASC, context_min_tokens ASC").
		Find(&rates).Error; err != nil {
		return nil, fmt.Errorf("list provider model price rates: %w", err)
	}
	grouped := make(map[uint][]AIModelPriceRate, len(prices))
	for _, r := range rates {
		grouped[r.PriceID] = append(grouped[r.PriceID], r)
	}
	for i := range prices {
		snapRates := grouped[prices[i].ID]
		if snapRates == nil {
			snapRates = []AIModelPriceRate{}
		}
		snap := PriceSnapshot{Price: prices[i], Rates: snapRates}
		sortPriceRates(snap.Rates)
		snapshots = append(snapshots, snap)
	}
	return snapshots, nil
}

// GetProviderModelPriceSnapshot 按 ID 读取价目快照（头 + 全量费率行）。
func (s *Store) GetProviderModelPriceSnapshot(ctx context.Context, priceID uint) (PriceSnapshot, error) {
	price, err := s.GetProviderModelPrice(ctx, priceID)
	if err != nil {
		return PriceSnapshot{}, err
	}
	var rates []AIModelPriceRate
	if err := s.db.WithContext(ctx).
		Where("price_id = ?", priceID).
		Order("component ASC, period ASC, context_min_tokens ASC").
		Find(&rates).Error; err != nil {
		return PriceSnapshot{}, fmt.Errorf("get provider model price rates: %w", err)
	}
	if rates == nil {
		rates = []AIModelPriceRate{}
	}
	sortPriceRates(rates)
	return PriceSnapshot{Price: price, Rates: rates}, nil
}

// GetProviderModelPrice 按 ID 读取价目快照的规则头（不含费率行）。
func (s *Store) GetProviderModelPrice(ctx context.Context, priceID uint) (AIModelPrice, error) {
	var price AIModelPrice
	if err := s.db.WithContext(ctx).First(&price, priceID).Error; err != nil {
		return AIModelPrice{}, fmt.Errorf("get provider model price: %w", err)
	}
	return price, nil
}

// DeleteProviderModelPrice 删除未被任何用量引用的价目快照与费率行（同事务）。
//
// 已被 llm_usage_logs.price_id 引用的快照返回 ErrPriceInUse（只能纠错不能删除）；
// 删除不存在的行不算错误；ai_model_price_corrections 审计行保留不删。
func (s *Store) DeleteProviderModelPrice(ctx context.Context, id uint) error {
	// id==0 直接视为不存在（与删除不存在行相同：no-op）。
	if id == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var used int64
		if err := tx.Model(&LLMUsageLog{}).Where("price_id = ?", id).Count(&used).Error; err != nil {
			return fmt.Errorf("count price usage logs: %w", err)
		}
		if used > 0 {
			return ErrPriceInUse
		}
		if err := tx.Where("price_id = ?", id).Delete(&AIModelPriceRate{}).Error; err != nil {
			return fmt.Errorf("delete provider model price rates: %w", err)
		}
		if err := tx.Delete(&AIModelPrice{}, id).Error; err != nil {
			return fmt.Errorf("delete provider model price: %w", err)
		}
		return nil
	})
}

// ListBillingCalendarDays 列出 [from, to] 内的日历登记（含首含尾，按日期升序）。
func (s *Store) ListBillingCalendarDays(ctx context.Context, from, to time.Time) ([]BillingCalendarDay, error) {
	var days []BillingCalendarDay
	if err := s.db.WithContext(ctx).
		Where("date >= ? AND date <= ?", calendarDate(from), calendarDate(to)).
		Order("date ASC").Find(&days).Error; err != nil {
		return nil, fmt.Errorf("list billing calendar days: %w", err)
	}
	return days, nil
}

// UpsertBillingCalendarDays 批量登记日历（按日期覆盖写）。
//
// IsWorkday 有 default:true，Create 会跳过零值，放到 OnConflict 里显式赋值，
// 保证「改为节假日」不会被默认值悄悄改写回 true。
func (s *Store) UpsertBillingCalendarDays(ctx context.Context, days []BillingCalendarDay) error {
	if len(days) == 0 {
		return nil
	}
	rows := make([]map[string]any, 0, len(days))
	now := time.Now().UTC()
	for _, d := range days {
		if d.Date.IsZero() {
			// 零值时间会被 GORM 当作「未设置」而落 NULL，主键为 NULL 时每次插入都是新行。
			return fmt.Errorf("upsert billing calendar days: %w", invalidInput("calendar day date must not be zero"))
		}
		// 逐行用 map 写入：is_workday 有 default:true，走结构体时 GORM 会跳过 false 这个零值，
		// 于是「把某天改成节假日」会被列默认值悄悄改回 true。
		rows = append(rows, map[string]any{
			"date":       calendarDate(d.Date),
			"is_workday": d.IsWorkday,
			"note":       d.Note,
			"updated_at": now,
		})
	}
	err := s.db.WithContext(ctx).Model(&BillingCalendarDay{}).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "date"}},
		DoUpdates: clause.AssignmentColumns([]string{"is_workday", "note", "updated_at"}),
	}).Create(&rows).Error
	if err != nil {
		return fmt.Errorf("upsert billing calendar days: %w", err)
	}
	return nil
}

// DeleteBillingCalendarDay 删除某一天的登记（之后该日回落到按星期几推断）。
func (s *Store) DeleteBillingCalendarDay(ctx context.Context, date time.Time) error {
	if err := s.db.WithContext(ctx).Where("date = ?", calendarDate(date)).
		Delete(&BillingCalendarDay{}).Error; err != nil {
		return fmt.Errorf("delete billing calendar day: %w", err)
	}
	return nil
}

// CreateCurrencyRate 追加一条汇率快照（同一币种对同一 effective_at 唯一）。
func (s *Store) CreateCurrencyRate(ctx context.Context, r *CurrencyRate) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if err := s.db.WithContext(ctx).Create(r).Error; err != nil {
		return fmt.Errorf("create currency rate: %w", err)
	}
	return nil
}

// ListCurrencyRates 列出某币种对的全部汇率快照，按 effective_at 倒序（最新在前）。
func (s *Store) ListCurrencyRates(ctx context.Context, from, to string) ([]CurrencyRate, error) {
	var rates []CurrencyRate
	if err := s.db.WithContext(ctx).
		Where("from_currency = ? AND to_currency = ?", from, to).
		Order("effective_at DESC").Find(&rates).Error; err != nil {
		return nil, fmt.Errorf("list currency rates: %w", err)
	}
	return rates, nil
}

// DeleteCurrencyRate 按 ID 删除一条汇率快照（删除不存在的行不算错误）。
func (s *Store) DeleteCurrencyRate(ctx context.Context, id uint) error {
	if err := s.db.WithContext(ctx).Delete(&CurrencyRate{}, id).Error; err != nil {
		return fmt.Errorf("delete currency rate: %w", err)
	}
	return nil
}

// ---- 价目纠错事务方法 ----

// GetProviderModelPriceForUpdate 按 ID 读取价目快照规则头并加行锁（MySQL 用 SELECT ... FOR UPDATE；
// SQLite 依赖单写事务，不加锁子句）。查不到返回包装后的 gorm.ErrRecordNotFound。
func (s *Store) GetProviderModelPriceForUpdate(ctx context.Context, id uint) (AIModelPrice, error) {
	q := s.db.WithContext(ctx)
	if s.db.Dialector.Name() == "mysql" {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var price AIModelPrice
	if err := q.First(&price, id).Error; err != nil {
		return AIModelPrice{}, fmt.Errorf("get provider model price for update: %w", err)
	}
	return price, nil
}

// ListAIModelPriceRates 列出某价目快照的全部费率行（按组件、时段、档位升序）。
func (s *Store) ListAIModelPriceRates(ctx context.Context, priceID uint) ([]AIModelPriceRate, error) {
	var rates []AIModelPriceRate
	if err := s.db.WithContext(ctx).
		Where("price_id = ?", priceID).
		Order("component ASC, period ASC, context_min_tokens ASC").
		Find(&rates).Error; err != nil {
		return nil, fmt.Errorf("list ai model price rates: %w", err)
	}
	if rates == nil {
		rates = []AIModelPriceRate{}
	}
	return rates, nil
}

// UpdateAIModelPriceForCorrection 覆盖更新价目快照的 peak_hours 与 4 个基础价列（仅纠错路径使用）。
func (s *Store) UpdateAIModelPriceForCorrection(ctx context.Context, id uint, peakHours string, baseInput, baseOutput, baseCacheRead, baseCacheWrite int64) error {
	err := s.db.WithContext(ctx).Model(&AIModelPrice{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"peak_hours":             peakHours,
			"base_input_nanos":       baseInput,
			"base_output_nanos":      baseOutput,
			"base_cache_read_nanos":  baseCacheRead,
			"base_cache_write_nanos": baseCacheWrite,
		}).Error
	if err != nil {
		return fmt.Errorf("update ai model price for correction: %w", err)
	}
	return nil
}

// ReplaceAIModelPriceRates 删除某价目快照的全部旧费率行并批量插入新行；空 rates 仅删不插。
func (s *Store) ReplaceAIModelPriceRates(ctx context.Context, priceID uint, rates []AIModelPriceRate) error {
	db := s.db.WithContext(ctx)
	if err := db.Where("price_id = ?", priceID).Delete(&AIModelPriceRate{}).Error; err != nil {
		return fmt.Errorf("delete ai model price rates: %w", err)
	}
	if len(rates) == 0 {
		return nil
	}
	rows := make([]AIModelPriceRate, 0, len(rates))
	for _, r := range rates {
		rows = append(rows, AIModelPriceRate{
			PriceID:          priceID,
			Component:        r.Component,
			Period:           r.Period,
			ContextMinTokens: r.ContextMinTokens,
			AmountNanos:      r.AmountNanos,
		})
	}
	if err := db.Create(&rows).Error; err != nil {
		return fmt.Errorf("insert ai model price rates: %w", err)
	}
	return nil
}

// ListUsageLogsByPriceSource 按 ID 游标分批读取某价目快照下指定计价来源的用量明细（升序）。
func (s *Store) ListUsageLogsByPriceSource(ctx context.Context, priceID uint, source string, afterID uint, limit int) ([]LLMUsageLog, error) {
	q := s.db.WithContext(ctx).
		Where("price_id = ? AND pricing_source = ? AND id > ?", priceID, source, afterID).
		Order("id ASC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	var logs []LLMUsageLog
	if err := q.Find(&logs).Error; err != nil {
		return nil, fmt.Errorf("list usage logs by price source: %w", err)
	}
	return logs, nil
}

// CountUsageLogsByPriceSource 统计某价目快照下指定计价来源的用量明细条数。
func (s *Store) CountUsageLogsByPriceSource(ctx context.Context, priceID uint, source string) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&LLMUsageLog{}).
		Where("price_id = ? AND pricing_source = ?", priceID, source).
		Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count usage logs by price source: %w", err)
	}
	return n, nil
}

// CountUsageLogsByPriceIDs 按价目快照 ID 批量统计引用它的用量明细条数；
// 未被引用的 ID 不出现在返回 map 中（调用方按零值读取即可）。
func (s *Store) CountUsageLogsByPriceIDs(ctx context.Context, ids []uint) (map[uint]int64, error) {
	counts := make(map[uint]int64, len(ids))
	if len(ids) == 0 {
		return counts, nil
	}
	var rows []struct {
		PriceID    uint
		UsageCount int64
	}
	if err := s.db.WithContext(ctx).Model(&LLMUsageLog{}).
		Select("price_id, COUNT(*) AS usage_count").
		Where("price_id IN ?", ids).
		Group("price_id").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("count usage logs by price ids: %w", err)
	}
	for _, row := range rows {
		counts[row.PriceID] = row.UsageCount
	}
	return counts, nil
}

// CountUnexpectedPricingSource 统计某价目快照下非 computed/upstream 的异常计价来源条数。
func (s *Store) CountUnexpectedPricingSource(ctx context.Context, priceID uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&LLMUsageLog{}).
		Where("price_id = ? AND pricing_source NOT IN ?", priceID, []string{PricingSourceComputed, PricingSourceUpstream}).
		Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count unexpected pricing source: %w", err)
	}
	return n, nil
}

// UpdateUsageLogCosts 按 ID 与 price_id 守卫更新一条用量明细的金额与时段。
//
// MySQL 对「值未变化」的 UPDATE 返回 RowsAffected=0，不能直接当作未命中：
// RowsAffected=0 时再按 (id, price_id) 查一次存在性，不存在返回错误，存在则视为成功。
func (s *Store) UpdateUsageLogCosts(ctx context.Context, id, priceID uint, vendorNanos, platformNanos int64, pricingPeriod string) error {
	res := s.db.WithContext(ctx).Model(&LLMUsageLog{}).
		Where("id = ? AND price_id = ?", id, priceID).
		Updates(map[string]any{
			"cost_vendor_nanos":   vendorNanos,
			"cost_platform_nanos": platformNanos,
			"pricing_period":      pricingPeriod,
		})
	if res.Error != nil {
		return fmt.Errorf("update usage log costs: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		var count int64
		if err := s.db.WithContext(ctx).Model(&LLMUsageLog{}).
			Where("id = ? AND price_id = ?", id, priceID).
			Count(&count).Error; err != nil {
			return fmt.Errorf("update usage log costs: check usage log %d: %w", id, err)
		}
		if count == 0 {
			return fmt.Errorf("update usage log costs: usage log %d for price %d not found", id, priceID)
		}
	}
	return nil
}

// UsageLogCreatedRangeByPriceID 返回某价目快照下指定来源用量明细的最小/最大 created_at。
func (s *Store) UsageLogCreatedRangeByPriceID(ctx context.Context, priceID uint, source string) (minAt, maxAt time.Time, ok bool, err error) {
	var first []LLMUsageLog
	if err := s.db.WithContext(ctx).
		Select("id", "created_at").
		Where("price_id = ? AND pricing_source = ?", priceID, source).
		Order("created_at ASC").
		Limit(1).
		Find(&first).Error; err != nil {
		return time.Time{}, time.Time{}, false, fmt.Errorf("usage log created range min: %w", err)
	}
	if len(first) == 0 {
		return time.Time{}, time.Time{}, false, nil
	}
	var last []LLMUsageLog
	if err := s.db.WithContext(ctx).
		Select("id", "created_at").
		Where("price_id = ? AND pricing_source = ?", priceID, source).
		Order("created_at DESC").
		Limit(1).
		Find(&last).Error; err != nil {
		return time.Time{}, time.Time{}, false, fmt.Errorf("usage log created range max: %w", err)
	}
	minAt = first[0].CreatedAt
	maxAt = last[0].CreatedAt
	if maxAt.Before(minAt) {
		maxAt = minAt
	}
	return minAt, maxAt, true, nil
}

// InsertAIModelPriceCorrection 追加一条价目纠错审计行（append-only）。
func (s *Store) InsertAIModelPriceCorrection(ctx context.Context, rec *AIModelPriceCorrection) error {
	if rec == nil {
		return invalidInput("correction record must not be nil")
	}
	if rec.CorrectedAt.IsZero() {
		rec.CorrectedAt = time.Now().UTC()
	}
	if err := s.db.WithContext(ctx).Create(rec).Error; err != nil {
		return fmt.Errorf("insert ai model price correction: %w", err)
	}
	return nil
}
