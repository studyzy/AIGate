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

// 本文件实现 guardrailSink：数据面写客户端的唯一出口，位于整个降级/重试循环之外
// （设计 §响应侧接入点：`guardrailSink` 与「数据面交出 body」的重构）。
//
// 它同时承担两件事：
//   - 包住 http.ResponseWriter，让内层写出路径写进它，由它决定何时真正下发；
//   - 作为 Engine.After 的接入点：内层交出完整 body 后由 Commit 统一判定与写客户端。
//
// 三条不变式（设计原文，实现必须守住）：
//  1. 非流式的 After 不在降级循环内调用：循环内的 WriteHeader/Write 只落进 buf，
//     循环返回后入口层调一次 Commit；chatAttempt / chatStreamAttempt 的签名与
//     committed 判据完全不动。
//  2. Flush 与 WriteHeader 的语义要分清：buffer 模式下 WriteHeader 只记待发状态码、
//     不向真实 writer 下发，真正下发在 Commit；直通模式（流式 observe 与内层错误通道）
//     下 WriteHeader 立即下发，否则流式首字节会被拖到流结束。
//  3. 内层仍直接写 w 的几处必须经过 sink：降级循环的 httpx.WriteError(w, 502)
//     写进 sink 的普通错误通道（非 2xx，Commit 原样放行、不跑 After）；
//     setFallbackHeader(w, ...) 与 writeAnthropicError 经 Header() 透传，无需改动。
//
// Header() 必须返回真实 writer 的 header（照 internal/requestlog/capture.go 的
// captureWriter 范式），否则 §5.6 的 X-AIGate-Guardrails 与请求日志中间件写入的
// X-AIGate-Request-Id 会丢；Unwrap() 让 http.ResponseController 能穿透到真实 writer。

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"aigate/internal/guardrail"
)

// sseRollbackHeaders 是 buffer 阻断时必须回滚的响应头（设计 §响应侧接入点）。
//
// 内层流式路径在 WriteHeader 之前就 Header().Set("Content-Type", "text/event-stream")
// 等（provider 的 setSSEHeaders、各入口自己的 SSE 头），若不清掉，客户端会拿到
// text/event-stream + JSON 错误体的组合。
var sseRollbackHeaders = [...]string{
	"Content-Type",
	"Content-Encoding",
	"Content-Length",
	"Cache-Control",
	"Connection",
	"X-Accel-Buffering",
}

// responseLogCopyHook 是流结束后投递 logging_only 日志副本的钩子（Task 21 在
// guardrails.go 装配）。用变量而不是直接调函数，避免两个 Task 的提交顺序造成
// 编译断裂；sink 侧只负责把累积文本交给它。
var responseLogCopyHook func(*guardrailSink, []string)

// guardrailSink 是数据面写客户端的唯一出口：位于整个降级/重试循环之外，
// 内层流式路径与所有非流式写都经过它；它同时是 Engine.After 的接入点。
type guardrailSink struct {
	w    http.ResponseWriter // 真实 writer（Header/Flush/Unwrap 都转发给它）
	eng  *guardrail.Engine   // 可为 nil：此时 sink 退化成纯透传
	ctx  context.Context     // 请求上下文（Commit 里跑 After 用；nil 时用 Background）
	meta guardrail.Meta      // 本次请求的身份与形态（Commit 时改写为 post_call）

	// buffer 为真时累积到 buf 并在 Commit 决定是否下发；为假时直通真实 writer。
	// 非流式恒为真；流式由 stream_mode 裁决（buffer 缓冲、observe/off 直通）。
	buffer bool

	// mode 是流式写出模式（off/observe/buffer），与 Engine.StreamModeFor 同源。
	// streamBuffer 标记「入口是否 buffer」：它决定能否写 Outcome 头、Commit 走
	// After 还是 Observe；超限降级后置假。非流式不用这两个字段。
	mode         string
	streamBuffer bool
	overflow     bool

	// acc 按写出路径累积 SSE 文本；off 与 eng=nil 时为 nil。
	acc *guardrail.StreamAccumulator

	// writeError 是可选的错误体写出通道（Anthropic 入口需要自己的错误形态）；
	// nil 时用 writeGuardrailError（OpenAI 风格 httpx.ErrorBody）。
	writeError func(http.ResponseWriter, int, guardrailErrorDetail)

	statusCode  int  // 内层写出的状态码（WriteHeader 记录，未写时为 0）
	wroteHeader bool // 内层是否已调用过 WriteHeader
	headerSent  bool // 头部是否已真正下发给真实 writer
	wroteBytes  bool // 内层是否写出过字节

	buf bytes.Buffer // 响应侧缓冲：非流式累积整个 body；流式直通时为空

	// aborted 标记内层已以错误收尾（见 Abort）：此后 Commit 不得再跑 After、
	// 不得改写状态码，只能把已缓冲内容（通常是内层的错误响应）原样下发。
	aborted bool

	// pendingUsage 是推迟到 Commit 才提交的用量记账：post_call 可能把结论改成
	// block 并把最终状态码改成 400，而 token 已经在上游消耗，仍须落库（设计 §5.7）。
	pendingUsage []func(status int)
	// detok 是响应侧令牌还原器；nil 表示本次请求没产生令牌（零开销，不做转换）。
	detok *guardrail.Detokenizer
	// rewriter 是流式 SSE 重写器（仅流式且持有 detok 时非 nil）。
	rewriter *guardrail.StreamRewriter
}

