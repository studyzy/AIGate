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

// 本文件是 guardrailSink 的白盒用例（设计 §响应侧接入点 的三条不变式）。
//
// 为什么白盒：sink 的全部语义都是「对真实 writer 的可见性」——何时下发头部、
// 何时丢弃缓冲、哪些响应头被回滚——只有直接持有 sink 与一个记录型 writer
// 才能精确断言；黑盒经 HTTP 往返看不到「第 0 字节」。sink 本身也只在本包可见。
//
// 本文件同时导出两个测试辅助（go 的 _test.go 文件里的大写符号对同包与被测包的
// 外部测试包都可见），供 guardrail_test.go（package proxy_test）复用同一套
// 引擎装配与失败注入，避免两处各写一份夹具。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/keyword" // 注册 keyword 类型（数据面集成用例共用）
	"aigate/internal/httpx"
	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 记录型 writer 与引擎夹具
// ---------------------------------------------------------------------------

// sinkRecorder 记录真实 writer 收到的状态码、头与字节（Flush 只计数）。
type sinkRecorder struct {
	header  http.Header
	code    int
	body    bytes.Buffer
	writes  int
	flushes int
}

func newSinkRecorder() *sinkRecorder { return &sinkRecorder{header: http.Header{}} }

func (r *sinkRecorder) Header() http.Header { return r.header }

func (r *sinkRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}

func (r *sinkRecorder) Write(p []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	r.writes++
	return r.body.Write(p)
}

func (r *sinkRecorder) Flush() { r.flushes++ }

// status 返回 writer 收到的状态码（未写头时为 200，与 net/http 语义一致）。
func (r *sinkRecorder) status() int {
	if r.code == 0 {
		return http.StatusOK
	}
	return r.code
}

// newGuardrailTestStore 创建一个已建表的隔离 store（sink/集成用例共用）。
func newGuardrailTestStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "guardrail-sink.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// KeywordGuardrailSpec 描述一条测试用 keyword 护栏。
type KeywordGuardrailSpec struct {
	Name string
	// Hooks 是 event_hooks JSON，如 `["post_call"]`。
	Hooks string
	// Config 是 keyword 配置 JSON。
	Config string
	// BindSite 为真时绑定到站点级。
	BindSite bool
}

// CreateKeywordGuardrailForTest 入库一条 keyword 护栏（可绑定站点），返回护栏 ID。
//
// FailureMode 必须显式写 fail_closed：Task 4 的引擎把空串判为无效配置，
// 命中它的请求会拿到 503 而不是预期的 block/mask（见 task-10 的硬约束）。
func CreateKeywordGuardrailForTest(t *testing.T, store *model.Store, spec KeywordGuardrailSpec) uint {
	t.Helper()
	row := &model.Guardrail{
		Name:        spec.Name,
		Kind:        "keyword",
		Enabled:     true,
		EventHooks:  spec.Hooks,
		Action:      "block",
		FailureMode: "fail_closed",
		StreamMode:  "observe",
		TimeoutMS:   5000,
		Config:      spec.Config,
	}
	if err := store.CreateGuardrail(context.Background(), row); err != nil {
		t.Fatalf("create guardrail %q: %v", spec.Name, err)
	}
	if spec.BindSite {
		if err := store.ReplaceGuardrailBindings(context.Background(), row.ID, []model.GuardrailBinding{{
			Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true,
		}}); err != nil {
			t.Fatalf("bind guardrail %q: %v", spec.Name, err)
		}
	}
	return row.ID
}

