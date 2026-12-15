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

// 本文件是数据面接入护栏的胶水（设计 §数据面调用顺序、§5.1、§5.6）：
//   - 构造 Meta（身份 + 形态），解析本次请求的 RequestID；
//   - 在 chat 入口执行 pre_call：剥离 metadata.guardrails、跑引擎、按裁决写错误或回写 body；
//   - 设置 X-AIGate-Guardrails / X-AIGate-Guardrail-Outcome 响应头；
//   - 按 §可观测性与事件投递 guardrail.* webhook 事件（绝不阻塞数据面）。
//
// Engine 为 nil 时本文件的所有步骤都被跳过，未启用护栏的部署行为完全不变。

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"aigate/internal/event"
	"aigate/internal/guardrail"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/requestlog"
)

// 护栏响应头（设计 §5.6）。
const (
	// guardrailNamesHeader 列出本次 pre_call 执行过的护栏名，逗号分隔、按护栏 ID 升序。
	guardrailNamesHeader = "X-AIGate-Guardrails"
	// guardrailOutcomeHeader 是结论确定时写出的最终裁决，取值与内部 Action 逐字一致。
	guardrailOutcomeHeader = "X-AIGate-Guardrail-Outcome"
)

// 护栏错误体的 type 取值（设计 §5.6 的状态码表）。
const (
	guardrailViolationType   = "guardrail_violation"
	guardrailUnavailableType = "guardrail_unavailable"
	unknownGuardrailType     = "unknown_guardrail"
)

// 护栏对外错误文案（恒英文）。
const (
	msgGuardrailBlocked      = "request blocked by guardrail"
	msgGuardrailUnavailable  = "guardrail unavailable"
	msgUnknownGuardrail      = "unknown guardrail"
	msgGuardrailRewriteError = "failed to apply guardrail rewrite"
)

// chatRoute 是 chat.completions 入口的路由标识（与设计 §5.1 的入口名一致）。
const chatRoute = "chat.completions"

// chatBodyRebuildHook 是测试钩子：非 nil 时替代 rewriteBodyForTarget 生成转发 body。
//
// 生产恒为 nil（零开销：一次包级变量读）。它存在的唯一理由是钉住
// 「rewriteBodyForTarget 返回 nil 必须拒绝转发」这条分支——该分支在 HTTP 层不可达，
// 因为 reqBody 来自 JSON 解析，map 里不可能出现不可序列化值（如 NaN/Inf/函数）。
var chatBodyRebuildHook func(reqBody map[string]any) []byte

// rebuildChatBody 生成转发 body：测试钩子优先，否则按目标模型重新收敛并序列化。
func (h *Handler) rebuildChatBody(reqBody map[string]any, key *model.APIKey, resolved *model.Resolved) []byte {
	if chatBodyRebuildHook != nil {
		return chatBodyRebuildHook(reqBody)
	}
	return h.rewriteBodyForTarget(reqBody, key, resolved)
}

// guardrailErrorDetail 是护栏错误体的补充字段，直接复用 httpx.ErrorDetail（设计 §5.6）。
// 用别名保留 guardrail_sink.go 的调用点写法不变。
type guardrailErrorDetail = httpx.ErrorDetail

// guardrailErrorBody 是 httpx.ErrorBody 的别名（同包白盒测试用它解析错误体）。
type guardrailErrorBody = httpx.ErrorBody

// writeGuardrailError 写出护栏错误响应：唯一写出口是 httpx.WriteGuardrailError，
// 它保留调用方传入的 Type（不强制成 "error"）。
func writeGuardrailError(w http.ResponseWriter, status int, d guardrailErrorDetail) {
	httpx.WriteGuardrailError(w, status, d)
	// post_call 的错误写回也经过这里（guardrailSink 不在本文件），补发对应事件。
	emitGuardrailResponseEvents(w, d)
}

// guardrailErrorResponse 把引擎返回的错误折成 §5.6 的状态码与错误体文案。
func guardrailErrorResponse(err error) (status int, typ, message string) {
	switch {
	case errors.Is(err, guardrail.ErrUnknownGuardrail):
		return http.StatusBadRequest, unknownGuardrailType, msgUnknownGuardrail
	case errors.Is(err, guardrail.ErrGuardrailUnavailable),
		errors.Is(err, guardrail.ErrInvalidConfig):
		// 配置非法导致无法执行同样是 503 guardrail_unavailable（§5.6）。
		return http.StatusServiceUnavailable, guardrailUnavailableType, msgGuardrailUnavailable
	default:
		return http.StatusInternalServerError, "error", msgInternalError
	}
}

