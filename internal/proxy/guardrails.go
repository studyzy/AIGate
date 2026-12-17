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
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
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

// init 装配响应侧日志副本的投递点（设计 §5.5 的「一次日志回调里扫描两侧」）。
//
// 调用时机约定（与 guardrailSink 的分工）：
//   - 请求侧：三个入口各自在 pre_call 之后投递，含被 pre_call 拒绝的请求；
//   - 响应侧非流式：logUsageDeferred 在上游响应写出完成后投递，累积文本传 nil；
//   - 响应侧流式：guardrailSink.commitStream 在流结束后经 responseLogCopyHook 投递，
//     累积文本传 s.streamTexts()（对齐 complete_streaming_response 优先）。
//   - 请求/响应两侧的文本副本按 Meta.Route 取各自协议形态，复用请求侧/响应侧
//     Surface 的 Units() 与 Messages()，不重复实现形态解析。
//
// 用钩子装配而不是直接调函数，是为了让两个并行改动的文件互不产生编译期依赖。
func init() { responseLogCopyHook = deliverGuardrailResponseLogCopy }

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

// resultError 把 ActionError 结果的 Reason 还原成可判定的错误值。
//
// 引擎的 Result 不带 error 字段，但 Reason 就是 err.Error()，包装过的哨兵错误
// 因此保留着 "unknown guardrail" / "guardrail unavailable" / "invalid guardrail
// config" 前缀。按前缀重建包装，就能让 emitGuardrailDecisionEvents 复用
// guardrailErrorType 的同一套分类，而不是把所有失败都记成 guardrail_unavailable。
func resultError(reason string) error {
	for _, sentinel := range []error{
		guardrail.ErrUnknownGuardrail, guardrail.ErrGuardrailUnavailable, guardrail.ErrInvalidConfig,
	} {
		if strings.Contains(reason, sentinel.Error()) {
			return fmt.Errorf("%w: %s", sentinel, reason)
		}
	}
	return errors.New(reason)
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

// guardrailErrorEventWindow 是 guardrail.error 去重环形窗口的大小：裁决事件与
// 各入口 fail_closed 补发点在同一请求内紧邻发生，只需覆盖近期请求，不随请求数增长。
const guardrailErrorEventWindow = 1024

var (
	guardrailErrorEventMu   sync.Mutex
	guardrailErrorEventKeys [guardrailErrorEventWindow]string
	guardrailErrorEventNext int
)

// guardrailErrorEventSeen 按 (type, stage, request_id) 判重：首次登记并返回 false，
// 重复返回 true。先到的裁决事件胜出，其 error_type 已按 guardrailErrorType 分类。
func guardrailErrorEventSeen(key string) bool {
	guardrailErrorEventMu.Lock()
	defer guardrailErrorEventMu.Unlock()
	for _, k := range guardrailErrorEventKeys {
		if k == key {
			return true
		}
	}
	guardrailErrorEventKeys[guardrailErrorEventNext] = key
	guardrailErrorEventNext = (guardrailErrorEventNext + 1) % len(guardrailErrorEventKeys)
	return false
}

// emitGuardrailEvent 组装并异步投递护栏事件：event.Emit 队列满即丢，绝不阻塞数据面。
func emitGuardrailEvent(typ string, f guardrailEventFields) {
	// 同一次请求里 emitGuardrailDecisionEvents 与 fail_closed 补发点会重复发
	// guardrail.error，按 (type, stage, request_id) 只放行一条，避免失败率监控双计。
	// 只约束 error：同一请求里多条 block/flag 结果本就该各发一次。
	if typ == event.TypeGuardrailError &&
		guardrailErrorEventSeen(typ+"\x00"+f.stage+"\x00"+f.requestID) {
		return
	}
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

// guardrailEventModel 返回护栏事件 data.model 的回显口径：下游对外名优先，
// 为空（未经过下游名的路径）时回退到上游 Model。运行记录与日志仍用 meta.Model。
func guardrailEventModel(meta guardrail.Meta) string {
	if meta.ServiceModelName != "" {
		return meta.ServiceModelName
	}
	return meta.Model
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
			err := resultError(r.Reason)
			// 点名未知护栏是调用方错误，不是护栏失败，不进失败率监控。
			if errors.Is(err, guardrail.ErrUnknownGuardrail) {
				continue
			}
			typ, errorType = event.TypeGuardrailError, guardrailErrorType(err)
		default:
			continue
		}
		stage := string(r.Event)
		if stage == "" {
			stage = string(meta.Event)
		}
		emitGuardrailEvent(typ, guardrailEventFields{
			requestID: meta.RequestID, guardrailName: r.GuardrailName, kind: r.Kind,
			stage: stage, model: guardrailEventModel(meta), categories: r.Categories, errorType: errorType,
		})
	}
}

