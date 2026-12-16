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

// 本文件以白盒方式钉住数据面尝试埋点的本地语义：attemptMetrics 生命周期与幂等、
// 流式 TTFT/inflight、结果分类 helper，以及 chat attempt 的真实 HTTP 行为。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/routemetrics"
)

// attemptFinishRecord 是一次 Finish 调用的观测记录。
type attemptFinishRecord struct {
	providerModelID uint
	outcome         routemetrics.Outcome
}

// attemptLatencyRecord 是一次 ObserveLatency 调用的观测记录。
type attemptLatencyRecord struct {
	providerModelID uint
	kind            routemetrics.LatencyKind
	duration        time.Duration
}

// recordingAttemptMetrics 是可观测的 routemetrics.Metrics 桩：记录每次 Begin/Finish/ObserveLatency。
// recordingAttemptLease 不自行去重 Finish——重复 Finish 必须由 attemptMetrics 的 sync.Once 拦住。
type recordingAttemptMetrics struct {
	mu        sync.Mutex
	begins    []uint
	finishes  []attemptFinishRecord
	latencies []attemptLatencyRecord
}

func (m *recordingAttemptMetrics) Snapshot(context.Context, []uint) map[uint]routemetrics.State {
	return nil
}

func (m *recordingAttemptMetrics) Begin(_ context.Context, providerModelID uint) routemetrics.Attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.begins = append(m.begins, providerModelID)
	return &recordingAttemptLease{metrics: m, providerModelID: providerModelID}
}

func (m *recordingAttemptMetrics) ObserveLatency(
	_ context.Context, providerModelID uint, kind routemetrics.LatencyKind, d time.Duration,
) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latencies = append(m.latencies, attemptLatencyRecord{
		providerModelID: providerModelID, kind: kind, duration: d,
	})
}

func (m *recordingAttemptMetrics) Close() error { return nil }

func (m *recordingAttemptMetrics) snapshot() (begins []uint, finishes []attemptFinishRecord, latencies []attemptLatencyRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]uint(nil), m.begins...),
		append([]attemptFinishRecord(nil), m.finishes...),
		append([]attemptLatencyRecord(nil), m.latencies...)
}

type recordingAttemptLease struct {
	metrics         *recordingAttemptMetrics
	providerModelID uint
}

func (l *recordingAttemptLease) Finish(outcome routemetrics.Outcome) {
	l.metrics.mu.Lock()
	defer l.metrics.mu.Unlock()
	l.metrics.finishes = append(l.metrics.finishes, attemptFinishRecord{
		providerModelID: l.providerModelID, outcome: outcome,
	})
}

// allowLoopbackUpstreams 放行回环 mock 上游（与 proxy_test 夹具同口径），用例结束还原。
func allowLoopbackUpstreams(t *testing.T) {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
}

// TestAttemptMetrics_NonStreamSuccessIsIdempotent：非流式成功 Begin 一次、Finish(Success) 一次、
// 只记一条 Total 延迟；重复 Finish（含换成其它结果）不产生第二次效果。
func TestAttemptMetrics_NonStreamSuccessIsIdempotent(t *testing.T) {
	rm := &recordingAttemptMetrics{}
	h := &Handler{routerMetrics: rm}
	target := &model.Resolved{ProviderModelID: 7}

	am := h.beginAttemptMetrics(context.Background(), target, false)
	if am == nil {
		t.Fatal("beginAttemptMetrics returned nil with routerMetrics configured")
	}
	am.finish(routemetrics.OutcomeSuccess)
	am.finish(routemetrics.OutcomeSuccess)
	am.finish(routemetrics.OutcomeFailure)

	begins, finishes, latencies := rm.snapshot()
	if len(begins) != 1 || begins[0] != 7 {
		t.Fatalf("begins = %v, want [7]", begins)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
		t.Fatalf("finishes = %+v, want exactly one Success", finishes)
	}
	if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
		t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
	}
	if latencies[0].providerModelID != 7 {
		t.Fatalf("latency providerModelID = %d, want 7", latencies[0].providerModelID)
	}
}