// SetDetokenizer 装配响应侧令牌还原器。
func (s *guardrailSink) SetDetokenizer(d *guardrail.Detokenizer) {
	if d == nil {
		return
	}
	s.detok = d
	if s.meta.Stream {
		s.rewriter = guardrail.NewStreamRewriter(s.meta.Route, d)
	}
}

// writeOut 把已改写的字节写到当前目标（缓冲或直通），并维护 wroteHeader/statusCode。
func (s *guardrailSink) writeOut(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if s.buffer {
		if !s.wroteHeader {
			s.wroteHeader = true
			s.statusCode = http.StatusOK
		}
		s.wroteBytes = true
		_, err := s.buf.Write(p)
		return err
	}
	s.ensureHeader(s.statusOr())
	if s.buf.Len() > 0 {
		if _, err := s.w.Write(s.buf.Bytes()); err != nil {
			return err
		}
		s.buf.Reset()
	}
	s.wroteBytes = true
	_, err := s.w.Write(p)
	return err
}

// 编译期断言：sink 必须满足数据面与 http.ResponseController 的契约。
var (
	_ http.ResponseWriter                       = (*guardrailSink)(nil)
	_ http.Flusher                              = (*guardrailSink)(nil)
	_ interface{ Unwrap() http.ResponseWriter } = (*guardrailSink)(nil)
)

// newGuardrailSink 构造 sink：非流式请求缓冲到 Commit；流式按 Engine.StreamModeFor
// 裁决的模式切换缓冲与 SSE 累积。引擎为 nil 时退化成纯透传（不做任何扫描）。
func newGuardrailSink(w http.ResponseWriter, eng *guardrail.Engine, m guardrail.Meta) *guardrailSink {
	s := &guardrailSink{w: w, eng: eng, meta: m, buffer: !m.Stream}
	if m.Stream && eng != nil {
		s.setStreamMode(eng.StreamModeFor(m))
	}
	return s
}

// setStreamMode 配置流式写出模式，必须且只能在首字节下发前调用。
// buffer 同时缓冲 buf 与累积 SSE 文本；observe 直通但仍累积文本；off 两者都不做。
func (s *guardrailSink) setStreamMode(mode string) {
	if s.headerSent {
		return
	}
	s.mode = mode
	s.streamBuffer = mode == guardrail.StreamModeBuffer
	s.buffer = s.streamBuffer
	if s.streamBuffer || mode == guardrail.StreamModeObserve {
		if s.acc == nil {
			s.acc = guardrail.NewAccumulator(s.meta.Route)()
		}
		return
	}
	s.acc = nil
}

// setBuffer 切换缓冲模式。头部一旦下发就无法回收已写出的字节，此时切换没有意义。
func (s *guardrailSink) setBuffer(on bool) {
	if s.headerSent {
		return
	}
	s.buffer = on
}

// Header 返回底层真实 writer 的 header（必须是同一个 map）。
func (s *guardrailSink) Header() http.Header { return s.w.Header() }