// StartGuardrailEngineForTest 装配并启动引擎（含运行记录写入器），用例结束自动 Stop 排空。
func StartGuardrailEngineForTest(t *testing.T, store *model.Store) *guardrail.Engine {
	t.Helper()
	eng := guardrail.NewEngine(store)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("start guardrail engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })
	return eng
}

// failingKindName 是测试用「运行期必失败」护栏的注册名。
//
// 它模拟 llm_judge / http 这类远程护栏的可失败路径：Evaluate 返回 error（不是命中、
// 也不是契约违约），引擎据此按该护栏的 failure_mode 裁决——fail_closed 时聚合出
// ActionError。这条路径是「pre_call 把 ActionError 当 allow 放行」缺陷唯一能真实
// 触发的方式，因此需要一个真正会失败的 Kind。
const failingKindName = "proxy_test_failing"

// FailingKindName 是测试护栏的注册名（供外部测试包断言 guardrail_kind 使用）。
const FailingKindName = failingKindName

// failingKind 的 Evaluate 恒返回错误；Validate 接受任意合法 JSON。
type failingKind struct{}

func (failingKind) Name() string { return failingKindName }

func (failingKind) Validate(cfg json.RawMessage) error {
	if len(cfg) == 0 {
		return errors.New("config is empty")
	}
	return nil
}

func (failingKind) SupportsMask() bool { return false }

func (failingKind) Evaluate(context.Context, *guardrail.EvalInput, json.RawMessage) (*guardrail.Verdict, error) {
	return nil, errors.New("simulated remote guardrail failure")
}

// registerFailingKindOnce 保证测试 Kind 在本测试进程内只注册一次。
var registerFailingKindOnce sync.Once

// CreateFailingGuardrailForTest 入库一条「运行期必失败」的护栏并绑定站点，返回护栏 ID。
//
// FailureMode 显式写 fail_closed：fail_open 的语义是「护栏跑不动就放行」，
// 与本用例要钉住的 fail_closed 阻断是相反结论，必须区分开。
func CreateFailingGuardrailForTest(t *testing.T, store *model.Store, name, hooks string) uint {
	t.Helper()
	registerFailingKindOnce.Do(func() {
		guardrail.Register(failingKindName, func(*guardrail.Deps) guardrail.Kind { return failingKind{} })
	})
	row := &model.Guardrail{
		Name:        name,
		Kind:        failingKindName,
		Enabled:     true,
		EventHooks:  hooks,
		Action:      "block",
		FailureMode: "fail_closed",
		StreamMode:  "observe",
		TimeoutMS:   5000,
		Config:      `{}`,
	}
	if err := store.CreateGuardrail(context.Background(), row); err != nil {
		t.Fatalf("create failing guardrail %q: %v", name, err)
	}
	if err := store.ReplaceGuardrailBindings(context.Background(), row.ID, []model.GuardrailBinding{{
		Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true,
	}}); err != nil {
		t.Fatalf("bind failing guardrail %q: %v", name, err)
	}
	return row.ID
}

// ReloadGuardrailEngineForTest 在数据变更后刷新快照（生产由管理面写后同步调用）。
func ReloadGuardrailEngineForTest(t *testing.T, eng *guardrail.Engine) {
	t.Helper()
	if err := eng.Reload(context.Background()); err != nil {
		t.Fatalf("reload guardrail engine: %v", err)
	}
}

// export_test.go 惯用法：_test.go 里的大写符号可被外部测试包引用。

// InstallChatBodyRebuildFailureForTest 让 chat 入口的转发 body 重建返回 nil，
// 用于钉住「rewriteBodyForTarget 返回 nil 时拒绝转发」的分支。
//
// 该分支在 HTTP 层无法触达：reqBody 来自 JSON 解析，map 里不可能出现不可序列化值，
// 因此只能由同包白盒钩子注入。返回的 restore 必须 defer 调用。
func InstallChatBodyRebuildFailureForTest() (restore func()) {
	chatBodyRebuildHook = func(map[string]any) []byte { return nil }
	return func() { chatBodyRebuildHook = nil }
}

// ---------------------------------------------------------------------------
// 不变式 1：非流式缓冲到 Commit
// ---------------------------------------------------------------------------

// TestSinkBuffersUntilCommit：WriteHeader+Write 之后真实 writer 收到 0 字节，
// Commit（跑完 post_call）之后才收到 200 + body。
func TestSinkBuffersUntilCommit(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name:     "allow-all",
		Hooks:    `["post_call"]`,
		Config:   `{"words":[{"value":"nonexistent-token","action":"block"}]}`,
		BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, guardrail.Meta{RequestID: "req-buffer", Route: chatRoute})

	sink.Header().Set("Content-Type", "application/json")
	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(`{"choices":[{"message":{"content":"hello"}}]}`)); err != nil {
		t.Fatalf("sink write: %v", err)
	}

	if rec.writes != 0 || rec.body.Len() != 0 || rec.code != 0 {
		t.Fatalf("缓冲期不应向真实 writer 写任何东西: writes=%d code=%d body=%q",
			rec.writes, rec.code, rec.body.String())
	}

	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusOK {
		t.Fatalf("commit 后状态码 = %d, want 200", rec.status())
	}
	if got := rec.body.String(); !strings.Contains(got, `"hello"`) {
		t.Fatalf("commit 后 body = %q, want 含 hello", got)
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != string(guardrail.ActionAllow) {
		t.Fatalf("outcome 头 = %q, want allow", got)
	}
}

