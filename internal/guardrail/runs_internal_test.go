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

package guardrail

// 白盒单测：运行记录写入器的有界队列、批量刷写、Submit 非阻塞、
// Stop 排空与 CreatedAt 打戳时机。队列行为与时间戳来源必须断内部实现，
// 因此放在同包。

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 夹具
// ---------------------------------------------------------------------------

// newRunsTestStore 建一个临时 SQLite 库（运行记录落库断言用）。
func newRunsTestStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		_ = store.Close()
		t.Fatalf("automigrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// countRuns 统计运行记录条数。
func countRuns(t *testing.T, store *model.Store) int64 {
	t.Helper()
	_, total, err := store.ListGuardrailRuns(context.Background(), model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	return total
}

// testRun 构造一条运行记录。
func testRun(requestID string) model.GuardrailRun {
	return model.GuardrailRun{
		RequestID:     requestID,
		APIKeyID:      1,
		UserID:        2,
		GroupID:       3,
		Model:         "gpt-4o",
		GuardrailID:   7,
		GuardrailName: "pii",
		Kind:          "keyword",
		Stage:         string(EventPreCall),
		Action:        string(ActionFlag),
		LatencyMS:     3,
		Detail:        `{"input_type":"request","stream":false}`,
	}
}

// newStartedWriter 创建并启动写入器（测试结束自动 Stop）。
func newStartedWriter(t *testing.T, store *model.Store) *GuardrailRunWriter {
	t.Helper()
	w := NewGuardrailRunWriter(store)
	w.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx)
	})
	return w
}

// ---------------------------------------------------------------------------
// 常量
// ---------------------------------------------------------------------------

// TestRunWriterConstants 钉住设计 §可观测性与事件 的取值（改小会让批量刷写策略变化）。
func TestRunWriterConstants(t *testing.T) {
	if GuardrailRunQueueSize != 256 {
		t.Errorf("GuardrailRunQueueSize = %d, want 256", GuardrailRunQueueSize)
	}
	if GuardrailRunBatchSize != 64 {
		t.Errorf("GuardrailRunBatchSize = %d, want 64", GuardrailRunBatchSize)
	}
	if GuardrailRunFlushInterval != 2*time.Second {
		t.Errorf("GuardrailRunFlushInterval = %v, want 2s", GuardrailRunFlushInterval)
	}
}

// ---------------------------------------------------------------------------
// Submit 非阻塞
// ---------------------------------------------------------------------------

// TestSubmitNeverBlocks：队列满后继续 Submit，耗时必须可忽略且不 panic。
//
// 刻意**不调用 Start**：没有 consumer 时队列会在 256 条后确定性地填满，
// 这样「满队列」是构造出来的而不是靠时间赛跑撞出来的。
func TestSubmitNeverBlocks(t *testing.T) {
	store := newRunsTestStore(t)
	w := NewGuardrailRunWriter(store)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx) // Stop 会启动 consumer 并排空
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < GuardrailRunQueueSize*2; i++ {
			w.Submit(testRun("fill"))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Submit 阻塞了（队列满时必须丢弃而非等待）")
	}

	// 队列此刻必然已满：再 Submit 100 次，耗时必须可忽略。
	if w.Dropped() == 0 {
		t.Fatalf("提交 %d 条到容量 %d 的队列后应有丢弃，Dropped() = 0",
			GuardrailRunQueueSize*2, GuardrailRunQueueSize)
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		w.Submit(testRun("overflow"))
	}
	if elapsed := time.Since(start); elapsed > 10*time.Millisecond {
		t.Errorf("满队列时 100 次 Submit 耗时 %v，应可忽略（< 10ms）", elapsed)
	}
}

// TestSubmitNeverBlocksWithSlowStore 用真实慢 Store 复核：刷写阻塞时 Submit 仍立即返回。
func TestSubmitNeverBlocksWithSlowStore(t *testing.T) {
	store := newRunsTestStore(t)
	// 小队列 + 极短刷写周期，让 consumer 立刻进入刷写并阻塞在 DB 上。
	w := NewGuardrailRunWriterWithTuning(store, 1, 1, time.Nanosecond)
	w.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx)
	})

	start := time.Now()
	for i := 0; i < 200; i++ {
		w.Submit(testRun("slow"))
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Errorf("200 次 Submit 耗时 %v，应远小于刷写耗时", elapsed)
	}
}

// ---------------------------------------------------------------------------
// Stop 排空
// ---------------------------------------------------------------------------

