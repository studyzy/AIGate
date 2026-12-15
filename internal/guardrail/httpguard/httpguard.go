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

// Package httpguard 实现 http 护栏：按通用远程护栏契约对接第三方
// 内容安全服务（设计 §内置护栏规格 4）。
//
// 边界：
//   - 出站只走 provider.DoSSRFProtectedRequest + provider.ReadUpstreamBody，
//     不使用裸 http.Client；URL 不得指向本网关数据面 /v1/*；
//   - 配置只存 credential_id 与 secret 名映射，密钥明文不落配置、不入 detail；
//   - 实现并发安全：Kind 实例被多个请求共享，配置按原始字节缓存（结果只读），
//     max_concurrency 用可丢弃的信号量实现，不持有需要 Close 的资源；
//   - 响应动作映射与原样段回写语义按契约固定：只有 BLOCKED 阻断，
//     其余取值一律按 texts / structured_messages 字段回写。
package httpguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/version"
)

// 远端响应动作取值（设计 §内置护栏规格 4 动作映射表）。只有 BLOCKED 决定阻断；
// 键缺失等价 NONE，未知取值按非阻断处理，绝不当成护栏失败。
const (
	actionBlocked    = "BLOCKED"
	actionNone       = "NONE"
	actionIntervened = "GUARDRAIL_INTERVENED"

	defaultBlockedReason = "Content violates policy"

	defaultTimeout        = 3 * time.Second
	defaultMaxConcurrency = 8
	maxMaxConcurrency     = 128

	// maxDetailReasonRunes 是 blocked_reason 进入 Verdict.Reason 前的字符上限。
	// 该文本来自不可信外部服务，可能回显会话原文；引擎还会再截断一次，
	// 这里先截断，保证 slog 日志侧也拿不到超长文本。
	maxDetailReasonRunes = 1024

	// hardFailActionPrefix 是「响应不可应用」的裁决通道。
	// Kind 接口没有独立的硬失败返回值：返回 error 会被引擎按 failure_mode 削弱，
	// 而设计明令 texts 长度不等与 tool_calls 返回是硬失败。引擎的
	// normalizeVerdict 会把「未知 action / 改写长度不自洽」判为契约违约
	// （evaluate 的 hardFail），该通道不受 failure_mode 影响，也不允许静默放行。
	hardFailActionPrefix = "unappliable_response: "
)

func init() {
	guardrail.Register("http", func(deps *guardrail.Deps) guardrail.Kind {
		var store *model.Store
		if deps != nil {
			store = deps.Store
		}
		return &kind{store: store}
	})
}

// kind 是 http 护栏实现。唯一状态是只读的配置缓存；缓存里的信号量可随
// 实例一起丢弃，Reload 重建实例时无需 Close 钩子。
type kind struct {
	store *model.Store
	cache atomic.Pointer[settings]
	// cacheMu 串行化缓存写入（读侧无锁）。
	cacheMu sync.Mutex
}

var _ guardrail.Kind = (*kind)(nil)

// Name 见 guardrail.Kind。
func (*kind) Name() string { return "http" }

// SupportsMask 恒为 true：远端可能经 texts 或 structured_messages 回写（能力矩阵）。
func (*kind) SupportsMask() bool { return true }

// Validate 校验配置。未知字段必须拒绝（DisallowUnknownFields），因此配置里的
// 每个合法键都要在 config 结构里显式声明。
func (*kind) Validate(cfg json.RawMessage) error {
	_, err := parseConfig(cfg)
	return err
}

// config 是 http 的配置形状（设计 §内置护栏规格 4）。
type config struct {
	URL            string            `json:"url"`
	CredentialID   uint              `json:"credential_id"`
	HeaderSecrets  map[string]string `json:"header_secrets"`
	Headers        map[string]string `json:"headers"`
	Timeout        string            `json:"timeout"`
	MaxConcurrency int               `json:"max_concurrency"`
	// FailureMode 只做校验：实际生效的失败策略来自 guardrails.failure_mode 列，
	// 与 keyword 实现保持同口径，避免同名双来源让配置产生误导。
	FailureMode string `json:"failure_mode"`
}

// settings 是一份编译后的配置，构造完成后只读。
type settings struct {
	raw           json.RawMessage
	url           string
	credentialID  uint
	headerSecrets map[string]string
	headers       map[string]string
	timeout       time.Duration
	sem           chan struct{}
}