// WriteHeader 记录状态码：buffer 模式只记待发状态码、不向真实 writer 下发；
// 直通模式立即下发（否则流式首字节会被拖到流结束）。
func (s *guardrailSink) WriteHeader(code int) {
	if s.wroteHeader {
		return
	}
	s.wroteHeader = true
	s.statusCode = code
	if !s.buffer {
		s.ensureHeader(code)
	}
}

// Write 在 buffer 模式累积到 buf，在直通模式立即下发并返回真实 writer 的结果。
func (s *guardrailSink) Write(p []byte) (int, error) {
	// 三个入口的 SSE 字节都喂累加器：Write 永不返回错误，上限内截断由累加器负责。
	if s.acc != nil {
		wasOverflow := s.acc.Overflow()
		_, _ = s.acc.Write(p)
		if !wasOverflow && s.acc.Overflow() {
			slog.Error("guardrail stream accumulator overflow, text accumulation truncated",
				"request_id", s.meta.RequestID, "route", s.meta.Route,
				"limit_bytes", guardrail.GuardrailStreamBufferMaxBytes)
		}
	}
	// buffer 超限降级 observe：8 MiB 上限不能只截断扫描文本，还必须停止缓冲响应字节。
	if s.streamBuffer && s.buf.Len()+len(p) > guardrail.GuardrailStreamBufferMaxBytes {
		s.degradeToObserve()
	}
	if s.rewriter != nil {
		// 可逆令牌化的流式还原：先喂累加器（审计只见令牌），再改写后写出。
		// 返回 len(p) 满足 io.Writer 契约：调用方（io.Copy / ReverseProxy）要求 n==len(p)。
		out := s.rewriter.Write(p)
		if err := s.writeOut(out); err != nil {
			return len(p), err
		}
		return len(p), nil
	}
	if s.buffer {
		if !s.wroteHeader {
			// 与 net/http 的隐式语义一致：未显式写头时按 200 记。
			s.wroteHeader = true
			s.statusCode = http.StatusOK
		}
		s.wroteBytes = true
		return s.buf.Write(p)
	}
	s.ensureHeader(s.statusOr())
	if s.buf.Len() > 0 {
		// 切换模式前缓冲的内容先补发，保证字节顺序。
		if _, err := s.w.Write(s.buf.Bytes()); err != nil {
			return 0, err
		}
		s.buf.Reset()
	}
	s.wroteBytes = true
	return s.w.Write(p)
}

// Flush 透传给底层 flusher；头部还没下发时是 no-op（buffer 模式不能提前泄露字节）。
func (s *guardrailSink) Flush() {
	if s.buffer || !s.headerSent {
		return
	}
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
}

// degradeToObserve 在缓冲超限时降级为 observe：记 ERROR、切直通、把已缓冲字节
// 按原状态码补发，之后 Commit 只跑 Observe（内容已流出，绝不回填阻断）。
func (s *guardrailSink) degradeToObserve() {
	if s.overflow {
		return
	}
	s.overflow = true
	s.mode = guardrail.StreamModeObserve
	s.streamBuffer = false
	s.buffer = false
	slog.Error("guardrail stream buffer overflow, degraded to observe",
		"request_id", s.meta.RequestID, "route", s.meta.Route,
		"limit_bytes", guardrail.GuardrailStreamBufferMaxBytes)
	if s.headerSent {
		return
	}
	s.ensureHeader(s.statusOr())
	if s.buf.Len() > 0 {
		_, _ = s.w.Write(s.buf.Bytes())
		s.buf.Reset()
	}
}

// Unwrap 供 http.ResponseController 取得底层 ResponseWriter。
func (s *guardrailSink) Unwrap() http.ResponseWriter { return s.w }

// ensureHeader 幂等地下发响应头；buffer 模式与已下发时直接返回。
func (s *guardrailSink) ensureHeader(code int) {
	if s.buffer || s.headerSent {
		return
	}
	s.headerSent = true
	if code <= 0 {
		code = http.StatusOK
	}
	s.w.WriteHeader(code)
}

// statusOr 返回待发状态码（未写过时为 200，与 net/http 的隐式语义一致）。
func (s *guardrailSink) statusOr() int {
	if s.statusCode > 0 {
		return s.statusCode
	}
	return http.StatusOK
}

