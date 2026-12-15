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

// 本文件实现 logging_only 的日志副本扫描（设计 §5.5、§可观测性与事件）。
//
// 语义：logging_only 是日志回调，不是「响应写完后再跑一次 pre_call/post_call」。
//   - 文本来源是日志事件的深拷贝副本（对齐 _scan_logged_call 的 copy.deepcopy）：
//     队列里只放值类型字符串与 Message 值，绝不持有 pre_call 的 Surface 引用或请求
//     body 的 map，因此响应写完、Surface 生命周期结束后异步任务仍能用；
//   - 非流式一次日志回调里扫描两侧：请求侧与响应侧各投递一次、各写一行
//     stage=logging_only 的运行记录，detail.input_type 分别为 request / response。
//     两侧必须分开，裁判护栏对两侧的取文方式不同（request 取末尾连续 user 块、
//     response 拼全部 texts），合成一次会得到错误结论；
//   - 独立有界队列 + 单 consumer，队列满即丢弃并打 Warn，绝不阻塞数据面；
//   - 裁决只记 allow / flag：block/mask 由引擎降级，异步任务不改任何流量；
//   - stream_mode=off 只过滤 post_call + 流式（filterEvent），logging_only 不受其管；
//   - logging_only_scope（input/output）留 v2，未设则两侧都扫。
//
// 异步任务用 context.Background()：请求上下文在响应写完时就被取消，而日志副本
// 扫描必须能在那之后继续跑完。

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// LoggingOnlyQueueSize 是日志副本队列容量；满即丢弃。
const LoggingOnlyQueueSize = 256

// RequestSnapshot 是日志事件里请求侧内容的深拷贝副本。
// Messages 供裁判/远程护栏取结构化视图，Texts 与 Tools 是待扫描文本。
type RequestSnapshot struct {
	Messages []Message
	Texts    []string
	Tools    []string
}

// ResponseSnapshot 是日志事件里响应侧内容的深拷贝副本。
// Texts 是完整响应文本（流式用累积文本），Messages 是结构化视图。
type ResponseSnapshot struct {
	Texts    []string
	Messages []Message
}

// ResponseTextsFromLogEvent 按固定取数顺序选响应文本：
// 优先 complete_streaming_response / async_complete_streaming_response（流结束后的
// 累积文本），其次 result（非流式响应 body）。流式只读 result 会拿到空文本。
func ResponseTextsFromLogEvent(completeStreaming, result []string) []string {
	if len(completeStreaming) > 0 {
		return append([]string(nil), completeStreaming...)
	}
	return append([]string(nil), result...)
}

// loggingJob 是队列里唯一的数据形态：只含字符串与 Message 值切片，
// 绝不携带 Surface、interface 或 map。所有切片在 Submit 时就复制一份，
// 调用方随后改写原容器不影响异步任务。
type loggingJob struct {
	meta      Meta
	inputType string
	texts     []string
	tools     []string
	messages  []Message
}

// LoggingDispatcher 是 logging_only 的独立有界队列 + 单 consumer。
type LoggingDispatcher struct {
	eng  *Engine
	ch   chan loggingJob
	done chan struct{}

	dropped atomic.Int64

	// mu/closed 保护「Submit 发送」与「Stop 关闭」的竞争，避免 send on closed channel。
	mu       sync.RWMutex
	closed   bool
	stopOnce sync.Once
}

// 编译期断言：副本 Surface 必须满足契约（run 只读取 Units/Messages/Route）。
var _ Surface = (*loggingSurface)(nil)

// NewLoggingDispatcher 创建投递器并启动唯一的 consumer goroutine。
func NewLoggingDispatcher(eng *Engine) *LoggingDispatcher {
	d := &LoggingDispatcher{
		eng:  eng,
		ch:   make(chan loggingJob, LoggingOnlyQueueSize),
		done: make(chan struct{}),
	}
	go d.loop()
	return d
}

// LoggingDispatcher 返回该引擎共享的投递器（懒装配，重复调用返回同一实例）。
// 数据面只需要从 *Engine 找到日志回调出口，无需自己保存额外指针。
func (e *Engine) LoggingDispatcher() *LoggingDispatcher {
	if e == nil {
		return nil
	}
	loggingDispatchersMu.Lock()
	defer loggingDispatchersMu.Unlock()
	if d, ok := loggingDispatchers[e]; ok {
		return d
	}
	d := NewLoggingDispatcher(e)
	loggingDispatchers[e] = d
	return d
}

