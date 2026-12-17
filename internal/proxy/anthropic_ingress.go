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

// 本文件实现 Anthropic Messages 协议的入站管线（POST /v1/messages）：
//   - 鉴权：x-api-key 优先，其次 Authorization: Bearer；错误恒为 Anthropic 风格；
//   - 双路径分派（design D1）：
//       anthropic-messages 上游 → 原生直通（仅替换 model、施加密钥 max_tokens 上限）；
//       其余上游               → Anthropic 请求转 OpenAI、OpenAI 响应/SSE 回译；
//   - 复用既有「密钥鉴权 → 模型解析 → 四级配额（全局→模型→用户→密钥）→ max_tokens 上限」链（prepareForward）。
//   - 护栏（设计 §5.2）：pre_call 在原始 Anthropic body 上执行，mask/剥离 metadata 后
//     重建 rawBody → openAIBody → rewrittenBody；响应侧由 guardrailSink 的 After 接入。
//     Engine 为 nil 时上述步骤全部跳过，未启用护栏的部署行为完全不变。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aigate/internal/callback"
	"aigate/internal/event"
	"aigate/internal/guardrail"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/quota"
	"aigate/internal/routemetrics"
)

const (
	// anthropicMessagesPath 是 Anthropic Messages 上游路径。
	anthropicMessagesPath = "/v1/messages"
	// defaultAnthropicVersion 是入站未携带 anthropic-version 头时的缺省版本。
	defaultAnthropicVersion = "2023-06-01"

	// 上游超时：非流式 5 分钟、流式 30 分钟（design 风险 3）。
	anthropicUpstreamTimeout = 5 * time.Minute
	anthropicStreamTimeout   = 30 * time.Minute

	// 直通流转发时的读取缓冲大小。
	anthropicStreamCopyBuffer = 32 * 1024

	// guardrailAnthropicRoute 是护栏 Meta 的入口标识（设计 §5.2）。
	guardrailAnthropicRoute = "anthropic.messages"
)

// Anthropic 入站专用错误文案与错误类型（通用文案在 errors.go）。
const (
	msgMaxTokensRequired       = "max_tokens is required"
	msgInvalidUpstreamResponse = "invalid upstream response"

	kindAuthenticationError = "authentication_error"
	kindInvalidRequestError = "invalid_request_error"
	kindRateLimitError      = "rate_limit_error"
	kindAPIError            = "api_error"
)

// --- 鉴权与错误响应 ---

// authKeyAnthropic 优先 x-api-key，其次 Authorization: Bearer；失败写出 401 authentication_error。
// 已过期密钥同样按「无效凭据」口径拒绝（不暴露过期状态）。
func (h *Handler) authKeyAnthropic(w http.ResponseWriter, r *http.Request) *model.APIKey {
	token := strings.TrimSpace(r.Header.Get("x-api-key"))
	if token == "" {
		token = extractBearerToken(r)
	}
	if token == "" {
		writeAnthropicError(w, http.StatusUnauthorized, kindAuthenticationError, msgMissingAPIKey)
		return nil
	}
	key, err := h.store.GetAPIKeyByTokenHash(r.Context(), model.HashToken(token))
	if err != nil || !key.Enabled {
		writeAnthropicError(w, http.StatusUnauthorized, kindAuthenticationError, msgInvalidAPIKey)
		return nil
	}
	if rejectExpiredKey(r.Context(), h.store, key, time.Now()) {
		writeAnthropicError(w, http.StatusUnauthorized, kindAuthenticationError, msgInvalidAPIKey)
		return nil
	}
	return key
}

// writeAnthropicError 输出 {"type":"error","error":{"type":kind,"message":msg}}。
func writeAnthropicError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": kind, "message": message},
	})
}

// anthropicErrorKindForStatus 把 HTTP 状态码映射为 Anthropic 错误类型：
// 401→authentication_error；400→invalid_request_error；429→rate_limit_error；
// 其余 4xx→invalid_request_error；5xx→api_error。
func anthropicErrorKindForStatus(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return kindAuthenticationError
	case status == http.StatusBadRequest:
		return kindInvalidRequestError
	case status == http.StatusTooManyRequests:
		return kindRateLimitError
	case status >= http.StatusInternalServerError:
		return kindAPIError
	case status >= http.StatusBadRequest:
		return kindInvalidRequestError
	default:
		return kindAPIError
	}
}

// ingressKind 标识当前请求属于哪条数据面入口，决定错误信封与上游协议守卫。
type ingressKind int

const (
	ingressChat ingressKind = iota
	ingressResponses
	ingressAnthropic
	ingressDecisions
	ingressSystemOne
)

// ingressFormat 返回请求所属的入口格式。以 ServeMux 记录的路由模式为准，
// 回退到路径比较（直接调用 handler 的场景）。
//
// 决策入口与 Responses 入口同样使用 OpenAI 风格错误信封，故只有 Anthropic
// 需要单独分支；但类型必须分得出来，否则 chat 入口的协议守卫无从判断。
func ingressFormat(r *http.Request) ingressKind {
	path := r.URL.Path
	if r.Pattern != "" {
		path = r.Pattern
		if i := strings.IndexByte(path, ' '); i >= 0 {
			path = path[i+1:]
		}
	}
	switch path {
	case anthropicMessagesPath:
		return ingressAnthropic
	case "/v1/responses", "/responses":
		return ingressResponses
	case "/v1/decisions", "/decisions":
		return ingressDecisions
	case "/v1/systemone", "/systemone":
		return ingressSystemOne
	default:
		return ingressChat
	}
}

// isAnthropicIngressRoute 判断当前请求是否命中 /v1/messages 路由。
// 以 ServeMux 记录的路由模式为准，回退到路径比较（直接调用 handler 的场景）。
func isAnthropicIngressRoute(r *http.Request) bool {
	if r.Pattern != "" {
		return strings.HasSuffix(r.Pattern, anthropicMessagesPath)
	}
	return r.URL.Path == anthropicMessagesPath
}

