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

package admin

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"aigate/internal/billing"
	"aigate/internal/httpx"
	"aigate/internal/model"
)

// 管理面的计费数据：模型价目快照、计费日历、汇率与平台结算币种。
//
// 三张快照表都是「按 effective_at / 日期追加」的不可变集合，数据面把它们缓存在
// billing.StoreSource 里。缓存没有任何自动失效钩子，因此**每个写操作成功后必须调用
// 对应的 Invalidate* 方法**（见各 handler 内的 invalidate* 辅助），否则新价目/新汇率/
// 新日历要等到进程重启才对已运行的数据面可见——那段时间里所有请求都在按旧数据记账。
//
// validatePeakHours 在写入前把时段校验到「可评估或为空」：无法评估的时段会让数据面
// fail-closed 取高峰价，等于系统性多收钱，故在写入口直接拒绝；数据面的 fail-closed
// 规则保留为历史脏数据的兜底。

// dateLayout 是计费日历的日期格式（业务时区日期标签，与每日用量聚合同口径）。
const dateLayout = "2006-01-02"

// maxRateMicros 是汇率上限：1 单位 from 至多等于 1000 单位 to。
// 与 billing.ConvertNanos 的调用约定一致（超限会让折算结果溢出 int64，故在写入侧拒绝）。
const maxRateMicros int64 = 1_000_000_000

// ---------------------------------------------------------------------------
// 当前生效价目
// ---------------------------------------------------------------------------

