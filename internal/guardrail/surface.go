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

import (
	"encoding/json"
	"fmt"
)

// UnitKind 标记一个待扫描片段的种类。结构化回写（MaskedMessages）只能覆盖
// role 结构化行里的文本；工具参数单元没有对应的表达位置，只能由 ApplyMask 改写。
// 用显式种类而不是从 Path 猜形状：三个入口的工具参数路径各不相同，靠字符串
// 匹配会漏掉整类单元，进而让结构化通道丢掉它们的脱敏结果。
type UnitKind string

const (
	// UnitKindText 是普通文本（零值，保持既有构造方式不变）。
	UnitKindText UnitKind = ""
	// UnitKindToolArguments 是工具参数：chat 的 tool_calls.arguments、
	// Anthropic 的 tool_use.input、Responses 的 function_call.arguments。
	UnitKindToolArguments UnitKind = "tool_arguments"
)

// TextUnit 是一个待扫描的文本片段。Path 是稳定定位符，用于审计与定位，
// 例如 "messages.3.content"、"messages.0.tool_calls.0.function.arguments"；
// Kind 由 Surface 在构造时填好，供护栏判定可用的回写通道。
type TextUnit struct {
	Path string
	Text string
	// Role 是该片段所属消息的角色（system/user/assistant/tool）；
	// 不属于任何消息的片段（如 Responses 的 instructions）为空。
	Role string
	// Kind 是单元种类；零值表示普通文本。
	Kind UnitKind
}

// Message 是 role 结构化的一行，对应 structured_messages 视图。
// 裁判护栏靠它取「末尾连续 user 块」与对话上下文，远程护栏靠它收发 structured_messages。
//
// 除 role/content 外还带 OpenAI 消息行的可选工具字段：严格按消息类型解析的远端
// （严格消息类型）要求 role=tool 行带 tool_call_id、assistant 的
// tool_calls 行带 tool_calls，缺键会 400。ToolCalls 存原始 JSON，避免契约层
// 复制一份 OpenAI tool_call 结构；它是只读值，Surface 只改写 Content。
type Message struct {
	Role       string
	Content    string
	Name       string
	ToolCallID string
	ToolCalls  json.RawMessage
}

// Surface 是一次请求或响应的可扫描视图。
type Surface interface {
	// Route 返回入口标识：chat.completions | anthropic.messages | responses。
	Route() string
	// Units 返回全部待扫描文本，顺序稳定。
	Units() []TextUnit
	// Messages 返回 role 结构化视图，顺序稳定；无法还原角色的入口返回 nil。
	Messages() []Message
	// ApplyMask 按与 Units 一一对应的顺序写回脱敏文本。
	// 长度不一致返回错误，调用方按护栏失败策略处理。
	ApplyMask(masked []string) error
	// ApplyMessages 按与 Messages 一一对应的顺序写回结构化消息。
	// 长度不一致返回错误，调用方按护栏失败策略处理。
	ApplyMessages(rows []Message) error
	// Bytes 返回回写后的完整 body。
	Bytes() ([]byte, error)
}

// ApplyDecision 把引擎给出的脱敏结果写回 Surface；无 mask 时为 no-op。
// View 与数据不匹配、或 Surface 长度不一致时返回错误，调用方按 failure_mode 处理。
//
// 回写路径互斥由本函数兜底：一次裁决只会走 ApplyMask 或 ApplyMessages 其中之一，
// 因为 Decision.View 只能取一个值。不匹配（View 要求某个字段而该字段为空）按实现缺陷
// 处理并返回 ErrInvalidConfig，绝不静默降级为不改写。
func ApplyDecision(s Surface, d *Decision) error {
	// 两个入参都是调用方的必备参数：nil 属编程缺陷，返回错误而非 panic。
	if s == nil {
		return fmt.Errorf("%w: surface is nil", ErrInvalidConfig)
	}
	if d == nil {
		return fmt.Errorf("%w: decision is nil", ErrInvalidConfig)
	}
	switch d.View {
	case MaskedNone:
		return nil
	case MaskedUnits:
		if len(d.MaskedTexts) == 0 {
			return fmt.Errorf("%w: view=units requires non-empty MaskedTexts", ErrInvalidConfig)
		}
		if err := s.ApplyMask(d.MaskedTexts); err != nil {
			return fmt.Errorf("apply mask: %w", err)
		}
		return nil
	case MaskedMessages:
		if len(d.MaskedRows) == 0 {
			return fmt.Errorf("%w: view=messages requires non-empty MaskedRows", ErrInvalidConfig)
		}
		if err := s.ApplyMessages(d.MaskedRows); err != nil {
			return fmt.Errorf("apply messages: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown masked view %q", ErrInvalidConfig, d.View)
	}
}