// writeIngressError 按当前路由写出错误：/v1/messages 用 Anthropic 风格，其余沿用统一错误体。
// 与 /v1/chat/completions 的既有行为保持一致（该路由走 httpx.WriteError 分支）。
func (h *Handler) writeIngressError(w http.ResponseWriter, r *http.Request, status int, message string) {
	if isAnthropicIngressRoute(r) {
		writeAnthropicError(w, status, anthropicErrorKindForStatus(status), message)
		return
	}
	httpx.WriteError(w, status, message)
}

// writeIngressQuotaExceeded 写出配额超限响应：/v1/messages 用 Anthropic 风格（rate_limit_error），
// 其余沿用既有 OpenAI 风格错误体；两条分支都带 Retry-After 头与配置的状态码。
// 响应后发出 quota.exceeded 事件（key/resolved 提供事件维度字段）。
func (h *Handler) writeIngressQuotaExceeded(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	resolved *model.Resolved,
	st quota.Status,
) {
	if !isAnthropicIngressRoute(r) {
		h.writeQuotaExceeded(w, key, resolved, st)
		return
	}
	msg := msgUserQuotaExceeded
	switch st.Kind {
	case "global":
		msg = msgGlobalQuotaExceeded
	case "model":
		msg = msgModelQuotaExceeded
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(st.RetryAfter)))
	writeAnthropicError(w, h.quotaExceededStatus, kindRateLimitError, msg)
	emitQuotaExceeded(key, resolved, st)
}

// --- 主处理 ---

func (h *Handler) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// 1. 密钥鉴权（x-api-key 优先，其次 Bearer）。
	key := h.authKeyAnthropic(w, r)
	if key == nil {
		return
	}

	// 2. 读取请求体（上限 -max-request-body-mb，见 readRequestBody）。
	rawBody, err := h.readRequestBody(r)
	if err != nil {
		if errors.Is(err, httpx.ErrBodyTooLarge) {
			writeAnthropicError(w, http.StatusRequestEntityTooLarge, kindInvalidRequestError, msgBodyTooLarge)
			return
		}
		writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, msgReadRequestBody)
		return
	}

	// 3. 解析 JSON（未知字段保留在 map 中，不做严格拒绝）。
	var reqBody map[string]any
	if err := json.Unmarshal(rawBody, &reqBody); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, msgInvalidJSON)
		return
	}

	// 4. Anthropic 语义校验：model 必填、max_tokens 必填且 > 0。
	requestedModel := extractRequestedModel(reqBody)
	if requestedModel == "" {
		writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, msgModelRequired)
		return
	}
	if n, ok := anthJSONInt(reqBody["max_tokens"]); !ok || n <= 0 {
		writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, msgMaxTokensRequired)
		return
	}

	// 5. 转换为 OpenAI 兼容请求体（错误文案沿用转换器）。
	openAIBody, err := anthropicRequestToOpenAI(rawBody)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, err.Error())
		return
	}

	// 6. 模型解析 → 配额检查 → max_tokens 上限 → body 重写。
	resolved, rewrittenBody, ok := h.prepareForward(w, r, key, openAIBody, KindChat)
	if !ok {
		return
	}
	isStream, _ := reqBody["stream"].(bool)

	// 密钥限流准入（设计 §5.4a）：用 prepareForward 改写后的 OpenAI 形状 body 计算预留，
	// 排在护栏 pre_call 之前；超限已写出 Anthropic 风格 429，直接返回。
	st, ok := h.admitKeyRateLimit(w, r, key, resolved, openAIBody, KindChat)
	if !ok {
		return
	}
	r = r.WithContext(withRateLimitState(r.Context(), st))
	defer st.refundUnsettled()

	// 7. 护栏 pre_call（设计 §5.2）：引擎为 nil 时原样返回，后续路径与接入前一致。
	pre, ok := h.runAnthropicPreCall(w, r, key, resolved, reqBody,
		rawBody, rewrittenBody, openAIBody, isStream)
	if !ok {
		return
	}

	// 8. 按上游类型分派：Anthropic 上游直通用入站原始 body（保真 cache_control 等）。
	//    两条路径都经 fallback 循环：首字节写出之前，上游不可用时换下一个候选模型。
	//    sink 挂在循环之外：非流式在此只累积 body，循环返回后由 Commit 统一跑 post_call。
	if h.guardrails == nil {
		h.forwardAnthropicWithFallback(w, r, key, resolved, pre.rawBody, pre.rewrittenBody,
			pre.openAIBody, isStream, start, anthropicInboundHeaders(r), KindChat)
		return
	}
	sink := newGuardrailSink(&anthropicGuardrailErrorWriter{w: w}, h.guardrails, pre.meta)
	sink.ctx = r.Context()
	sink.SetDetokenizer(h.guardrails.DetokenizerFor(r.Context(), pre.meta, pre.producedTokens))
	h.forwardAnthropicWithFallback(sink, r, key, resolved, pre.rawBody, pre.rewrittenBody,
		pre.openAIBody, isStream, start, anthropicInboundHeaders(r), KindChat)
	_ = sink.Commit(newAnthropicResponseSurface)
}

// --- 护栏接入（设计 §5.2） ---

// anthropicPreCallResult 是 pre_call 之后的转发材料与响应侧要复用的 Meta。
type anthropicPreCallResult struct {
	rawBody        []byte
	rewrittenBody  []byte
	openAIBody     map[string]any
	meta           guardrail.Meta
	producedTokens int
}

