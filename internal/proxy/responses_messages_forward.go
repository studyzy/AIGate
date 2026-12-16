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

// 本文件：Responses 入口 × anthropic-messages 上游的 messages 路线（compat_options.responses_route=messages）。
//
// 与 chat 转换路线的区别：直接把 Responses 请求翻译成 Anthropic Messages 请求，因此能保留
// system、思考块（含签名，跨轮回放）、自定义工具（apply_patch 等）与工具结果中的图片；
// 上游 SSE 由 messagesStreamConverter 翻译回 Responses 事件。
//
// 同步与后台两条路径共用 runMessagesStream：它负责首字节前重试、签名失效重试、空闲超时，
// 并把翻译后的帧交给调用方提供的 sink（写客户端或丢弃）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/routemetrics"
)

const (
	// messagesSSEMaxLine 是单行 SSE 的上限（大段工具参数 / 思考签名可能很长）。
	messagesSSEMaxLine = 64 << 20
	// messagesErrorBodyLimit 是读取上游错误体的上限。
	messagesErrorBodyLimit = 1 << 20
	// codeContextLengthExceeded 让 Codex 自动压缩历史后重试（而不是直接报错）。
	codeContextLengthExceeded = "context_length_exceeded"
)

// messagesRetryBackoff 是首字节前重试的等待时长（越界取最后一个）。
var messagesRetryBackoff = []time.Duration{time.Second, 3 * time.Second}

// messagesUpstreamError 是首字节前上游给出的错误（尚未向客户端写任何内容）。
type messagesUpstreamError struct {
	status int
	body   []byte
}

// messagesStreamRun 是一次 messages 路线执行的结果。
type messagesStreamRun struct {
	conv *messagesStreamConverter
	// upstreamErr 非空表示首字节前失败（HTTP 错误状态），调用方可原样回写。
	upstreamErr *messagesUpstreamError
	// connectErr 非空表示首字节前连接失败（重试耗尽）。
	connectErr error
	// convertErr 非空表示请求转换失败（客户端错误）。
	convertErr error
}

// messagesFrameSink 接收翻译后的 Responses SSE 帧。
type messagesFrameSink func(frames [][]byte)

// forwardViaMessages 是同步 messages 路线：流式客户端逐帧写出，非流式客户端返回终态 JSON。
//
// 返回的 outcome 里 committed 表示已经向客户端写出过字节——调用方据此决定还能不能换模型。
func (h *Handler) forwardViaMessages(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	resolved *model.Resolved,
	reqBody map[string]any,
	requestedModel string,
	isStream bool,
	start time.Time,
	state *responsesStatefulInput,
	ctx context.Context,
) attemptOutcome {
	respID := newResponsesID()
	if respID == "" {
		httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
		return attemptOutcome{committed: true}
	}
	var flusher http.Flusher
	if isStream {
		f, ok := w.(http.Flusher)
		if !ok {
			httpx.WriteError(w, http.StatusInternalServerError, msgStreamNotSupported)
			return attemptOutcome{committed: true}
		}
		flusher = f
	}
	committed := false
	sink := func(frames [][]byte) {
		if !isStream || len(frames) == 0 {
			return
		}
		if !committed {
			committed = true
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
		}
		for _, f := range frames {
			_, _ = w.Write(f)
		}
		flusher.Flush()
	}

	run := h.runMessagesStream(ctx, resolved, reqBody, requestedModel, respID, state.store,
		upstreamHeaders(r, resolved), sink)
	switch {
	case run.convertErr != nil:
		httpx.WriteError(w, http.StatusBadRequest, run.convertErr.Error())
		return attemptOutcome{committed: true}
	case run.connectErr != nil:
		slog.Error("messages upstream connect error", "error", run.connectErr, "model", resolved.ModelID)
		failure := classifyUpstreamError(ctx, 0, run.connectErr)
		if failure.retryable && !committed {
			// 首字节之前的连接失败：交给调用方决定是否换模型（不记账——没有任何计费依据）。
			return attemptOutcome{failure: &failure, err: run.connectErr}
		}
		h.logUsage(ctx, key, resolved, nil, http.StatusBadGateway, start)
		httpx.WriteError(w, http.StatusBadGateway, msgUpstreamConnect)
		return attemptOutcome{committed: true}
	case run.upstreamErr != nil:
		failure := upstreamFailure{
			retryable: provider.IsRetryableStatus(run.upstreamErr.status),
			status:    run.upstreamErr.status,
		}
		if failure.retryable && !committed && fallbackEnabled(resolved) {
			return attemptOutcome{failure: &failure}
		}
		h.logUsage(ctx, key, resolved, nil, run.upstreamErr.status, start)
		h.writeMessagesUpstreamError(w, run, isStream, sink)
		return attemptOutcome{committed: true}
	}

	conv := run.conv
	statusCode := http.StatusOK
	if conv.outcome == messagesOutcomeFailed {
		statusCode = http.StatusBadGateway
	}
	if conv.terminal != nil && conv.outcome != messagesOutcomeFailed {
		h.persistMessagesState(r.Context(), key, respID, state, requestedModel, reqBody, conv)
	}
	h.logUsage(ctx, key, resolved, conv.providerUsage(), statusCode, start)
	if isStream {
		return attemptOutcome{committed: true}
	}
	body, err := json.Marshal(conv.terminal)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
		return attemptOutcome{committed: true}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(body)
	return attemptOutcome{committed: true}
}

