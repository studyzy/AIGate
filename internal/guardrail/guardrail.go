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

// Package guardrail 是护栏功能的契约层与执行层：事件/动作/裁决类型、Surface 屏蔽入口差异、
// Kind 护栏实现接口、注册表、引擎（绑定解析、并发执行、结果聚合）。
//
// 边界（见 docs/plans/2026-12-14-guardrail-design.md §总体架构）：
//   - 依赖方向为 internal/guardrail → internal/model、internal/provider；
//   - 本包**不 import internal/proxy 与 internal/admin**，避免循环依赖——数据面与管理面
//     只通过这里的导出类型与 Engine 交互；
//   - 本包不直接写 HTTP：错误体由 internal/httpx 在调用方组装。
package guardrail

import (
	"context"
	"encoding/json"
	"errors"
)

// Event 是护栏运行的生命周期阶段。
type Event string

const (
	EventPreCall     Event = "pre_call"     // 上游调用前，可 block/mask
	EventPostCall    Event = "post_call"    // 上游返回后，可 block/mask
	EventLoggingOnly Event = "logging_only" // 仅记录，永不改变请求或响应
)

// Action 是单条护栏对本次内容的裁决。
type Action string

const (
	ActionAllow Action = "allow"
	ActionFlag  Action = "flag"  // 命中但只记录
	ActionMask  Action = "mask"  // 命中并脱敏后放行
	ActionBlock Action = "block" // 命中并拒绝
	ActionError Action = "error" // 护栏自身失败，按 failure_mode 处理
)

// MaskedView 指出本次聚合结果要按哪条路径回写。
type MaskedView string

const (
	MaskedNone     MaskedView = ""         // 没有 mask（allow / flag / block）
	MaskedUnits    MaskedView = "units"    // 走 Surface.ApplyMask(Decision.MaskedTexts)
	MaskedMessages MaskedView = "messages" // 走 Surface.ApplyMessages(Decision.MaskedRows)
)

// 契约层与引擎共用的哨兵错误，供 errors.Is 判定。
var (
	// ErrUnknownGuardrail 表示请求 metadata 点名的护栏不存在（或未启用）。
	ErrUnknownGuardrail = errors.New("unknown guardrail")
	// ErrInvalidConfig 表示护栏配置或引擎内部契约不匹配（如 Decision.View 与其数据不自洽）。
	ErrInvalidConfig = errors.New("invalid guardrail config")
	// ErrGuardrailUnavailable 表示护栏不可用（未加载、正在重载或依赖的内部资源不可用）。
	ErrGuardrailUnavailable = errors.New("guardrail unavailable")
)

// EvalInput 是引擎传给具体护栏的输入。
type EvalInput struct {
	Texts     []string
	Units     []TextUnit
	Messages  []Message // role 结构化视图，可能为 nil
	Event     Event
	Route     string
	RequestID string
	APIKeyID  uint
	UserID    uint
	GroupID   uint
	Model     string
	Stream    bool
	// InputType 是输入侧别：request / response。
	// pre_call 与 logging_only 的请求侧为 request，post_call 与 logging_only 的响应侧为 response。
	InputType string
	// SessionID 是调用方提供的会话标识（可逆令牌化的会话级作用域用）；空串表示未提供。
	SessionID string
	// OwnerID 是密钥级隔离的命名空间，格式为十进制 APIKeyID 字符串。
	// 空串与 "0" 都表示没有可用密钥（管理面测试、内部调用），可逆令牌化据此降级。
	OwnerID string
	// Action 是该护栏在 guardrails.action 列上的顶层动作（block | log | ...）。
	// 只有以顶层 action 为动作来源的类型才读它（当前仅 llm_judge）；其余类型
	// 按设计 §动作优先级 忽略，避免同一份配置出现两套动作来源。
	// 引擎按条目逐次填入，Kind.Evaluate 收到的永远是本次护栏自己的值。
	Action string
}

