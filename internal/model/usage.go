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

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 计价元数据枚举（llm_usage_logs.pricing_source / pricing_period）。
const (
	PricingSourceComputed = "computed"
	PricingSourceUpstream = "upstream"
	PricingPeriodPeak     = "peak"
	PricingPeriodOffpeak  = "offpeak"
)

// LLMUsageLog 请求级用量日志（append-only）。
type LLMUsageLog struct {
	ID       uint `gorm:"primaryKey"`
	APIKeyID uint `gorm:"not null;default:0;index"`
	UserID   uint `gorm:"not null;default:0;index"`
	GroupID  uint `gorm:"not null;default:0;index"`
	// ProviderModelID 是本次请求实际转发到的上游模型（价目与成本按它归属）。
	ProviderModelID uint `gorm:"not null;default:0"`
	// ServiceModelID 是本次请求命中的下游对外模型（0 表示未经过下游名，如护栏内部直连）。
	ServiceModelID         uint   `gorm:"not null;default:0"`
	Model                  string `gorm:"size:191;not null;default:''"`
	Provider               string `gorm:"size:64;not null;default:''"`
	PromptTokens           int    `gorm:"not null;default:0"`
	CompletionTokens       int    `gorm:"not null;default:0"`
	TotalTokens            int    `gorm:"not null;default:0"`
	PromptCacheReadTokens  int    `gorm:"not null;default:0"`
	PromptCacheWriteTokens int    `gorm:"not null;default:0"`
	StatusCode             int    `gorm:"not null;default:0"`
	Latency                int    `gorm:"not null;default:0"` // 毫秒
	// CostVendorNanos 模型币种金额（纳元）；币种不在此表冗余，报表关联 provider_models.currency。
	CostVendorNanos int64 `gorm:"not null;default:0"`
	// CostPlatformNanos 平台结算币种金额（纳元）；记账时刻按汇率定死，之后改汇率不影响历史行。
	CostPlatformNanos int64 `gorm:"not null;default:0"`
	// PriceID 是记账时选中的价目快照 ai_model_prices.id；0 表示未选中价目/计价失败。
	PriceID uint `gorm:"not null;default:0;index"`
	// PricingPeriod 是记账时实际使用的时段口径：'' / peak / offpeak。
	PricingPeriod string `gorm:"size:16;not null;default:''"`
	// PricingSource 是金额来源：computed（按价目自算）/ upstream（采信上游自报）/ ''（未计价）。
	PricingSource string `gorm:"size:16;not null;default:''"`
	// FXRateMicros 是记账时使用的模型币种→平台币种汇率；同币种记 SameCurrencyRate=1e6；缺汇率记 0。
	FXRateMicros int64 `gorm:"not null;default:0"`
	// CountTowardQuota 标记本次用量是否计入用户/密钥/全局配额。
	//   - true：普通请求（默认，与升级前一致）；
	//   - false：网关自身的内部开销（如 auto 路由的决策调用），成本照记、配额不算。
	// 必须持久化：配额的四类 token 规则与 cost 规则都直接扫本表（SumUsageCostNanosInWindow 等），
	// 仅靠内存标志无法把它们排除出配额统计。
	// 用指针承载，是为了能在插入时表达「显式 false」：GORM 对带 default 标记的布尔字段
	// 在取零值（false）时会改用列默认值（true），使「不计配额」的行被静默写成「计配额」。
	// 指针非 nil 即视为显式值，写入语义成立。读取时用 CountsTowardQuota() 取默认值 true。
	CountTowardQuota *bool     `gorm:"not null;default:true;column:count_toward_quota"`
	CreatedAt        time.Time `gorm:"not null;index"`
	// ReportedCost 是上游自报的本次请求成本（usage.cost），非持久化：
	// logUsage 用它把自报值带给 UsageWriter 计价，不落库。
	ReportedCost *float64 `gorm:"-"`
	// Currency 是本次请求计价所用币种，非持久化（明细表不冗余币种）：
	// 仅用于把模型币种带给日聚合的 Currency 列，日聚合按聚合键币种唯一。
	Currency string `gorm:"-"`
}