// writeMessagesUpstreamError 回写首字节前的上游错误。
//
// 上下文超限在流式下改为 response.failed（code=context_length_exceeded）：Codex 据此自动
// 压缩历史后重试；以 HTTP 400 回写则只会把原始错误展示给用户，会话就此卡住。
func (h *Handler) writeMessagesUpstreamError(w http.ResponseWriter, run *messagesStreamRun, isStream bool, sink messagesFrameSink) {
	upstream := run.upstreamErr
	if isStream && isContextLengthError(upstream.body) {
		sink(run.conv.failWithCode(innermostErrorMessage(upstream.body), codeContextLengthExceeded))
		return
	}
	body := upstream.body
	if len(body) == 0 || !json.Valid(body) {
		if encoded, err := json.Marshal(openAIErrorBody(upstreamStatusMessage(upstream.status), upstream.status)); err == nil {
			body = encoded
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(upstream.status)
	_, _ = w.Write(body)
}

// persistMessagesState 落库终态（只在上游自行收尾时调用，中断/失败不落库，口径同 persistResponsesStream）。
func (h *Handler) persistMessagesState(
	ctx context.Context,
	key *model.APIKey,
	respID string,
	state *responsesStatefulInput,
	requestedModel string,
	reqBody map[string]any,
	conv *messagesStreamConverter,
) {
	if !state.store {
		return
	}
	body, err := json.Marshal(conv.terminal)
	if err != nil {
		slog.Error("marshal messages terminal response failed", "error", err, "response_id", respID)
		return
	}
	items := buildResponsesItemsSnapshot(state.history, reqBody, conv.sortedOutput())
	h.persistResponsesState(ctx, key, respID, state, requestedModel, items, body)
}

// runResponseBackgroundMessages 是 messages 路线的后台执行：帧全部丢弃，只落终态。
func (h *Handler) runResponseBackgroundMessages(
	ctx context.Context,
	persist context.Context,
	bg *responsesBackgroundRequest,
	start time.Time,
) {
	run := h.runMessagesStream(ctx, bg.resolved, bg.reqBody, bg.requestedModel, bg.respID, true,
		bg.customHeaders, func([][]byte) {})
	fail := func(reason string) {
		h.finishResponseBackground(persist, bg.respID, model.ResponseStateStatusFailed, reason,
			nil, failedResponseBody(bg.respID, reason))
	}
	switch {
	case run.convertErr != nil:
		fail(run.convertErr.Error())
		return
	case run.connectErr != nil:
		fail(msgUpstreamConnect)
		return
	case run.upstreamErr != nil:
		fail(upstreamStatusMessage(run.upstreamErr.status))
		return
	}
	conv := run.conv
	h.logUsage(ctx, bg.key, bg.resolved, conv.providerUsage(), http.StatusOK, start)
	body, err := json.Marshal(conv.terminal)
	if err != nil || conv.terminal == nil {
		fail(msgResponsesInvalidUpstream)
		return
	}
	if conv.outcome == messagesOutcomeFailed {
		reason := msgResponsesInvalidUpstream
		if e, ok := conv.terminal["error"].(map[string]any); ok {
			if m, _ := e["message"].(string); m != "" {
				reason = m
			}
		}
		h.finishResponseBackground(persist, bg.respID, model.ResponseStateStatusFailed, reason, nil, body)
		return
	}
	items := marshalResponseItems(buildResponsesItemsSnapshot(bg.state.history, bg.reqBody, conv.sortedOutput()))
	h.finishResponseBackground(persist, bg.respID, responsesStatusOf(conv.terminal), "", items, body)
}

// runMessagesStream 执行一次 messages 路线调用。
//
// 重试口径：只在**尚未向 sink 写出任何内容**时重试——连接失败 / 429 / 5xx / 529 最多
// compat.max_retries 次；400 且错误提到思考签名时，丢弃全部历史思考块后再试一次
// （跨模型或跨账号回放的签名会被上游判无效）。一旦写出内容，后续错误只能以 response.failed 收尾。
func (h *Handler) runMessagesStream(
	ctx context.Context,
	resolved *model.Resolved,
	reqBody map[string]any,
	requestedModel, respID string,
	store bool,
	headers map[string]string,
	sink messagesFrameSink,
) *messagesStreamRun {
	compat := resolved.Compat
	cleanMessagesHistory(reqBody)
	opts := messagesConvertOptions{upstreamModel: resolved.ModelID, compat: compat}
	// 首字节前的重试统一交给 provider 层（L1）：ctx 里的重试预算来自 compat_options.max_retries。
	// 本层只保留两条**语义性**重试：思考签名失效（丢弃历史思考块再试一次）与
	// 「上游在产出内容前断流」（换一次连接），两者都不属于可用性问题。
	ctx = provider.WithRetryBudget(ctx, compat.MaxRetries)
	clientStreaming, _ := reqBody["stream"].(bool)
	signatureRetried := false
	for {
		conversion, err := convertResponsesToMessages(reqBody, opts)
		if err != nil {
			return &messagesStreamRun{convertErr: err}
		}
		body, err := json.Marshal(conversion.body)
		if err != nil {
			return &messagesStreamRun{convertErr: errResponsesInvalidBody}
		}
		conv := newMessagesStreamConverter(conversion.tools, requestedModel, respID, store)
		am := h.beginAttemptMetrics(ctx, resolved, clientStreaming)
		attemptSink := sink
		if clientStreaming && am != nil {
			attemptSink = func(frames [][]byte) {
				if len(frames) > 0 {
					am.markFirstWrite()
				}
				sink(frames)
			}
		}
		resp, err := provider.OpenAnthropicMessagesStream(ctx, resolved.APIKey, resolved.URL, body, headers)
		if err != nil {
			am.finish(attemptHealthOutcome(0, err, false, ctx))
			return &messagesStreamRun{conv: conv, connectErr: err}
		}
		if resp.StatusCode >= http.StatusBadRequest {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, messagesErrorBodyLimit))
			_ = resp.Body.Close()
			outcome := attemptHealthOutcome(resp.StatusCode, nil, true, ctx)
			if !signatureRetried && resp.StatusCode == http.StatusBadRequest && isThinkingSignatureError(errBody) {
				am.finish(outcome)
				signatureRetried = true
				opts.stripAllThinking = true
				slog.Warn("messages upstream rejected thinking signature, retrying without history thinking",
					"model", resolved.ModelID)
				continue
			}
			am.finish(outcome)
			return &messagesStreamRun{conv: conv, upstreamErr: &messagesUpstreamError{status: resp.StatusCode, body: errBody}}
		}
		retry := h.pumpMessagesStream(ctx, resp, conv, compat, attemptSink)
		var outcome routemetrics.Outcome
		switch {
		case ctx.Err() == context.Canceled:
			// 客户端取消不归咎上游健康度。
			outcome = routemetrics.OutcomeNeutral
		case retry || conv.outcome == messagesOutcomeFailed || (ctx.Err() != nil && !conv.finished()):
			// 流中断（含产出内容前断流、空闲超时、读错误）计入失败。
			outcome = routemetrics.OutcomeFailure
		default:
			outcome = attemptHealthOutcome(http.StatusOK, nil, true, ctx)
		}
		am.finish(outcome)
		if retry && ctx.Err() == nil && sleepCtx(ctx, time.Second) {
			slog.Warn("messages upstream stream broke before content, retrying", "model", resolved.ModelID)
			continue
		}
		if retry {
			// 重试耗尽：sink 尚未收到任何帧（被缓存的 created 已随断流丢弃），用新翻译器补发完整的失败终态。
			conv = newMessagesStreamConverter(conversion.tools, requestedModel, respID, store)
			sink(conv.interrupt("upstream stream ended before any content"))
		}
		if conversion.thinkingDropped > 0 || conversion.imagesMoved > 0 {
			slog.Debug("messages conversion adjusted history", "thinking_kept", conversion.thinkingKept,
				"thinking_dropped", conversion.thinkingDropped, "images_moved", conversion.imagesMoved)
		}
		return &messagesStreamRun{conv: conv}
	}
}

