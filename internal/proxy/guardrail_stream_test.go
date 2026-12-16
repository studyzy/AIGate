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

// 本文件是流式 observe / buffer 的白盒用例（设计 §5.4、§5.6、§可观测性与事件）。
// 白盒是因为要断言「真实 writer 在 Commit 之前收到 0 字节」、6 个头的回滚、
// 8 MiB 超限降级、以及引擎裁决与事件发射时机；这些经 HTTP 往返看不到。

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"aigate/internal/guardrail"
	"aigate/internal/httpx"
	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 夹具：日志捕获与流式 sink
// ---------------------------------------------------------------------------

// streamLogCapture 捕获 slog 记录，供「只告警一次」「ERROR 降级」断言。
type streamLogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *streamLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *streamLogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *streamLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *streamLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *streamLogCapture) count(msg string, level slog.Level, key string, want any) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.records {
		if r.Message != msg || r.Level != level {
			continue
		}
		found := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == key && a.Value.Equal(slog.AnyValue(want)) {
				found = true
				return false
			}
			return true
		})
		if found {
			n++
		}
	}
	return n
}

func installStreamLogCapture(t *testing.T) *streamLogCapture {
	t.Helper()
	old := slog.Default()
	c := &streamLogCapture{}
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(old) })
	return c
}

// streamMeta 是流式 chat 请求的 Meta。
func streamMeta(id string) guardrail.Meta {
	return guardrail.Meta{RequestID: id, Route: chatRoute, Stream: true, Model: "mock-a"}
}

// newBufferSinkForTest 把 sink 切成 buffer 模式（白盒测显式指定写出模式，
// 避免为每个用例都装配 decision_model / llm_judge 的模拟上游）。
func newBufferSinkForTest(rec http.ResponseWriter, eng *guardrail.Engine, meta guardrail.Meta) *guardrailSink {
	s := newGuardrailSink(rec, eng, meta)
	s.setStreamMode(guardrail.StreamModeBuffer)
	return s
}

const chatHelloFrame = `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"

func writeStreamFrames(t *testing.T, s *guardrailSink, frames ...string) {
	t.Helper()
	s.WriteHeader(http.StatusOK)
	for _, f := range frames {
		if _, err := s.Write([]byte(f)); err != nil {
			t.Fatalf("sink write: %v", err)
		}
	}
}

func setSSERollbackHeaders(s *guardrailSink) {
	for _, key := range sseRollbackHeaders {
		s.Header().Set(key, "sse-value")
	}
}

func assertRollbackHeaders(t *testing.T, rec *sinkRecorder) {
	t.Helper()
	for _, key := range sseRollbackHeaders {
		if key == "Content-Type" {
			continue // 错误体会写回 application/json
		}
		if got := rec.Header().Get(key); got != "" {
			t.Errorf("buffer 阻断后响应头 %s = %q, want 已回滚", key, got)
		}
	}
}

// ---------------------------------------------------------------------------
// buffer：首字节前完成判定
// ---------------------------------------------------------------------------

// TestBufferBlocksBeforeFirstByte：buffer + post_call block → 真实 writer 收到 400，
// 没有任何 SSE 字节；6 个流式头全部回滚；结论头写 block（E/G）。
func TestBufferBlocksBeforeFirstByte(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name: "buffer-block", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"block"}]}`, BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newBufferSinkForTest(rec, eng, streamMeta("req-buffer-block"))
	setSSERollbackHeaders(sink)
	writeStreamFrames(t, sink, chatHelloFrame, "data: [DONE]\n\n")

	if rec.writes != 0 || rec.code != 0 || rec.body.Len() != 0 {
		t.Fatalf("缓冲期真实 writer 应收到 0 字节: writes=%d code=%d body=%q",
			rec.writes, rec.code, rec.body.String())
	}
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.status())
	}
	if strings.Contains(rec.body.String(), "data:") || strings.Contains(rec.body.String(), "hello") {
		t.Fatalf("阻断响应不得含任何 SSE 字节: %q", rec.body.String())
	}
	var eb guardrailErrorBody
	if err := json.Unmarshal(rec.body.Bytes(), &eb); err != nil {
		t.Fatalf("错误体不是 JSON: %v (body=%q)", err, rec.body.String())
	}
	if eb.Error.Type != guardrailViolationType {
		t.Fatalf("error.type = %q, want %q", eb.Error.Type, guardrailViolationType)
	}
	assertRollbackHeaders(t, rec)
	if got := rec.Header().Get(guardrailOutcomeHeader); got != string(guardrail.ActionBlock) {
		t.Fatalf("buffer 模式 outcome 头 = %q, want block（E）", got)
	}
}