// Verdict 是单条护栏的裁决。
type Verdict struct {
	Action     Action
	Reason     string
	Categories []string
	Score      *float64
	// MaskedTexts 仅在 ActionMask 时使用，必须与 EvalInput.Texts 等长。
	// 与 MaskedMessages 二选一，不同时非空。
	MaskedTexts []string
	// MaskedMessages 仅在 ActionMask 时使用，必须与 EvalInput.Messages 等长。
	MaskedMessages []Message
	// Detail 是写入 guardrail_runs 的结构化细节，禁止包含原文。
	Detail map[string]any
	// ProducedTokens 是本次 Evaluate 成功写入 vault 的令牌数。
	//
	// 只有 pre_call 会产生令牌；post_call / logging_only / 管理面测试面板恒为 0。
	// 它是数据面决定是否装配还原器的判据——Detail 不携带它（Detail 只进 guardrail_runs）。
	ProducedTokens int
}

// Kind 是护栏实现。实现必须并发安全，同一实例会被多个请求共享。
type Kind interface {
	// Name 返回注册名：keyword | llm_judge | decision_model | http。
	Name() string
	// Validate 在管理面写入与引擎加载时校验配置，未知字段必须拒绝。
	Validate(cfg json.RawMessage) error
	// SupportsMask 表示该类型是否可能返回 ActionMask。
	SupportsMask() bool
	// Evaluate 执行一次判定。返回 error 表示护栏自身失败，不是内容命中。
	Evaluate(ctx context.Context, in *EvalInput, cfg json.RawMessage) (*Verdict, error)
}

// Result 汇总本次所有护栏的单条结果。它不含运行记录主键：guardrail_runs 由
// GuardrailRunWriter 异步批量插入，自增 ID 在刷写后才存在；需要定位时用 Meta.RequestID 关联。
type Result struct {
	GuardrailID   uint
	GuardrailName string
	Kind          string
	Event         Event
	Action        Action
	Reason        string
	Categories    []string
	Score         *float64
	LatencyMS     int
	// ProducedTokens 见 Verdict.ProducedTokens：单条护栏产生的令牌数。
	ProducedTokens int
}

// Decision 汇总本次所有护栏的聚合结果。
type Decision struct {
	Action  Action // 聚合后的最终动作：block > error(fail_closed) > mask > flag > allow
	Results []Result
	// View 与下面两个字段三者自洽：View==MaskedNone 时两者都为空。
	View MaskedView
	// MaskedTexts 与输入 Surface.Units() 一一对应，View==MaskedUnits 时非空。
	MaskedTexts []string
	// MaskedRows 与输入 Surface.Messages() 一一对应，View==MaskedMessages 时非空。
	MaskedRows []Message
	// ProducedTokens 是本次请求各护栏 ProducedTokens 的合计；
	// logging_only 与流式 observe（dropRewrite）路径上恒为 0。
	ProducedTokens int
}

// Meta 是一次请求的身份与形态，由数据面在接入点填好。
// 它与 EvalInput 的区别：Meta 是「谁在什么形态下发起的」，EvalInput 是「这次要扫什么」。
// 引擎用 Meta 解析生效护栏、写运行记录、拼 X-AIGate-Guardrails 头。
type Meta struct {
	RequestID string // 见 §5.6：请求日志启用时复用其值，否则护栏生成
	Route     string // chat.completions | anthropic.messages | responses
	Event     Event  // pre_call | post_call | logging_only
	InputType string // request | response（见 EvalInput）
	Stream    bool   // 本次请求是否流式
	APIKeyID  uint   // APIKey.ID
	UserID    uint   // APIKey.UserID
	GroupID   uint   // APIKey.GroupID
	// Model 是解析后的上游模型名（model.platform 侧的 ModelID，不是客户端请求名）。
	Model string
	// ServiceModelName 是下游对外模型名（ai_model 的 down 行 name）：webhook 护栏事件按回显口径
	// 报它，与上游 Model（运行记录/日志口径）刻意不同（裁决 38）。
	ServiceModelName string
	// ServiceModelID 是解析后的下游 ai_model 的 down 行 id，模型级绑定按它匹配（裁决 37）。
	// 它不随本次选中的上游候选漂移：换候选上游时生效护栏集合保持不变。
	ServiceModelID uint
	// Guardrails 是请求 body metadata.guardrails 点名的护栏名（仅点名启用）。
	Guardrails []string
	// SessionID 是调用方提供的会话标识（X-AIGate-Session-Id 或 metadata.session_id）；
	// 空串表示未提供，可逆令牌化退化为单请求作用域。
	SessionID string
}