// TestStopDrainsQueue：提交 10 条后立即 Stop，库里必须 10 条都在。
func TestStopDrainsQueue(t *testing.T) {
	store := newRunsTestStore(t)
	w := NewGuardrailRunWriter(store)
	w.Start()

	for i := 0; i < 10; i++ {
		w.Submit(testRun("drain"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := countRuns(t, store); got != 10 {
		t.Errorf("Stop 后库里有 %d 条运行记录，want 10（队列未排空）", got)
	}
}

// TestStopWithoutStartDrainsQueue：未显式 Start 时 Stop 也要排空。
func TestStopWithoutStartDrainsQueue(t *testing.T) {
	store := newRunsTestStore(t)
	w := NewGuardrailRunWriter(store)

	for i := 0; i < 5; i++ {
		w.Submit(testRun("nostart"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := countRuns(t, store); got != 5 {
		t.Errorf("Stop 后库里有 %d 条，want 5", got)
	}
}

// TestStopIsIdempotent：重复 Stop 不 panic、不重复落库。
func TestStopIsIdempotent(t *testing.T) {
	store := newRunsTestStore(t)
	w := NewGuardrailRunWriter(store)
	w.Start()
	w.Submit(testRun("idem"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := w.Stop(ctx); err != nil {
		t.Fatalf("Stop 重复调用: %v", err)
	}
	if got := countRuns(t, store); got != 1 {
		t.Errorf("库里有 %d 条，want 1（重复 Stop 不应重复写入）", got)
	}
}

// TestStopAfterStopDropsSilently：Stop 之后 Submit 不得 panic 也不得阻塞。
func TestStopAfterStopDropsSilently(t *testing.T) {
	store := newRunsTestStore(t)
	w := NewGuardrailRunWriter(store)
	w.Start()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Submit(testRun("after-stop"))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 之后 Submit 阻塞了")
	}
}

// ---------------------------------------------------------------------------
// 队列满丢弃 + Warn
// ---------------------------------------------------------------------------

// TestQueueFullDropsAndWarns：队列满时丢弃并打 Warn（slog 断言）。
func TestQueueFullDropsAndWarns(t *testing.T) {
	store := newRunsTestStore(t)
	// 不自动刷写 + 容量 4：第 5 条必然丢弃。
	w := NewGuardrailRunWriterWithTuning(store, 4, 4, time.Hour)
	w.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx)
	})

	logs := captureRunsWarnLogs(t)
	for i := 0; i < 20; i++ {
		w.Submit(testRun("full"))
	}

	if logs() == "" {
		t.Fatal("队列满时应打 Warn 日志（集成测试依赖它定位丢记录）")
	}
	if !containsAny(logs(), "queue full", "dropping") {
		t.Errorf("Warn 日志应说明队列满丢弃，实得 %q", logs())
	}
	if w.Dropped() == 0 {
		t.Error("Dropped() 应大于 0")
	}
}

// ---------------------------------------------------------------------------
// 批量刷写
// ---------------------------------------------------------------------------

// TestFlushOnBatchSize：凑满一批立即刷写（不等 2 秒）。
func TestFlushOnBatchSize(t *testing.T) {
	store := newRunsTestStore(t)
	// 周期设得极长：只有「批次满」能触发刷写。
	w := NewGuardrailRunWriterWithTuning(store, 32, 8, time.Hour)
	w.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx)
	})

	for i := 0; i < 8; i++ {
		w.Submit(testRun("batch"))
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if countRuns(t, store) == 8 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("凑满 %d 条后应立即刷写，库里只有 %d 条", 8, countRuns(t, store))
}

// TestFlushOnInterval：未凑满一批时按周期刷写。
func TestFlushOnInterval(t *testing.T) {
	store := newRunsTestStore(t)
	// 批次设得极大：只有「周期到」能触发刷写。
	w := NewGuardrailRunWriterWithTuning(store, 64, 1<<10, 20*time.Millisecond)
	w.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx)
	})

	w.Submit(testRun("interval"))

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if countRuns(t, store) == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("周期到期应刷写未满的一批")
}

// ---------------------------------------------------------------------------
// CreatedAt 打戳
// ---------------------------------------------------------------------------

// TestSubmitStampsCreatedAtPerRun 是 Task 1 交接下来的硬约束：
// CreatedAt 必须在 Submit 时打戳，不能依赖 GORM 批内补齐——否则一批刷写共享
// 同一时间戳，保留期语义（DeleteGuardrailRunsBefore）会被破坏。
func TestSubmitStampsCreatedAtPerRun(t *testing.T) {
	store := newRunsTestStore(t)
	// 批次放大、周期拉长：确保多条在同一批里刷写。
	w := NewGuardrailRunWriterWithTuning(store, 64, 64, time.Hour)
	w.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = w.Stop(ctx)
	})

	before := time.Now().UTC()
	for i := 0; i < 3; i++ {
		w.Submit(testRun("stamp"))
		time.Sleep(3 * time.Millisecond) // 拉开执行时刻
	}
	after := time.Now().UTC()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	rows, _, err := store.ListGuardrailRuns(context.Background(), model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("落库 %d 条，want 3", len(rows))
	}
	var seen []time.Time
	for _, row := range rows {
		if row.CreatedAt.Before(before) || row.CreatedAt.After(after) {
			t.Errorf("CreatedAt = %v 不在 [%v, %v] 内（应是 Submit 时刻而非刷写时刻）",
				row.CreatedAt, before, after)
		}
		seen = append(seen, row.CreatedAt)
	}
	// 三条的执行时刻被拉开了 3ms，时间戳不应完全相同
	// （同一批刷写若由 GORM 补齐，三条会是同一个纳秒级时刻）。
	if seen[0].Equal(seen[1]) && seen[1].Equal(seen[2]) {
		t.Errorf("同一批的 3 条 CreatedAt 完全相同（%v），说明打戳发生在刷写而非 Submit", seen[0])
	}
}