var (
	loggingDispatchersMu sync.Mutex
	loggingDispatchers   = map[*Engine]*LoggingDispatcher{}
)

// SubmitRequest 投递请求侧日志副本，绝不阻塞。
func (d *LoggingDispatcher) SubmitRequest(snapshot RequestSnapshot, m Meta) {
	d.submit(loggingJob{
		meta:      cloneLoggingMeta(m),
		inputType: "request",
		texts:     append([]string(nil), snapshot.Texts...),
		tools:     append([]string(nil), snapshot.Tools...),
		messages:  append([]Message(nil), snapshot.Messages...),
	})
}

// SubmitResponse 投递响应侧日志副本，绝不阻塞。
func (d *LoggingDispatcher) SubmitResponse(snapshot ResponseSnapshot, m Meta) {
	d.submit(loggingJob{
		meta:      cloneLoggingMeta(m),
		inputType: "response",
		texts:     append([]string(nil), snapshot.Texts...),
		messages:  append([]Message(nil), snapshot.Messages...),
	})
}

// cloneLoggingMeta 复制 Meta 里的切片字段，保证 job 完全独立于调用方。
func cloneLoggingMeta(m Meta) Meta {
	m.Guardrails = append([]string(nil), m.Guardrails...)
	return m
}

// Dropped 返回累计丢弃条数（监控与测试断言用）。
func (d *LoggingDispatcher) Dropped() int64 { return d.dropped.Load() }

// submit 是唯一的入队口：队列满或已关闭时丢弃并计数，绝不阻塞数据面。
func (d *LoggingDispatcher) submit(job loggingJob) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		d.dropped.Add(1)
		return
	}
	select {
	case d.ch <- job:
	default:
		n := d.dropped.Add(1)
		slog.Warn("guardrail logging queue full, dropping log copy",
			"request_id", job.meta.RequestID, "input_type", job.inputType,
			"stream", job.meta.Stream, "dropped_total", n)
	}
}

// Stop 关闭队列并等待排空；ctx 到期仍未排空时返回错误（调用方只记日志）。
// 重复调用为空操作，且返回首次调用的结果。
func (d *LoggingDispatcher) Stop(ctx context.Context) error {
	var stopErr error
	d.stopOnce.Do(func() {
		d.mu.Lock()
		d.closed = true
		close(d.ch)
		d.mu.Unlock()
		select {
		case <-d.done:
		case <-ctx.Done():
			stopErr = fmt.Errorf("guardrail logging dispatcher drain timed out: %w", ctx.Err())
		}
	})
	return stopErr
}

// loop 是唯一 consumer：channel 关闭后处理完剩余 job 再返回。
func (d *LoggingDispatcher) loop() {
	defer close(d.done)
	for job := range d.ch {
		d.scan(job)
	}
}

// scan 用副本构造只读 Surface 并跑一次 logging_only 阶段。
// 错误只记日志：日志回调失败绝不影响已经下发的请求或响应。
func (d *LoggingDispatcher) scan(job loggingJob) {
	if d.eng == nil {
		return
	}
	m := job.meta
	m.Event = EventLoggingOnly
	m.InputType = job.inputType

	s := &loggingSurface{route: m.Route, messages: job.messages}
	s.units = make([]TextUnit, 0, len(job.texts)+len(job.tools))
	for i, text := range job.texts {
		s.units = append(s.units, TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text})
	}
	for i, text := range job.tools {
		s.units = append(s.units, TextUnit{Path: fmt.Sprintf("tools.%d", i), Text: text})
	}
	if _, err := d.eng.run(context.Background(), s, m, false); err != nil {
		slog.Error("guardrail logging_only scan failed",
			"request_id", m.RequestID, "input_type", m.InputType, "error", err)
	}
}

// loggingSurface 是日志副本的只读可扫描视图，只在 consumer 内构造。
// Units 与 Messages 都来自 loggingJob 的独立副本，不引用任何请求期对象。
type loggingSurface struct {
	route    string
	units    []TextUnit
	messages []Message
}

func (s *loggingSurface) Route() string       { return s.route }
func (s *loggingSurface) Units() []TextUnit   { return s.units }
func (s *loggingSurface) Messages() []Message { return s.messages }

// logging_only 永不回写：这两个方法只是为满足 Surface 契约而存在。
func (s *loggingSurface) ApplyMask([]string) error      { return nil }
func (s *loggingSurface) ApplyMessages([]Message) error { return nil }

// Bytes 保留契约但日志副本没有可回写的 body。
func (s *loggingSurface) Bytes() ([]byte, error) { return nil, nil }