// runAnthropicPreCall 在 prepareForward 之后、forwardAnthropicWithFallback 之前执行。
//
// 返回值 ok=false 表示已写出响应、调用方必须 return。引擎为 nil 时原样返回入参，
// 调用方走原有路径，行为与未接入护栏完全一致。
func (h *Handler) runAnthropicPreCall(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	primary *model.Resolved,
	reqBody map[string]any,
	rawBody, rewrittenBody []byte,
	openAIBody map[string]any,
	isStream bool,
) (anthropicPreCallResult, bool) {
	out := anthropicPreCallResult{rawBody: rawBody, rewrittenBody: rewrittenBody, openAIBody: openAIBody}
	if h.guardrails == nil {
		return out, true
	}
	meta := guardrail.Meta{
		RequestID:        guardrailRequestID(w),
		Route:            guardrailAnthropicRoute,
		Event:            guardrail.EventPreCall,
		InputType:        "request",
		Stream:           isStream,
		APIKeyID:         key.ID,
		UserID:           key.UserID,
		GroupID:          key.GroupID,
		Model:            primary.ModelID,
		ServiceModelName: primary.ServiceModelName,
		ServiceModelID:   primary.ServiceModelID,
		Guardrails:       namedGuardrailsFromBody(reqBody),
		SessionID:        sessionIDFrom(r, reqBody),
	}
	out.meta = meta

	// 读取点名（只点名启用，无关闭键）后剥离控制键：直通路径原样转发 rawBody，
	// 不剥离就会把 metadata.guardrails 发给只接受 user_id 的 Anthropic 上游。
	// session_id 只从 metadata 内剥离（不动顶层）。
	stripped := guardrail.StripGuardrailMetadata(reqBody)
	if guardrail.StripSessionIDMetadata(reqBody) {
		stripped = true
	}
	surface := guardrail.NewAnthropicRequestSurface(reqBody)
	// logging_only 的请求副本在 pre_call 之后投递（§5.5）：defer 覆盖 block/error
	// 等全部提前返回，被拒绝的请求也只跑请求侧；副本只含字符串。
	defer submitGuardrailRequestLogCopy(h.guardrails, meta, reqBody)
	dec, err := h.guardrails.Before(r.Context(), surface, meta)
	if err != nil {
		status, _, message := guardrailErrorResponse(err)
		slog.Warn("guardrail pre_call failed",
			"error", err, "request_id", meta.RequestID, "route", meta.Route, "status", status)
		emitGuardrailEngineError(meta, err)
		if !isStream {
			setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
		}
		writeAnthropicError(w, status, anthropicErrorKindForStatus(status), message)
		return anthropicPreCallResult{}, false
	}

	setGuardrailNamesHeader(w.Header(), dec)
	emitGuardrailDecisionEvents(meta, dec)
	if !isStream && dec != nil {
		setGuardrailOutcomeHeader(w.Header(), dec.Action)
	}

	if dec != nil && dec.Action == guardrail.ActionBlock {
		writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, guardrailBlockedMessage(dec))
		return anthropicPreCallResult{}, false
	}
	// 护栏自身失败且 fail_closed：不能落到末尾按 allow 放行，否则未脱敏内容直送上游。
	if dec != nil && dec.Action == guardrail.ActionError {
		slog.Warn("guardrail pre_call unavailable, failing closed",
			"request_id", meta.RequestID, "route", meta.Route,
			"guardrail", firstGuardrailName(dec))
		emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
			requestID:     meta.RequestID,
			guardrailName: firstGuardrailName(dec),
			kind:          firstGuardrailKind(dec),
			stage:         string(guardrail.EventPreCall),
			model:         meta.Model,
			errorType:     errorTypeEvaluateFailed,
		})
		if !isStream {
			setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
		}
		writeAnthropicError(w, http.StatusServiceUnavailable,
			anthropicErrorKindForStatus(http.StatusServiceUnavailable),
			fmt.Sprintf("%s: %s", msgGuardrailUnavailable, firstGuardrailName(dec)))
		return anthropicPreCallResult{}, false
	}

	masked := dec != nil && dec.Action == guardrail.ActionMask
	if masked {
		if err := guardrail.ApplyDecision(surface, dec); err != nil {
			slog.Error("guardrail pre_call rewrite rejected",
				"error", err, "request_id", meta.RequestID)
			emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
				requestID: meta.RequestID, stage: string(guardrail.EventPreCall),
				model: meta.Model, errorType: errorTypeRewriteFailed,
			})
			if !isStream {
				setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
			}
			writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, msgGuardrailRewriteError)
			return anthropicPreCallResult{}, false
		}
	}

	// mask 回写与 metadata 剥离都会改 reqBody：三个 body 必须由新 rawBody 依次重派生，
	// 否则直通路径发原文、转换路径发的还是 prepareForward 预生成的旧字节。
	if masked || stripped {
		raw, openAI, rewritten, err := h.rebuildAnthropicBodies(surface, key, primary)
		if err != nil {
			// 转换失败按 fail_closed 返回 400，不允许带着未脱敏内容继续转发。
			slog.Error("guardrail anthropic body rebuild rejected",
				"error", err, "request_id", meta.RequestID)
			emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
				requestID: meta.RequestID, stage: string(guardrail.EventPreCall),
				model: meta.Model, errorType: errorTypeRewriteFailed,
			})
			if !isStream {
				setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
			}
			writeAnthropicError(w, http.StatusBadRequest, kindInvalidRequestError, msgGuardrailRewriteError)
			return anthropicPreCallResult{}, false
		}
		out.rawBody, out.openAIBody, out.rewrittenBody = raw, openAI, rewritten
	}
	out.producedTokens = decisionProducedTokens(dec)
	return out, true
}

// rebuildAnthropicBodies 按设计 §5.2 的顺序重建三个 body：
// 脱敏后的 rawBody → anthropicRequestToOpenAI → rewriteBodyForTarget。
//
// 转换函数返回 nil（或错误）时必须拒绝转发：nil body 传给 provider 会发空请求体，
// 得到一个无声的 400。错误细节只进日志，对外文案恒为英文短句。
func (h *Handler) rebuildAnthropicBodies(
	surface guardrail.Surface,
	key *model.APIKey,
	primary *model.Resolved,
) ([]byte, map[string]any, []byte, error) {
	rawBody, err := surface.Bytes()
	if err != nil {
		return nil, nil, nil, err
	}
	if rawBody == nil {
		return nil, nil, nil, errors.New("guardrail rewrite produced no body")
	}
	openAIBody, err := anthropicRequestToOpenAI(rawBody)
	if err != nil {
		return nil, nil, nil, err
	}
	if openAIBody == nil {
		return nil, nil, nil, errors.New("guardrail conversion produced no body")
	}
	rewritten := h.rewriteBodyForTarget(openAIBody, key, primary)
	if rewritten == nil {
		return nil, nil, nil, errors.New("guardrail body rewrite produced no body")
	}
	return rawBody, openAIBody, rewritten, nil
}