// currentPrice 返回模型在 now 时刻生效的价目（取 effective_at 不晚于 now 的最新一条）。
// 无生效价目时返回 nil；读取失败时返回错误——模型响应宁可报错，也不静默漏掉价目。
func currentPrice(r *http.Request, store *model.Store, modelID uint) (*priceResponse, error) {
	snapshots, err := store.ListProviderModelPriceSnapshots(r.Context(), modelID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for i := range snapshots {
		if snapshots[i].Price.EffectiveAt.After(now) {
			continue
		}
		out := toPriceResponse(snapshots[i], 0)
		return &out, nil
	}
	return nil, nil
}

// ---------------------------------------------------------------------------
// 价目
// ---------------------------------------------------------------------------

// priceBase 是价目快照的 4 个基础单价（每百万 token 的纳元，JSON 十进制字符串）。
type priceBase struct {
	InputNanos      int64 `json:"input_nanos,string"`
	OutputNanos     int64 `json:"output_nanos,string"`
	CacheReadNanos  int64 `json:"cache_read_nanos,string"`
	CacheWriteNanos int64 `json:"cache_write_nanos,string"`
}

// priceBaseRequest 是写入口的基础价：指针区分「未传/显式 null」与合法值 0，四项必须全部给出。
type priceBaseRequest struct {
	InputNanos      *int64 `json:"input_nanos,string"`
	OutputNanos     *int64 `json:"output_nanos,string"`
	CacheReadNanos  *int64 `json:"cache_read_nanos,string"`
	CacheWriteNanos *int64 `json:"cache_write_nanos,string"`
}

// priceRateRequest 是写入口的扩展费率行：按（组件、时段、上下文最小 token 档位）覆盖基础价。
type priceRateRequest struct {
	Component        string `json:"component"`
	Period           string `json:"period"`
	ContextMinTokens int64  `json:"context_min_tokens"`
	AmountNanos      *int64 `json:"amount_nanos,string"`
}

// priceRateResponse 是对外的扩展费率行。
type priceRateResponse struct {
	ID               uint   `json:"id"`
	Component        string `json:"component"`
	Period           string `json:"period"`
	ContextMinTokens int64  `json:"context_min_tokens"`
	AmountNanos      int64  `json:"amount_nanos,string"`
}

// priceResponse 是价目快照的对外表示：规则头 + 基础价 + 排序后的扩展费率行。
type priceResponse struct {
	ID              uint   `json:"id"`
	ProviderModelID uint   `json:"provider_model_id"`
	Currency        string `json:"currency"`
	EffectiveAt     string `json:"effective_at"`
	// PeakHours 原样回显存储的 JSON 文本（便于直接核对厂商价目页），无时段时为 "{}"。
	PeakHours  string              `json:"peak_hours"`
	Base       priceBase           `json:"base"`
	Rates      []priceRateResponse `json:"rates"`
	UsageCount int64               `json:"usage_count"`
	CreatedAt  string              `json:"created_at"`
}

// priceCreateRequest 是追加价目快照的请求体；currency 缺省取模型当前币种，base 必填。
type priceCreateRequest struct {
	Currency    string             `json:"currency"`
	EffectiveAt string             `json:"effective_at"`
	PeakHours   string             `json:"peak_hours"`
	Base        *priceBaseRequest  `json:"base"`
	Rates       []priceRateRequest `json:"rates"`
}

// priceCorrectionRequest 是价目纠错请求体：仅 peak_hours、base 与 rates 可变。
// 三个可变字段用指针接收，省略或显式 null 都返回 400——纠错是整份替换，
// 静默按零值落库会把历史价目改写成零价。不可变字段用指针接收，仅为在显式传入时拒绝（400）而非静默忽略。
type priceCorrectionRequest struct {
	PeakHours *string             `json:"peak_hours"`
	Base      *priceBaseRequest   `json:"base"`
	Rates     *[]priceRateRequest `json:"rates"`

	Currency        *string `json:"currency"`
	EffectiveAt     *string `json:"effective_at"`
	ProviderModelID *uint   `json:"provider_model_id"`
}

// priceBaseFromRequest 把请求基础价转为响应/存储结构；缺失、显式 null 或任一项缺失均返回英文错误。
func priceBaseFromRequest(req *priceBaseRequest) (priceBase, string) {
	if req == nil {
		return priceBase{}, "base is required"
	}
	if req.InputNanos == nil || req.OutputNanos == nil || req.CacheReadNanos == nil || req.CacheWriteNanos == nil {
		return priceBase{}, "base.input_nanos, base.output_nanos, base.cache_read_nanos and base.cache_write_nanos are required"
	}
	b := priceBase{
		InputNanos:      *req.InputNanos,
		OutputNanos:     *req.OutputNanos,
		CacheReadNanos:  *req.CacheReadNanos,
		CacheWriteNanos: *req.CacheWriteNanos,
	}
	if msg := validatePriceBase(b); msg != "" {
		return priceBase{}, msg
	}
	return b, ""
}

// priceRatesFromRequest 把请求费率行转为存储层结构；amount_nanos 缺失或显式 null 返回英文错误。
func priceRatesFromRequest(req []priceRateRequest) ([]model.AIModelPriceRate, string) {
	out := make([]model.AIModelPriceRate, 0, len(req))
	for i, r := range req {
		if r.AmountNanos == nil {
			return nil, fmt.Sprintf("rates[%d].amount_nanos is required", i)
		}
		out = append(out, model.AIModelPriceRate{
			Component:        r.Component,
			Period:           r.Period,
			ContextMinTokens: r.ContextMinTokens,
			AmountNanos:      *r.AmountNanos,
		})
	}
	return out, ""
}

// billingRatesFromRequest 把请求费率行转为计费包结构；amount_nanos 缺失或显式 null 返回英文错误。
func billingRatesFromRequest(req []priceRateRequest) ([]billing.Rate, string) {
	out := make([]billing.Rate, 0, len(req))
	for i, r := range req {
		if r.AmountNanos == nil {
			return nil, fmt.Sprintf("rates[%d].amount_nanos is required", i)
		}
		out = append(out, billing.Rate{
			Component:        r.Component,
			Period:           r.Period,
			ContextMinTokens: r.ContextMinTokens,
			AmountNanos:      *r.AmountNanos,
		})
	}
	return out, ""
}

// validatePriceBase 校验基础价非负；合法时返回空串。
func validatePriceBase(b priceBase) string {
	if b.InputNanos < 0 || b.OutputNanos < 0 || b.CacheReadNanos < 0 || b.CacheWriteNanos < 0 {
		return "base prices must not be negative"
	}
	return ""
}

// handleListModelPrices 实现 `GET /admin/provider-models/{id}/prices`：列出全部价目快照（新快照在前）。
func handleListModelPrices(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		if _, err := store.GetProviderModel(r.Context(), id); err != nil {
			writeLookupError(w, err, "model")
			return
		}
		snapshots, err := store.ListProviderModelPriceSnapshots(r.Context(), id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		ids := make([]uint, 0, len(snapshots))
		for i := range snapshots {
			ids = append(ids, snapshots[i].Price.ID)
		}
		counts, err := store.CountUsageLogsByPriceIDs(r.Context(), ids)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out := make([]priceResponse, 0, len(snapshots))
		for i := range snapshots {
			out = append(out, toPriceResponse(snapshots[i], counts[snapshots[i].Price.ID]))
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"prices": out})
	}
}