// ---------------------------------------------------------------------------
// 失败处理
// ---------------------------------------------------------------------------

// TestFlushFailureDoesNotRequeeue：刷写失败只记日志，不回灌队列（避免死循环放大）。
func TestFlushFailureDoesNotRequeeue(t *testing.T) {
	// 关闭底层连接模拟持续失败。
	store := newRunsTestStore(t)
	w := NewGuardrailRunWriterWithTuning(store, 64, 2, time.Hour)
	w.Start()

	logs := captureRunsErrorLogs(t)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	for i := 0; i < 4; i++ {
		w.Submit(testRun("fail"))
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if logs() != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if logs() == "" {
		t.Fatal("刷写失败应记 ERROR 日志")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err != nil {
		t.Errorf("刷写失败不应让 Stop 返回错误以外的阻塞: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 测试辅助
// ---------------------------------------------------------------------------

// captureRunsWarnLogs / captureRunsErrorLogs 把默认 slog 重定向到内存缓冲。
func captureRunsWarnLogs(t *testing.T) func() string {
	t.Helper()
	return captureRunsLogs(t, slog.LevelWarn)
}

func captureRunsErrorLogs(t *testing.T) func() string {
	t.Helper()
	return captureRunsLogs(t, slog.LevelError)
}

func captureRunsLogs(t *testing.T, level slog.Level) func() string {
	t.Helper()
	var buf runsLogBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf.String
}

// runsLogBuffer 是并发安全的日志缓冲。
type runsLogBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *runsLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *runsLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// containsAny 报告 s 是否含任一非空子串。
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 与 Engine 的接线
// ---------------------------------------------------------------------------

// TestEngineWritesRunsEndToEnd 钉住接线：Engine.Start 启动写入器、
// 请求期执行后记录真的落库、Engine.Stop 排空队列（不丢尾部记录）。
func TestEngineWritesRunsEndToEnd(t *testing.T) {
	store := newRunsTestStore(t)

	// 一条启用的 keyword 风格护栏（用测试 Kind，避免依赖后续 Task 的实现）。
	k := &engineTestKind{name: "runs_e2e_probe", evaluate: func(*EvalInput) (*Verdict, error) {
		return &Verdict{Action: ActionBlock, Reason: "hit"}, nil
	}}
	Register(k.name, func(*Deps) Kind { return k })
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "runs-e2e", Kind: k.name, Enabled: true, FailureMode: failureModeFailClosed,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := NewEngine(store) // 默认已装配写入器
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	m := testMeta()
	m.InputType = "request"
	m.Stream = true
	if _, err := e.Before(context.Background(), testSurface("hello"), m); err != nil {
		t.Fatalf("Before: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	rows, total, err := store.ListGuardrailRuns(context.Background(), model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if total != 1 {
		t.Fatalf("运行记录条数 = %d, want 1", total)
	}
	row := rows[0]
	if row.RequestID != "req-1" || row.GuardrailName != "runs-e2e" || row.Action != string(ActionBlock) {
		t.Errorf("运行记录内容不符: %+v", row)
	}
	if row.CreatedAt.IsZero() {
		t.Error("CreatedAt 应已打戳")
	}
	if !strings.Contains(row.Detail, `"input_type":"request"`) || !strings.Contains(row.Detail, `"stream":true`) {
		t.Errorf("detail 必须带 input_type 与 stream，实得 %q", row.Detail)
	}
}

// TestEngineStopDrainsRunsBeforeReturn 钉住 Stop 的排空语义：
// Stop 返回后记录必须已经落库，否则停机窗口内的审计会静默丢失。
func TestEngineStopDrainsRunsBeforeReturn(t *testing.T) {
	store := newRunsTestStore(t)

	k := &engineTestKind{name: "runs_drain_probe"}
	Register(k.name, func(*Deps) Kind { return k })
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "runs-drain", Kind: k.name, Enabled: true, FailureMode: failureModeFailClosed,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := NewEngine(store)
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for i := 0; i < 10; i++ {
		m := testMeta()
		if _, err := e.Before(context.Background(), testSurface("x"), m); err != nil {
			t.Fatalf("Before: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := countRuns(t, store); got != 10 {
		t.Errorf("Stop 返回后库里有 %d 条，want 10", got)
	}
}