// CountsTowardQuota 报告该用量是否计入配额；未显式设置时按 true（与列默认值一致）。
func (e LLMUsageLog) CountsTowardQuota() bool {
	return e.CountTowardQuota == nil || *e.CountTowardQuota
}

// SetCountTowardQuota 显式设置是否计入配额（nil 不可见，用此方法避免调用方散落指针操作）。
func (e *LLMUsageLog) SetCountTowardQuota(v bool) {
	e.CountTowardQuota = &v
}

// DailyUsageSummary 按（日期，用户，密钥，上游模型，下游模型）聚合的日用量，
// 配额实时查询的数据源。
//
// 聚合键必须同时含 provider_model_id 与 service_model_id：同一上游经两个下游名
// 产生的用量是两笔不同的对外消费，合并会让按下游名的报表与配额互相污染。
type DailyUsageSummary struct {
	ID                     uint      `gorm:"primaryKey"`
	Date                   time.Time `gorm:"not null;uniqueIndex:uk_daily_usage"`
	UserID                 uint      `gorm:"not null;default:0;uniqueIndex:uk_daily_usage"`
	APIKeyID               uint      `gorm:"not null;default:0;uniqueIndex:uk_daily_usage"`
	ProviderModelID        uint      `gorm:"not null;default:0;uniqueIndex:uk_daily_usage"`
	ServiceModelID         uint      `gorm:"not null;default:0;uniqueIndex:uk_daily_usage"`
	GroupID                uint      `gorm:"not null;default:0;index"`
	PromptTokens           int64     `gorm:"not null;default:0"`
	CompletionTokens       int64     `gorm:"not null;default:0"`
	TotalTokens            int64     `gorm:"not null;default:0"`
	PromptCacheReadTokens  int64     `gorm:"not null;default:0"`
	PromptCacheWriteTokens int64     `gorm:"not null;default:0"`
	RequestCount           int64     `gorm:"not null;default:0"`
	CostVendorNanos        int64     `gorm:"not null;default:0"`
	CostPlatformNanos      int64     `gorm:"not null;default:0"`
	// Currency 模型计价币种；聚合键含 provider_model_id，同行币种唯一，存一份便于分组。
	Currency string `gorm:"size:3;not null;default:''"`
}

// InsertUsageLog 写入一条用量明细。
//
// count_toward_quota 是 bool 指针：nil 时沿用列默认值（true），非 nil 时写入显式值。
func (s *Store) InsertUsageLog(ctx context.Context, entry *LLMUsageLog) error {
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	if err := s.db.WithContext(ctx).Create(entry).Error; err != nil {
		return fmt.Errorf("insert usage log: %w", err)
	}
	return nil
}