// handleCreateModelPrice 实现 `POST /admin/provider-models/{id}/prices`：追加一份价目快照。
// 同一模型同一 effective_at 重复追加返回 409。
func handleCreateModelPrice(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		var req priceCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		m, err := store.GetProviderModel(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "model")
			return
		}
		p, rates, msg := parsePriceCreateRequest(req, m.Currency)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		p.ProviderModelID = id
		if err := store.CreateProviderModelPrice(r.Context(), p, rates); err != nil {
			if model.IsNotFound(err) {
				writeLookupError(w, err, "model")
				return
			}
			if model.IsValidationError(err) {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			if isDuplicateWriteError(err) {
				httpx.WriteError(w, http.StatusConflict,
					fmt.Sprintf("a price for model %d already exists at %s", id, p.EffectiveAt.UTC().Format(time.RFC3339)))
				return
			}
			writeInternalError(w, err)
			return
		}
		invalidateModel(src, id)
		httpx.WriteJSON(w, http.StatusCreated, toPriceResponse(model.PriceSnapshot{Price: *p, Rates: rates}, 0))
	}
}

// parsePriceCreateRequest 校验价目创建请求并构造规则头与费率行（ProviderModelID 由调用方填）。
func parsePriceCreateRequest(req priceCreateRequest, modelCurrency string) (*model.AIModelPrice, []model.AIModelPriceRate, string) {
	currency, ok := resolvePriceCurrency(req.Currency, modelCurrency)
	if !ok {
		return nil, nil, "currency must be a 3-letter ISO 4217 code (or set one on the model first)"
	}
	effectiveAt, err := time.Parse(time.RFC3339, strings.TrimSpace(req.EffectiveAt))
	if err != nil {
		return nil, nil, "effective_at must be an RFC3339 timestamp"
	}
	// 统一按 UTC 落库与回显：SQLite 以字符串存时间，带偏移的写法会让同一时刻绕过唯一索引。
	effectiveAt = effectiveAt.UTC()
	peakHours, msg := normalizePeakHours(req.PeakHours)
	if msg != "" {
		return nil, nil, msg
	}
	base, msg := priceBaseFromRequest(req.Base)
	if msg != "" {
		return nil, nil, msg
	}
	rates, msg := priceRatesFromRequest(req.Rates)
	if msg != "" {
		return nil, nil, msg
	}
	if err := model.ValidatePriceRates(rates); err != nil {
		return nil, nil, err.Error()
	}
	return &model.AIModelPrice{
		Currency:            currency,
		EffectiveAt:         effectiveAt,
		PeakHours:           peakHours,
		BaseInputNanos:      base.InputNanos,
		BaseOutputNanos:     base.OutputNanos,
		BaseCacheReadNanos:  base.CacheReadNanos,
		BaseCacheWriteNanos: base.CacheWriteNanos,
	}, rates, ""
}

// handleDeleteModelPrice 实现 `DELETE /admin/model-prices/{id}`。
// 被用量明细引用的快照不可删除（409），只能走纠错接口改写。
func handleDeleteModelPrice(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid price id")
			return
		}
		// 删除要按 (模型, 价目) 双键失效，先定位价目所属模型；不存在即为 404。
		owner, err := store.GetProviderModelPrice(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "price")
			return
		}
		if err := store.DeleteProviderModelPrice(r.Context(), id); err != nil {
			if errors.Is(err, model.ErrPriceInUse) {
				httpx.WriteError(w, http.StatusConflict,
					"price snapshot has billed usage; correct it instead of deleting")
				return
			}
			writeInternalError(w, err)
			return
		}
		invalidateModel(src, owner.ProviderModelID)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// handleCorrectModelPrice 实现 `POST /admin/model-prices/{id}/correct`：