// guardrailBlockedMessage 组装 block 裁决的对外文案：带上护栏名，便于调用方定位。
//
// 文案里不能出现命中内容或 reason 原文（§安全要求 3：错误体也是泄漏通道）。
func guardrailBlockedMessage(dec *guardrail.Decision) string {
	name := firstGuardrailName(dec)
	if name == "" {
		return msgGuardrailBlocked
	}
	return fmt.Sprintf("%s: %s", msgGuardrailBlocked, name)
}

// firstGuardrailName 返回本次裁决里第一条 block/mask/error 结果的护栏名。
func firstGuardrailName(dec *guardrail.Decision) string {
	if dec == nil {
		return ""
	}
	for _, r := range dec.Results {
		switch r.Action {
		case guardrail.ActionBlock, guardrail.ActionMask, guardrail.ActionError:
			return r.GuardrailName
		}
	}
	if len(dec.Results) > 0 {
		return dec.Results[0].GuardrailName
	}
	return ""
}

// firstGuardrailKind 返回 firstGuardrailName 对应结果的护栏类型（用于错误体与事件）。
func firstGuardrailKind(dec *guardrail.Decision) string {
	if dec == nil {
		return ""
	}
	for _, r := range dec.Results {
		switch r.Action {
		case guardrail.ActionBlock, guardrail.ActionMask, guardrail.ActionError:
			return r.Kind
		}
	}
	if len(dec.Results) > 0 {
		return dec.Results[0].Kind
	}
	return ""
}

// decisionCategories 汇总本次裁决命中结果的分类（去重、保序）。
func decisionCategories(dec *guardrail.Decision) []string {
	if dec == nil {
		return nil
	}
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	for _, r := range dec.Results {
		for _, c := range r.Categories {
			if _, dup := seen[c]; dup {
				continue
			}
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out
}

// executedGuardrailNames 返回本次执行的护栏名，按护栏 ID 升序（§5.6：并发执行下
// 「执行顺序」不确定，必须排序才能让响应头可复现）。
func executedGuardrailNames(dec *guardrail.Decision) []string {
	if dec == nil || len(dec.Results) == 0 {
		return nil
	}
	sorted := make([]guardrail.Result, len(dec.Results))
	copy(sorted, dec.Results)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].GuardrailID < sorted[j].GuardrailID })
	names := make([]string, 0, len(sorted))
	for _, r := range sorted {
		if r.GuardrailName == "" {
			continue
		}
		names = append(names, r.GuardrailName)
	}
	return names
}

// setGuardrailNamesHeader 写 X-AIGate-Guardrails。没有护栏执行时不写（§5.6）。
func setGuardrailNamesHeader(h http.Header, dec *guardrail.Decision) {
	names := executedGuardrailNames(dec)
	if len(names) == 0 {
		return
	}
	h.Set(guardrailNamesHeader, strings.Join(names, ","))
}

// setGuardrailOutcomeHeader 写 X-AIGate-Guardrail-Outcome；取值与内部 Action 逐字一致（§5.6）。
func setGuardrailOutcomeHeader(h http.Header, action guardrail.Action) {
	h.Set(guardrailOutcomeHeader, string(action))
}

// 护栏 webhook 事件的 error_type 取值（§可观测性与事件：guardrail.error 载荷补一个字段）。
const (
	errorTypeUnknownGuardrail = "unknown_guardrail"
	errorTypeUnavailable      = "guardrail_unavailable"
	errorTypeInvalidConfig    = "invalid_config"
	errorTypeRewriteFailed    = "rewrite_failed"
	errorTypeEvaluateFailed   = "evaluate_error"
	errorTypeInternal         = "internal_error"
)

// guardrailErrorType 把引擎错误折成事件里的 error_type。
func guardrailErrorType(err error) string {
	switch {
	case errors.Is(err, guardrail.ErrUnknownGuardrail):
		return errorTypeUnknownGuardrail
	case errors.Is(err, guardrail.ErrGuardrailUnavailable):
		return errorTypeUnavailable
	case errors.Is(err, guardrail.ErrInvalidConfig):
		return errorTypeInvalidConfig
	default:
		return errorTypeInternal
	}
}

// guardrailEventFields 是 webhook 事件 data 的字段集合（§可观测性与事件）。
// 全部为元数据，绝不含原文或被扫描的响应文本。
type guardrailEventFields struct {
	requestID     string
	guardrailName string
	kind          string
	stage         string
	model         string
	categories    []string
	errorType     string
}

