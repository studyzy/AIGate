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

package proxy

// 本文件实现数据面每次上游尝试的埋点：
//   - Begin 在真正发起上游请求前登记 inflight 并返回结束句柄；
//   - 成功尝试记录延迟（流式记首次写出时的 TTFT，非流式记 Total）；
//   - 无论成功失败都在一次且仅一次 Finish 中释放 inflight 并记健康结果。
//
// 结果分类独立于 resilience.go 的 classifyUpstreamError：后者为 L1 重试把 429 视为
// retryable，而路由健康口径下 429 必须记 Neutral（限流不是上游健康问题）。

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/routemetrics"
)

// attemptMetrics 跟踪一次上游尝试的开始时间、首次写出时间与结束结果。
type attemptMetrics struct {
	metrics         routemetrics.Metrics
	providerModelID uint
	lease           routemetrics.Attempt
	start           time.Time
	streaming       bool
	firstWriteAt    time.Time
	done            sync.Once
}

// beginAttemptMetrics 在真正发起上游请求前登记一次尝试；未装配指标或没有目标时返回 nil。
func (h *Handler) beginAttemptMetrics(ctx context.Context, target *model.Resolved, streaming bool) *attemptMetrics {
	if h.routerMetrics == nil || target == nil {
		return nil
	}
	lease := h.routerMetrics.Begin(ctx, target.ProviderModelID)
	return &attemptMetrics{
		metrics:         h.routerMetrics,
		providerModelID: target.ProviderModelID,
		lease:           lease,
		start:           time.Now(),
		streaming:       streaming,
	}
}

// markFirstWrite 记录首次向下游写出的时间；只取第一次。
func (a *attemptMetrics) markFirstWrite() {
	if a != nil && a.firstWriteAt.IsZero() {
		a.firstWriteAt = time.Now()
	}
}

// finish 幂等：先记录成功延迟，再释放 inflight 并记录健康结果。
func (a *attemptMetrics) finish(outcome routemetrics.Outcome) {
	if a == nil || a.lease == nil {
		return
	}
	a.done.Do(func() {
		if outcome == routemetrics.OutcomeSuccess {
			bg := context.Background()
			if a.streaming {
				if !a.firstWriteAt.IsZero() {
					a.metrics.ObserveLatency(bg, a.providerModelID,
						routemetrics.LatencyTTFT, a.firstWriteAt.Sub(a.start))
				}
			} else {
				a.metrics.ObserveLatency(bg, a.providerModelID,
					routemetrics.LatencyTotal, time.Since(a.start))
			}
		}
		a.lease.Finish(outcome)
	})
}

// attemptHealthOutcome 把一次上游尝试归为路由健康口径的结果：
//   - Success：2xx 且响应完整读完（流式读到正常结束且无错误）；
//   - Failure：连接/传输错误、可重试 5xx（provider.IsRetryableStatus）、流式已开始后中断；
//   - Neutral：非可重试 4xx、429（限流不是上游健康问题）、客户端取消。
//
// 取消口径：只有客户端主动取消（context.Canceled）记 Neutral；网关内部超时
// （context.DeadlineExceeded，如 decision/background/请求截止时间）在 err 非空时记 Failure。
//
// status 与 err 可能同时携带状态码（*provider.UpstreamStatusError 的 StatusCode 优先）；
// complete 表示响应体是否完整读完，仅对 2xx 的成功判定有意义。
func attemptHealthOutcome(status int, err error, complete bool, ctx context.Context) routemetrics.Outcome {
	if err != nil {
		if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
			// 客户端取消不归咎上游健康度；DeadlineExceeded 视为传输失败。
			return routemetrics.OutcomeNeutral
		}
		var statusErr *provider.UpstreamStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode != 0 {
			status = statusErr.StatusCode
		}
		// 429 与其余非可重试 4xx 记 Neutral：它们说明请求或限流，不是上游不可用。
		if status == http.StatusTooManyRequests ||
			(status >= http.StatusBadRequest && status < http.StatusInternalServerError) {
			return routemetrics.OutcomeNeutral
		}
		return routemetrics.OutcomeFailure
	}
	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		if complete {
			return routemetrics.OutcomeSuccess
		}
		return routemetrics.OutcomeFailure
	}
	if status == http.StatusTooManyRequests {
		return routemetrics.OutcomeNeutral
	}
	if provider.IsRetryableStatus(status) {
		return routemetrics.OutcomeFailure
	}
	if status >= http.StatusBadRequest {
		return routemetrics.OutcomeNeutral
	}
	return routemetrics.OutcomeFailure
}

// observeFirstWrite 包装流式路径的 ResponseWriter：首次 Write 时记录 TTFT，
// 同时保留 http.Flusher 能力，保证既有 w.(http.Flusher) 路径仍然可用。
// 未启用指标时原样返回，避免给未装配指标的部署增加包装层。
func observeFirstWrite(w http.ResponseWriter, am *attemptMetrics) http.ResponseWriter {
	if am == nil {
		return w
	}
	return &firstWriteObserver{ResponseWriter: w, am: am}
}

// firstWriteObserver 是首次写出观测器。
type firstWriteObserver struct {
	http.ResponseWriter
	am *attemptMetrics
}

var (
	_ http.ResponseWriter                       = (*firstWriteObserver)(nil)
	_ http.Flusher                              = (*firstWriteObserver)(nil)
	_ interface{ Unwrap() http.ResponseWriter } = (*firstWriteObserver)(nil)
)

func (o *firstWriteObserver) Write(p []byte) (int, error) {
	o.am.markFirstWrite()
	return o.ResponseWriter.Write(p)
}

func (o *firstWriteObserver) Flush() {
	if f, ok := o.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (o *firstWriteObserver) Unwrap() http.ResponseWriter { return o.ResponseWriter }