// ---------------------------------------------------------------------------
// buffer 阻断必须回滚 SSE 头
// ---------------------------------------------------------------------------

// TestSinkBlockClearsSSEHeaders：6 个流式响应头全部删除、状态码 400、
// body 是 guardrail_violation 的 JSON 错误体。
func TestSinkBlockClearsSSEHeaders(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name:     "block-hello",
		Hooks:    `["post_call"]`,
		Config:   `{"words":[{"value":"hello","action":"block"}]}`,
		BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, guardrail.Meta{RequestID: "req-block", Route: chatRoute})

	// 模拟内层流式路径在 WriteHeader 之前设置的头（provider.setSSEHeaders 等）。
	for _, key := range sseRollbackHeaders {
		sink.Header().Set(key, "sse-value")
	}
	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(`{"choices":[{"message":{"content":"hello"}}]}`)); err != nil {
		t.Fatalf("sink write: %v", err)
	}

	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Content-Type 被删掉后由错误体写回 application/json；关键是绝不能残留 SSE 值。
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("block 后 Content-Type = %q, want application/json（不能是 text/event-stream）", got)
	}
	for _, key := range sseRollbackHeaders {
		if key == "Content-Type" {
			continue
		}
		if v := rec.Header().Get(key); v != "" {
			t.Fatalf("block 后响应头 %s = %q, want 已删除", key, v)
		}
	}
	if rec.status() != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.status())
	}
	var eb guardrailErrorBody
	if err := json.Unmarshal(rec.body.Bytes(), &eb); err != nil {
		t.Fatalf("错误体不是 JSON: %v (body=%q)", err, rec.body.String())
	}
	if eb.Error.Type != guardrailViolationType {
		t.Fatalf("error.type = %q, want %q", eb.Error.Type, guardrailViolationType)
	}
	if eb.Error.Code != http.StatusBadRequest {
		t.Fatalf("error.code = %d, want 400", eb.Error.Code)
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != string(guardrail.ActionBlock) {
		t.Fatalf("outcome 头 = %q, want block", got)
	}
}

// ---------------------------------------------------------------------------
// 不变式 2：直通（observe / 流式）模式立即下发
// ---------------------------------------------------------------------------

// TestSinkObservePassesThrough：流式（observe）模式下 WriteHeader/Write 立即到达真实
// writer，且 Flush 真的透传——否则流式首字节会被拖到流结束。
func TestSinkObservePassesThrough(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{RequestID: "req-observe", Route: chatRoute, Stream: true})

	sink.Header().Set("Content-Type", "text/event-stream")
	sink.WriteHeader(http.StatusOK)
	if rec.status() != http.StatusOK || rec.code == 0 {
		t.Fatalf("observe 下 WriteHeader 必须立即下发: code=%d", rec.code)
	}
	if _, err := sink.Write([]byte("data: {}\n\n")); err != nil {
		t.Fatalf("sink write: %v", err)
	}
	if rec.body.String() != "data: {}\n\n" {
		t.Fatalf("observe 下 Write 必须立即下发: body=%q", rec.body.String())
	}
	sink.Flush()
	if rec.flushes != 1 {
		t.Fatalf("Flush 透传次数 = %d, want 1", rec.flushes)
	}
	// 流式不写结论头（结论要到流结束才产生，§5.4）。
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("流式不应写 outcome 头, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// Abort：丢弃缓冲，只留内层错误响应
// ---------------------------------------------------------------------------

// TestSinkAbortDiscardsBuffer：Abort 后真实 writer 只收到内层随后写出的错误响应，
// 缓冲里的「成功响应」全丢。
func TestSinkAbortDiscardsBuffer(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{RequestID: "req-abort", Route: chatRoute})

	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(`{"choices":[{"message":{"content":"half"}}]}`)); err != nil {
		t.Fatalf("sink write: %v", err)
	}
	sink.Header().Set("Content-Type", "text/event-stream")

	sink.Abort(errStreamNotSupported)
	// 内层随后按既有语义写错误（降级循环里的 httpx.WriteError(w, 502)）。
	httpx.WriteError(sink, http.StatusBadGateway, msgUpstreamConnect)

	if rec.status() != http.StatusBadGateway {
		t.Fatalf("状态码 = %d, want 502", rec.status())
	}
	if got := rec.body.String(); strings.Contains(got, "half") {
		t.Fatalf("缓冲内容必须丢弃, got %q", got)
	}
	if !strings.Contains(rec.body.String(), msgUpstreamConnect) {
		t.Fatalf("应只留内层错误响应, got %q", rec.body.String())
	}
	// 错误通道不回滚头，但因为 buffer 已关且头未下发，Content-Type 由 WriteJSON 覆盖。
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("abort 后不应写 outcome 头, got %q", got)
	}
	// Abort 后 Commit 不应再跑 After（缓冲已空、状态码非 2xx）。
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("abort 后的 commit 应为 no-op: %v", err)
	}
	if rec.status() != http.StatusBadGateway {
		t.Fatalf("commit 不得改写内层错误状态码: %d", rec.status())
	}
}