// 就地改写一份价目快照并回溯重算引用它的历史自算用量。
func handleCorrectModelPrice(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid price id")
			return
		}
		var req priceCorrectionRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Currency != nil || req.EffectiveAt != nil || req.ProviderModelID != nil {
			httpx.WriteError(w, http.StatusBadRequest,
				"currency, effective_at and provider_model_id are immutable during correction")
			return
		}
		if req.PeakHours == nil || req.Base == nil || req.Rates == nil {
			httpx.WriteError(w, http.StatusBadRequest,
				"peak_hours, base and rates are required; correction replaces the full price")
			return
		}
		peakHours, msg := normalizePeakHours(*req.PeakHours)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		base, msg := priceBaseFromRequest(req.Base)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		ratesReq := *req.Rates
		rates, msg := priceRatesFromRequest(ratesReq)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		billingRates, msg := billingRatesFromRequest(ratesReq)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		if err := model.ValidatePriceRates(rates); err != nil {
			if model.IsValidationError(err) {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeInternalError(w, err)
			return
		}
		owner, err := store.GetProviderModelPrice(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "price")
			return
		}
		res, err := billing.CorrectPrice(r.Context(), store, id, billing.PriceCorrection{
			PeakHours: peakHours,
			Base: billing.BasePrice{
				Input:      base.InputNanos,
				Output:     base.OutputNanos,
				CacheRead:  base.CacheReadNanos,
				CacheWrite: base.CacheWriteNanos,
			},
			Rates: billingRates,
		})
		if err != nil {
			if model.IsValidationError(err) {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			if model.IsNotFound(err) {
				httpx.WriteError(w, http.StatusNotFound, "price not found")
				return
			}
			writeInternalError(w, err)
			return
		}
		invalidateModel(src, owner.ProviderModelID)
		resynced, err := billing.ResyncPriceUsage(r.Context(), store, id, res.PeakHoursChanged)
		if err != nil {
			slog.Warn("resync price usage after correction failed", "price_id", id, "error", err)
			resynced = 0
		}
		// 纠错已提交，提交后的读操作失败不能返回 500（否则客户端会认为纠错未生效）；
		// 快照读失败时用已知请求值兜底构造响应。
		var snap model.PriceSnapshot
		if loaded, loadErr := store.GetProviderModelPriceSnapshot(r.Context(), id); loadErr != nil {
			slog.Warn("load price snapshot after correction failed", "price_id", id, "error", loadErr)
			snap = fallbackCorrectionSnapshot(owner, id, peakHours, base, rates)
		} else {
			snap = loaded
		}
		var usageCount int64
		if counts, countErr := store.CountUsageLogsByPriceIDs(r.Context(), []uint{id}); countErr != nil {
			slog.Warn("count price usage after correction failed", "price_id", id, "error", countErr)
		} else {
			usageCount = counts[id]
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"price":                  toPriceResponse(snap, usageCount),
			"affected_usage_count":   res.AffectedUsageCount,
			"skipped_upstream_count": res.SkippedUpstreamCount,
			"resynced_usage_count":   resynced,
		})
	}
}

// fallbackCorrectionSnapshot 在纠错提交后快照回读失败时，用纠错前读到的不可变字段与
// 本次请求的可变字段拼出响应所需的快照（费率行无数据库 ID）。
func fallbackCorrectionSnapshot(owner model.AIModelPrice, id uint, peakHours string, base priceBase, rates []model.AIModelPriceRate) model.PriceSnapshot {
	price := owner
	price.ID = id
	price.PeakHours = peakHours
	price.BaseInputNanos = base.InputNanos
	price.BaseOutputNanos = base.OutputNanos
	price.BaseCacheReadNanos = base.CacheReadNanos
	price.BaseCacheWriteNanos = base.CacheWriteNanos
	return model.PriceSnapshot{Price: price, Rates: rates}
}