// newAnthropicResponseSurface 是 Anthropic 非流式响应侧 Surface 的构造器。
// 返回 nil Surface 表示「不是 JSON 对象」：Commit 原样放行、不拦截。
func newAnthropicResponseSurface(body []byte) (guardrail.Surface, error) {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil
	}
	if parsed == nil {
		return nil, nil
	}
	return guardrail.NewAnthropicResponseSurface(parsed), nil
}

// anthropicGuardrailErrorWriter 把 sink 写出的护栏错误体转成 Anthropic 风格。
//
// sink 保持单一职责（不给单个入口加错误格式钩子），适配器只包住 real writer：
// Header/WriteHeader/Write/Flush/Unwrap 全透传，因此请求日志中间件、SSE 头回滚与
// post_call 结论头都不受影响。只认 error.type 以 guardrail_ 开头的 OpenAI 风格
// 错误体（§5.6 的 guardrail_violation / guardrail_unavailable），其余响应逐字透传。
type anthropicGuardrailErrorWriter struct {
	w      http.ResponseWriter
	status int
}

var (
	_ http.ResponseWriter                       = (*anthropicGuardrailErrorWriter)(nil)
	_ http.Flusher                              = (*anthropicGuardrailErrorWriter)(nil)
	_ interface{ Unwrap() http.ResponseWriter } = (*anthropicGuardrailErrorWriter)(nil)
)

func (a *anthropicGuardrailErrorWriter) Header() http.Header { return a.w.Header() }

func (a *anthropicGuardrailErrorWriter) WriteHeader(code int) {
	a.status = code
	a.w.WriteHeader(code)
}

func (a *anthropicGuardrailErrorWriter) Write(p []byte) (int, error) {
	message, ok := anthropicGuardrailErrorMessage(p)
	if !ok {
		return a.w.Write(p)
	}
	kind := anthropicErrorKindForStatus(a.status)
	body, err := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": kind, "message": message},
	})
	if err != nil {
		return a.w.Write(p)
	}
	// 与 writeAnthropicError 的 json.Encoder.Encode 一样以换行收尾。
	if _, err := a.w.Write(append(body, '\n')); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (a *anthropicGuardrailErrorWriter) Flush() {
	if f, ok := a.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *anthropicGuardrailErrorWriter) Unwrap() http.ResponseWriter { return a.w }