// emitGuardrailEngineError 发引擎直接返回错误（没有 Decision）时的 error 事件。
// unknown_guardrail 是调用方点名错误、不是护栏失败，按 §可观测性与事件的口径跳过，
// 避免给护栏失败率监控制造误报；它已经由 400 unknown_guardrail 错误体告知调用方。
func emitGuardrailEngineError(meta guardrail.Meta, err error) {
	if errors.Is(err, guardrail.ErrUnknownGuardrail) {
		return
	}
	emitGuardrailEvent(event.TypeGuardrailError, guardrailEventFields{
		requestID: meta.RequestID, stage: string(meta.Event), model: guardrailEventModel(meta),
		errorType: guardrailErrorType(err),
	})
}

// 响应侧事件不再从错误体/响应头反推：guardrailSink.Commit 拿到 After/Observe 的
// Decision 后统一调 emitGuardrailDecisionEvents，引擎错误调 emitGuardrailEngineError，
// 载荷里的 kind / model / request_id 天然齐全，也不会与错误写回双发。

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
// sessionIDHeader 是网关控制头：承载可逆令牌化的会话级作用域标识。
const sessionIDHeader = "X-AIGate-Session-Id"

// maxSessionIDLen 是 session_id 的最大字节数；超长忽略并告警，不拒绝请求。
const maxSessionIDLen = 128

// sessionIDFrom 提取会话标识：请求头优先，body metadata.session_id 次之。
//
// 规范化后为空或超长时返回空串（调用方回退到单请求作用域并告警），不拒绝请求。
// 注意 session_id 是 bearer 式标识：同密钥下知道该值即可共享映射，调用方须生成
// 不可猜测的值且不得跨用户复用。
func sessionIDFrom(r *http.Request, body map[string]any) string {
	id := ""
	if r != nil {
		id = strings.TrimSpace(r.Header.Get(sessionIDHeader))
	}
	if id == "" && body != nil {
		if md, ok := body["metadata"].(map[string]any); ok {
			if v, ok := md["session_id"].(string); ok {
				id = strings.TrimSpace(v)
			}
		}
	}
	if id == "" {
		return ""
	}
	if len(id) > maxSessionIDLen {
		slog.Warn("guardrail session id too long, falling back to request scope", "length", len(id))
		return ""
	}
	return id
}