// ---------------------------------------------------------------------------
// Flusher / Unwrap / Header 同一 map
// ---------------------------------------------------------------------------

// TestSinkImplementsFlusherAndUnwrap：Header() 返回底层同一个 map，Unwrap 返回底层 writer。
func TestSinkImplementsFlusherAndUnwrap(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{Route: chatRoute})

	var _ http.Flusher = sink
	if sink.Unwrap() != http.ResponseWriter(rec) {
		t.Fatal("Unwrap() 必须返回底层 writer")
	}
	// 经 sink 写的头必须落在真实 writer 的同一个 map 上（否则 §5.6 的头会丢）。
	sink.Header().Set(guardrailNamesHeader, "g1")
	if rec.Header().Get(guardrailNamesHeader) != "g1" {
		t.Fatalf("Header() 必须返回底层同一 map, got %q", rec.Header().Get(guardrailNamesHeader))
	}
	if sink.Header() == nil {
		t.Fatal("Header() 不得为 nil")
	}
}

// ---------------------------------------------------------------------------
// 内层非 2xx：不跑 After、不写结论头
// ---------------------------------------------------------------------------

// TestSinkSkipsOutcomeHeaderOnUpstreamError：内层以 502 收尾时 Commit 必须原样放行，
// 既不跑 post_call，也不能给失败响应写 X-AIGate-Guardrail-Outcome。
func TestSinkSkipsOutcomeHeaderOnUpstreamError(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name:     "block-hello",
		Hooks:    `["post_call"]`,
		Config:   `{"words":[{"value":"hello","action":"block"}]}`,
		BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, guardrail.Meta{RequestID: "req-upstream-error", Route: chatRoute})

	httpx.WriteError(sink, http.StatusBadGateway, msgUpstreamConnect)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if rec.status() != http.StatusBadGateway {
		t.Fatalf("状态码 = %d, want 502（错误响应必须原样放行）", rec.status())
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != "" {
		t.Fatalf("失败响应不应写 outcome 头, got %q", got)
	}
	if got := rec.body.String(); !strings.Contains(got, msgUpstreamConnect) {
		t.Fatalf("body = %q, want 内层错误体原样", got)
	}
}

// ---------------------------------------------------------------------------
// 响应体非 JSON：不拦死
// ---------------------------------------------------------------------------

// TestSinkNonJSONResponsePassesThrough：上游返回非 JSON 时 makeSurface 给出 nil Surface，
// sink 必须原样下发而不是 500。
func TestSinkNonJSONResponsePassesThrough(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name:     "block-hello",
		Hooks:    `["post_call"]`,
		Config:   `{"words":[{"value":"hello","action":"block"}]}`,
		BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, guardrail.Meta{RequestID: "req-nonjson", Route: chatRoute})
	sink.Header().Set("Content-Type", "text/plain")
	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte("plain hello")); err != nil {
		t.Fatalf("sink write: %v", err)
	}
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rec.status() != http.StatusOK || rec.body.String() != "plain hello" {
		t.Fatalf("非 JSON 响应必须原样下发: code=%d body=%q", rec.status(), rec.body.String())
	}
}