// Commit 在内层流程正常返回后由入口层调用一次：非流式构造响应 Surface 跑 After，
// 流式按模式跑 After（buffer）或 Observe（observe），再按裁决写客户端。
//
// 以下几类不进入 After，都按内层既有语义原样放行：
//   - 引擎为 nil 或调用方未给 makeSurface；
//   - 头部已下发（流式直通；buffer 模式会在下发前完成判定）；
//   - 内层以非 2xx 收尾（上游错误响应）：这是失败响应，既不扫描也不写结论头；
//   - 响应体为空（没有可扫描内容）。
func (s *guardrailSink) Commit(makeSurface func([]byte) (guardrail.Surface, error)) error {
	if s.meta.Stream {
		status, err := s.commitStream()
		s.flushPendingUsage(status)
		return err
	}
	// 最终状态码供推迟的用量记账使用：post_call block 会成为 400，token 已消耗仍记账。
	finalStatus := s.statusOr()
	defer func() { s.flushPendingUsage(finalStatus) }()

	if s.eng == nil || makeSurface == nil {
		s.release()
		return nil
	}
	// 已 Abort：内层以错误收尾，不得再跑 After，也不得改写状态码。
	// 已缓冲的内容（若保留）由 release 原样下发。
	if s.aborted || s.headerSent {
		s.release()
		return nil
	}
	if !isSuccessStatus(finalStatus) || s.buf.Len() == 0 {
		s.release()
		return nil
	}

	surface, err := makeSurface(s.buf.Bytes())
	if err != nil {
		slog.Error("guardrail response surface build failed",
			"error", err, "request_id", s.meta.RequestID, "route", s.meta.Route)
		emitGuardrailEngineError(metaForResponse(s.meta), err)
		finalStatus = http.StatusInternalServerError
		s.fail(http.StatusInternalServerError, "error", msgInternalError)
		return err
	}
	if surface == nil {
		// 上游返回的不是本入口认识的 JSON 形态：不拦死，原样下发。
		s.release()
		return nil
	}

	meta := s.meta
	meta.Event = guardrail.EventPostCall
	meta.InputType = "response"
	dec, err := s.eng.After(s.context(), surface, meta)
	if err != nil {
		status, typ, message := guardrailErrorResponse(err)
		slog.Error("guardrail post_call failed",
			"error", err, "request_id", meta.RequestID, "route", meta.Route)
		emitGuardrailEngineError(meta, err)
		finalStatus = status
		s.fail(status, typ, message)
		return err
	}
	if dec == nil {
		s.release()
		return nil
	}

	// 响应侧裁决的 flag / block / error 事件在这里发（载荷取 meta 与 Result），
	// 不再从错误体或响应头反推；emitGuardrailEvent 走非阻塞投递。
	emitGuardrailDecisionEvents(meta, dec)
	s.writeOutcomeHeader(dec.Action)
	switch dec.Action {
	case guardrail.ActionBlock:
		// 「内容命中 block」按 §5.6 回 400；用量仍记账（由 deferred 提交，状态码 400）。
		finalStatus = http.StatusBadRequest
		s.block(dec)
		return nil
	case guardrail.ActionError:
		// 护栏自身失败且 fail_closed（§5.6：503 guardrail_unavailable）。
		finalStatus = http.StatusServiceUnavailable
		s.fail(http.StatusServiceUnavailable, guardrailUnavailableType, msgGuardrailUnavailable)
		return nil
	case guardrail.ActionMask:
		if err := guardrail.ApplyDecision(surface, dec); err != nil {
			slog.Error("guardrail response rewrite rejected",
				"error", err, "request_id", meta.RequestID)
			emitGuardrailEngineError(meta, err)
			finalStatus = http.StatusInternalServerError
			s.fail(http.StatusInternalServerError, "error", msgInternalError)
			return err
		}
		body, err := surface.Bytes()
		if err != nil {
			slog.Error("guardrail response encode failed",
				"error", err, "request_id", meta.RequestID)
			emitGuardrailEngineError(meta, err)
			finalStatus = http.StatusInternalServerError
			s.fail(http.StatusInternalServerError, "error", msgInternalError)
			return err
		}
		s.replaceBody(body)
		s.release()
		return nil
	default:
		s.release()
		return nil
	}
}