// anthropicGuardrailErrorMessage 识别护栏错误体并拼出对外 message（护栏名 + 原因），
// 文案里不出现命中内容或 reason 原文（§安全要求 3）。
func anthropicGuardrailErrorMessage(body []byte) (string, bool) {
	var parsed struct {
		Type  string `json:"type"`
		Error *struct {
			Type          string `json:"type"`
			Message       string `json:"message"`
			GuardrailName string `json:"guardrail_name"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false
	}
	// Anthropic 原生错误体带顶层 type:"error"，不是本适配器的目标。
	if parsed.Type == "error" || parsed.Error == nil ||
		!strings.HasPrefix(parsed.Error.Type, "guardrail_") {
		return "", false
	}
	message := parsed.Error.Message
	if message == "" {
		message = msgGuardrailBlocked
	}
	if name := parsed.Error.GuardrailName; name != "" && !strings.Contains(message, name) {
		message = fmt.Sprintf("%s: %s", message, name)
	}
	return message, true
}

// anthropicInboundHeaders 取出必须原样透传给 Anthropic 上游的入站协议头。
//
// 直通路径的保真契约包含这两个头：anthropic-version 决定上游按哪版协议解释请求体，
// anthropic-beta 决定 cache_control 等 beta 能力是否生效，丢任何一个都会让行为偏离客户端预期。
func anthropicInboundHeaders(r *http.Request) map[string]string {
	out := map[string]string{"anthropic-version": anthropicVersionOrDefault(r)}
	if beta := strings.TrimSpace(r.Header.Get("anthropic-beta")); beta != "" {
		out["anthropic-beta"] = beta
	}
	return out
}

// forwardAnthropicWithFallback 在 Anthropic 入口按 L1 重试 → L3 fallback 的顺序尝试候选模型。
//
// 不变式：只要已经向客户端写出过字节，就绝不换模型（流式换模型会产生两个起始事件）。
func (h *Handler) forwardAnthropicWithFallback(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	primary *model.Resolved,
	rawBody, rewrittenBody []byte,
	openAIBody map[string]any,
	isStream bool,
	start time.Time,
	inboundHeaders map[string]string,
	kind IngressKind,
) {
	ctx := r.Context()
	chain := h.fallbackChainFor(ctx, key, primary, openAIBody, kind)
	tried := map[uint]bool{}
	sel := &fallbackSelection{}
	st := rateLimitStateFromContext(ctx)
	reserved := int64(0)
	if st != nil {
		reserved = st.reserve()
	}

	for attempt := 0; ; attempt++ {
		// 候选选择处同时占用上游桶；被限流跳过的候选也已标记进 tried（预检与失败语义一致）。
		target := h.nextAttemptTarget(ctx, chain, tried, sel, reserved)
		if target == nil {
			// 一次尝试都没发出、且至少跳过过一个满的上游桶：回 429 而非既有 502。
			if !sel.attempted && sel.rateLimited {
				h.writeRateLimitExceeded(w, r, msgUpstreamRateLimit, sel.effectiveRetryAfter())
				return
			}
			abortGuardrailSink(w, nil)
			writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
			return
		}
		sel.attempted = true
		// 每次上游尝试开始时计数：失败尝试通常不经过记账点，只能在这里计入。
		callback.ObserveAttempt(ctx)
		// 响应头必须在首字节之前写：流式路线开始写 SSE 之后就没有机会再改了。
		setFallbackHeader(w, primary, target)

		attemptCtx := provider.WithRetryBudget(ctx, target.Compat.MaxRetries)
		if fallbackEnabled(target) || breakerEnabled(target) {
			attemptCtx = provider.WithDeferredUpstreamError(attemptCtx)
		}

		var outcome attemptOutcome
		if target.ModelType == model.ModelTypeAnthropic {
			outcome = h.anthropicPassthroughAttempt(w, attemptCtx, key, target, rawBody,
				primary.ServiceModelName, isStream, start, inboundHeaders)
		} else {
			// 换模型时按目标模型重新收敛输出预算：不同模型的窗口与上限不同。
			// 主模型被熔断跳过时第一次尝试就是兜底模型，所以判据是「是不是主模型」而不是循环次数。
			body := rewrittenBody
			if isFallbackTarget(primary, target) {
				body = h.rewriteBodyForTarget(openAIBody, key, target)
				if body == nil {
					// null body 传给 provider 会发出空请求体，得到无声的 400。
					slog.Error("anthropic fallback body rewrite failed",
						"error", "rewrite returned nil", "model", target.ModelID)
					abortGuardrailSink(w, nil)
					writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgInternalError)
					return
				}
			}
			// 回显口径统一为下游名（设计 §7）：与直通路径和 chat 路径一致，
			// 不再回显客户端请求里的原始拼写（大小写/别名差异会让同一入口两种口径）。
			outcome = h.openAIConversionAttempt(w, attemptCtx, key, target, body,
				primary.ServiceModelName, isStream, start)
		}

		h.observeAttempt(target, outcome)
		if outcome.shouldFallback() && h.nextFallbackTarget(chain, tried) != nil {
			slog.Warn("anthropic upstream unavailable, falling back",
				"model", target.ModelID, "status", outcome.failure.status,
				"error", outcome.failure.err, "attempt", attempt)
			if st != nil {
				st.refundUpstream()
			}
			continue
		}
		if outcome.err != nil && !outcome.committed {
			// 链已用尽（或该失败不可 fallback）且尚未写出任何字节：回写 502。
			// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
			abortGuardrailSink(w, outcome.err)
			writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
		}
		// 上游流中途失败（已写出字节）：缓冲由 sink 丢弃，内层照常按 committed 收尾。
		if outcome.err != nil && outcome.committed {
			abortGuardrailSink(w, outcome.err)
		}
		return
	}
}

// anthropicPassthroughAttempt 发起一次 Anthropic 直通尝试（失败时已按需写出错误响应）。
func (h *Handler) anthropicPassthroughAttempt(
	w http.ResponseWriter,
	ctx context.Context,
	key *model.APIKey,
	target *model.Resolved,
	inboundBody []byte,
	downstreamName string,
	isStream bool,
	start time.Time,
	inboundHeaders map[string]string,
) attemptOutcome {
	outBody, err := buildAnthropicPassthroughBody(inboundBody, target.ModelID, key.MaxTokens)
	if err != nil {
		slog.Error("anthropic passthrough body rewrite failed", "error", err, "model", target.ModelID)
		writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgInternalError)
		return attemptOutcome{committed: true}
	}
	url := strings.TrimRight(target.URL, "/") + anthropicMessagesPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(outBody))
	if err != nil {
		slog.Error("build anthropic passthrough request failed", "error", err, "model", target.ModelID)
		writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
		return attemptOutcome{committed: true}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", target.APIKey)
	for k, v := range inboundHeaders {
		req.Header.Set(k, v)
	}
	timeout := anthropicUpstreamTimeout
	if isStream {
		timeout = anthropicStreamTimeout
	}
	am := h.beginAttemptMetrics(ctx, target, isStream)
	outcome := routemetrics.OutcomeFailure
	defer func() { am.finish(outcome) }()

	resp, err := provider.DoSSRFProtectedRequest(req, timeout)
	if err != nil {
		outcome = attemptHealthOutcome(0, err, false, ctx)
		// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
		slog.Error("anthropic upstream request error", "error", err, "model", target.ModelID)
		failure := classifyUpstreamError(ctx, 0, err)
		return attemptOutcome{failure: &failure, err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest && provider.IsRetryableStatus(resp.StatusCode) {
		// 可用性问题（429/5xx）：把 body 读出来，交给调用方决定是否换模型。
		body, readErr := provider.ReadUpstreamBody(resp.Body)
		outcome = attemptHealthOutcome(resp.StatusCode, readErr, readErr == nil, ctx)
		failure := upstreamFailure{retryable: true, status: resp.StatusCode}
		if h.nextFallbackWritable(target) {
			return attemptOutcome{failure: &failure}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		// 护栏启用时推迟到 sink.Commit：post_call block 会把最终状态码改成 400。
		h.logUsageDeferred(ctx, w, key, target, anthropicUsageFromBody(body), resp.StatusCode, start)
		return attemptOutcome{committed: true}
	}

	// 非流式（或流式请求遇到上游错误）：原样回传响应体与状态码。
	if !isStream || resp.StatusCode >= http.StatusBadRequest {
		respBody, readErr := provider.ReadUpstreamBody(resp.Body)
		outcome = attemptHealthOutcome(resp.StatusCode, readErr, readErr == nil, ctx)
		if readErr != nil {
			slog.Error("read anthropic upstream response failed", "error", readErr, "model", target.ModelID)
			writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgInvalidUpstreamResponse)
			return attemptOutcome{committed: true}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		// 回显下游名（设计 §7）：只换 model 字段，其余字节与上游逐字一致。
		_, _ = w.Write(rewriteJSONModelField(respBody, downstreamName))
		h.logUsageDeferred(ctx, w, key, target, anthropicUsageFromBody(respBody), resp.StatusCode, start)
		return attemptOutcome{committed: true}
	}

	// 流式：SSE 头就绪后逐块转发，同时轻量扫描事件累积 usage。
	flusher, ok := w.(http.Flusher)
	if !ok {
		// 网关侧不支持流式，不归咎上游健康度。
		outcome = routemetrics.OutcomeNeutral
		writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgStreamNotSupported)
		return attemptOutcome{committed: true}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	// SSE 事件的 model 字段（message_start 里的 message.model）同样回显下游名。
	var out http.ResponseWriter = w
	echo := newSSEModelEchoWriter(w, flusher, downstreamName)
	if echo != nil {
		out = echo
	}
	out = observeFirstWrite(out, am)
	usage := &anthropicStreamUsage{}
	buf := make([]byte, anthropicStreamCopyBuffer)
	var streamErr error
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, writeErr := out.Write(chunk); writeErr != nil {
				streamErr = writeErr
				break
			}
			if echo != nil {
				echo.Flush()
			} else {
				flusher.Flush()
			}
			usage.observe(chunk)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				streamErr = readErr
			}
			break
		}
	}
	outcome = attemptHealthOutcome(resp.StatusCode, streamErr, streamErr == nil, ctx)
	if echo != nil {
		echo.Finish()
	}
	h.logUsageDeferred(ctx, w, key, target, usage.usage(), resp.StatusCode, start)
	return attemptOutcome{committed: true}
}

// nextFallbackWritable 报告该模型是否可能换到下一个候选（用于决定错误是回写还是留给循环）。
func (h *Handler) nextFallbackWritable(target *model.Resolved) bool {
	return fallbackEnabled(target)
}

// openAIConversionAttempt 发起一次「Anthropic 入口 × OpenAI 兼容上游」的尝试。
func (h *Handler) openAIConversionAttempt(
	w http.ResponseWriter,
	ctx context.Context,
	key *model.APIKey,
	target *model.Resolved,
	openAIBody []byte,
	downstreamName string,
	isStream bool,
	start time.Time,
) attemptOutcome {
	p := provider.GetProvider(target.ModelType)
	customHeaders := target.Compat.UpstreamHeaders

	if isStream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgStreamNotSupported)
			return attemptOutcome{committed: true}
		}
		tw := &translationWriter{
			anthropicStreamTranslator: newAnthropicStreamTranslator(w, flusher, downstreamName),
			w:                         w,
		}
		am := h.beginAttemptMetrics(ctx, target, true)
		outcome := routemetrics.OutcomeFailure
		defer func() { am.finish(outcome) }()
		result, statusCode, err := p.ChatCompletionStream(
			ctx, target.APIKey, target.URL, target.ModelID, openAIBody, observeFirstWrite(tw, am), flusher, customHeaders,
		)
		outcome = attemptHealthOutcome(statusCode, err, err == nil, ctx)
		if err != nil {
			failure := classifyUpstreamError(ctx, statusCode, err)
			if tw.Wrote() {
				// 已写出部分事件后中断：不补发收尾事件，让客户端感知到流不完整。
				slog.Error("upstream stream error after output", "error", err, "model", target.ModelID)
				abortGuardrailSink(w, err)
				h.logUsageDeferred(ctx, w, key, target, streamResultUsage(result), http.StatusBadGateway, start)
				return attemptOutcome{committed: true}
			}
			// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
			slog.Error("upstream stream error", "error", err, "model", target.ModelID)
			return attemptOutcome{failure: &failure, err: err}
		}
		if statusCode >= http.StatusBadRequest && !tw.Wrote() {
			failure := upstreamFailure{retryable: provider.IsRetryableStatus(statusCode), status: statusCode}
			if failure.retryable && fallbackEnabled(target) {
				return attemptOutcome{failure: &failure}
			}
			h.logUsageDeferred(ctx, w, key, target, streamResultUsage(result), statusCode, start)
			writeAnthropicError(w, statusCode, anthropicErrorKindForStatus(statusCode),
				upstreamStatusMessage(statusCode))
			return attemptOutcome{committed: true}
		}
		tw.Finish()
		h.logUsageDeferred(ctx, w, key, target, streamResultUsage(result), statusCode, start)
		return attemptOutcome{committed: true}
	}

	am := h.beginAttemptMetrics(ctx, target, false)
	outcome := routemetrics.OutcomeFailure
	defer func() { am.finish(outcome) }()
	result, statusCode, err := p.ChatCompletion(
		ctx, target.APIKey, target.URL, target.ModelID, openAIBody, customHeaders,
	)
	outcome = attemptHealthOutcome(statusCode, err, err == nil, ctx)
	if err != nil {
		failure := classifyUpstreamError(ctx, statusCode, err)
		// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
		slog.Error("upstream request error", "error", err, "model", target.ModelID)
		return attemptOutcome{failure: &failure, err: err}
	}
	if statusCode != http.StatusOK {
		failure := upstreamFailure{retryable: provider.IsRetryableStatus(statusCode), status: statusCode}
		if failure.retryable && fallbackEnabled(target) {
			return attemptOutcome{failure: &failure}
		}
		h.logUsageDeferred(ctx, w, key, target, completionResultUsage(result), statusCode, start)
		writeAnthropicError(w, statusCode, anthropicErrorKindForStatus(statusCode),
			upstreamStatusMessage(statusCode))
		return attemptOutcome{committed: true}
	}
	body, convErr := openAIResponseToAnthropic(result.Body, downstreamName)
	if convErr != nil {
		h.logUsageDeferred(ctx, w, key, target, completionResultUsage(result), http.StatusBadGateway, start)
		writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgInvalidUpstreamResponse)
		return attemptOutcome{committed: true}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	h.logUsageDeferred(ctx, w, key, target, completionResultUsage(result), http.StatusOK, start)
	return attemptOutcome{committed: true}
}

// --- 直通路径：anthropic-messages 上游 ---

// forwardAnthropicPassthrough 把入站 Anthropic 请求原样转发到 Anthropic 上游，并原样回传响应。
// 请求体仅两处修改：model 替换为解析命中的上游 ID；max_tokens 施加密钥上限。
func (h *Handler) forwardAnthropicPassthrough(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	resolved *model.Resolved,
	inboundBody []byte,
	isStream bool,
	start time.Time,
) {
	outBody, err := buildAnthropicPassthroughBody(inboundBody, resolved.ModelID, key.MaxTokens)
	if err != nil {
		slog.Error("anthropic passthrough body rewrite failed", "error", err, "model", resolved.ModelID)
		writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgInternalError)
		return
	}

	url := strings.TrimRight(resolved.URL, "/") + anthropicMessagesPath
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(outBody))
	if err != nil {
		slog.Error("build anthropic passthrough request failed", "error", err, "model", resolved.ModelID)
		writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", resolved.APIKey)
	req.Header.Set("anthropic-version", anthropicVersionOrDefault(r))
	if beta := strings.TrimSpace(r.Header.Get("anthropic-beta")); beta != "" {
		req.Header.Set("anthropic-beta", beta)
	}
	for k, v := range upstreamHeaders(r, resolved) {
		if req.Header.Get(k) == "" {
			req.Header.Set(k, v)
		}
	}

	timeout := anthropicUpstreamTimeout
	if isStream {
		timeout = anthropicStreamTimeout
	}
	resp, err := provider.DoSSRFProtectedRequest(req, timeout)
	if err != nil {
		// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
		slog.Error("anthropic upstream request error", "error", err, "model", resolved.ModelID)
		writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
		return
	}
	defer resp.Body.Close()

	// 非流式（或流式请求遇到上游错误）：原样回传响应体与状态码。
	if !isStream || resp.StatusCode >= http.StatusBadRequest {
		respBody, readErr := provider.ReadUpstreamBody(resp.Body)
		if readErr != nil {
			slog.Error("read anthropic upstream response failed", "error", readErr, "model", resolved.ModelID)
			writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgInvalidUpstreamResponse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
		h.logUsage(r.Context(), key, resolved, anthropicUsageFromBody(respBody), resp.StatusCode, start)
		return
	}

	// 流式：SSE 头就绪后逐块转发，同时轻量扫描事件累积 usage。
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgStreamNotSupported)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	usage := &anthropicStreamUsage{}
	buf := make([]byte, anthropicStreamCopyBuffer)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, writeErr := w.Write(chunk); writeErr != nil {
				break
			}
			flusher.Flush()
			usage.observe(chunk)
		}
		if readErr != nil {
			break
		}
	}
	h.logUsage(r.Context(), key, resolved, usage.usage(), resp.StatusCode, start)
}

// buildAnthropicPassthroughBody 复刻入站请求体，仅替换 model 并施加密钥 max_tokens 上限。
func buildAnthropicPassthroughBody(inboundBody []byte, upstreamModelID string, maxTokensLimit int) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(inboundBody, &req); err != nil {
		return nil, err
	}
	req["model"] = upstreamModelID
	if maxTokensLimit > 0 {
		if n, ok := anthJSONInt(req["max_tokens"]); ok {
			if n > maxTokensLimit {
				req["max_tokens"] = maxTokensLimit
			}
		} else if f, ok := req["max_tokens"].(float64); ok && f > float64(maxTokensLimit) {
			// 超大/非整数值（anthJSONInt 判非法）：同样收敛到上限，不留绕过口子。
			req["max_tokens"] = maxTokensLimit
		}
	}
	return json.Marshal(req)
}

// anthropicVersionOrDefault 返回入站 anthropic-version 头，缺省时回退默认版本。
func anthropicVersionOrDefault(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("anthropic-version")); v != "" {
		return v
	}
	return defaultAnthropicVersion
}

// --- 转换路径：OpenAI 兼容上游 ---

// forwardViaOpenAIConversion 把已转换为 OpenAI 格式的请求交给 provider 管线，
// 并把响应（或 SSE 事件流）回译为 Anthropic 格式。
func (h *Handler) forwardViaOpenAIConversion(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	resolved *model.Resolved,
	openAIBody []byte,
	isStream bool,
	start time.Time,
) {
	p := provider.GetProvider(resolved.ModelType)
	customHeaders := upstreamHeaders(r, resolved)
	ctx := r.Context()

	if isStream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeAnthropicError(w, http.StatusInternalServerError, kindAPIError, msgStreamNotSupported)
			return
		}
		tw := &translationWriter{
			anthropicStreamTranslator: newAnthropicStreamTranslator(w, flusher, resolved.ServiceModelName),
			w:                         w,
		}
		result, statusCode, err := p.ChatCompletionStream(
			ctx,
			resolved.APIKey,
			resolved.URL,
			resolved.ModelID,
			openAIBody,
			tw,
			flusher,
			customHeaders,
		)
		if err != nil {
			// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
			slog.Error("upstream stream error", "error", err, "model", resolved.ModelID)
			// 未写出任何数据（如连接失败）：返回 502，与非流式语义一致；
			// 此时没有计费依据，不记。
			if !tw.Wrote() {
				writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
				return
			}
			// 已写出部分事件后中断：不补发收尾事件，让客户端感知到流不完整。
			// 记账完整性：上游已开始回包、客户端已收到一半内容，这次请求就是被消耗掉的，
			// 必须落库（金额按已抓到的 usage 计算；未收到 usage 帧时为 0，但行不能丢）。
			h.logUsage(ctx, key, resolved, streamResultUsage(result), http.StatusBadGateway, start)
			return
		}
		if statusCode >= http.StatusBadRequest && !tw.Wrote() {
			h.logUsage(ctx, key, resolved, streamResultUsage(result), statusCode, start)
			writeAnthropicError(
				w,
				statusCode,
				anthropicErrorKindForStatus(statusCode),
				upstreamStatusMessage(statusCode),
			)
			return
		}
		tw.Finish()
		h.logUsage(ctx, key, resolved, streamResultUsage(result), statusCode, start)
		return
	}

	result, statusCode, err := p.ChatCompletion(
		ctx,
		resolved.APIKey,
		resolved.URL,
		resolved.ModelID,
		openAIBody,
		customHeaders,
	)
	if err != nil {
		// 错误细节只进日志，不回显给调用方（避免泄漏内网地址/拓扑）。
		slog.Error("upstream request error", "error", err, "model", resolved.ModelID)
		writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgUpstreamConnect)
		return
	}
	if statusCode != http.StatusOK {
		h.logUsage(ctx, key, resolved, completionResultUsage(result), statusCode, start)
		writeAnthropicError(w, statusCode, anthropicErrorKindForStatus(statusCode), upstreamStatusMessage(statusCode))
		return
	}
	body, err := openAIResponseToAnthropic(result.Body, resolved.ServiceModelName)
	if err != nil {
		h.logUsage(ctx, key, resolved, completionResultUsage(result), http.StatusBadGateway, start)
		writeAnthropicError(w, http.StatusBadGateway, kindAPIError, msgInvalidUpstreamResponse)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	h.logUsage(ctx, key, resolved, completionResultUsage(result), http.StatusOK, start)
}

// translationWriter 让流式翻译器可作为 http.ResponseWriter 传给 provider
// （Header/WriteHeader 透传底层，Write 交给翻译器）。
type translationWriter struct {
	*anthropicStreamTranslator
	w http.ResponseWriter
}

func (tw *translationWriter) Header() http.Header  { return tw.w.Header() }
func (tw *translationWriter) WriteHeader(code int) { tw.w.WriteHeader(code) }

// upstreamStatusMessage 是上游非 200 时的错误文案。
func upstreamStatusMessage(statusCode int) string {
	return fmt.Sprintf("upstream returned status %d", statusCode)
}

// completionResultUsage 返回非流式结果中的用量（结果为 nil 时返回 nil）。
func completionResultUsage(result *provider.CompletionResult) *provider.Usage {
	if result == nil {
		return nil
	}
	return result.Usage
}

// streamResultUsage 返回流式结果中的用量（结果为 nil 时返回 nil）。
func streamResultUsage(result *provider.StreamResult) *provider.Usage {
	if result == nil {
		return nil
	}
	return result.Usage
}

// --- 用量解析（直通路径） ---

// anthropicUsageFields 是 Anthropic usage 对象中的四个 token 字段，外加上游自报成本。
type anthropicUsageFields struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	// Cost 上游自报的本次请求成本；缺省或 <=0 视为未报。
	Cost *float64 `json:"cost"`
}

// toProviderUsage 组装记账口径的用量；统一走 provider.NewAnthropicUsage，避免两处口径漂移。
// NewAnthropicUsage 的签名与 provider 侧共用，自报成本在此处补上。
func (u anthropicUsageFields) toProviderUsage() *provider.Usage {
	usage := provider.NewAnthropicUsage(u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens)
	// 上游报 0 视为未报，与「完全没报」同口径。
	if u.Cost != nil && *u.Cost > 0 {
		usage.ReportedCost = u.Cost
	}
	return usage
}

// anthropicUsageFromBody 从非流式 Anthropic 响应体中解析 usage；无 usage 时返回 nil。
func anthropicUsageFromBody(body []byte) *provider.Usage {
	var parsed struct {
		Usage *anthropicUsageFields `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Usage == nil {
		return nil
	}
	return parsed.Usage.toProviderUsage()
}

// anthropicStreamUsage 从 Anthropic SSE 事件流中累积 usage：
// message_start.message.usage 提供 input/cache 计数，message_delta.usage 提供 output_tokens。
type anthropicStreamUsage struct {
	buf    []byte
	fields anthropicUsageFields
	seen   bool
}

// observe 接收一段任意切分的 SSE 字节，按行解析出完整事件。
func (u *anthropicStreamUsage) observe(p []byte) {
	u.buf = append(u.buf, p...)
	for {
		idx := bytes.IndexByte(u.buf, '\n')
		if idx < 0 {
			return
		}
		line := strings.TrimSuffix(string(u.buf[:idx]), "\r")
		u.buf = u.buf[idx+1:]
		u.observeLine(line)
	}
}

// observeLine 解析单行 SSE：仅关注 data: 行中的 message_start / message_delta 事件。
func (u *anthropicStreamUsage) observeLine(line string) {
	rest, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return
	}
	data := strings.TrimSpace(rest)
	if data == "" || data == "[DONE]" {
		return
	}
	var event struct {
		Type    string `json:"type"`
		Message *struct {
			Usage map[string]any `json:"usage"`
		} `json:"message"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return
	}
	switch event.Type {
	case "message_start":
		if event.Message != nil {
			u.apply(event.Message.Usage)
		}
	case "message_delta":
		u.apply(event.Usage)
	}
}

// apply 就出现的字段覆盖累积值（字段缺失时保留旧值）。
func (u *anthropicStreamUsage) apply(usage map[string]any) {
	if usage == nil {
		return
	}
	if n, ok := anthJSONInt(usage["input_tokens"]); ok {
		u.fields.InputTokens = n
		u.seen = true
	}
	if n, ok := anthJSONInt(usage["output_tokens"]); ok {
		u.fields.OutputTokens = n
		u.seen = true
	}
	if n, ok := anthJSONInt(usage["cache_read_input_tokens"]); ok {
		u.fields.CacheReadInputTokens = n
		u.seen = true
	}
	if n, ok := anthJSONInt(usage["cache_creation_input_tokens"]); ok {
		u.fields.CacheCreationInputTokens = n
		u.seen = true
	}
	// 自报成本只在新事件带了正数成本时覆盖，没带时保留已累积值（与 token 字段同口径）。
	if v, ok := usage["cost"].(float64); ok && v > 0 {
		u.fields.Cost = &v
	}
}

// usage 返回累积用量；流中从未出现任何 token 字段时返回 nil。
func (u *anthropicStreamUsage) usage() *provider.Usage {
	if !u.seen {
		return nil
	}
	return u.fields.toProviderUsage()
}
