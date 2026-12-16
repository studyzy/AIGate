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

package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// 本文件定义模型级「兼容选项」（provider_models.compat_options，JSON 对象）。
//
// 背景：不同上游对同一协议的实现差异很大（默认输出上限、思考参数、图片、历史推理项等），
// 而 Codex 这类 Agent 客户端对这些差异极其敏感。兼容选项把「为某个上游打的补丁」收敛成
// 按模型声明的数据，而不是散落在转发代码里的 if 分支：
//   - 新增一种适配只需加一个字段 + 一处消费点；
//   - 未配置（空对象）时行为与旧版本逐字一致，保证 v0.x 向后兼容；
//   - 解析严格（未知字段、非法取值一律拒绝），写错配置在管理面就暴露，而不是在数据面静默失效。

// Responses 入口对 anthropic-messages 模型的转发方式（CompatOptions.ResponsesRoute）。
const (
	// ResponsesRouteChat 经 chat completions 中间形态转换（默认，历史行为）。
	ResponsesRouteChat = "chat"
	// ResponsesRouteMessages 直接把 Responses 请求转换为 Anthropic Messages：
	// 保留 system、思考块签名回放、自定义工具与图片位置，适合 Codex 等 Agent 客户端。
	ResponsesRouteMessages = "messages"
)

// 历史推理项保留策略（CompatOptions.ReasoningHistory），仅作用于 openai-responses 直通。
const (
	// ReasoningHistoryKeep 原样转发（默认）。
	ReasoningHistoryKeep = "keep"
	// ReasoningHistoryOpenAIOnly 只保留 OpenAI 自己能回放的推理项：丢弃带明文 content 的
	// （如 DeepSeek）与非 OpenAI 密文的；保留项若没有 encrypted_content 则去掉其 id，
	// 避免 store:false 下上游按 id 查存储失败。用于会话中途从其他模型切入 GPT。
	ReasoningHistoryOpenAIOnly = "openai_only"
	// ReasoningHistoryDrop 丢弃全部历史推理项。
	ReasoningHistoryDrop = "drop"
)

// 换模型策略（CompatOptions.Fallback）。
const (
	// FallbackOff 关闭换模型（默认，行为与旧版本逐字一致）。
	FallbackOff = "off"
	// FallbackOn 开启换模型：首字节写出之前，上游出现可用性问题（连接失败、429、5xx、529）
	// 且重试用尽时，按候选集的 (priority, provider_model_id) 切到下一个上游模型。
	FallbackOn = "on"
)

// 熔断与 fallback 的取值上界。
const (
	// MaxBreakerThreshold 是连续失败阈值上限（超过就没有「快速失败」的意义了）。
	MaxBreakerThreshold = 100
	// MaxBreakerCooldownSeconds 是熔断冷却上限（1 小时）。
	MaxBreakerCooldownSeconds = 3600
)

// maxCompatHeaders 限制固定上游头的数量，防止把任意大对象塞进模型配置。
const maxCompatHeaders = 32