// toPriceResponse 将价目快照（规则头 + 费率行）与引用用量条数转为对外表示。
func toPriceResponse(snap model.PriceSnapshot, usageCount int64) priceResponse {
	p := snap.Price
	peakHours := strings.TrimSpace(p.PeakHours)
	if peakHours == "" {
		peakHours = "{}"
	}
	rates := make([]priceRateResponse, 0, len(snap.Rates))
	for i := range snap.Rates {
		rates = append(rates, priceRateResponse{
			ID:               snap.Rates[i].ID,
			Component:        snap.Rates[i].Component,
			Period:           snap.Rates[i].Period,
			ContextMinTokens: snap.Rates[i].ContextMinTokens,
			AmountNanos:      snap.Rates[i].AmountNanos,
		})
	}
	sort.Slice(rates, func(i, j int) bool {
		if rates[i].Component != rates[j].Component {
			return rates[i].Component < rates[j].Component
		}
		if rates[i].Period != rates[j].Period {
			return rates[i].Period < rates[j].Period
		}
		return rates[i].ContextMinTokens < rates[j].ContextMinTokens
	})
	return priceResponse{
		ID:              p.ID,
		ProviderModelID: p.ProviderModelID,
		Currency:        p.Currency,
		EffectiveAt:     p.EffectiveAt.UTC().Format(time.RFC3339),
		PeakHours:       peakHours,
		Base: priceBase{
			InputNanos:      p.BaseInputNanos,
			OutputNanos:     p.BaseOutputNanos,
			CacheReadNanos:  p.BaseCacheReadNanos,
			CacheWriteNanos: p.BaseCacheWriteNanos,
		},
		Rates:      rates,
		UsageCount: usageCount,
		CreatedAt:  p.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// resolvePriceCurrency 归一化价目币种：缺省取模型当前币种。
//
// 两处都不合法时返回错误——价目的币种是快照，落空串等于这份价目永远不参与金额记账，
// 那是静默漏记，必须在写入口拒绝。
func resolvePriceCurrency(requested, modelCurrency string) (string, bool) {
	raw := requested
	if strings.TrimSpace(raw) == "" {
		raw = modelCurrency
	}
	cur, ok := normalizeCurrency(raw)
	if !ok || cur == "" {
		return "", false
	}
	return cur, true
}

// normalizeCurrency 把币种归一为大写三位字母；不合法时返回 false。
// 空串归一为 ""（调用方按语义决定是否合法）。
func normalizeCurrency(raw string) (string, bool) {
	cur := strings.ToUpper(strings.TrimSpace(raw))
	if cur == "" {
		return "", true
	}
	// 恰好三位 ASCII 大写字母（不用正则：避免为一行判断引入一个包级正则）。
	if len(cur) != 3 {
		return "", false
	}
	for i := 0; i < len(cur); i++ {
		if cur[i] < 'A' || cur[i] > 'Z' {
			return "", false
		}
	}
	return cur, true
}

// normalizePeakHours 校验并规范化 peak_hours，返回可落库的 JSON 文本与错误消息。
// 校验口径统一收在 billing.NormalizePeakHours，管理面不重复实现一套。
func normalizePeakHours(raw string) (string, string) {
	normalized, err := billing.NormalizePeakHours(raw)
	if err != nil {
		return "", err.Error()
	}
	return normalized, ""
}

// ---------------------------------------------------------------------------
// 计费日历
// ---------------------------------------------------------------------------

// calendarDayResponse 是日历一天的对外表示。
type calendarDayResponse struct {
	Date      string `json:"date"`
	IsWorkday bool   `json:"is_workday"`
	Note      string `json:"note"`
}

// calendarDayRequest 是日历登记的一天；is_workday 用指针区分「未传」与「false」。
type calendarDayRequest struct {
	Date      string `json:"date"`
	IsWorkday *bool  `json:"is_workday"`
	Note      string `json:"note"`
}

// calendarUpsertRequest 是 `PUT /admin/billing-calendar` 的请求体（批量覆盖写）。
type calendarUpsertRequest struct {
	Days []calendarDayRequest `json:"days"`
}

// handleListBillingCalendar 实现 `GET /admin/billing-calendar?year=2026[&month=10]`：
// 未给 year 时取业务时区的当年；给了 month（1..12）时只返回该月。
func handleListBillingCalendar(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().In(model.BusinessLocation())
		year, month := now.Year(), 0
		if raw := strings.TrimSpace(r.URL.Query().Get("year")); raw != "" {
			v, err := parseQueryInt(raw)
			if err != nil || v < 1 || v > 9999 {
				httpx.WriteError(w, http.StatusBadRequest, "year must be a 4-digit year")
				return
			}
			year = v
		}
		if raw := strings.TrimSpace(r.URL.Query().Get("month")); raw != "" {
			v, err := parseQueryInt(raw)
			if err != nil || v < 1 || v > 12 {
				httpx.WriteError(w, http.StatusBadRequest, "month must be between 1 and 12")
				return
			}
			month = v
		}
		from := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(year, time.December, 31, 0, 0, 0, 0, time.UTC)
		if month != 0 {
			from = time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
			to = from.AddDate(0, 1, -1)
		}
		rows, err := store.ListBillingCalendarDays(r.Context(), from, to)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		days := make([]calendarDayResponse, 0, len(rows))
		for i := range rows {
			days = append(days, calendarDayResponse{
				Date:      rows[i].Date.Format(dateLayout),
				IsWorkday: rows[i].IsWorkday,
				Note:      rows[i].Note,
			})
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"year": year, "days": days})
	}
}