func guardrailMetaForChat(
	w http.ResponseWriter,
	key *model.APIKey,
	resolved *model.Resolved,
	isStreaming bool,
	named []string,
	sessionID string,
) guardrail.Meta {
	return guardrail.Meta{
		RequestID:        guardrailRequestID(w),
		Route:            chatRoute,
		Event:            guardrail.EventPreCall,
		InputType:        "request",
		Stream:           isStreaming,
		APIKeyID:         key.ID,
		UserID:           key.UserID,
		GroupID:          key.GroupID,
		Model:            resolved.ModelID,
		ServiceModelName: resolved.ServiceModelName,
		ServiceModelID:   resolved.ServiceModelID,
		Guardrails:       named,
		SessionID:        sessionID,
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

// chatRequestLogSnapshot 从日志事件的请求数据里抽出值类型副本（§5.5 的 copy.deepcopy）。
// 只读 map 里的字符串，绝不把 reqBody、pre_call 的 Surface 或其中的 map/[]any
// 交给异步任务；多模态 content 数组等非字符串形态按不可扫描文本跳过。
func chatRequestLogSnapshot(body map[string]any) guardrail.RequestSnapshot {
	var snap guardrail.RequestSnapshot
	rows, _ := body["messages"].([]any)
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		text, _ := m["content"].(string)
		snap.Messages = append(snap.Messages, guardrail.Message{Role: role, Content: text})
		if text != "" {
			snap.Texts = append(snap.Texts, text)
		}
	}
	tools, _ := body["tools"].([]any)
	for _, row := range tools {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := m["function"].(map[string]any)
		name, _ := fn["name"].(string)
		desc, _ := fn["description"].(string)
		switch {
		case name != "" && desc != "":
			snap.Tools = append(snap.Tools, name+": "+desc)
		case name != "":
			snap.Tools = append(snap.Tools, name)
		case desc != "":
			snap.Tools = append(snap.Tools, desc)
		}
	}
	return snap
}

// guardrailRequestLogSnapshot 按入口形态从日志事件的请求数据里抽值类型副本
// （§5.5 的 copy.deepcopy）。chat 走 chatRequestLogSnapshot，另外两个入口复用
// 对应请求 Surface 的 Units()/Messages()：只取字符串，绝不把 body 的 map 交给异步任务。
func guardrailRequestLogSnapshot(route string, body map[string]any) guardrail.RequestSnapshot {
	var surface guardrail.Surface
	switch route {
	case guardrailAnthropicRoute:
		surface = guardrail.NewAnthropicRequestSurface(body)
	case responsesRoute:
		surface = guardrail.NewResponsesRequestSurface(body)
	default:
		return chatRequestLogSnapshot(body)
	}
	var snap guardrail.RequestSnapshot
	for _, u := range surface.Units() {
		if u.Text != "" {
			snap.Texts = append(snap.Texts, u.Text)
		}
	}
	snap.Messages = surface.Messages()
	return snap
}

// submitGuardrailRequestLogCopy 投递请求侧日志副本：Meta 只在此处改写为 logging_only，
// 数据面原有的 pre_call Meta 不受影响。三个入口共用。
func submitGuardrailRequestLogCopy(eng *guardrail.Engine, meta guardrail.Meta, reqBody map[string]any) {
	if eng == nil {
		return
	}
	m := meta
	m.Event = guardrail.EventLoggingOnly
	m.InputType = "request"
	if d := eng.LoggingDispatcher(); d != nil {
		d.SubmitRequest(guardrailRequestLogSnapshot(meta.Route, reqBody), m)
	}
}

// chatPreCallResult 是 chat 入口 pre_call 的结论。
type chatPreCallResult struct {
	// body 是最终要转发的请求体字节（可能被 mask 或 metadata 剥离改写）。
	body []byte
	// meta 是本次请求的护栏身份；调用方用它构造 sink 并在响应侧复用。
	meta guardrail.Meta
	// producedTokens 是本次 pre_call 成功令牌化的组数，来自 Decision.ProducedTokens。
	producedTokens int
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

	// 1. 读取 metadata 点名的护栏（只点名启用，无关闭键）与会话标识。
	named := namedGuardrailsFromBody(reqBody)
	sessionID := sessionIDFrom(r, reqBody)
	// 2. 剥离控制键：读完后必须从转发 body 删掉，否则严格上游会因未知 metadata 键 400。
	//    剥离与 mask 回写共用同一次重新 marshal（下面的 rebuild 只在需要时执行一次）。
	modified := false
	if guardrail.StripGuardrailMetadata(reqBody) {
		modified = true
	}
	if guardrail.StripSessionIDMetadata(reqBody) {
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

	meta := guardrailMetaForChat(w, key, resolved, isStreaming, named, sessionID)
	surface := guardrail.NewChatRequestSurface(reqBody)
	// logging_only 的请求副本在 pre_call 之后投递（§5.5）：defer 覆盖 block/error 等
	// 全部提前返回，被拒绝的请求也只跑请求侧；副本只含字符串，不持有 Surface 引用。
	defer submitGuardrailRequestLogCopy(h.guardrails, meta, reqBody)
	// 结论确定时（非流式，或流式 buffer 模式）才写 Outcome；判据是入口是否 buffer，
	// 不是 Observe 返回的 Decision。流式 observe 下结论只在流结束后产生，不写。
	writeOutcome := !isStreaming || h.guardrails.StreamModeFor(meta) == guardrail.StreamModeBuffer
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
			model:         guardrailEventModel(meta),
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
				model: guardrailEventModel(meta), errorType: errorTypeRewriteFailed,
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
				model: guardrailEventModel(meta), errorType: errorTypeRewriteFailed,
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

	return chatPreCallResult{body: modifiedBody, meta: meta, producedTokens: decisionProducedTokens(dec)}, true
}

// decisionProducedTokens 取聚合裁决里的令牌数；dec 为 nil（无命中/allow）时为 0。
func decisionProducedTokens(dec *guardrail.Decision) int {
	if dec == nil {
		return 0
	}
	return dec.ProducedTokens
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

// newResponsesResponseSurface 是 Responses 非流式响应侧 Surface 的构造器。
// 返回 nil Surface 表示「不是 JSON 对象」：Commit 原样放行、不拦截。
func newResponsesResponseSurface(body []byte) (guardrail.Surface, error) {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil
	}
	if parsed == nil {
		return nil, nil
	}
	return guardrail.NewResponsesResponseSurface(parsed), nil
}

// chatResponseLogTexts 从日志事件的非流式响应 body 里抽出文本副本（result）。
// 流式响应只读这里会拿到空文本，因此取数顺序由 deliverGuardrailResponseLogCopy 裁决。
func chatResponseLogTexts(body []byte) []string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	choices, _ := parsed["choices"].([]any)
	var texts []string
	for _, row := range choices {
		choice, _ := row.(map[string]any)
		msg, _ := choice["message"].(map[string]any)
		if text, ok := msg["content"].(string); ok && text != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

// responseLogTexts 按入口形态从非流式响应 body 里抽 result 文本副本：
// chat 用 choices[*].message.content；Anthropic / Responses 复用各自响应
// Surface 的 Units()（content[*].text / output[*].content[*].text）。
func responseLogTexts(route string, body []byte) []string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil || parsed == nil {
		return nil
	}
	var surface guardrail.Surface
	switch route {
	case guardrailAnthropicRoute:
		surface = guardrail.NewAnthropicResponseSurface(parsed)
	case responsesRoute:
		surface = guardrail.NewResponsesResponseSurface(parsed)
	default:
		return chatResponseLogTexts(body)
	}
	var texts []string
	for _, u := range surface.Units() {
		if u.Text != "" {
			texts = append(texts, u.Text)
		}
	}
	return texts
}

// deliverGuardrailResponseLogCopy 在响应侧结束后投递 logging_only 响应副本。
//
// 响应文本的固定取数顺序：优先 complete_streaming_response /
// async_complete_streaming_response（流结束后的累积文本），其次 result（非流式
// 响应 body）；流式只读 result 会拿到空文本。两侧各写一行 stage=logging_only 的
// 运行记录，detail.input_type 分别为 request / response。
func deliverGuardrailResponseLogCopy(s *guardrailSink, completeStreaming []string) {
	if s == nil || s.eng == nil {
		return
	}
	texts := guardrail.ResponseTextsFromLogEvent(completeStreaming,
		responseLogTexts(s.meta.Route, s.buf.Bytes()))
	if len(texts) == 0 {
		return // 没有响应文本：pre_call 拒绝的请求只跑请求侧（§5.5）。
	}
	meta := s.meta
	meta.Event = guardrail.EventLoggingOnly
	meta.InputType = "response"
	if d := s.eng.LoggingDispatcher(); d != nil {
		d.SubmitResponse(guardrail.ResponseSnapshot{
			Texts:    texts,
			Messages: []guardrail.Message{{Role: "assistant", Content: strings.Join(texts, "\n")}},
		}, meta)
	}
}

// logUsageDeferred 把一次用量记账推迟到 sink.Commit 之后提交，使最终状态码
// （post_call block 时为 400）进入用量行。
//
// 只有装配了护栏引擎、且当前 writer 是 guardrailSink 时才推迟；其余情形立即提交，
// 与未接入护栏时逐字一致。
func (h *Handler) logUsageDeferred(
	ctx context.Context,
	w http.ResponseWriter,
	key *model.APIKey,
	resolved *model.Resolved,
	usage *provider.Usage,
	statusCode int,
	start time.Time,
) {
	// 非流式：上游响应 body 已写进 sink 缓冲，此处投递响应侧日志副本（§5.5）。
	// 流式由 commitStream 经 responseLogCopyHook 在流结束后投递，不在这里（避免双投）。
	if s, ok := w.(*guardrailSink); ok && !s.meta.Stream {
		deliverGuardrailResponseLogCopy(s, nil)
	}
	if sink, ok := w.(*guardrailSink); ok && sink.eng != nil {
		// 复制入参，避免闭包捕获调用方后续可能改写的变量。
		keyCopy, resolvedCopy, usageCopy := key, resolved, usage
		sink.deferUsage(func(status int) {
			h.logUsage(ctx, keyCopy, resolvedCopy, usageCopy, status, start)
		})
		return
	}
	h.logUsage(ctx, key, resolved, usage, statusCode, start)
}