// UpsertDailyUsage 按日聚合累计用量（total_tokens<=0 时跳过）。
func (s *Store) UpsertDailyUsage(ctx context.Context, entry *LLMUsageLog) error {
	if entry.TotalTokens <= 0 {
		return nil
	}
	// 聚合日期取明细 CreatedAt 的业务日，避免异步落库跨零点错日；零值（调用方未设置）回落当前时刻。
	date := entry.CreatedAt
	if date.IsZero() {
		date = time.Now()
	}
	row := DailyUsageSummary{
		Date:                   localDate(date),
		UserID:                 entry.UserID,
		APIKeyID:               entry.APIKeyID,
		ProviderModelID:        entry.ProviderModelID,
		ServiceModelID:         entry.ServiceModelID,
		GroupID:                entry.GroupID,
		PromptTokens:           int64(entry.PromptTokens),
		CompletionTokens:       int64(entry.CompletionTokens),
		TotalTokens:            int64(entry.TotalTokens),
		PromptCacheReadTokens:  int64(entry.PromptCacheReadTokens),
		PromptCacheWriteTokens: int64(entry.PromptCacheWriteTokens),
		RequestCount:           1,
		CostVendorNanos:        entry.CostVendorNanos,
		CostPlatformNanos:      entry.CostPlatformNanos,
		Currency:               entry.Currency,
	}
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "date"}, {Name: "user_id"}, {Name: "api_key_id"},
			{Name: "provider_model_id"}, {Name: "service_model_id"},
		},
		// currency 不在累加列里：聚合键已含 provider_model_id，同一行币种唯一，首写即定。
		DoUpdates: clause.Assignments(map[string]any{
			"prompt_tokens":             gorm.Expr("prompt_tokens + ?", entry.PromptTokens),
			"completion_tokens":         gorm.Expr("completion_tokens + ?", entry.CompletionTokens),
			"total_tokens":              gorm.Expr("total_tokens + ?", entry.TotalTokens),
			"prompt_cache_read_tokens":  gorm.Expr("prompt_cache_read_tokens + ?", entry.PromptCacheReadTokens),
			"prompt_cache_write_tokens": gorm.Expr("prompt_cache_write_tokens + ?", entry.PromptCacheWriteTokens),
			"request_count":             gorm.Expr("request_count + 1"),
			"cost_vendor_nanos":         gorm.Expr("cost_vendor_nanos + ?", entry.CostVendorNanos),
			"cost_platform_nanos":       gorm.Expr("cost_platform_nanos + ?", entry.CostPlatformNanos),
		}),
	}).Create(&row).Error
	if err != nil {
		return fmt.Errorf("upsert daily usage: %w", err)
	}
	return nil
}

// DailyUsageCostDelta 是日聚合表的一笔成本增量：按聚合键定位已存在的日聚合行并累加金额，
// 供价目纠错回溯重算使用；不插入新行（缺行视为数据不一致由上层回滚）。
type DailyUsageCostDelta struct {
	Date                       time.Time
	UserID, APIKeyID           uint
	ProviderModelID            uint
	ServiceModelID             uint
	VendorNanos, PlatformNanos int64
}

// ApplyDailyUsageCostDeltas 按聚合键排序后逐条增量更新 daily_usage_summaries 的成本列。
// 两个金额增量均为 0 的项跳过；任一非零增量未命中行返回错误，让调用方回滚整个事务。
func (s *Store) ApplyDailyUsageCostDeltas(ctx context.Context, deltas []DailyUsageCostDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	sorted := make([]DailyUsageCostDelta, len(deltas))
	copy(sorted, deltas)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := &sorted[i], &sorted[j]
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
	for _, d := range sorted {
		if d.VendorNanos == 0 && d.PlatformNanos == 0 {
			continue
		}
		res := s.db.WithContext(ctx).Model(&DailyUsageSummary{}).
			Where("date = ? AND user_id = ? AND api_key_id = ? AND provider_model_id = ? AND service_model_id = ?",
				d.Date, d.UserID, d.APIKeyID, d.ProviderModelID, d.ServiceModelID).
			Updates(map[string]any{
				"cost_vendor_nanos":   gorm.Expr("cost_vendor_nanos + ?", d.VendorNanos),
				"cost_platform_nanos": gorm.Expr("cost_platform_nanos + ?", d.PlatformNanos),
			})
		if res.Error != nil {
			return fmt.Errorf("apply daily usage cost delta: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("apply daily usage cost delta: daily summary not found for date=%s user=%d key=%d provider_model=%d service_model=%d",
				d.Date.Format("2006-01-02"), d.UserID, d.APIKeyID, d.ProviderModelID, d.ServiceModelID)
		}
	}
	return nil
}

// ---- 窗口用量查询（配额检查用） ----

// SumUserTokensInWindow 统计用户在 [from, to) 的 token 总量；groupID>0 时只统计该分组，0 为全部。
func (s *Store) SumUserTokensInWindow(
	ctx context.Context,
	userID, groupID uint,
	from time.Time,
	to *time.Time,
) (int64, error) {
	q := s.db.WithContext(ctx).Model(&LLMUsageLog{}).Where("user_id = ? AND created_at >= ?", userID, from)
	q = q.Where("count_toward_quota = ?", true)
	if to != nil {
		q = q.Where("created_at < ?", *to)
	}
	if groupID > 0 {
		q = q.Where("group_id = ?", groupID)
	}
	var total int64
	if err := q.Select("COALESCE(SUM(total_tokens), 0)").Scan(&total).Error; err != nil {
		return 0, fmt.Errorf("sum user tokens: %w", err)
	}
	return total, nil
}

