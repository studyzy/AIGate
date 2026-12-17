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

package callback

// 本文件实现数据面的边缘采集中间件：只拦三条推理入口，tee 请求体前缀后还原完整 body，
// 包装 ResponseWriter 累积响应（含 SSE 原始帧）并记录首字节时刻；请求结束后把
// ctx 收集器中的结构化事实与报文合并成一条 Event 投递给 Sink。
// 采集与投递失败都不影响数据面响应。

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"aigate/internal/piimask"
)

const (
	// MaxCapturedBodyBytes 是单侧（请求或响应）正文的采集上限，与 httpx.MaxBodyBytes 一致。
	MaxCapturedBodyBytes = 1 << 20
	// RequestIDHeader 是与 requestlog 共用的请求 ID 响应头。
	RequestIDHeader = "X-AIGate-Request-Id"
	// TraceIDHeader 允许客户端指定 Langfuse trace id（用于跨系统关联）。
	TraceIDHeader = "X-Langfuse-Trace-Id"
	// SessionIDHeader 允许客户端把多轮请求聚合到同一 Langfuse session。
	SessionIDHeader = "X-Langfuse-Session-Id"
)

// capturedPaths 是唯一会被采集的推理入口（POST + 精确路径），其余一律直通。
var capturedPaths = map[string]struct{}{
	"/v1/chat/completions": {},
	"/v1/messages":         {},
	"/v1/responses":        {},
}

// traceIDPattern 是 Langfuse trace id 允许的字符集与长度。
var traceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Middleware 包装 next：命中推理入口时采集并投递一条 Event，否则原样直通。
func Middleware(next http.Handler, sink Sink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !shouldCapture(r) {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now().UTC()

		// 请求 ID 复用更外层已生成的 ID；当前 callback 在 requestlog 外层，
		// 通常由本层生成并供 requestlog 复用，保证请求日志行与 Langfuse trace 可对账。
		id := w.Header().Get(RequestIDHeader)
		if id == "" {
			id = newID()
			w.Header().Set(RequestIDHeader, id)
		}
		traceID := id
		if v := strings.TrimSpace(r.Header.Get(TraceIDHeader)); traceIDPattern.MatchString(v) {
			traceID = v
		}
		sessionID := clip(strings.TrimSpace(r.Header.Get(SessionIDHeader)), 200)

		// 读请求体前缀后拼回完整 body，超限的请求仍由数据面判为 413。
		original := r.Body
		prefix, err := io.ReadAll(io.LimitReader(original, MaxCapturedBodyBytes+1))
		if err != nil {
			slog.Warn("callback: read request body prefix failed", "error", err)
		}
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(prefix), original))
		truncated := len(prefix) > MaxCapturedBodyBytes
		// 先保留完整 prefix，掩码之后再截断（与 requestlog 一致：先掩码后截断）。

		meta := parseRequestMeta(prefix)
		c := &collector{}
		// 日志掩码：护栏命中区间通过 ctx 里的 Recorder 汇集。本中间件在 requestlog 外层，
		// 先装 Recorder，内层 requestlog 发现已有就复用同一个。
		r = r.WithContext(piimask.WithRecorder(r.Context(), piimask.NewRecorder()))
		cw := &captureWriter{w: w, statusCode: http.StatusOK}
		next.ServeHTTP(cw, r.WithContext(withCollector(r.Context(), c)))
		end := time.Now().UTC()

		// 掩码在任何内容组装之前完成：Input/Output 都不得落原文。
		if rec := piimask.RecorderFrom(r.Context()); rec != nil {
			prefix = []byte(rec.Apply(string(prefix)))
			if cw.buf.Len() > 0 {
				masked := rec.Apply(cw.buf.String())
				cw.buf.Reset()
				cw.buf.WriteString(masked)
			}
		}
		if len(prefix) > MaxCapturedBodyBytes {
			prefix = prefix[:MaxCapturedBodyBytes]
		}

		facts, attempts, ok := c.snapshot()
		if !ok {
			// 未走到记账点（鉴权失败、配额拒绝等）：不产生 trace。
			return
		}

		// 状态码以客户端实际看到的为准；handler 未写头时才回退记账事实。
		statusCode := cw.statusCode
		if !cw.wroteHeader && facts.StatusCode != 0 {
			statusCode = facts.StatusCode
		}
		// 请求体超限截断或非 JSON 时 body 里的 stream 不可靠，按响应头补判：
		// SSE 响应一律视为流式，否则整段可解析的 SSE 会被丢弃。
		stream := meta.stream || strings.HasPrefix(cw.Header().Get("Content-Type"), "text/event-stream")
		output := buildOutput(r.URL.Path, stream, cw.buf.Bytes())
		if output == nil && cw.buf.Len() > 0 {
			// 响应正文存在但重建失败：事件照发，仅告警，便于定位上游格式变化。
			slog.Warn("callback: reconstruct output failed", "path", r.URL.Path)
		}
		e := Event{
			ID:                traceID,
			RequestID:         id,
			Start:             start,
			End:               end,
			CompletionAt:      cw.firstWrite,
			Path:              r.URL.Path,
			Stream:            stream,
			ModelRequested:    meta.model,
			ModelResolved:     facts.ModelResolved,
			Provider:          facts.Provider,
			APIKeyID:          facts.APIKeyID,
			UserID:            facts.UserID,
			GroupID:           facts.GroupID,
			EndUser:           clip(endUser(meta.user, facts.UserID), 200),
			SessionID:         sessionID,
			StatusCode:        statusCode,
			BillingStatusCode: facts.StatusCode,
			LatencyMS:         facts.LatencyMS,
			Attempts:          attempts,
			Input:             prefix,
			Output:            output,
			Truncated:         truncated || cw.truncated,
			Usage:             facts.Usage,
		}
		if e.LatencyMS == 0 {
			e.LatencyMS = int(end.Sub(start).Milliseconds())
		}
		if statusCode >= http.StatusBadRequest {
			e.Error = errorMessage(statusCode, cw.buf.Bytes())
		} else if facts.StatusCode >= http.StatusBadRequest {
			// 已输出部分 SSE 后上游中断：客户端看到 200，记账点为 4xx/5xx。
			// SSE 正文不是 JSON，errorMessage 会回退状态文本。
			e.Error = errorMessage(facts.StatusCode, cw.buf.Bytes())
		}
		sink.Submit(e)
	})
}