// handleUpsertBillingCalendar 实现 `PUT /admin/billing-calendar`：按日期批量覆盖写。
func handleUpsertBillingCalendar(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req calendarUpsertRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(req.Days) == 0 {
			httpx.WriteError(w, http.StatusBadRequest, "days must not be empty")
			return
		}
		days := make([]model.BillingCalendarDay, 0, len(req.Days))
		seen := make(map[string]struct{}, len(req.Days))
		for i, d := range req.Days {
			date, ok := parseDateLabel(d.Date)
			if !ok {
				httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf("days[%d].date must be YYYY-MM-DD", i))
				return
			}
			// is_workday 必须显式给出：省略后按 false 落库会把工作日悄悄变成节假日。
			if d.IsWorkday == nil {
				httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf("days[%d].is_workday is required", i))
				return
			}
			label := date.Format(dateLayout)
			if _, dup := seen[label]; dup {
				httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf("days[%d].date duplicates %s", i, label))
				return
			}
			seen[label] = struct{}{}
			days = append(days, model.BillingCalendarDay{Date: date, IsWorkday: *d.IsWorkday, Note: d.Note})
		}
		if err := store.UpsertBillingCalendarDays(r.Context(), days); err != nil {
			writeMutationError(w, err)
			return
		}
		invalidateCalendar(src)
		out := make([]calendarDayResponse, 0, len(days))
		for _, d := range days {
			out = append(out, calendarDayResponse{
				Date:      d.Date.Format(dateLayout),
				IsWorkday: d.IsWorkday,
				Note:      d.Note,
			})
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"days": out})
	}
}

// handleDeleteBillingCalendarDay 实现 `DELETE /admin/billing-calendar/{date}`（{date} 为 YYYY-MM-DD）。
func handleDeleteBillingCalendarDay(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		date, ok := parseDateLabel(r.PathValue("date"))
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
			return
		}
		if err := store.DeleteBillingCalendarDay(r.Context(), date); err != nil {
			writeInternalError(w, err)
			return
		}
		invalidateCalendar(src)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// parseDateLabel 解析 YYYY-MM-DD 为业务时区的日期标签（当日 00:00 的 UTC 表示）。
func parseDateLabel(raw string) (time.Time, bool) {
	d, err := time.Parse(dateLayout, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	return d, true
}

// ---------------------------------------------------------------------------
// 汇率
// ---------------------------------------------------------------------------

// rateResponse 是汇率快照的对外表示：1 单位 from = rate_micros/1e6 单位 to。
type rateResponse struct {
	ID           uint   `json:"id"`
	FromCurrency string `json:"from_currency"`
	ToCurrency   string `json:"to_currency"`
	EffectiveAt  string `json:"effective_at"`
	RateMicros   int64  `json:"rate_micros"`
	CreatedAt    string `json:"created_at"`
}

// rateCreateRequest 是追加汇率快照的请求体。
type rateCreateRequest struct {
	FromCurrency string `json:"from_currency"`
	ToCurrency   string `json:"to_currency"`
	EffectiveAt  string `json:"effective_at"`
	RateMicros   int64  `json:"rate_micros"`
}

// handleListCurrencyRates 实现 `GET /admin/currency-rates?from=&to=`（币种对必填）。
func handleListCurrencyRates(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		from, ok := normalizeCurrency(r.URL.Query().Get("from"))
		if !ok || from == "" {
			httpx.WriteError(w, http.StatusBadRequest, "from must be a 3-letter ISO 4217 code")
			return
		}
		to, ok := normalizeCurrency(r.URL.Query().Get("to"))
		if !ok || to == "" {
			httpx.WriteError(w, http.StatusBadRequest, "to must be a 3-letter ISO 4217 code")
			return
		}
		rows, err := store.ListCurrencyRates(r.Context(), from, to)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out := make([]rateResponse, 0, len(rows))
		for i := range rows {
			out = append(out, toRateResponse(&rows[i]))
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"from_currency": from,
			"to_currency":   to,
			"rates":         out,
		})
	}
}