// parseConfig 反序列化并校验配置；Validate 与 Evaluate 共用同一条路径，
// 保证「能保存的配置」与「运行时会执行的配置」一致。
func parseConfig(raw json.RawMessage) (*settings, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: http config is empty", guardrail.ErrInvalidConfig)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: invalid http config: %v", guardrail.ErrInvalidConfig, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: invalid http config: unexpected trailing data", guardrail.ErrInvalidConfig)
	}
	if cfg.FailureMode != "" && cfg.FailureMode != "fail_open" && cfg.FailureMode != "fail_closed" {
		return nil, fmt.Errorf("%w: http only supports failure_mode fail_open or fail_closed, got %q",
			guardrail.ErrInvalidConfig, cfg.FailureMode)
	}

	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid http guardrail url: %v", guardrail.ErrInvalidConfig, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: http guardrail url must use http or https", guardrail.ErrInvalidConfig)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: http guardrail url has no host", guardrail.ErrInvalidConfig)
	}
	// 与管理面校验同口径：禁止护栏调用递归进入本网关数据面。
	if u.Path == "/v1" || strings.HasPrefix(u.Path, "/v1/") {
		return nil, fmt.Errorf("%w: http guardrail url must not point to /v1/* data plane paths",
			guardrail.ErrInvalidConfig)
	}

	timeout := defaultTimeout
	if cfg.Timeout != "" {
		timeout, err = time.ParseDuration(cfg.Timeout)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid http guardrail timeout: %v", guardrail.ErrInvalidConfig, err)
		}
		if timeout <= 0 {
			return nil, fmt.Errorf("%w: http guardrail timeout must be positive", guardrail.ErrInvalidConfig)
		}
	}
	concurrency := defaultMaxConcurrency
	if cfg.MaxConcurrency != 0 {
		concurrency = cfg.MaxConcurrency
	}
	if concurrency < 0 || concurrency > maxMaxConcurrency {
		return nil, fmt.Errorf("%w: http guardrail max_concurrency must be in [1,%d]",
			guardrail.ErrInvalidConfig, maxMaxConcurrency)
	}
	if len(cfg.HeaderSecrets) > 0 && cfg.CredentialID == 0 {
		return nil, fmt.Errorf("%w: header_secrets requires credential_id", guardrail.ErrInvalidConfig)
	}
	for name, secretKey := range cfg.HeaderSecrets {
		if !validHeaderName(name) || strings.TrimSpace(secretKey) == "" {
			return nil, fmt.Errorf("%w: invalid header_secrets entry", guardrail.ErrInvalidConfig)
		}
	}
	for name, value := range cfg.Headers {
		if !validHeaderName(name) || !validHeaderValue(value) {
			return nil, fmt.Errorf("%w: invalid headers entry", guardrail.ErrInvalidConfig)
		}
	}

	return &settings{
		raw:           append(json.RawMessage(nil), raw...),
		url:           cfg.URL,
		credentialID:  cfg.CredentialID,
		headerSecrets: cfg.HeaderSecrets,
		headers:       cfg.Headers,
		timeout:       timeout,
		sem:           make(chan struct{}, concurrency),
	}, nil
}

// validHeaderName 按 RFC 7230 tchar 校验头名，避免配置驱动的无效头名或注入。
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r > 0x7e || r < '!' {
			return false
		}
		switch r {
		case '"', '(', ')', ',', '/', ':', ';', '<', '=', '>', '?', '@', '[', '\\', ']', '{', '}':
			return false
		}
	}
	return true
}