// pumpMessagesStream 解析上游 SSE 并把翻译后的帧交给 sink。
// 返回 true 表示上游在产出任何内容之前断流（可安全重试；此时未向 sink 写出任何帧）。
func (h *Handler) pumpMessagesStream(
	ctx context.Context,
	resp *http.Response,
	conv *messagesStreamConverter,
	compat model.CompatOptions,
	sink messagesFrameSink,
) bool {
	defer resp.Body.Close()
	idle := time.Duration(compat.StreamIdleTimeoutSeconds) * time.Second
	var timedOut atomic.Bool
	var watchdog *time.Timer
	if idle > 0 {
		watchdog = time.AfterFunc(idle, func() {
			timedOut.Store(true)
			_ = resp.Body.Close()
		})
		defer watchdog.Stop()
	}
	// 首个有内容的帧之前先缓存（message_start 等），便于断流时重试而客户端无感知。
	var held [][]byte
	emit := func(frames [][]byte) {
		if len(frames) == 0 {
			return
		}
		if !conv.producedContent && !conv.finished() {
			held = append(held, frames...)
			return
		}
		if len(held) > 0 {
			frames = append(held, frames...)
			held = nil
		}
		sink(frames)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), messagesSSEMaxLine)
	for scanner.Scan() {
		if watchdog != nil {
			watchdog.Reset(idle)
		}
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var event map[string]any
		if json.Unmarshal(payload, &event) != nil {
			continue
		}
		emit(conv.push(event))
		if conv.finished() {
			return false
		}
	}
	if conv.finished() {
		return false
	}
	if !conv.producedContent && ctx.Err() == nil && !timedOut.Load() {
		return true
	}
	message := "upstream stream ended unexpectedly"
	switch {
	case timedOut.Load():
		message = "upstream stream idle timeout"
	case ctx.Err() != nil:
		message = "request cancelled"
	case scanner.Err() != nil:
		message = "upstream stream read error: " + scanner.Err().Error()
	}
	emit(conv.interrupt(message))
	return false
}