// ---------------------------------------------------------------------------
// Commit 的失败映射：ActionError → 503、makeSurface error → 500
// ---------------------------------------------------------------------------

// TestSinkPostCallFailClosedReturns503：post_call 聚合出 ActionError（fail_closed）时
// Commit 必须回 503 guardrail_unavailable、写 error 结论头、清掉 SSE 头。
func TestSinkPostCallFailClosedReturns503(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateFailingGuardrailForTest(t, store, "sink-post-failing", `["post_call"]`)
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, guardrail.Meta{RequestID: "req-post-error", Route: chatRoute})
	for _, key := range sseRollbackHeaders {
		sink.Header().Set(key, "sse-value")
	}
	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(okChatResponseForSink)); err != nil {
		t.Fatalf("sink write: %v", err)
	}
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if rec.status() != http.StatusServiceUnavailable {
		t.Fatalf("状态码 = %d, want 503", rec.status())
	}
	var eb guardrailErrorBody
	if err := json.Unmarshal(rec.body.Bytes(), &eb); err != nil {
		t.Fatalf("错误体不是 JSON: %v (body=%q)", err, rec.body.String())
	}
	if eb.Error.Type != guardrailUnavailableType {
		t.Fatalf("error.type = %q, want %q", eb.Error.Type, guardrailUnavailableType)
	}
	if got := rec.Header().Get(guardrailOutcomeHeader); got != string(guardrail.ActionError) {
		t.Fatalf("outcome 头 = %q, want error", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json（不能残留 SSE）", got)
	}
}

// TestSinkSurfaceBuildErrorReturns500：makeSurface 返回 error 时必须回 500，
// 且不能下发未扫描的原始响应。
func TestSinkSurfaceBuildErrorReturns500(t *testing.T) {
	store := newGuardrailTestStore(t)
	CreateKeywordGuardrailForTest(t, store, KeywordGuardrailSpec{
		Name:     "any",
		Hooks:    `["post_call"]`,
		Config:   `{"words":[{"value":"never","action":"block"}]}`,
		BindSite: true,
	})
	eng := StartGuardrailEngineForTest(t, store)

	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, eng, guardrail.Meta{RequestID: "req-surface-err", Route: chatRoute})
	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(`{"choices":[]}`)); err != nil {
		t.Fatalf("sink write: %v", err)
	}

	buildErr := errors.New("surface build exploded")
	err := sink.Commit(func([]byte) (guardrail.Surface, error) { return nil, buildErr })
	if !errors.Is(err, buildErr) {
		t.Fatalf("Commit 应返回构造错误, got %v", err)
	}
	if rec.status() != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.status())
	}
	if got := rec.body.String(); strings.Contains(got, `"choices"`) {
		t.Fatalf("未扫描的原始响应不得下发: %q", got)
	}
}

// okChatResponseForSink 是一段可被 chat 响应 Surface 解析的最小响应体。
const okChatResponseForSink = `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"}}]}`

// ---------------------------------------------------------------------------
// 不变式 2 的 buffer 侧：Flush 不得提前下发字节
// ---------------------------------------------------------------------------

// TestSinkFlushIsNoOpWhileBuffering：buffer 模式下 Flush 必须 no-op——
// 既不能向真实 writer 写字节，也不能触发 Flush 透传，否则「首字节前阻断」失效。
func TestSinkFlushIsNoOpWhileBuffering(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{RequestID: "req-flush", Route: chatRoute})

	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(`{"choices":[]}`)); err != nil {
		t.Fatalf("sink write: %v", err)
	}
	sink.Flush()
	sink.Flush()

	if rec.writes != 0 || rec.flushes != 0 {
		t.Fatalf("buffer 模式 Flush 必须 no-op: writes=%d flushes=%d", rec.writes, rec.flushes)
	}
	if rec.body.Len() != 0 {
		t.Fatalf("buffer 模式不得下发字节, got %q", rec.body.String())
	}
}