// TestBufferFailClosedReturns503BeforeFirstByte：buffer 走 After（dropRewrite 只属于
// Observe），护栏失败 + fail_closed 的 503 仍能赶在首字节前写出（硬约束 C）。
func TestBufferFailClosedReturns503BeforeFirstByte(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateFailingGuardrailForTest(t, store, "buffer-failing", `["post_call"]`)
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newBufferSinkForTest(rec, eng, streamMeta("req-buffer-503"))
	setSSERollbackHeaders(sink)
	writeStreamFrames(t, sink, chatHelloFrame)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusServiceUnavailable {
		t.Fatalf("状态码 = %d, want 503（buffer 走 After 才拿得到）", rec.status())
	}
	if strings.Contains(rec.body.String(), "data:") {
		t.Fatalf("503 前不得泄露 SSE 字节: %q", rec.body.String())
	}
	assertRollbackHeaders(t, rec)
	if got := rec.Header().Get(guardrailOutcomeHeader); got != string(guardrail.ActionError) {
		t.Fatalf("outcome 头 = %q, want error", got)
	}
}

// TestBufferDegradesOnOverflow：超 8 MiB → 降级 observe + ERROR 日志，仍然放行
// 且不写 Outcome；accumulator 也真的截断。
func TestBufferDegradesOnOverflow(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name: "overflow-block", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"block"}]}`, BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)
	logs := installStreamLogCapture(t)

	rec := newSinkRecorder()
	sink := newBufferSinkForTest(rec, eng, streamMeta("req-overflow"))
	writeStreamFrames(t, sink, chatHelloFrame)
	chunk := []byte(strings.Repeat("x", 64<<10))
	for i := 0; i < guardrail.GuardrailStreamBufferMaxBytes/len(chunk)+2; i++ {
		if _, err := sink.Write(chunk); err != nil {
			t.Fatalf("sink write: %v", err)
		}
	}
	if sink.mode != guardrail.StreamModeObserve || sink.streamBuffer || sink.buffer || !sink.overflow {
		t.Fatalf("超限后应降级 observe: mode=%q streamBuffer=%v buffer=%v overflow=%v",
			sink.mode, sink.streamBuffer, sink.buffer, sink.overflow)
	}
	if sink.acc == nil || !sink.acc.Overflow() || sink.acc.Bytes() != guardrail.GuardrailStreamBufferMaxBytes {
		t.Fatalf("累加器必须真的截断: acc=%+v", sink.acc)
	}
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusOK {
		t.Fatalf("降级后应放行: status=%d body=%q", rec.status(), rec.body.String())
	}
	if !strings.Contains(rec.body.String(), "hello") {
		t.Fatalf("降级后原始 chunks 必须到达客户端: %q", rec.body.String())
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("降级 observe 后不得写 outcome 头, got %q", got)
	}
	if n := logs.count("guardrail stream buffer overflow, degraded to observe", slog.LevelError,
		"request_id", "req-overflow"); n != 1 {
		t.Fatalf("降级 ERROR 日志条数 = %d, want 1", n)
	}
}

// TestBufferDropsContentOnUpstreamFailure：上游中途失败 → 缓冲内容全丢，
// 按内层 committed 语义写错误响应；Commit 不再跑 After。
func TestBufferDropsContentOnUpstreamFailure(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name: "abort-block", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"block"}]}`, BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newBufferSinkForTest(rec, eng, streamMeta("req-abort"))
	setSSERollbackHeaders(sink)
	writeStreamFrames(t, sink, chatHelloFrame)
	sink.Abort(errStreamNotSupported)
	httpx.WriteError(sink, http.StatusBadGateway, msgUpstreamConnect)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusBadGateway {
		t.Fatalf("状态码 = %d, want 502（内层既有语义）", rec.status())
	}
	if strings.Contains(rec.body.String(), "hello") || strings.Contains(rec.body.String(), "data:") {
		t.Fatalf("缓冲内容必须全丢: %q", rec.body.String())
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("Abort 后不得写 outcome 头, got %q", got)
	}
}