// retryableStatus 报告上游状态码是否值得在首字节前重试。
func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

func retryBackoff(attempt int) time.Duration {
	if attempt >= len(messagesRetryBackoff) {
		return messagesRetryBackoff[len(messagesRetryBackoff)-1]
	}
	return messagesRetryBackoff[attempt]
}

// sleepCtx 等待 d；ctx 先结束时返回 false。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// isThinkingSignatureError 识别「历史思考块签名无效」类 400。
func isThinkingSignatureError(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "signature") && strings.Contains(lower, "thinking")
}

// isContextLengthError 识别上下文超限错误（含上游网关多层包裹的形态）。
func isContextLengthError(body []byte) bool {
	lower := strings.ToLower(innermostErrorMessage(body) + " " + string(body))
	return strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "input length too long") ||
		strings.Contains(lower, "context_length_exceeded")
}

// innermostErrorMessage 逐层展开 {"error":{"message":"<json>"}} 形态，取最内层 message。
func innermostErrorMessage(body []byte) string {
	text := string(body)
	for depth := 0; depth < 4; depth++ {
		var envelope struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(text), &envelope) != nil || envelope.Error.Message == "" {
			break
		}
		text = envelope.Error.Message
	}
	if text == "" {
		return "upstream request failed"
	}
	return text
}