// commitStream 是流式响应的收尾：buffer 跑 After（首字节前定结论），observe 跑
// Observe（内容已流出，只记录），off 与 Abort 直接放行。返回最终状态码供用量记账。
func (s *guardrailSink) commitStream() (int, error) {
	finalStatus := s.statusOr()
	// 流结束：先把重写器里暂缓的帧冲刷出来（不合成帧），再走原有结论逻辑。
	// Abort 时重写器已 Discard，这里刻意不补发任何内容。
	if s.rewriter != nil && !s.aborted {
		if tail := s.rewriter.Finish(); len(tail) > 0 {
			if err := s.writeOut(tail); err != nil {
				slog.Warn("guardrail detokenize tail write failed",
					"error", err, "request_id", s.meta.RequestID, "route", s.meta.Route)
			}
		}
	}
	if s.aborted || s.eng == nil {
		s.release()
		return finalStatus, nil
	}
	texts := s.streamTexts()
	// logging_only 的响应侧日志副本在流结束后投递（§5.5）：优先累积文本，
	// 没有累加器时传 nil，让 helper 按 result 兜底。
	if responseLogCopyHook != nil {
		defer func() { responseLogCopyHook(s, texts) }()
	}
	if s.mode == guardrail.StreamModeOff || s.acc == nil ||
		!isSuccessStatus(finalStatus) || s.buf.Len() == 0 && !s.headerSent {
		s.release()
		return finalStatus, nil
	}
	surface := newStreamSurface(s.meta.Route, texts, s.acc.Messages())
	meta := metaForResponse(s.meta)

	if s.streamBuffer && !s.headerSent {
		// buffer 走 After（dropRewrite 只属于 Observe）：fail_closed 的 503 能赶在
		// 首字节前写出，block 也能回滚 6 个 SSE 头。
		dec, err := s.eng.After(s.context(), surface, meta)
		if err != nil {
			status, typ, message := guardrailErrorResponse(err)
			slog.Error("guardrail streaming buffer post_call failed",
				"error", err, "request_id", meta.RequestID, "route", meta.Route)
			emitGuardrailEngineError(meta, err)
			finalStatus = status
			s.fail(status, typ, message)
			return finalStatus, err
		}
		emitGuardrailDecisionEvents(meta, dec)
		if dec == nil {
			s.release()
			return finalStatus, nil
		}
		// 流式固定 block_only：mask 不是能写进 Outcome 的结论（原文本照常流出）。
		if dec.Action != guardrail.ActionMask {
			s.writeOutcomeHeader(dec.Action)
		}
		switch dec.Action {
		case guardrail.ActionBlock:
			finalStatus = http.StatusBadRequest
			s.block(dec)
		case guardrail.ActionError:
			finalStatus = http.StatusServiceUnavailable
			s.fail(http.StatusServiceUnavailable, guardrailUnavailableType, msgGuardrailUnavailable)
		case guardrail.ActionMask:
			// 流式固定 block_only：改写丢弃，原文本照常流出，只告警一次（§对账第 6 条）。
			s.warnDroppedRewrite(dec)
			s.release()
		default:
			s.release()
		}
		return finalStatus, nil
	}

	// observe（含超限降级）：结论只写 guardrail_runs / 日志 / webhook，不改客户端内容，
	// 也绝不写 X-AIGate-Guardrail-Outcome（判据是入口是否 buffer，不是 Decision）。
	dec, err := s.eng.Observe(s.context(), surface, meta)
	if err != nil {
		slog.Error("guardrail streaming observe failed",
			"error", err, "request_id", meta.RequestID, "route", meta.Route)
		emitGuardrailEngineError(meta, err)
		s.release()
		return finalStatus, nil
	}
	emitGuardrailDecisionEvents(meta, dec)
	s.release()
	return finalStatus, nil
}

// metaForResponse 把请求侧 Meta 折成响应侧 Meta（post_call / response）。
func metaForResponse(m guardrail.Meta) guardrail.Meta {
	m.Event = guardrail.EventPostCall
	m.InputType = "response"
	return m
}

// streamTexts 返回累积文本；没有累加器时返回 nil。
func (s *guardrailSink) streamTexts() []string {
	if s.acc == nil {
		return nil
	}
	return s.acc.Texts()
}