// shouldCapture 判断是否为「POST + 三条推理入口」。
func shouldCapture(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	_, ok := capturedPaths[r.URL.Path]
	return ok
}

// requestMeta 是能从请求体直接解析出的元信息。
type requestMeta struct {
	model  string
	stream bool
	user   string
}

// parseRequestMeta 尽力解析 model / stream / user（OpenAI 的 user 或 Anthropic 的 metadata.user_id）。
func parseRequestMeta(body []byte) requestMeta {
	var v struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		User     string `json:"user"`
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(body, &v)
	user := strings.TrimSpace(v.User)
	if user == "" {
		user = strings.TrimSpace(v.Metadata.UserID)
	}
	return requestMeta{model: strings.TrimSpace(v.Model), stream: v.Stream, user: user}
}

// endUser 决定 Langfuse 的 user_id：请求体用户优先，否则用网关用户 ID。
func endUser(fromBody string, gatewayUserID uint) string {
	if fromBody != "" {
		return fromBody
	}
	if gatewayUserID != 0 {
		return strconv.FormatUint(uint64(gatewayUserID), 10)
	}
	return ""
}

// errorMessage 从错误响应体提取 error.message；失败用状态文本兜底。
func errorMessage(status int, body []byte) string {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &v) == nil && v.Error.Message != "" {
		return v.Error.Message
	}
	if t := http.StatusText(status); t != "" {
		return t
	}
	return "request failed"
}

// clip 截断字符串到 n 字节上限内的最后一个 rune 边界（session id 等短字段用），避免切坏 UTF-8。
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// captureWriter 包装 ResponseWriter：透传语义的同时累积响应正文到上限，并记录首字节时刻。
type captureWriter struct {
	w           http.ResponseWriter
	statusCode  int
	wroteHeader bool
	firstWrite  time.Time
	buf         bytes.Buffer
	truncated   bool
}

func (cw *captureWriter) Header() http.Header { return cw.w.Header() }

func (cw *captureWriter) WriteHeader(code int) {
	if cw.wroteHeader {
		return
	}
	cw.wroteHeader = true
	cw.statusCode = code
	cw.w.WriteHeader(code)
}

func (cw *captureWriter) Write(p []byte) (int, error) {
	if !cw.wroteHeader {
		cw.WriteHeader(http.StatusOK)
	}
	if len(p) > 0 && cw.firstWrite.IsZero() {
		cw.firstWrite = time.Now().UTC()
	}
	cw.accumulate(p)
	return cw.w.Write(p)
}

// Flush 透传 http.Flusher 语义给底层（流式 SSE 需要）。
// 尚未写头时 Flush 会隐式发送 200，这里同步状态，保证客户端可见状态码一致。
func (cw *captureWriter) Flush() {
	if !cw.wroteHeader {
		cw.WriteHeader(http.StatusOK)
	}
	if f, ok := cw.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 供 http.ResponseController 取得底层 ResponseWriter。
func (cw *captureWriter) Unwrap() http.ResponseWriter { return cw.w }

// accumulate 累积到上限后只置 truncated、不再追加；空写入不改变状态。
func (cw *captureWriter) accumulate(p []byte) {
	if cw.truncated || len(p) == 0 {
		return
	}
	remaining := MaxCapturedBodyBytes - cw.buf.Len()
	if len(p) > remaining {
		cw.buf.Write(p[:remaining])
		cw.truncated = true
		return
	}
	cw.buf.Write(p)
}