// SumKeyTokensInWindow 统计指定密钥在 [from, to) 的 token 总量（密钥级配额检查用）。
func (s *Store) SumKeyTokensInWindow(ctx context.Context, apiKeyID uint, from time.Time, to *time.Time) (int64, error) {
	q := s.db.WithContext(ctx).Model(&LLMUsageLog{}).Where("api_key_id = ? AND created_at >= ?", apiKeyID, from)
	q = q.Where("count_toward_quota = ?", true)
	if to != nil {
		q = q.Where("created_at < ?", *to)
	}
	var total int64
	if err := q.Select("COALESCE(SUM(total_tokens), 0)").Scan(&total).Error; err != nil {
		return 0, fmt.Errorf("sum key tokens: %w", err)
	}
	return total, nil
}

// SumGroupTokensInWindow 统计分组在 [from, to) 的 token 总量。
func (s *Store) SumGroupTokensInWindow(
	ctx context.Context,
	groupID uint,
	from time.Time,
	to *time.Time,
) (int64, error) {
	q := s.db.WithContext(ctx).Model(&LLMUsageLog{}).Where("group_id = ? AND created_at >= ?", groupID, from)
	q = q.Where("count_toward_quota = ?", true)
	if to != nil {
		q = q.Where("created_at < ?", *to)
	}
	var total int64
	if err := q.Select("COALESCE(SUM(total_tokens), 0)").Scan(&total).Error; err != nil {
		return 0, fmt.Errorf("sum group tokens: %w", err)
	}
	return total, nil
}

// SumGlobalTokensInWindow 统计全站在 [from, to) 的 token 总量。
func (s *Store) SumGlobalTokensInWindow(ctx context.Context, from time.Time, to *time.Time) (int64, error) {
	q := s.db.WithContext(ctx).Model(&LLMUsageLog{}).Where("created_at >= ?", from)
	q = q.Where("count_toward_quota = ?", true)
	if to != nil {
		q = q.Where("created_at < ?", *to)
	}
	var total int64
	if err := q.Select("COALESCE(SUM(total_tokens), 0)").Scan(&total).Error; err != nil {
		return 0, fmt.Errorf("sum global tokens: %w", err)
	}
	return total, nil
}

// SumModelDailyTokens 返回上游模型在业务时区「今天」的 token 总量（走日聚合表）。
//
// 配额挂在**上游模型**上：日聚合键虽含 service_model_id，这里必须跨下游名求和，
// 否则同一上游经两个下游名就能各拿一份额度。
func (s *Store) SumModelDailyTokens(ctx context.Context, providerModelID uint) (int64, error) {
	var total int64
	err := s.db.WithContext(ctx).Model(&DailyUsageSummary{}).
		Where("provider_model_id = ? AND date = ?", providerModelID, LocalToday()).
		Select("COALESCE(SUM(total_tokens), 0)").Scan(&total).Error
	if err != nil {
		return 0, fmt.Errorf("sum model daily tokens: %w", err)
	}
	return total, nil
}

// SumUsageCostNanosInWindow 统计过滤条件命中的用量明细在 [from, to) 的平台结算币种金额（纳元）。
// 明细表的金额列即记账时刻定死的值，配额路径据此与 cost 限额比较。
//
// 只统计 count_toward_quota 的行：网关自身的内部开销（如 auto 路由的决策调用）照记账、
// 但不消耗用户配额（见 count_toward_quota 字段注释）。
func (s *Store) SumUsageCostNanosInWindow(ctx context.Context, f UsageFilter, from time.Time, to *time.Time) (int64, error) {
	q := s.applyUsageFilter(s.db.WithContext(ctx).Model(&LLMUsageLog{}), f, "created_at").
		Where("created_at >= ?", from).
		Where("count_toward_quota = ?", true)
	if to != nil {
		q = q.Where("created_at < ?", *to)
	}
	var total int64
	if err := q.Select("COALESCE(SUM(cost_platform_nanos), 0)").Scan(&total).Error; err != nil {
		return 0, fmt.Errorf("sum usage cost nanos: %w", err)
	}
	return total, nil
}