// streamSurface 把 SSE 累积文本折成响应侧 Surface。
//
// v1 流式固定 block_only（§对账第 6 条），sink 从不经 ApplyDecision 回写，
// Bytes 也不参与下发：原始 SSE 字节由 sink 的 buf 或真实 writer 自己管。
// 这里只提供引擎所需的 Units / Messages 视图，两个 Apply* 仍做长度校验，
// 这样万一将来接入改写也不会静默错位。
type streamSurface struct {
	route    string
	units    []guardrail.TextUnit
	messages []guardrail.Message
}

func newStreamSurface(route string, texts []string, messages []guardrail.Message) guardrail.Surface {
	units := make([]guardrail.TextUnit, 0, len(texts))
	for i, text := range texts {
		units = append(units, guardrail.TextUnit{
			Path: "texts." + strconv.Itoa(i), Text: text, Role: "assistant",
		})
	}
	return &streamSurface{route: route, units: units, messages: messages}
}

func (s *streamSurface) Route() string                 { return s.route }
func (s *streamSurface) Units() []guardrail.TextUnit   { return s.units }
func (s *streamSurface) Messages() []guardrail.Message { return s.messages }
func (s *streamSurface) Bytes() ([]byte, error)        { return nil, nil }
func (s *streamSurface) ApplyMask(masked []string) error {
	if len(masked) != len(s.units) {
		return fmt.Errorf("%w: streaming mask length mismatch", guardrail.ErrInvalidConfig)
	}
	return nil
}
func (s *streamSurface) ApplyMessages(rows []guardrail.Message) error {
	if len(rows) != len(s.messages) {
		return fmt.Errorf("%w: streaming messages length mismatch", guardrail.ErrInvalidConfig)
	}
	return nil
}

// Abort 在内层流程以错误收尾时调用：丢弃失败尝试的缓冲、保留内层的错误响应。
//
// 语义（设计 §响应侧接入点「内层流程以错误收尾时调用 Abort(原错误)」）：
//   - 内层已经写出错误响应（statusCode >= 400）时，**保留**该响应并只切到直通，
//     后续 Commit 不再跑 After（aborted 标记），错误体原样到达客户端；
//   - 否则丢弃缓冲、切换直通并复位待发状态：内层随后写出的 httpx.WriteError
//     会立即下发，客户端不会看到失败尝试留下的半截成功响应。
//
// 两种顺序都必须安全：先写错误再 Abort（设计描述的顺序），以及先 Abort 再写错误
// （降级循环当前的实际顺序）。前者若清空缓冲会吞掉错误体，是 Task 20 的陷阱。
func (s *guardrailSink) Abort(err error) {
	if err != nil {
		slog.Debug("guardrail sink aborted",
			"error", err, "request_id", s.meta.RequestID, "route", s.meta.Route)
	}
	s.aborted = true
	s.streamBuffer = false
	if s.rewriter != nil {
		s.rewriter.Discard()
	}
	if s.headerSent {
		// 头部已下发：只能丢弃未下发的缓冲。
		s.buf.Reset()
		return
	}
	// 内层已明确写出错误响应：保留它，只切到直通，不重置状态。
	if s.wroteHeader && s.statusCode >= http.StatusBadRequest {
		s.buffer = false
		return
	}
	s.buf.Reset()
	s.buffer = false
	s.wroteHeader = false
	s.statusCode = 0
}

// abortGuardrailSink 是内层降级/重试循环调用 Abort 的唯一入口（设计 §5.4：
// 「上游中途失败时由入口层调 sink.Abort(err) 丢弃缓冲内容」）。
// 未启用护栏时 w 是普通 ResponseWriter，这里是空操作，行为逐字不变。
func abortGuardrailSink(w http.ResponseWriter, err error) {
	if s, ok := w.(*guardrailSink); ok {
		s.Abort(err)
	}
}

// release 把缓冲内容按原状态码下发给真实 writer；直通模式下等价于补写残留缓冲。
func (s *guardrailSink) release() {
	if !s.headerSent {
		s.buffer = false
		s.ensureHeader(s.statusOr())
	}
	if s.buf.Len() > 0 {
		body := s.buf.Bytes()
		// 非流式响应在这里做整串令牌还原：不依赖 Surface.Units() 的覆盖面，
		// 也不碰 ApplyDecision 的通道互斥。流式已由 rewriter 在写出层处理。
		if s.detok != nil && !s.meta.Stream {
			if repl, changed := s.detok.ReplaceJSONBytes(body); changed {
				body = repl
			}
		}
		_, _ = s.w.Write(body)
		s.buf.Reset()
	}
}