// emitGuardrailEvent 组装并异步投递护栏事件：event.Emit 队列满即丢，绝不阻塞数据面。
func emitGuardrailEvent(typ string, f guardrailEventFields) {
	categories := append([]string(nil), f.categories...)
	if categories == nil {
		categories = []string{}
	}
	data := map[string]any{
		"request_id": f.requestID,
		"guardrail":  f.guardrailName,
		"kind":       f.kind,
		"stage":      f.stage,
		"model":      f.model,
		"categories": categories,
	}
	if typ == event.TypeGuardrailError {
		data["error_type"] = f.errorType
	}
	event.Emit(typ, data)
}

// emitGuardrailDecisionEvents 在裁决处发 block / flag / error 三类事件：
// 每条命中或失败的结果各发一次，载荷取 Meta 与 Result 的元数据。
func emitGuardrailDecisionEvents(meta guardrail.Meta, dec *guardrail.Decision) {
	if dec == nil {
		return
	}
	for _, r := range dec.Results {
		var typ, errorType string
		switch r.Action {
		case guardrail.ActionBlock:
			typ = event.TypeGuardrailBlocked
		case guardrail.ActionFlag:
			typ = event.TypeGuardrailFlagged
		case guardrail.ActionError:
			typ, errorType = event.TypeGuardrailError, errorTypeUnavailable
		default:
			continue
		}
		stage := string(r.Event)
		if stage == "" {
			stage = string(meta.Event)
		}
		emitGuardrailEvent(typ, guardrailEventFields{
			requestID: meta.RequestID, guardrailName: r.GuardrailName, kind: r.Kind,
			stage: stage, model: meta.Model, categories: r.Categories, errorType: errorType,
		})
	}
}

// emitGuardrailEngineError 发引擎直接返回错误（没有 Decision）时的 error 事件。
func emitGuardrailEngineError(meta guardrail.Meta, err error) {
	emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
		requestID: meta.RequestID, stage: string(meta.Event), model: meta.Model,
		errorType: guardrailErrorType(err),
	})
}

// emitGuardrailResponseEvents 补发响应侧错误写回的事件：guardrailSink 的 block/fail
// 都经 writeGuardrailError 写错误体，那里拿不到 Meta，只能从响应头与错误体取字段。
// pre_call 已在裁决处发过（Stage=pre_call），此处跳过以免重复。
func emitGuardrailResponseEvents(w http.ResponseWriter, d guardrailErrorDetail) {
	if d.Stage == string(guardrail.EventPreCall) {
		return
	}
	var typ, errorType string
	switch d.Type {
	case guardrailViolationType:
		typ = event.TypeGuardrailBlocked
	case guardrailUnavailableType:
		typ, errorType = event.TypeGuardrailError, errorTypeUnavailable
	case "error":
		typ, errorType = event.TypeGuardrailError, errorTypeInternal
	default:
		// unknown_guardrail 是调用方点名错误，不是护栏失败。
		return
	}
	stage := d.Stage
	if stage == "" {
		stage = string(guardrail.EventPostCall)
	}
	emitGuardrailEvent(typ, guardrailEventFields{
		requestID:     w.Header().Get(requestlog.RequestIDHeader),
		guardrailName: d.GuardrailName,
		kind:          d.GuardrailKind,
		stage:         stage,
		categories:    d.Categories,
		errorType:     errorType,
	})
}

// newGuardrailRequestID 生成 32 位十六进制请求 ID（请求日志未启用时由护栏生成，§5.6）。
func newGuardrailRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败极罕见：退化为空串，运行记录按空 request_id 落库，
		// 不因为审计 ID 缺失而阻断数据面。
		slog.Error("generate guardrail request id failed", "error", err)
		return ""
	}
	return hex.EncodeToString(b[:])
}

// guardrailRequestID 复用请求日志中间件已写入的 ID；没有时由护栏生成并写回响应头。
//
// 归属（§5.6）：中间件在调用 next 之前就写入该头，护栏读到的就是日志行的 id；
// 未启用请求日志时护栏自己生成，两种情况下 guardrail_runs.request_id 用的是同一个值。
func guardrailRequestID(w http.ResponseWriter) string {
	if id := w.Header().Get(requestlog.RequestIDHeader); id != "" {
		return id
	}
	id := newGuardrailRequestID()
	if id != "" {
		w.Header().Set(requestlog.RequestIDHeader, id)
	}
	return id
}