// ---- 用量查询（管理面 / 用户面） ----

// UsageFilter 用量查询过滤条件；日期为业务时区日期标签（含首含尾）。
type UsageFilter struct {
	StartDate *time.Time
	EndDate   *time.Time
	UserID    uint
	GroupID   uint
	APIKeyID  uint
	// ProviderModelID 按上游模型过滤；ServiceModelID 按下游对外模型过滤。
	ProviderModelID uint
	ServiceModelID  uint
}

// UsageSummaryRow 聚合行（按 groupBy 填充对应维度字段）。
type UsageSummaryRow struct {
	Date                   *time.Time `json:"date,omitempty"`
	UserID                 uint       `json:"user_id,omitempty"`
	APIKeyID               uint       `json:"api_key_id,omitempty"`
	ProviderModelID        uint       `json:"provider_model_id,omitempty"`
	ServiceModelID         uint       `json:"service_model_id,omitempty"`
	GroupID                uint       `json:"group_id,omitempty"`
	PromptTokens           int64      `json:"prompt_tokens"`
	CompletionTokens       int64      `json:"completion_tokens"`
	TotalTokens            int64      `json:"total_tokens"`
	PromptCacheReadTokens  int64      `json:"prompt_cache_read_tokens"`
	PromptCacheWriteTokens int64      `json:"prompt_cache_write_tokens"`
	RequestCount           int64      `json:"request_count"`
	// Currency 仅在 group_by=model 时唯一有意义；跨模型聚合时币种可能混合（见 MixedCurrency）。
	Currency string `json:"currency,omitempty"`
	// CostVendorNanos 模型币种金额（纳元）：仅 group_by=model 时有意义，
	// 其余维度币种可能混合、不可相加，恒为 0。
	CostVendorNanos int64 `json:"cost_vendor_nanos,string"`
	// CostPlatformNanos 平台结算币种金额（纳元）：记账时刻已统一到结算币种，任何维度都可相加。
	CostPlatformNanos int64 `json:"cost_platform_nanos,string"`
	// MixedCurrency 标识本聚合行跨越了多个计价币种（MAX(currency) <> MIN(currency)）。
	MixedCurrency bool `json:"mixed_currency,omitempty"`
}

const usageSumSelect = "COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens, " +
	"COALESCE(SUM(completion_tokens), 0) AS completion_tokens, " +
	"COALESCE(SUM(total_tokens), 0) AS total_tokens, " +
	"COALESCE(SUM(prompt_cache_read_tokens), 0) AS prompt_cache_read_tokens, " +
	"COALESCE(SUM(prompt_cache_write_tokens), 0) AS prompt_cache_write_tokens, " +
	"COALESCE(SUM(request_count), 0) AS request_count, " +
	"COALESCE(SUM(cost_vendor_nanos), 0) AS cost_vendor_nanos, " +
	"COALESCE(SUM(cost_platform_nanos), 0) AS cost_platform_nanos, " +
	"COALESCE(MAX(currency), '') AS currency, " +
	"CASE WHEN MAX(currency) <> MIN(currency) THEN 1 ELSE 0 END AS mixed_currency"