// TestSinkFlushPassesThroughOnlyAfterHeaderSent：头部下发前 Flush no-op；
// 直通模式下发头部后 Flush 才真正透传。
func TestSinkFlushPassesThroughOnlyAfterHeaderSent(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{Route: chatRoute, Stream: true})

	// 直通模式：WriteHeader 立即下发 → headerSent 置位 → Flush 透传。
	sink.Flush()
	if rec.flushes != 0 {
		t.Fatalf("头部未下发时 Flush 必须 no-op, got %d", rec.flushes)
	}
	sink.WriteHeader(http.StatusOK)
	sink.Flush()
	if rec.flushes != 1 {
		t.Fatalf("头部下发后 Flush 必须透传, got %d", rec.flushes)
	}
}

// TestSinkFlushDoesNotAffectStreamWriterCommitted：内层 streamWriter 的 wrote 判据
// 只看 Write，不看 Flush。sink 的 Flush no-op 不得让 sw.wrote 变真（否则 committed
// 误判，失败时不再 fallback）；反之写出字节后流式直通仍必须让 sw.wrote 为真。
func TestSinkFlushDoesNotAffectStreamWriterCommitted(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{Route: chatRoute, Stream: true})
	sink.WriteHeader(http.StatusOK)

	flusher, ok := http.ResponseWriter(sink).(http.Flusher)
	if !ok {
		t.Fatal("sink 必须实现 http.Flusher（chatStreamAttempt 会断言）")
	}
	sw := &streamWriter{ResponseWriter: sink, flusher: flusher}
	sw.Flush()
	if sw.wrote {
		t.Fatal("仅 Flush 不得让 streamWriter.wrote 为真（committed 判据会误判）")
	}
	if _, err := sw.Write([]byte("data: {}\n\n")); err != nil {
		t.Fatalf("stream write: %v", err)
	}
	if !sw.wrote {
		t.Fatal("写出字节后 streamWriter.wrote 必须为真")
	}
	if rec.body.String() != "data: {}\n\n" {
		t.Fatalf("流式直通必须立即到达真实 writer, got %q", rec.body.String())
	}
}

// ---------------------------------------------------------------------------
// I2：Abort 与内层错误响应的先后顺序都不能丢错误体
// ---------------------------------------------------------------------------

// TestSinkAbortAfterErrorBodyKeepsError：按设计 §响应侧接入点的顺序
// 「内层先写错误体、再 Abort」时，错误响应不得被 Abort 吞掉。
//
// 这是 Task 20 的陷阱：若 Abort 无脑清空缓冲并复位状态，先写出的 502 会被丢弃，
// 随后 Commit 会以 200 空 body 收尾。
func TestSinkAbortAfterErrorBodyKeepsError(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{RequestID: "req-abort-after", Route: chatRoute})

	httpx.WriteError(sink, http.StatusBadGateway, msgUpstreamConnect)
	sink.Abort(errStreamNotSupported)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if rec.status() != http.StatusBadGateway {
		t.Fatalf("状态码 = %d, want 502（Abort 不得吞掉已缓冲的错误响应）", rec.status())
	}
	if !strings.Contains(rec.body.String(), msgUpstreamConnect) {
		t.Fatalf("错误体必须保留, got %q", rec.body.String())
	}
}

// TestSinkAbortThenCommitDoesNotWrite200：Abort 后 Commit 不得改写既有状态码
// （无论错误体是在 Abort 之前还是之后写出）。
func TestSinkAbortThenCommitDoesNotWrite200(t *testing.T) {
	rec := newSinkRecorder()
	sink := newGuardrailSink(rec, nil, guardrail.Meta{RequestID: "req-abort-then-commit", Route: chatRoute})

	sink.WriteHeader(http.StatusOK)
	if _, err := sink.Write([]byte(`{"choices":[{"message":{"content":"half"}}]}`)); err != nil {
		t.Fatalf("sink write: %v", err)
	}
	sink.Abort(errStreamNotSupported)
	httpx.WriteError(sink, http.StatusBadGateway, msgUpstreamConnect)
	if err := sink.Commit(newChatResponseSurface); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if rec.status() != http.StatusBadGateway {
		t.Fatalf("状态码 = %d, want 502", rec.status())
	}
	if strings.Contains(rec.body.String(), "half") {
		t.Fatalf("半截成功响应必须丢弃, got %q", rec.body.String())
	}
}