// TestAttemptMetrics_StreamSuccessRecordsTTFTAndReleasesInflight：流式成功在首次 Write 记录
// TTFT（只记 TTFT 不记 Total），Finish 后 inflight 释放；重复 Finish 不再追加样本。
func TestAttemptMetrics_StreamSuccessRecordsTTFTAndReleasesInflight(t *testing.T) {
	rm := routemetrics.NewMemory()
	h := &Handler{routerMetrics: rm}
	target := &model.Resolved{ProviderModelID: 9}

	am := h.beginAttemptMetrics(context.Background(), target, true)
	if am == nil {
		t.Fatal("beginAttemptMetrics returned nil with routerMetrics configured")
	}
	if got := rm.Snapshot(context.Background(), []uint{9})[9].Inflight; got != 1 {
		t.Fatalf("inflight after Begin = %d, want 1", got)
	}

	rec := httptest.NewRecorder()
	w := observeFirstWrite(rec, am)
	flusher, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("observeFirstWrite writer must still satisfy http.Flusher")
	}
	flusher.Flush()
	if !rec.Flushed {
		t.Fatal("Flush did not reach the underlying http.Flusher")
	}
	if _, err := w.Write([]byte("data: first\n")); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if am.firstWriteAt.IsZero() {
		t.Fatal("firstWriteAt is zero after first Write")
	}
	firstWrite := am.firstWriteAt
	time.Sleep(time.Millisecond)
	if _, err := w.Write([]byte("data: second\n")); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if !am.firstWriteAt.Equal(firstWrite) {
		t.Fatalf("firstWriteAt changed on second write: %v -> %v", firstWrite, am.firstWriteAt)
	}
	if got := rec.Body.String(); got != "data: first\ndata: second\n" {
		t.Fatalf("underlying body = %q, want both writes", got)
	}

	am.finish(routemetrics.OutcomeSuccess)
	st := rm.Snapshot(context.Background(), []uint{9})[9]
	if st.Inflight != 0 {
		t.Fatalf("inflight after Finish = %d, want 0", st.Inflight)
	}
	if len(st.TTFT) != 1 {
		t.Fatalf("TTFT samples = %v, want exactly one", st.TTFT)
	}
	if len(st.Total) != 0 {
		t.Fatalf("Total samples = %v, want none for a streaming attempt", st.Total)
	}

	am.finish(routemetrics.OutcomeSuccess)
	st = rm.Snapshot(context.Background(), []uint{9})[9]
	if len(st.TTFT) != 1 {
		t.Fatalf("TTFT samples after repeated Finish = %v, want still one", st.TTFT)
	}
}

// TestAttemptMetrics_StreamInterruptedAfterWriteIsFailure：流式写出后上游中断必须记 Failure 且不记延迟。
func TestAttemptMetrics_StreamInterruptedAfterWriteIsFailure(t *testing.T) {
	allowLoopbackUpstreams(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 声明远大于实际写出的 Content-Length，让读取端收到 unexpected EOF（模拟流中断）。
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	}))
	t.Cleanup(up.Close)

	rm := &recordingAttemptMetrics{}
	h := &Handler{routerMetrics: rm}
	target := &model.Resolved{
		ProviderModelID: 11,
		ModelType:       model.ModelTypeOpenAI,
		URL:             up.URL,
		ModelID:         "mock-a",
		APIKey:          "sk-test",
	}
	rec := httptest.NewRecorder()
	outcome, wrote := h.chatStreamAttempt(
		rec,
		context.Background(),
		&model.APIKey{},
		target,
		"mock-a",
		provider.GetProvider(model.ModelTypeOpenAI),
		[]byte(`{"model":"mock-a","messages":[{"role":"user","content":"hi"}]}`),
		nil,
		time.Now(),
	)
	if !wrote {
		t.Fatal("chatStreamAttempt wrote = false, want true (partial stream had already reached the client)")
	}
	if outcome.err == nil {
		t.Fatal("chatStreamAttempt err = nil, want the interrupted stream error")
	}

	begins, finishes, latencies := rm.snapshot()
	if len(begins) != 1 || begins[0] != 11 {
		t.Fatalf("begins = %v, want [11]", begins)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeFailure {
		t.Fatalf("finishes = %+v, want exactly one Failure", finishes)
	}
	if len(latencies) != 0 {
		t.Fatalf("latencies = %+v, want none for an interrupted stream", latencies)
	}
}