// QueryUsageSummary 按 groupBy（date | model | key | user）聚合日用量表；groupBy 非法时按 date。
//
// model 维度是「上游模型 + 下游模型」的一对：日聚合按这对键分行，
// 只取其中一半会把同一上游经不同下游名的用量错误合并。
func (s *Store) QueryUsageSummary(ctx context.Context, f UsageFilter, groupBy string) ([]UsageSummaryRow, error) {
	col := "date"
	switch groupBy {
	case "model":
		// 上下游两个 id 一起成为聚合列与排序键。
		col = "provider_model_id, service_model_id"
	case "key":
		col = "api_key_id"
	case "user":
		col = "user_id"
	case "group":
		col = "group_id"
	}
	q := s.applyUsageFilter(s.db.WithContext(ctx).Model(&DailyUsageSummary{}), f, "date")
	var rows []UsageSummaryRow
	err := q.Select(col + ", " + usageSumSelect).Group(col).Order(col + " ASC").Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("query usage summary: %w", err)
	}
	// 非 model 维度可能跨币种：模型币种金额不可相加，置 0 并由 mixed_currency 提示，
	// 只有结算币种金额（cost_platform_nanos）在这些维度上仍有意义。
	if groupBy != "model" {
		for i := range rows {
			rows[i].CostVendorNanos = 0
		}
	}
	return rows, nil
}

// ListUsageLogs 分页查询用量明细（按时间倒序）。
func (s *Store) ListUsageLogs(ctx context.Context, f UsageFilter, page, pageSize int) ([]LLMUsageLog, int64, error) {
	base := s.applyUsageFilter(s.db.WithContext(ctx).Model(&LLMUsageLog{}), f, "created_at")
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count usage logs: %w", err)
	}
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 50
	}
	var logs []LLMUsageLog
	err := base.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&logs).Error
	if err != nil {
		return nil, 0, fmt.Errorf("list usage logs: %w", err)
	}
	return logs, total, nil
}

// ExportUsageLogs 以 id 游标分批（正序）遍历符合条件的用量明细，每批回调一次；
// 用于导出流式写出，避免整表载入内存。batch <= 0 时使用默认批大小。
func (s *Store) ExportUsageLogs(ctx context.Context, f UsageFilter, batch int, fn func([]LLMUsageLog) error) error {
	if batch <= 0 {
		batch = 5000
	}
	var lastID uint
	for {
		var rows []LLMUsageLog
		q := s.applyUsageFilter(s.db.WithContext(ctx).Model(&LLMUsageLog{}), f, "created_at").
			Where("id > ?", lastID).Order("id ASC").Limit(batch)
		if err := q.Find(&rows).Error; err != nil {
			return fmt.Errorf("export usage logs: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		if err := fn(rows); err != nil {
			return err
		}
		lastID = rows[len(rows)-1].ID
		if len(rows) < batch {
			return nil
		}
	}
}

// applyUsageFilter 应用过滤条件；日期为业务时区日期标签，EndDate 含当日。
// dateCol 为表中参与日期过滤的列名（日聚合表为 date、日志表为 created_at）。
func (s *Store) applyUsageFilter(q *gorm.DB, f UsageFilter, dateCol string) *gorm.DB {
	if f.StartDate != nil {
		q = q.Where(dateCol+" >= ?", *f.StartDate)
	}
	if f.EndDate != nil {
		q = q.Where(dateCol+" < ?", f.EndDate.AddDate(0, 0, 1))
	}
	if f.UserID > 0 {
		q = q.Where("user_id = ?", f.UserID)
	}
	if f.GroupID > 0 {
		q = q.Where("group_id = ?", f.GroupID)
	}
	if f.APIKeyID > 0 {
		q = q.Where("api_key_id = ?", f.APIKeyID)
	}
	if f.ProviderModelID > 0 {
		q = q.Where("provider_model_id = ?", f.ProviderModelID)
	}
	if f.ServiceModelID > 0 {
		q = q.Where("service_model_id = ?", f.ServiceModelID)
	}
	return q
}

// ParseDateLabel 把 "2006-01-02" 解析为业务时区的日期标签（业务时区当日 00:00 的 UTC 表示）。
// 空串返回零值时间与错误；与 LocalToday 同口径，可直接用于 UsageFilter 的 StartDate / EndDate。
func ParseDateLabel(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("date must not be empty")
	}
	t, err := time.ParseInLocation("2006-01-02", s, businessLocation)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse date %q: %w", s, err)
	}
	return localDate(t), nil
}