// validHeaderValue 只挡换行与其它控制字符（水平 tab 是合法空白）。
func validHeaderValue(value string) bool {
	for _, r := range value {
		if r == '\t' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// settingsFor 返回配置对应的只读设置：优先取缓存，未命中时解析并回填。
func (k *kind) settingsFor(cfg json.RawMessage) (*settings, error) {
	if cached := k.cache.Load(); cached != nil && bytes.Equal(cached.raw, cfg) {
		return cached, nil
	}
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	// 锁内二次检查：并发 warm-up 时只保留一份 settings，避免每个 goroutine
	// 各建一个信号量，把 max_concurrency 放大到 N×配置值。
	if cached := k.cache.Load(); cached != nil && bytes.Equal(cached.raw, cfg) {
		return cached, nil
	}
	s, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	k.cache.Store(s)
	return s, nil
}

// outboundMessage 是发给远端的 OpenAI 格式消息行（只保留已声明键）。
// 工具字段只在原消息带它们时出现：role=tool 需要 tool_call_id、assistant 的
// tool_calls 需要 tool_calls，严格按消息类型解析的远端（含 AllMessageValues）
// 对缺键行会 400，fail_closed 下会让整站 tool 流量 503。
type outboundMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

// requestData 只放已脱敏的身份维度（设计 §内置护栏规格 4）。
type requestData struct {
	UserAPIKeyHash   string `json:"user_api_key_hash"`
	UserAPIKeyUserID string `json:"user_api_key_user_id"`
	UserAPIKeyTeamID string `json:"user_api_key_team_id"`
}

// outbound 是通用远程护栏请求的契约形状。
type outbound struct {
	InputType          string            `json:"input_type"`
	GuardrailCallID      string            `json:"litellm_call_id"`
	GuardrailTraceID     string            `json:"litellm_trace_id"`
	Texts              []string          `json:"texts"`
	StructuredMessages []outboundMessage `json:"structured_messages"`
	RequestData        requestData       `json:"request_data"`
	GuardrailVersion     string            `json:"litellm_version"`
	Model              string            `json:"model"`
}

// inbound 是通用远程护栏响应的契约形状。
// 远端可能返回 images / tools / stream_holdback_chars 等未声明字段，按设计忽略，
// 因此这里刻意不用 DisallowUnknownFields。
type inbound struct {
	Action             string           `json:"action"`
	BlockedReason      string           `json:"blocked_reason"`
	Texts              []string         `json:"texts"`
	StructuredMessages []map[string]any `json:"structured_messages"`
	// ToolCalls 本实现从不发送；远端返回非空即按护栏失败处理。
	ToolCalls []json.RawMessage `json:"tool_calls"`
}

// Evaluate 发一次远端判定并按动作表与原样段回写语义折成 Verdict。
func (k *kind) Evaluate(
	ctx context.Context, in *guardrail.EvalInput, cfg json.RawMessage,
) (*guardrail.Verdict, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: http guardrail requires an eval input", guardrail.ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s, err := k.settingsFor(cfg)
	if err != nil {
		return nil, err
	}
	// 远程调用并发上限：信号量按配置缓存，可随实例丢弃。
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	body, err := json.Marshal(k.outboundFor(ctx, in))
	if err != nil {
		return nil, fmt.Errorf("encode http guardrail request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build http guardrail request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range s.headers {
		req.Header.Set(name, value)
	}
	if err := k.applyCredentialHeaders(ctx, req, s); err != nil {
		return nil, err
	}

	resp, err := provider.DoSSRFProtectedRequest(req, s.timeout)
	if err != nil {
		return nil, fmt.Errorf("call http guardrail: %w", err)
	}
	defer resp.Body.Close()
	data, err := provider.ReadUpstreamBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read http guardrail response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("http guardrail returned status %d", resp.StatusCode)
	}
	var got inbound
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("http guardrail returned an empty response")
	}
	if err := json.Unmarshal(data, &got); err != nil {
		return nil, fmt.Errorf("decode http guardrail response: %w", err)
	}
	return decide(in, &got), nil
}

// outboundFor 组装远端请求体；身份哈希需要 Store 时实时查询，绝不使用快照。
func (k *kind) outboundFor(ctx context.Context, in *guardrail.EvalInput) *outbound {
	texts := in.Texts
	if texts == nil {
		texts = []string{}
	}
	rows := make([]outboundMessage, 0, len(in.Messages))
	for _, m := range in.Messages {
		rows = append(rows, outboundMessage{
			Role: m.Role, Content: m.Content,
			Name: m.Name, ToolCallID: m.ToolCallID, ToolCalls: m.ToolCalls,
		})
	}
	data := requestData{
		UserAPIKeyUserID: strconv.FormatUint(uint64(in.UserID), 10),
		UserAPIKeyTeamID: strconv.FormatUint(uint64(in.GroupID), 10),
	}
	if k.store != nil && in.APIKeyID > 0 {
		key, err := k.store.GetAPIKeyByID(ctx, in.APIKeyID)
		if err == nil && key != nil {
			data.UserAPIKeyHash = key.ProxyTokenHash
		}
	}
	return &outbound{
		InputType:          inputType(in),
		GuardrailCallID:      in.RequestID,
		GuardrailTraceID:     in.RequestID,
		Texts:              texts,
		StructuredMessages: rows,
		RequestData:        data,
		GuardrailVersion:     version.Version,
		Model:              in.Model,
	}
}

// inputType 是输入侧别；引擎未提供时按事件兜底。
func inputType(in *guardrail.EvalInput) string {
	switch in.InputType {
	case "request", "response":
		return in.InputType
	}
	if in.Event == guardrail.EventPostCall {
		return "response"
	}
	return "request"
}

// applyCredentialHeaders 实时解析凭据中的 header 密钥并注入请求头。
// 凭据停用、缺失或找不到指定 secret 一律按护栏失败处理，不静默回退。
func (k *kind) applyCredentialHeaders(ctx context.Context, req *http.Request, s *settings) error {
	if len(s.headerSecrets) == 0 {
		return nil
	}
	if k.store == nil {
		return fmt.Errorf("%w: http guardrail credential store unavailable", guardrail.ErrGuardrailUnavailable)
	}
	cred, err := k.store.GetCredentialByID(ctx, s.credentialID)
	if err != nil {
		return fmt.Errorf("load http guardrail credential %d: %w", s.credentialID, err)
	}
	if cred == nil || !cred.Enabled {
		return fmt.Errorf("http guardrail credential %d is disabled", s.credentialID)
	}
	items, err := cred.GetSecrets()
	if err != nil {
		return fmt.Errorf("decrypt http guardrail credential %d: %w", s.credentialID, err)
	}
	for header, secretKey := range s.headerSecrets {
		value := ""
		for _, it := range items {
			if it.Key != secretKey {
				continue
			}
			loc := strings.ToLower(strings.TrimSpace(it.Location))
			if loc == "" || loc == model.SecretLocationHeader {
				value = it.Value
				break
			}
		}
		if value == "" {
			return fmt.Errorf("http guardrail credential %d has no usable header secret %q",
				s.credentialID, secretKey)
		}
		req.Header.Set(header, value)
	}
	return nil
}

// decide 按设计 §内置护栏规格 4 的动作映射表与原样段回写语义给出裁决。
func decide(in *guardrail.EvalInput, got *inbound) *guardrail.Verdict {
	classification := classifyAction(got.Action)

	// BLOCKED 优先：设计 §733-737 把原样段回写（含长度不等、tool_calls）
	// 限定在「非 BLOCKED」条件，§744 明确改写结果丢弃。远端明确的策略命中
	// 必须保留 blocked_reason 报 block，不能被降级成 503 guardrail_unavailable。
	if got.Action == actionBlocked {
		reason := truncateRunes(got.BlockedReason, maxDetailReasonRunes)
		if reason == "" {
			reason = defaultBlockedReason
		}
		return &guardrail.Verdict{
			Action: guardrail.ActionBlock,
			Reason: reason,
			Detail: detail(classification, "block", "none"),
		}
	}

	// 响应形态的两条硬失败与 failure_mode 无关：返回 error 会被 fail_open 放行，
	// 因此返回「不可应用的裁决」，由引擎的契约违约通道（hardFail）兜成 503。
	if len(got.Texts) > 0 && len(got.Texts) != len(in.Texts) {
		return hardFailure(fmt.Sprintf("texts length mismatch: got %d, want %d", len(got.Texts), len(in.Texts)))
	}
	if len(got.ToolCalls) > 0 {
		return hardFailure("tool_calls returned without being sent")
	}

	if len(got.StructuredMessages) > 0 {
		rows, structured, fail := structuredRows(in.Messages, got.StructuredMessages)
		if fail != "" {
			return hardFailure(fail)
		}
		if structured {
			// Task 17 硬前置（方案 a）：结构化通道不覆盖 tool_calls.arguments，
			// 而引擎「rows 胜出即丢弃 texts 链」会让 arguments 的脱敏被整条丢掉。
			// 存在 arguments 单元时禁止走结构化回写：优先用严格等长的 texts，
			// 没有可用 texts 就硬失败，绝不静默放过明文参数。
			if hasToolCallArguments(in) {
				// texts 是 echo 时对 args 单元没有实际改写：此时若放行，
				// 动作记 mask 而 ApplyMask 是 no-op，明文参数会发往上游。
				if argsTextsRewritten(in, got.Texts) {
					return maskedTexts(got.Texts, detail(classification, "mask", "texts"))
				}
				return hardFailure("structured_messages rewrite cannot cover tool_calls.arguments")
			}
			return &guardrail.Verdict{
				Action:         guardrail.ActionMask,
				MaskedMessages: rows,
				Detail:         detail(classification, "mask", "messages"),
			}
		}
	}
	// 全部行 echo 时结构化消息不写回，改从 texts 读结果。
	if len(got.Texts) > 0 {
		return maskedTexts(got.Texts, detail(classification, "mask", "texts"))
	}
	if got.Action != actionNone && got.Action != "" {
		return &guardrail.Verdict{
			Action: guardrail.ActionFlag,
			Reason: "remote guardrail declared intervention without rewrite",
			Detail: detail(classification, "flag", "none"),
		}
	}
	return &guardrail.Verdict{Action: guardrail.ActionAllow, Detail: detail(classification, "allow", "none")}
}

// maskedTexts 生成与 EvalInput.Texts 严格等长的脱敏结果。
func maskedTexts(texts []string, d map[string]any) *guardrail.Verdict {
	masked := make([]string, len(texts))
	copy(masked, texts)
	return &guardrail.Verdict{Action: guardrail.ActionMask, MaskedTexts: masked, Detail: d}
}

// hardFailure 返回会被引擎判为契约违约的裁决，见 hardFailActionPrefix。
// code 只能是本地生成的分类/计数，绝不含远端文本。
func hardFailure(code string) *guardrail.Verdict {
	return &guardrail.Verdict{Action: guardrail.Action(hardFailActionPrefix + code)}
}

// classifyAction 把远端动作折成可入 detail 的分类，绝不把未知取值原文写进审计。
func classifyAction(action string) string {
	switch action {
	case actionBlocked:
		return "blocked"
	case actionNone, "":
		return "none"
	case actionIntervened:
		return "intervened"
	default:
		return "other"
	}
}

// detail 只存命中分类与裁决，不存 blocked_reason 原文、不存原文或脱敏后的值。
func detail(classification, outcome, rewrite string) map[string]any {
	return map[string]any{
		"remote_action": classification,
		"outcome":       outcome,
		"rewrite":       rewrite,
	}
}

// responseRow 是远端结构化行及其可写回 Role/Content 视图。
type responseRow struct {
	raw map[string]any
	msg guardrail.Message
}

// structuredRows 实现 _structured_rows_to_write_back：
//   - 行数不等直接采用返回行；
//   - 行数相等逐行做纯双向包含 echo 检测（默认路径 _is_shown_row）；
//   - 全 echo 视为没有结构化改写，改从 texts 读结果。
//
// fail 非空表示返回行无法表达成 Message，按硬失败处理。
func structuredRows(sent []guardrail.Message, returned []map[string]any) (rows []guardrail.Message, structured bool, fail string) {
	converted := make([]responseRow, 0, len(returned))
	for _, row := range returned {
		msg, err := messageFromRow(row)
		if err != "" {
			return nil, false, err
		}
		converted = append(converted, responseRow{raw: row, msg: msg})
	}
	// echo 检测必须按「发出去的完整行」判定，否则远端原样回显带工具字段的行
	// 会被当成改写，含 args 单元时进一步升级成硬失败。
	shown := make([]map[string]any, len(sent))
	for i := range sent {
		var err string
		shown[i], err = declaredRow(sent[i])
		if err != "" {
			return nil, false, err
		}
	}

	if len(converted) != len(sent) {
		rows = make([]guardrail.Message, len(converted))
		for i := range converted {
			rows[i] = converted[i].msg
		}
		return rows, true, ""
	}

	rows = make([]guardrail.Message, len(sent))
	for i := range sent {
		if isEcho(shown[i], converted[i].raw) {
			rows[i] = sent[i]
			continue
		}
		// 远端返回行丢掉工具键时以发出去的元数据补齐：结构化通道只改写 content，
		// 串行链里的下一个护栏仍要能发出完整行。
		merged := converted[i].msg
		if merged.Name == "" {
			merged.Name = sent[i].Name
		}
		if merged.ToolCallID == "" {
			merged.ToolCallID = sent[i].ToolCallID
		}
		if len(merged.ToolCalls) == 0 {
			merged.ToolCalls = sent[i].ToolCalls
		}
		rows[i] = merged
		structured = true
	}
	if !structured {
		return nil, false, ""
	}
	return rows, true, ""
}

// messageFromRow 把远端结构化行折成 Message；工具字段按原 JSON 保留。
func messageFromRow(row map[string]any) (guardrail.Message, string) {
	if row == nil {
		return guardrail.Message{}, "structured_messages contains a non-object row"
	}
	role, ok := row["role"].(string)
	if !ok {
		return guardrail.Message{}, "structured_messages row has no string role"
	}
	var m guardrail.Message
	m.Role = role
	switch v := row["content"].(type) {
	case nil:
	case string:
		m.Content = v
	default:
		// Message.Content 是字符串，无法无损采用数组等非字符串内容；
		// 静默丢弃会漏脱敏，按硬失败处理。
		return guardrail.Message{}, "structured_messages row has non-string content"
	}
	if v, ok := row["name"]; ok {
		s, ok := v.(string)
		if !ok {
			return guardrail.Message{}, "structured_messages row has non-string name"
		}
		m.Name = s
	}
	if v, ok := row["tool_call_id"]; ok {
		s, ok := v.(string)
		if !ok {
			return guardrail.Message{}, "structured_messages row has non-string tool_call_id"
		}
		m.ToolCallID = s
	}
	if v, ok := row["tool_calls"]; ok && v != nil {
		raw, err := json.Marshal(v)
		if err != nil {
			return guardrail.Message{}, "structured_messages row has invalid tool_calls"
		}
		m.ToolCalls = raw
	}
	return m, ""
}

// declaredRow 还原发出去的完整行，供 echo 的双向包含判定使用。
func declaredRow(m guardrail.Message) (map[string]any, string) {
	shown := map[string]any{"role": m.Role, "content": m.Content}
	if m.Name != "" {
		shown["name"] = m.Name
	}
	if m.ToolCallID != "" {
		shown["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		var calls any
		if err := json.Unmarshal(m.ToolCalls, &calls); err != nil {
			return nil, "sent structured_messages row has invalid tool_calls"
		}
		shown["tool_calls"] = calls
	}
	return shown, ""
}

// isEcho 用纯双向包含判定回显（不实现宽松的 _is_echo 变体）：
// 发送行声明的全部键（含工具字段），返回行多键少键或值不同都不是 echo。
func isEcho(shown, returned map[string]any) bool {
	return containsAll(shown, returned) && containsAll(returned, shown)
}

// containsAll 报告 inner 的每个键与值是否都在 outer 中。
func containsAll(outer, inner map[string]any) bool {
	for k, v := range inner {
		got, ok := outer[k]
		if !ok || !reflect.DeepEqual(got, v) {
			return false
		}
	}
	return true
}

// hasToolCallArguments 报告本次请求是否含 tool_calls 参数单元。
// Path 由 Surface 生成，形状为 "...tool_calls.N.function.arguments"。
func hasToolCallArguments(in *guardrail.EvalInput) bool {
	for _, u := range in.Units {
		if isToolCallArgumentsPath(u.Path) {
			return true
		}
	}
	return false
}

// isToolCallArgumentsPath 报告一个 unit 路径是否指向 tool_calls 参数。
func isToolCallArgumentsPath(path string) bool {
	return strings.Contains(path, ".tool_calls.") && strings.HasSuffix(path, ".arguments")
}

// argsTextsRewritten 断言 texts 改写真的覆盖了全部 tool_calls.arguments 单元。
// in.Texts 与 in.Units 由引擎一一对应生成；长度不自洽时按未改写处理（硬失败）。
func argsTextsRewritten(in *guardrail.EvalInput, texts []string) bool {
	if len(texts) != len(in.Texts) || len(in.Units) != len(in.Texts) {
		return false
	}
	for i, u := range in.Units {
		if isToolCallArgumentsPath(u.Path) && texts[i] == in.Texts[i] {
			return false
		}
	}
	return true
}

// truncateRunes 按字符（而非字节）截断不可信外部文本。
func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}
