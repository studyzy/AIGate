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

// 本文件实现 guardrail_runs 的异步写入器：有界队列 + 单 consumer + 批量刷写。
//
// 语义（设计 §可观测性与事件）：
//   - 队列 256、批量最多 64 条、每 2 秒刷盘；
//   - Submit 绝不阻塞：队列满即丢弃并打 Warn，数据面不会因为审计写入变慢；
//   - 刷写失败只记 ERROR、不回灌队列（回灌会在持续失败时死循环放大）；
//   - Stop 排空队列，超时返回错误（调用方只记日志，不阻断 shutdown）。
//
// CreatedAt 的归属：**在 Submit 时打戳**，不依赖 GORM 补齐。GORM 的批量 INSERT 会把
// 整批的零值 CreatedAt 补成同一个刷写时刻，而运行记录是审计数据——同一 request
// 的请求侧/响应侧记录必须保留各自的执行时刻，保留期清理（DeleteGuardrailRunsBefore）
// 也依赖这个时刻的准确性。

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"aigate/internal/model"
)

const (
	// GuardrailRunQueueSize 是待写队列容量；满即丢弃。
	GuardrailRunQueueSize = 256
	// GuardrailRunBatchSize 是单次刷写的最大条数，达到即刷写。
	GuardrailRunBatchSize = 64
	// GuardrailRunFlushInterval 是未凑满一批时的最长等待，到点刷写当前批次。
	GuardrailRunFlushInterval = 2 * time.Second
)

// GuardrailRunWriter 是有界队列 + 单 consumer 的异步运行记录写入器。
type GuardrailRunWriter struct {
	store *model.Store
	ch    chan model.GuardrailRun
	done  chan struct{}

	// batchSize / flushInterval 允许测试注入更小的值（生产由同名常量初始化）。
	batchSize     int
	flushInterval time.Duration

	dropped atomic.Int64

	startOnce sync.Once
	stopOnce  sync.Once

	// mu/closed 保护「Submit 发送」与「Stop 关闭」的竞争：
	// Submit 持读锁发送，Stop 持写锁置位并 close(ch)，避免 send on closed channel。
	mu     sync.RWMutex
	closed bool
}

// 编译期断言：写入器必须满足引擎的 runSink 契约。
var _ runSink = (*GuardrailRunWriter)(nil)

// NewGuardrailRunWriter 创建写入器（消费循环由 Start 启动）。
func NewGuardrailRunWriter(store *model.Store) *GuardrailRunWriter {
	return &GuardrailRunWriter{
		store:         store,
		ch:            make(chan model.GuardrailRun, GuardrailRunQueueSize),
		done:          make(chan struct{}),
		batchSize:     GuardrailRunBatchSize,
		flushInterval: GuardrailRunFlushInterval,
	}
}

// NewGuardrailRunWriterWithInterval 创建写入器并覆盖刷写周期（测试用：
// 拉长周期可稳定制造满队列）。
func NewGuardrailRunWriterWithInterval(store *model.Store, interval time.Duration) *GuardrailRunWriter {
	w := NewGuardrailRunWriter(store)
	w.flushInterval = interval
	return w
}

// NewGuardrailRunWriterWithTuning 创建写入器并覆盖队列容量、批量与周期（测试用）。
// 三者都必须为正，否则回退默认值——测试参数写错不该静默变成「永不刷写」。
func NewGuardrailRunWriterWithTuning(store *model.Store, queueSize, batchSize int, interval time.Duration) *GuardrailRunWriter {
	if queueSize <= 0 {
		queueSize = GuardrailRunQueueSize
	}
	if batchSize <= 0 {
		batchSize = GuardrailRunBatchSize
	}
	if interval <= 0 {
		interval = GuardrailRunFlushInterval
	}
	return &GuardrailRunWriter{
		store:         store,
		ch:            make(chan model.GuardrailRun, queueSize),
		done:          make(chan struct{}),
		batchSize:     batchSize,
		flushInterval: interval,
	}
}

// Submit 投递一条运行记录，绝不阻塞。
//
// CreatedAt 在这里打戳（见文件头注释）；调用方（引擎）不填，避免「执行时刻」与
// 「刷写时刻」混淆。队列满或已关闭时丢弃并计数。
func (w *GuardrailRunWriter) Submit(r model.GuardrailRun) {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		w.dropped.Add(1)
		return
	}
	select {
	case w.ch <- r:
	default:
		n := w.dropped.Add(1)
		slog.Warn("guardrail run queue full, dropping record",
			"guardrail", r.GuardrailName, "kind", r.Kind, "request_id", r.RequestID,
			"dropped_total", n)
	}
}

// Dropped 返回累计丢弃条数（监控与测试断言用）。
func (w *GuardrailRunWriter) Dropped() int64 {
	return w.dropped.Load()
}

// Start 启动消费 goroutine（重复调用为空操作）。
func (w *GuardrailRunWriter) Start() {
	w.startOnce.Do(func() { go w.loop() })
}

// Stop 关闭队列并等待排空；ctx 到期仍未排空时返回错误（剩余记录可能丢失）。
// 重复调用为空操作；未调用 Start 时也会先启动 consumer，保证队列被排空。
func (w *GuardrailRunWriter) Stop(ctx context.Context) error {
	var stopErr error
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		close(w.ch)
		w.mu.Unlock()
		w.Start() // 保证 consumer 一定运行、队列一定排空、done 一定关闭
		select {
		case <-w.done:
		case <-ctx.Done():
			stopErr = fmt.Errorf("guardrail run writer drain timed out: %w", ctx.Err())
		}
	})
	return stopErr
}

// loop 是唯一 consumer：按批次或周期刷写，channel 关闭后清空剩余并返回。
func (w *GuardrailRunWriter) loop() {
	defer close(w.done)
	ctx := context.Background()
	batch := make([]model.GuardrailRun, 0, w.batchSize)
	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	// flush 把当前批次落库；失败只记日志、不重试、不回灌。
	// 刷写后换一个新切片，保证交给写入的批次不会被后续 append 覆盖。
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := w.store.CreateGuardrailRuns(ctx, batch); err != nil {
			slog.Error("guardrail run write batch failed",
				"error", err, "runs", len(batch))
		}
		batch = make([]model.GuardrailRun, 0, w.batchSize)
	}

	for {
		select {
		case r, ok := <-w.ch:
			if !ok {
				flush() // 排空：提交最后不足一批的记录
				return
			}
			batch = append(batch, r)
			if len(batch) >= w.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