// guardrailMetaForChat 构造 chat 入口的 Meta（pre_call 请求侧）。
func guardrailMetaForChat(
	w http.ResponseWriter,
	key *model.APIKey,
	resolved *model.Resolved,
	isStreaming bool,
	named []string,
) guardrail.Meta {
	return guardrail.Meta{
		RequestID:  guardrailRequestID(w),
		Route:      chatRoute,
		Event:      guardrail.EventPreCall,
		InputType:  "request",
		Stream:     isStreaming,
		APIKeyID:   key.ID,
		UserID:     key.UserID,
		GroupID:    key.GroupID,
		Model:      resolved.ModelID,
		AIModelID:  resolved.AIModelID,
		Guardrails: named,
	}
}

// namedGuardrailsFromBody 读取 metadata.guardrails 点名的护栏名。
//
// 契约（设计 §5.1）：只点名启用，不提供任何关闭键。读取后必须剥离该键——
// 剥离由 guardrail.StripGuardrailMetadata 在 reqBody 上完成，本函数只负责取值。
// 非字符串元素忽略（JSON 已被解析成 any，脏数据不该变成 500）。
func namedGuardrailsFromBody(body map[string]any) []string {
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := metadata["guardrails"]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []any:
		names := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				names = append(names, strings.TrimSpace(s))
			}
		}
		return names
	case []string:
		return append([]string(nil), v...)
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{strings.TrimSpace(v)}
	default:
		return nil
	}
}

// chatPreCallResult 是 chat 入口 pre_call 的结论。
type chatPreCallResult struct {
	// body 是最终要转发的请求体字节（可能被 mask 或 metadata 剥离改写）。
	body []byte
	// meta 是本次请求的护栏身份；调用方用它构造 sink 并在响应侧复用。
	meta guardrail.Meta
}