// replaceBody 用脱敏后的响应体替换缓冲内容（仍等 release 统一下发）。
func (s *guardrailSink) replaceBody(body []byte) {
	s.buf.Reset()
	s.buf.Write(body)
}

// block 写出阻断响应：清掉内层已设置的 SSE 头，再写 §5.6 的错误体。
func (s *guardrailSink) block(dec *guardrail.Decision) {
	s.buf.Reset()
	if s.headerSent {
		// 已下发字节后无法改判（流式直通走不到这里，防御性记一条）。
		slog.Error("guardrail block requested after response was sent",
			"request_id", s.meta.RequestID, "route", s.meta.Route)
		return
	}
	s.clearStreamingHeaders()
	s.writeErrorResponse(http.StatusBadRequest, guardrailErrorDetail{
		Type:          guardrailViolationType,
		Message:       guardrailBlockedMessage(dec),
		GuardrailName: firstGuardrailName(dec),
		GuardrailKind: firstGuardrailKind(dec),
		Stage:         string(guardrail.EventPostCall),
		Categories:    decisionCategories(dec),
	})
	s.headerSent = true
}

// fail 丢弃缓冲并直接写出错误响应（500 / 503 收尾）。
func (s *guardrailSink) fail(status int, typ, message string) {
	s.buf.Reset()
	if s.headerSent {
		slog.Error("guardrail failure after response was sent",
			"request_id", s.meta.RequestID, "route", s.meta.Route, "status", status)
		return
	}
	s.clearStreamingHeaders()
	s.writeOutcomeHeader(guardrail.ActionError)
	s.writeErrorResponse(status, guardrailErrorDetail{Type: typ, Message: message})
	s.headerSent = true
}

// writeErrorResponse 走可选的错误体通道（Anthropic 入口要自己的错误形态）。
func (s *guardrailSink) writeErrorResponse(status int, d guardrailErrorDetail) {
	if s.writeError != nil {
		s.writeError(s.w, status, d)
		return
	}
	writeGuardrailError(s.w, status, d)
}

// clearStreamingHeaders 删除内层流式路径在 WriteHeader 之前设置的响应头。
func (s *guardrailSink) clearStreamingHeaders() {
	h := s.Header()
	for _, key := range sseRollbackHeaders {
		h.Del(key)
	}
}

// writeOutcomeHeader 写最终裁决头：判据是「入口是否 buffer」，不是 Meta.Stream，
// 也不是 Observe 返回的 Decision——只有非流式与流式 buffer 的结论在首字节前确定。
func (s *guardrailSink) writeOutcomeHeader(action guardrail.Action) {
	if (s.meta.Stream && !s.streamBuffer) || s.headerSent {
		return
	}
	setGuardrailOutcomeHeader(s.Header(), action)
}

// warnDroppedRewrite 在流式 buffer 下丢弃改写时只告警一次（observe 的同类告警在引擎里）。
func (s *guardrailSink) warnDroppedRewrite(dec *guardrail.Decision) {
	slog.Warn("guardrail mask rewrite dropped in streaming block_only mode",
		"guardrail", firstGuardrailName(dec), "kind", firstGuardrailKind(dec),
		"stage", string(guardrail.EventPostCall),
		"request_id", s.meta.RequestID, "model", s.meta.Model, "dropped_rewrite", true)
}

// context 返回 Commit 里跑 After 用的上下文。
func (s *guardrailSink) context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// deferUsage 登记一次推迟提交的用量记账（Commit 时按最终状态码提交）。
func (s *guardrailSink) deferUsage(submit func(status int)) {
	s.pendingUsage = append(s.pendingUsage, submit)
}

// flushPendingUsage 按最终状态码提交全部推迟的用量记录（每个只提交一次）。
func (s *guardrailSink) flushPendingUsage(status int) {
	pending := s.pendingUsage
	s.pendingUsage = nil
	for _, submit := range pending {
		submit(status)
	}
}

// isSuccessStatus 报告状态码是否为 2xx。
func isSuccessStatus(code int) bool { return code >= 200 && code < 300 }