// TestAttemptMetrics_HealthOutcomeClassification：结果分类口径的完整矩阵。
func TestAttemptMetrics_HealthOutcomeClassification(t *testing.T) {
	upstreamBadRequest := &provider.UpstreamStatusError{StatusCode: http.StatusBadRequest}
	upstreamRateLimited := &provider.UpstreamStatusError{StatusCode: http.StatusTooManyRequests}
	upstreamServerError := &provider.UpstreamStatusError{StatusCode: http.StatusServiceUnavailable}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer deadlineCancel()

	cases := []struct {
		name     string
		status   int
		err      error
		complete bool
		ctx      context.Context
		want     routemetrics.Outcome
	}{
		{"2xx complete", http.StatusOK, nil, true, context.Background(), routemetrics.OutcomeSuccess},
		{"204 complete", http.StatusNoContent, nil, true, context.Background(), routemetrics.OutcomeSuccess},
		{"2xx incomplete", http.StatusOK, nil, false, context.Background(), routemetrics.OutcomeFailure},
		{"400 neutral", http.StatusBadRequest, nil, true, context.Background(), routemetrics.OutcomeNeutral},
		{"401 neutral", http.StatusUnauthorized, nil, true, context.Background(), routemetrics.OutcomeNeutral},
		{"429 neutral", http.StatusTooManyRequests, nil, true, context.Background(), routemetrics.OutcomeNeutral},
		{"400 status error neutral", 0, upstreamBadRequest, false, context.Background(), routemetrics.OutcomeNeutral},
		{"429 status error neutral", 0, upstreamRateLimited, false, context.Background(), routemetrics.OutcomeNeutral},
		{"503 status error failure", 0, upstreamServerError, false, context.Background(), routemetrics.OutcomeFailure},
		{"500 failure", http.StatusInternalServerError, nil, false, context.Background(), routemetrics.OutcomeFailure},
		{"529 failure", 529, nil, false, context.Background(), routemetrics.OutcomeFailure},
		{"transport error failure", 0, errors.New("dial failed"), false, context.Background(), routemetrics.OutcomeFailure},
		{"stream interrupted failure", http.StatusOK, io.ErrUnexpectedEOF, false, context.Background(), routemetrics.OutcomeFailure},
		{"client canceled neutral", http.StatusOK, context.Canceled, false, canceledCtx, routemetrics.OutcomeNeutral},
		{"gateway deadline failure", 0, context.DeadlineExceeded, false, deadlineCtx, routemetrics.OutcomeFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := attemptHealthOutcome(tc.status, tc.err, tc.complete, tc.ctx)
			if got != tc.want {
				t.Fatalf("attemptHealthOutcome(%d, %v, %v, ctx) = %v, want %v",
					tc.status, tc.err, tc.complete, got, tc.want)
			}
		})
	}
}