// runChatPreCall 在 prepareForward 之后执行 chat 的 pre_call 护栏。
//
// 返回值 ok=false 表示已写出响应、调用方必须 return。引擎为 nil 时原样返回入参
// （decided=false），调用方走原有路径，行为与未接入护栏完全一致。
func (h *Handler) runChatPreCall(
	w http.ResponseWriter,
	r *http.Request,
	key *model.APIKey,
	resolved *model.Resolved,
	reqBody map[string]any,
	modifiedBody []byte,
	isStreaming bool,
) (chatPreCallResult, bool) {
	if h.guardrails == nil {
		return chatPreCallResult{body: modifiedBody}, true
	}
	ctx := r.Context()

	// 1. 读取 metadata 点名的护栏（只点名启用，无关闭键）。
	named := namedGuardrailsFromBody(reqBody)
	// 2. 剥离控制键：读完后必须从转发 body 删掉，否则严格上游会因未知 metadata 键 400。
	//    剥离与 mask 回写共用同一次重新 marshal（下面的 rebuild 只在需要时执行一次）。
	modified := false
	if guardrail.StripGuardrailMetadata(reqBody) {
		modified = true
	}
	if modified {
		body := h.rebuildChatBody(reqBody, key, resolved)
		if body == nil {
			// marshal 失败返回 nil：把 nil 当 body 传给 provider 会得到无声的 400。
			httpx.WriteError(w, http.StatusInternalServerError, msgInternalError)
			return chatPreCallResult{}, false
		}
		modifiedBody = body
	}

	meta := guardrailMetaForChat(w, key, resolved, isStreaming, named)
	surface := guardrail.NewChatRequestSurface(reqBody)
	// 结论确定时（非流式，或流式 buffer 模式）才写 Outcome：当前流式一律 observe
	// （Task 20 接 stream_mode 时把判据换成「入口是否 buffer」，不是 Observe 的 Decision）。
	writeOutcome := !isStreaming
	dec, err := h.guardrails.Before(ctx, surface, meta)
	if err != nil {
		status, typ, message := guardrailErrorResponse(err)
		slog.Warn("guardrail pre_call failed",
			"error", err, "request_id", meta.RequestID, "route", meta.Route, "status", status)
		emitGuardrailEngineError(meta, err)
		if writeOutcome {
			setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
		}
		writeGuardrailError(w, status, guardrailErrorDetail{
			Type: typ, Message: message, Stage: string(guardrail.EventPreCall),
		})
		// 被 pre_call 拦截的请求不记主请求用量（§5.7）：未产生上游调用。
		return chatPreCallResult{}, false
	}

	// 4.4 X-AIGate-Guardrails：pre_call 执行过的护栏名（按 ID 升序）。
	setGuardrailNamesHeader(w.Header(), dec)
	emitGuardrailDecisionEvents(meta, dec)
	if writeOutcome && dec != nil {
		setGuardrailOutcomeHeader(w.Header(), dec.Action)
	}

	if dec != nil && dec.Action == guardrail.ActionBlock {
		writeGuardrailError(w, http.StatusBadRequest, guardrailErrorDetail{
			Type:          guardrailViolationType,
			Message:       guardrailBlockedMessage(dec),
			GuardrailName: firstGuardrailName(dec),
			GuardrailKind: firstGuardrailKind(dec),
			Stage:         string(guardrail.EventPreCall),
			Categories:    decisionCategories(dec),
		})
		// 被 pre_call 拦截的请求不记主请求用量（§5.7）：未产生上游调用。
		return chatPreCallResult{}, false
	}

	// 护栏自身失败且 fail_closed：引擎把它聚合成 ActionError（不是 error 返回，
	// 因为那是「契约违约」的通道）。必须按 §5.6 回 503 guardrail_unavailable，
	// 绝不能落到末尾按 allow 放行——否则 fail_closed 退化成 fail_open，
	// 未脱敏内容会被直送上游。这一支与 post_call 侧（guardrail_sink.go 的
	// ActionError 分支）必须对称。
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
		writeGuardrailError(w, http.StatusServiceUnavailable, guardrailErrorDetail{
			Type:          guardrailUnavailableType,
			Message:       msgGuardrailUnavailable,
			GuardrailName: firstGuardrailName(dec),
			GuardrailKind: firstGuardrailKind(dec),
			Stage:         string(guardrail.EventPreCall),
		})
		// 被 pre_call 拦截的请求不记主请求用量（§5.7）：未产生上游调用。
		return chatPreCallResult{}, false
	}

	if dec != nil && dec.Action == guardrail.ActionMask {
		if err := guardrail.ApplyDecision(surface, dec); err != nil {
			slog.Error("guardrail pre_call rewrite rejected",
				"error", err, "request_id", meta.RequestID)
			emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
				requestID: meta.RequestID, stage: string(guardrail.EventPreCall),
				model: meta.Model, errorType: errorTypeRewriteFailed,
			})
			if writeOutcome {
				setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
			}
			writeGuardrailError(w, http.StatusInternalServerError, guardrailErrorDetail{
				Type: "error", Message: msgGuardrailRewriteError, Stage: string(guardrail.EventPreCall),
			})
			return chatPreCallResult{}, false
		}
		body := h.rebuildChatBody(reqBody, key, resolved)
		if body == nil {
			// 同上：绝不能把 nil 当 body 转发（provider 会发出空 body，得到一个无声的 400）。
			emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
				requestID: meta.RequestID, stage: string(guardrail.EventPreCall),
				model: meta.Model, errorType: errorTypeRewriteFailed,
			})
			if writeOutcome {
				setGuardrailOutcomeHeader(w.Header(), guardrail.ActionError)
			}
			writeGuardrailError(w, http.StatusInternalServerError, guardrailErrorDetail{
				Type: "error", Message: msgGuardrailRewriteError, Stage: string(guardrail.EventPreCall),
			})
			return chatPreCallResult{}, false
		}
		modifiedBody = body
	}

	return chatPreCallResult{body: modifiedBody, meta: meta}, true
}

// newChatResponseSurface 是 chat 非流式响应侧 Surface 的构造器。
//
// 入参是上游返回的原始 body 字节。返回 nil Surface 表示「这不是 JSON 对象」：
// 上层按「原样下发、不拦截」处理（非 JSON 响应不是 chat 协议，护栏无从扫描）。
func newChatResponseSurface(body []byte) (guardrail.Surface, error) {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil
	}
	if parsed == nil {
		return nil, nil
	}
	return guardrail.NewChatResponseSurface(parsed), nil
}

// logUsageDeferred 把一次用量记账推迟到 sink.Commit 之后提交，使最终状态码
// （post_call block 时为 400）进入用量行。
//
// 只有装配了护栏引擎、且当前 writer 是 guardrailSink 时才推迟；其余情形立即提交，
// 与未接入护栏时逐字一致。
func (h *Handler) logUsageDeferred(
	w http.ResponseWriter,
	key *model.APIKey,
	resolved *model.Resolved,
	usage *provider.Usage,
	statusCode int,
	start time.Time,
) {
	if sink, ok := w.(*guardrailSink); ok && sink.eng != nil {
		// 复制入参，避免闭包捕获调用方后续可能改写的变量。
		keyCopy, resolvedCopy, usageCopy := key, resolved, usage
		sink.deferUsage(func(status int) {
			h.logUsage(keyCopy, resolvedCopy, usageCopy, status, start)
		})
		return
	}
	h.logUsage(key, resolved, usage, statusCode, start)
}