// CompatOptions 是模型级兼容选项；零值表示「不做任何适配」。
type CompatOptions struct {
	// DefaultMaxOutputTokens 客户端未给输出上限时补上的默认值（Responses 入口）；0 表示不补。
	// Anthropic Messages 不给 max_tokens 时默认只有 4096，长任务会被截断成 incomplete。
	DefaultMaxOutputTokens int `json:"default_max_output_tokens,omitempty"`
	// MaxOutputTokensLimit 客户端输出上限的模型级封顶；0 表示不封顶（密钥级上限仍然生效）。
	MaxOutputTokensLimit int `json:"max_output_tokens_limit,omitempty"`
	// DefaultReasoningEffort 客户端未给 reasoning.effort 时补上的默认值（Responses 入口）。
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
	// UpstreamHeaders 每次转发都附带的固定上游请求头（如 anthropic-beta）。
	// 与 custom_http_headers（仅在客户端带同值时透传）不同，这里的头由网关无条件注入。
	UpstreamHeaders map[string]string `json:"upstream_headers,omitempty"`
	// ResponsesRoute Responses 入口转发 anthropic-messages 模型的方式："chat"（默认）| "messages"。
	ResponsesRoute string `json:"responses_route,omitempty"`
	// AnthropicThinking messages 路线原样下发的 thinking 对象（如 {"type":"adaptive"}）。
	// type 为 adaptive 时 reasoning.effort 映射到 output_config.effort；
	// 未配置时按 reasoning.effort 生成 {"type":"enabled","budget_tokens":N}。
	AnthropicThinking json.RawMessage `json:"anthropic_thinking,omitempty"`
	// ReasoningHistory 历史推理项保留策略（openai-responses 直通）："keep"（默认）| "openai_only" | "drop"。
	ReasoningHistory string `json:"reasoning_history,omitempty"`
	// StripImages 把请求中的图片替换为文字说明（上游不支持图片输入、或会静默忽略图片时使用）。
	StripImages bool `json:"strip_images,omitempty"`
	// RepairHistory 直通前修复历史 input（openai-responses）：去掉其他上游格式或前缀与类型不符的 item id、
	// 修复/丢弃非法工具参数、重命名重复 call_id、丢弃占位工具调用、展开被序列化的助手文本。
	// 会话中途从其他模型切入时，严格校验 id 前缀的上游（如 OpenAI）否则会 400。messages 路线恒做修复。
	RepairHistory bool `json:"repair_history,omitempty"`
	// MaxRetries 首字节写出前的上游重试次数（连接失败、429、5xx、529）；0 表示不重试。
	// 全部数据面路线（chat / messages / responses 直通 / Anthropic 入口）通用。
	MaxRetries int `json:"max_retries,omitempty"`
	// StreamIdleTimeoutSeconds messages 路线流式响应两次上游数据之间允许的最长静默；0 表示不限。
	StreamIdleTimeoutSeconds int `json:"stream_idle_timeout_seconds,omitempty"`
	// Fallback 上游不可用时是否换模型："off"（默认）| "on"。
	// 只在**首字节写出之前**生效；4xx（请求本身有问题）永不换模型。
	Fallback string `json:"fallback,omitempty"`
	// BreakerThreshold 连续多少次可用性失败后打开该模型的熔断；0 表示不熔断。
	// 熔断打开期间该模型不参与转发（含 fallback 候选），避免把请求打进已挂掉的上游。
	BreakerThreshold int `json:"breaker_threshold,omitempty"`
	// BreakerCooldownSeconds 熔断打开后的冷却时长（秒）；0 表示用默认 30 秒。
	BreakerCooldownSeconds int `json:"breaker_cooldown_seconds,omitempty"`
}

// IsZero 报告是否未配置任何兼容选项。
func (o CompatOptions) IsZero() bool {
	return o.DefaultMaxOutputTokens == 0 &&
		o.MaxOutputTokensLimit == 0 &&
		o.DefaultReasoningEffort == "" &&
		len(o.UpstreamHeaders) == 0 &&
		o.ResponsesRoute == "" &&
		len(o.AnthropicThinking) == 0 &&
		o.ReasoningHistory == "" &&
		!o.StripImages &&
		!o.RepairHistory &&
		o.MaxRetries == 0 &&
		o.StreamIdleTimeoutSeconds == 0 &&
		o.Fallback == "" &&
		o.BreakerThreshold == 0 &&
		o.BreakerCooldownSeconds == 0
}

// MessagesRoute 报告 Responses 入口是否应直接走 Anthropic Messages 转换。
func (o CompatOptions) MessagesRoute() bool {
	return o.ResponsesRoute == ResponsesRouteMessages
}

// AdaptiveThinking 报告 anthropic_thinking 是否为 adaptive 形态（effort 走 output_config）。
func (o CompatOptions) AdaptiveThinking() bool {
	if len(o.AnthropicThinking) == 0 {
		return false
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(o.AnthropicThinking, &head); err != nil {
		return false
	}
	return head.Type == "adaptive"
}

// validReasoningEfforts 是 default_reasoning_effort 允许的取值（覆盖 OpenAI 与 Codex 的等级）。
var validReasoningEfforts = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true,
}