// TestBufferDropsMaskRewrite：流式固定 block_only——即使 buffer 的 After 聚合出
// mask（例如混绑了一条会改写的护栏），改写也不得生效，且不写 mask 结论头（硬约束 F）。
func TestBufferDropsMaskRewrite(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name: "buffer-mask", Hooks: `["post_call"]`,
		Config: `{"mask_tag":"[MASKED]","words":[{"value":"hello","action":"mask"}]}`, BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)
	logs := installStreamLogCapture(t)

	rec := newSinkRecorder()
	sink := newBufferSinkForTest(rec, eng, streamMeta("req-buffer-mask"))
	writeStreamFrames(t, sink, chatHelloFrame)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusOK || rec.body.String() != chatHelloFrame {
		t.Fatalf("改写必须丢弃、原文本照常流出: status=%d body=%q", rec.status(), rec.body.String())
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("mask 不是流式结论, 不得写 outcome 头, got %q", got)
	}
	if n := logs.count("guardrail mask rewrite dropped in streaming block_only mode", slog.LevelWarn,
		"dropped_rewrite", true); n != 1 {
		t.Fatalf("丢弃改写的 Warn 条数 = %d, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// observe：只记录、不改内容、不写 Outcome
// ---------------------------------------------------------------------------

// TestObserveDropsMaskRewriteWithOneWarn：observe + 护栏返回 mask → 内容原样流出，
// 只 Warn 一次，且 guardrail_runs.detail 里有 dropped_rewrite: true（§可观测性与事件）。
func TestObserveDropsMaskRewriteWithOneWarn(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name: "observe-mask", Hooks: `["post_call"]`,
		Config: `{"mask_tag":"[MASKED]","words":[{"value":"hello","action":"mask"}]}`, BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)
	logs := installStreamLogCapture(t)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, streamMeta("req-observe-mask"))
	writeStreamFrames(t, sink, chatHelloFrame, "data: [DONE]\n\n")
	if !sink.headerSent {
		t.Fatal("observe 下 WriteHeader 必须立即下发")
	}
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := rec.body.String(); got != chatHelloFrame+"data: [DONE]\n\n" {
		t.Fatalf("流式改写必须丢弃，原文本照常流出: %q", got)
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("observe 不得写 outcome 头（判据是入口是否 buffer）, got %q", got)
	}
	if n := logs.count("guardrail mask rewrite dropped in streaming observe mode", slog.LevelWarn,
		"dropped_rewrite", true); n != 1 {
		t.Fatalf("丢弃改写的 Warn 条数 = %d, want 1", n)
	}
	// 运行记录 detail 里必须能断言「改写被丢弃」。
	if err := eng.Stop(context.Background()); err != nil {
		t.Fatalf("stop engine: %v", err)
	}
	runs, _, err := store.ListGuardrailRuns(context.Background(), model.GuardrailRunQuery{RequestID: "req-observe-mask"})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	found := false
	for _, run := range runs {
		var detail map[string]any
		if err := json.Unmarshal([]byte(run.Detail), &detail); err != nil {
			t.Fatalf("detail 不是 JSON: %v", err)
		}
		if detail["dropped_rewrite"] == true {
			found = true
		}
	}
	if !found {
		t.Fatalf("runs.detail 缺少 dropped_rewrite: true: %+v", runs)
	}
}