// handleCreateCurrencyRate 实现 `POST /admin/currency-rates`：追加一条汇率快照。
// 同一币种对同一 effective_at 重复追加返回 409。
func handleCreateCurrencyRate(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req rateCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		from, ok := normalizeCurrency(req.FromCurrency)
		if !ok || from == "" {
			httpx.WriteError(w, http.StatusBadRequest, "from_currency must be a 3-letter ISO 4217 code")
			return
		}
		to, ok := normalizeCurrency(req.ToCurrency)
		if !ok || to == "" {
			httpx.WriteError(w, http.StatusBadRequest, "to_currency must be a 3-letter ISO 4217 code")
			return
		}
		// 同币种折算恒为 1，不落行（记账时直接按恒等汇率处理）。
		if from == to {
			httpx.WriteError(w, http.StatusBadRequest, "from_currency and to_currency must differ")
			return
		}
		effectiveAt, err := time.Parse(time.RFC3339, strings.TrimSpace(req.EffectiveAt))
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "effective_at must be an RFC3339 timestamp")
			return
		}
		// 汇率上限：1 单位 from 至多等于 1000 单位 to（billing.ConvertNanos 的调用约定）。
		if req.RateMicros <= 0 || req.RateMicros > maxRateMicros {
			httpx.WriteError(w, http.StatusBadRequest,
				fmt.Sprintf("rate_micros must be between 1 and %d", maxRateMicros))
			return
		}
		rate := &model.CurrencyRate{
			FromCurrency: from,
			ToCurrency:   to,
			EffectiveAt:  effectiveAt,
			RateMicros:   req.RateMicros,
		}
		if err := store.CreateCurrencyRate(r.Context(), rate); err != nil {
			if isDuplicateWriteError(err) {
				httpx.WriteError(w, http.StatusConflict,
					fmt.Sprintf("a rate for %s/%s already exists at %s",
						from, to, effectiveAt.UTC().Format(time.RFC3339)))
				return
			}
			writeInternalError(w, err)
			return
		}
		invalidateRates(src)
		httpx.WriteJSON(w, http.StatusCreated, toRateResponse(rate))
	}
}

// handleDeleteCurrencyRate 实现 `DELETE /admin/currency-rates/{id}`。
func handleDeleteCurrencyRate(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid rate id")
			return
		}
		if err := store.DeleteCurrencyRate(r.Context(), id); err != nil {
			writeInternalError(w, err)
			return
		}
		invalidateRates(src)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// toRateResponse 将汇率实体转为对外表示。
func toRateResponse(c *model.CurrencyRate) rateResponse {
	return rateResponse{
		ID:           c.ID,
		FromCurrency: c.FromCurrency,
		ToCurrency:   c.ToCurrency,
		EffectiveAt:  c.EffectiveAt.UTC().Format(time.RFC3339),
		RateMicros:   c.RateMicros,
		CreatedAt:    c.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// ---------------------------------------------------------------------------
// 缓存失效
// ---------------------------------------------------------------------------

// invalidateModel 清掉某模型的计价配置与价目缓存。
func invalidateModel(src *billing.StoreSource, modelID uint) {
	if src != nil {
		src.InvalidateModel(modelID)
	}
}

// invalidateCalendar 清掉日历缓存。
func invalidateCalendar(src *billing.StoreSource) {
	if src != nil {
		src.InvalidateCalendar()
	}
}

// invalidateRates 清掉全部汇率缓存。
func invalidateRates(src *billing.StoreSource) {
	if src != nil {
		src.InvalidateRates()
	}
}

// invalidatePlatformCurrency 清掉平台结算币种缓存。
func invalidatePlatformCurrency(src *billing.StoreSource) {
	if src != nil {
		src.InvalidatePlatformCurrency()
	}
}

// isDuplicateWriteError 判定唯一键冲突（映射为 409）。
// 判定逻辑统一收在 model.IsDuplicated：管理面不 import gorm（见 register.go 的包注释），
// 驱动错误到哨兵的翻译也属于数据访问层的职责。
func isDuplicateWriteError(err error) bool {
	return model.IsDuplicated(err)
}

// parseQueryInt 解析查询参数里的十进制整数（非法或为空返回错误）。
func parseQueryInt(raw string) (int, error) {
	return strconv.Atoi(strings.TrimSpace(raw))
}