// ParseCompatOptions 严格解析兼容选项 JSON：空串 / null / {} 返回零值；
// 未知字段、类型错误与非法取值返回错误（错误文案为英文，可直接回给调用方）。
func ParseCompatOptions(raw []byte) (CompatOptions, error) {
	var out CompatOptions
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return out, nil
	}
	if trimmed[0] != '{' {
		return out, fmt.Errorf("compat_options must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return CompatOptions{}, fmt.Errorf("invalid compat_options: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if err := out.Validate(); err != nil {
		return CompatOptions{}, err
	}
	return out, nil
}

// Validate 校验各字段取值范围。
func (o CompatOptions) Validate() error {
	if o.DefaultMaxOutputTokens < 0 || o.MaxOutputTokensLimit < 0 {
		return fmt.Errorf("compat_options output token values must be >= 0")
	}
	if o.MaxOutputTokensLimit > 0 && o.DefaultMaxOutputTokens > o.MaxOutputTokensLimit {
		return fmt.Errorf("compat_options.default_max_output_tokens must not exceed max_output_tokens_limit")
	}
	if o.DefaultReasoningEffort != "" && !validReasoningEfforts[o.DefaultReasoningEffort] {
		return fmt.Errorf("compat_options.default_reasoning_effort is not a known effort level")
	}
	if len(o.UpstreamHeaders) > maxCompatHeaders {
		return fmt.Errorf("compat_options.upstream_headers allows at most %d entries", maxCompatHeaders)
	}
	for k, v := range o.UpstreamHeaders {
		if !validHeaderName(k) || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("compat_options.upstream_headers has an invalid header %q", k)
		}
		if isReservedUpstreamHeader(k) {
			return fmt.Errorf("compat_options.upstream_headers must not set %q", k)
		}
	}
	switch o.ResponsesRoute {
	case "", ResponsesRouteChat, ResponsesRouteMessages:
	default:
		return fmt.Errorf("compat_options.responses_route must be one of: chat, messages")
	}
	if len(o.AnthropicThinking) > 0 {
		var obj map[string]any
		if err := json.Unmarshal(o.AnthropicThinking, &obj); err != nil || obj == nil {
			return fmt.Errorf("compat_options.anthropic_thinking must be a JSON object")
		}
		if t, _ := obj["type"].(string); t == "" {
			return fmt.Errorf("compat_options.anthropic_thinking.type is required")
		}
	}
	switch o.ReasoningHistory {
	case "", ReasoningHistoryKeep, ReasoningHistoryOpenAIOnly, ReasoningHistoryDrop:
	default:
		return fmt.Errorf("compat_options.reasoning_history must be one of: keep, openai_only, drop")
	}
	if o.MaxRetries < 0 || o.MaxRetries > 5 {
		return fmt.Errorf("compat_options.max_retries must be between 0 and 5")
	}
	if o.StreamIdleTimeoutSeconds < 0 || o.StreamIdleTimeoutSeconds > 3600 {
		return fmt.Errorf("compat_options.stream_idle_timeout_seconds must be between 0 and 3600")
	}
	switch o.Fallback {
	case "", FallbackOff, FallbackOn:
	default:
		return fmt.Errorf("compat_options.fallback must be one of: off, on")
	}
	if o.BreakerThreshold < 0 || o.BreakerThreshold > MaxBreakerThreshold {
		return fmt.Errorf("compat_options.breaker_threshold must be between 0 and %d", MaxBreakerThreshold)
	}
	if o.BreakerCooldownSeconds < 0 || o.BreakerCooldownSeconds > MaxBreakerCooldownSeconds {
		return fmt.Errorf("compat_options.breaker_cooldown_seconds must be between 0 and %d", MaxBreakerCooldownSeconds)
	}
	if o.BreakerCooldownSeconds > 0 && o.BreakerThreshold == 0 {
		return fmt.Errorf("compat_options.breaker_cooldown_seconds requires breaker_threshold")
	}
	return nil
}

// isReservedUpstreamHeader 报告是否为网关自行管理、不允许被模型配置覆盖的头（鉴权与传输层）。
func isReservedUpstreamHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "X-Api-Key", "X-Goog-Api-Key", "Host", "Content-Length", "Content-Type",
		"Transfer-Encoding", "Connection":
		return true
	}
	return false
}

// validHeaderName 按 RFC 7230 token 规则校验头名。
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if c > 0x7e || c <= 0x20 || strings.ContainsRune("\"(),/:;<=>?@[\\]{}", c) {
			return false
		}
	}
	return true
}

// EncodeCompatOptions 把兼容选项序列化为落库字符串；零值落 "{}"。
func EncodeCompatOptions(o CompatOptions) (string, error) {
	if o.IsZero() {
		return "{}", nil
	}
	b, err := json.Marshal(o)
	if err != nil {
		return "", fmt.Errorf("encode compat_options: %w", err)
	}
	return string(b), nil
}

// GetCompatOptions 解析落库的兼容选项；历史行为一致起见，解析失败按零值处理并由写入侧保证合法。
func (m ProviderModel) GetCompatOptions() CompatOptions {
	o, err := ParseCompatOptions([]byte(m.CompatOptions))
	if err != nil {
		return CompatOptions{}
	}
	return o
}