// TestObserveNeverWritesOutcomeHeader：observe 下即使裁决是 block（引擎降级为 flag），
// 也不写 Outcome 头——判据是 stream_mode/入口，不是 Observe 返回的 Decision（硬约束 B）。
func TestObserveNeverWritesOutcomeHeader(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name: "observe-block", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"block"}]}`, BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, streamMeta("req-observe-block"))
	if sink.mode != guardrail.StreamModeObserve || sink.acc == nil {
		t.Fatalf("默认模式应为 observe 且带累加器: mode=%q acc=%v", sink.mode, sink.acc)
	}
	writeStreamFrames(t, sink, chatHelloFrame)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusOK || !strings.Contains(rec.body.String(), "hello") {
		t.Fatalf("observe 下 block 只记录不改内容: status=%d body=%q", rec.status(), rec.body.String())
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("observe 不得写 outcome 头, got %q", got)
	}
}

// TestStreamModeOffHasZeroSinkCoverage：off 是三值里唯一零覆盖的语义——
// 不累积、不扫描、不写 Outcome；预检由引擎的 pre_call 阶段照常执行（硬约束 A）。
func TestStreamModeOffHasZeroSinkCoverage(t *testing.T) {
	store := newGuardrailTestStore(t)
	row := &model.Guardrail{
		Name: "off-g", Kind: "keyword", Enabled: true, EventHooks: `["pre_call","post_call"]`,
		Action: "block", FailureMode: "fail_closed", StreamMode: "off", TimeoutMS: 5000,
		Config: `{"words":[{"value":"hello","action":"block"}]}`,
	}
	if err := store.CreateGuardrail(context.Background(), row); err != nil {
		t.Fatalf("create guardrail: %v", err)
	}
	if err := store.ReplaceGuardrailBindings(context.Background(), row.ID, []model.GuardrailBinding{{
		Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true,
	}}); err != nil {
		t.Fatalf("bind guardrail: %v", err)
	}
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, streamMeta("req-off"))
	if sink.mode != guardrail.StreamModeOff || sink.acc != nil {
		t.Fatalf("off 模式不得累积 SSE: mode=%q acc=%v", sink.mode, sink.acc)
	}
	writeStreamFrames(t, sink, chatHelloFrame)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusOK || !bytes.Contains(rec.body.Bytes(), []byte("hello")) {
		t.Fatalf("off 下响应原样放行: status=%d body=%q", rec.status(), rec.body.String())
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("off 不得写 outcome 头, got %q", got)
	}
}

// TestNewSinkPicksBufferFromKindWhitelist：buffer 的判据是类型白名单（effectiveStreamMode），
// 不是 SupportsMask()；keyword+buffer 降级 observe，llm_judge+buffer 才是 buffer，
// Responses 入口只支持 observe（硬约束 F）。
func TestNewSinkPicksBufferFromKindWhitelist(t *testing.T) {
	store := newGuardrailTestStore(t)
	create := func(name, kind string) {
		t.Helper()
		row := &model.Guardrail{
			Name: name, Kind: kind, Enabled: true, EventHooks: `["post_call"]`,
			Action: "block", FailureMode: "fail_closed", StreamMode: "buffer", TimeoutMS: 5000,
			Config: `{}`,
		}
		if err := store.CreateGuardrail(context.Background(), row); err != nil {
			t.Fatalf("create guardrail: %v", err)
		}
		if err := store.ReplaceGuardrailBindings(context.Background(), row.ID, []model.GuardrailBinding{{
			Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true,
		}}); err != nil {
			t.Fatalf("bind guardrail: %v", err)
		}
	}
	create("buf-keyword", "keyword")
	eng := StartGuardrailEngineForTest(t, store)
	meta := streamMeta("req-mode")
	if got := newGuardrailSink(newSinkRecorder(), eng, meta).mode; got != guardrail.StreamModeObserve {
		t.Fatalf("keyword+buffer 应降级 observe, got %q", got)
	}
	create("buf-judge", "llm_judge")
	ReloadGuardrailEngineForTest(t, eng)
	chatSink := newGuardrailSink(newSinkRecorder(), eng, meta)
	if got := chatSink.mode; got != guardrail.StreamModeBuffer || !chatSink.streamBuffer || chatSink.acc == nil {
		t.Fatalf("llm_judge+buffer 应为 buffer: mode=%q streamBuffer=%v acc=%v",
			got, chatSink.streamBuffer, chatSink.acc)
	}
	responsesMeta := meta
	responsesMeta.Route = "responses"
	if got := newGuardrailSink(newSinkRecorder(), eng, responsesMeta).mode; got != guardrail.StreamModeObserve {
		t.Fatalf("Responses 入口只支持 observe, got %q", got)
	}
}

// TestRunChatPreCallWritesOutcomeOnlyForBuffer：入口层 writeOutcome 的判据是
// 「是否 buffer」，不是 !isStreaming（硬约束 E）；observe 的流式预检不写结论头。
func TestRunChatPreCallWritesOutcomeOnlyForBuffer(t *testing.T) {
	setup := func(t *testing.T, kind string) *Handler {
		t.Helper()
		store := newGuardrailTestStore(t)
		row := &model.Guardrail{
			Name: "mode-g", Kind: kind, Enabled: true, EventHooks: `["post_call"]`,
			Action: "block", FailureMode: "fail_closed", StreamMode: "buffer", TimeoutMS: 5000,
			Config: `{}`,
		}
		if err := store.CreateGuardrail(context.Background(), row); err != nil {
			t.Fatalf("create guardrail: %v", err)
		}
		if err := store.ReplaceGuardrailBindings(context.Background(), row.ID, []model.GuardrailBinding{{
			Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true,
		}}); err != nil {
			t.Fatalf("bind guardrail: %v", err)
		}
		eng := StartGuardrailEngineForTest(t, store)
		h := NewHandler(store, nil, http.StatusTooManyRequests)
		h.SetGuardrailEngine(eng)
		return h
	}
	call := func(t *testing.T, h *Handler) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		body := map[string]any{"stream": true, "messages": []any{}}
		res, ok := h.runChatPreCall(w, r, &model.APIKey{ID: 1},
			&model.Resolved{ModelID: "mock-a", ProviderModelID: 1}, body, []byte(`{}`), true)
		if !ok || res.meta.RequestID == "" {
			t.Fatalf("runChatPreCall 应继续转发, ok=%v meta=%+v", ok, res.meta)
		}
		return w.Header().Get(guardrailOutcomeHeader)
	}

	t.Run("buffer", func(t *testing.T) {
		if got := call(t, setup(t, "llm_judge")); got != string(guardrail.ActionAllow) {
			t.Fatalf("buffer 入口的 Outcome = %q, want allow（结论在首字节前确定）", got)
		}
	})
	t.Run("observe", func(t *testing.T) {
		if got := call(t, setup(t, "keyword")); got != "" {
			t.Fatalf("keyword+buffer 降级 observe 后不得写 Outcome, got %q", got)
		}
	})
}