// TestAttemptMetrics_ChatAttemptOutcomes：真实 HTTP 下非流式 attempt 的分类与延迟记录。
func TestAttemptMetrics_ChatAttemptOutcomes(t *testing.T) {
	allowLoopbackUpstreams(t)
	cases := []struct {
		name        string
		status      int
		wantOutcome routemetrics.Outcome
		wantLatency bool
	}{
		{"success", http.StatusOK, routemetrics.OutcomeSuccess, true},
		{"bad request", http.StatusBadRequest, routemetrics.OutcomeNeutral, false},
		{"rate limited", http.StatusTooManyRequests, routemetrics.OutcomeNeutral, false},
		{"server error", http.StatusServiceUnavailable, routemetrics.OutcomeFailure, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"message":"mock"}}`)
			}))
			t.Cleanup(up.Close)

			rm := &recordingAttemptMetrics{}
			h := &Handler{routerMetrics: rm}
			target := &model.Resolved{
				ProviderModelID: 21,
				ModelType:       model.ModelTypeOpenAI,
				URL:             up.URL,
				ModelID:         "mock-a",
				APIKey:          "sk-test",
			}
			_, _, _ = h.chatAttempt(
				context.Background(),
				&model.APIKey{},
				target,
				provider.GetProvider(model.ModelTypeOpenAI),
				[]byte(`{"model":"mock-a","messages":[]}`),
				nil,
				time.Now(),
			)

			begins, finishes, latencies := rm.snapshot()
			if len(begins) != 1 || begins[0] != 21 {
				t.Fatalf("begins = %v, want [21]", begins)
			}
			if len(finishes) != 1 || finishes[0].outcome != tc.wantOutcome {
				t.Fatalf("finishes = %+v, want exactly one %v", finishes, tc.wantOutcome)
			}
			if tc.wantLatency {
				if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
					t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
				}
			} else if len(latencies) != 0 {
				t.Fatalf("latencies = %+v, want none", latencies)
			}
		})
	}
}

// TestAttemptMetrics_ChatConnectionFailure：连接失败记 Failure 且不记延迟。
func TestAttemptMetrics_ChatConnectionFailure(t *testing.T) {
	allowLoopbackUpstreams(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := up.URL
	up.Close()

	rm := &recordingAttemptMetrics{}
	h := &Handler{routerMetrics: rm}
	target := &model.Resolved{
		ProviderModelID: 22,
		ModelType:       model.ModelTypeOpenAI,
		URL:             url,
		ModelID:         "mock-a",
		APIKey:          "sk-test",
	}
	outcome, _, _ := h.chatAttempt(
		context.Background(),
		&model.APIKey{},
		target,
		provider.GetProvider(model.ModelTypeOpenAI),
		[]byte(`{"model":"mock-a","messages":[]}`),
		nil,
		time.Now(),
	)
	if outcome.err == nil {
		t.Fatal("chatAttempt outcome.err = nil, want a connection failure")
	}
	_, finishes, latencies := rm.snapshot()
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeFailure {
		t.Fatalf("finishes = %+v, want exactly one Failure", finishes)
	}
	if len(latencies) != 0 {
		t.Fatalf("latencies = %+v, want none", latencies)
	}
}

// TestAttemptMetrics_NeutralAndFailureCooldown：4xx/429 记 Neutral 不打开冷却；连续 5xx 才会打开。
func TestAttemptMetrics_NeutralAndFailureCooldown(t *testing.T) {
	allowLoopbackUpstreams(t)
	cases := []struct {
		name         string
		status       int
		wantCooldown bool
	}{
		{"400 never cools down", http.StatusBadRequest, false},
		{"429 never cools down", http.StatusTooManyRequests, false},
		{"503 failure opens cooldown", http.StatusServiceUnavailable, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"message":"mock"}}`)
			}))
			t.Cleanup(up.Close)

			rm := routemetrics.NewMemory()
			h := &Handler{routerMetrics: rm}
			target := &model.Resolved{
				ProviderModelID: 23,
				ModelType:       model.ModelTypeOpenAI,
				URL:             up.URL,
				ModelID:         "mock-a",
				APIKey:          "sk-test",
			}
			for i := 0; i < 3; i++ {
				_, _, _ = h.chatAttempt(
					context.Background(),
					&model.APIKey{},
					target,
					provider.GetProvider(model.ModelTypeOpenAI),
					[]byte(`{"model":"mock-a","messages":[]}`),
					nil,
					time.Now(),
				)
			}
			st := rm.Snapshot(context.Background(), []uint{23})[23]
			if st.Inflight != 0 {
				t.Fatalf("inflight after three attempts = %d, want 0", st.Inflight)
			}
			if st.Cooldown != tc.wantCooldown {
				t.Fatalf("cooldown after three status-%d attempts = %v, want %v", tc.status, st.Cooldown, tc.wantCooldown)
			}
		})
	}
}

// TestAttemptMetrics_NilMetricsAndTargetAreNoops：未装配指标或没有目标时 Begin 返回 nil 且调用安全。
func TestAttemptMetrics_NilMetricsAndTargetAreNoops(t *testing.T) {
	h := &Handler{}
	target := &model.Resolved{ProviderModelID: 1}

	am := h.beginAttemptMetrics(context.Background(), target, false)
	if am != nil {
		t.Fatalf("beginAttemptMetrics with nil routerMetrics = %v, want nil", am)
	}
	am.markFirstWrite()
	am.finish(routemetrics.OutcomeSuccess)

	if got := h.beginAttemptMetrics(context.Background(), nil, true); got != nil {
		t.Fatalf("beginAttemptMetrics with nil target = %v, want nil", got)
	}

	rec := httptest.NewRecorder()
	w := observeFirstWrite(rec, am)
	if _, err := w.Write([]byte("ok")); err != nil {
		t.Fatalf("Write through writer wrapping nil attemptMetrics: %v", err)
	}
	if got := rec.Body.String(); got != "ok" {
		t.Fatalf("body = %q, want %q", got, "ok")
	}
}
