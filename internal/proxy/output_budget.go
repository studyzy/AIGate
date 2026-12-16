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

import "aigate/internal/model"

// 本文件：把「模型配置里声明的输出/上下文上限」变成真实的转发约束。
//
// 背景：provider_models.context_window / max_output_tokens 原先只是展示字段，不参与转发；
// 客户端（如 Codex）会按模型能力自报 max_output_tokens，一旦管理端把它配成远超上游
// 实际能力的值（例如 1024000），上游就会直接 400（max_tokens 超限 / 输入+输出超窗口），
// 而网关只会看到一个笼统的 400。这里在转发前做两道收敛：
//   - 输出上限不得超过模型声明的 MaxOutputTokens；
//   - 输出上限 + 输入估算不得超过模型声明的 ContextWindow（留出配额余量）。
//
// 估算刻意保守（按 2 字符/token 计），宁可少给输出预算，也不让请求因超限被上游拒绝。

const (
	// outputBudgetMinFloor 是收敛后可接受的最小输出预算：再小就没有实际生成空间了。
	outputBudgetMinFloor = 1024
	// outputBudgetCharsPerToken 是保守的 token 估算比（每 2 个字符按 1 token 计）。
	outputBudgetCharsPerToken = 2
	// outputBudgetSafetyMargin 预留给上游模板/工具定义的额外 token。
	outputBudgetSafetyMargin = 4096
)

// capOutputBudgetByModel 按模型的声明能力收敛请求里的输出上限（Responses 形态与 chat 形态都适用）。
//
// 该函数只收紧、不放大：调用方已有的更严上限（密钥级）仍然生效。
func capOutputBudgetByModel(reqBody map[string]any, resolved *model.Resolved) {
	if resolved == nil {
		return
	}
	if limit := outputBudgetLimit(reqBody, resolved); limit > 0 {
		enforceMaxTokens(reqBody, limit)
	}
}

// outputBudgetLimit 结合模型声明算出一个安全的输出上限；0 表示不限制。
func outputBudgetLimit(reqBody map[string]any, resolved *model.Resolved) int {
	limit := resolved.MaxOutputTokens
	if resolved.ContextWindow > 0 {
		room := resolved.ContextWindow - estimateInputTokens(reqBody) - outputBudgetSafetyMargin
		if room < outputBudgetMinFloor {
			room = outputBudgetMinFloor
		}
		if limit <= 0 || room < limit {
			limit = room
		}
	}
	return limit
}

// estimateInputTokens 粗略估算请求体的输入 token 数：把消息/输入里的文本按保守比例折算。
//
// Responses 形态**必须**走 input 分支：它没有 messages 字段，只看 messages 会把输入当成 0，
// 于是输出预算按整个窗口下发——正是要修的那种「看起来合规、上游照样 400」。
func estimateInputTokens(reqBody map[string]any) int {
	chars := 0
	if items, ok := reqBody["input"].([]any); ok {
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			chars += countContentChars(item["content"])
			chars += countContentChars(item["arguments"])
			chars += countContentChars(item["output"])
		}
	} else if s, ok := reqBody["input"].(string); ok {
		chars += len(s)
	}
	switch v := reqBody["messages"].(type) {
	case []any:
		for _, raw := range v {
			msg, _ := raw.(map[string]any)
			chars += countContentChars(msg["content"])
			if calls, ok := msg["tool_calls"].([]any); ok {
				for _, c := range calls {
					call, _ := c.(map[string]any)
					fn, _ := call["function"].(map[string]any)
					chars += countContentChars(fn["arguments"])
					chars += countContentChars(fn["name"])
				}
			}
		}
	case string:
		chars += len(v)
	}
	chars += countContentChars(reqBody["instructions"])
	return chars/outputBudgetCharsPerToken + 1
}

// countContentChars 统计 content 字段的字符数（字符串或 part 数组）。
func countContentChars(v any) int {
	switch c := v.(type) {
	case string:
		return len(c)
	case []any:
		n := 0
		for _, raw := range c {
			part, _ := raw.(map[string]any)
			if s, ok := part["text"].(string); ok {
				n += len(s)
			}
			if s, ok := part["content"].(string); ok {
				n += len(s)
			}
		}
		return n
	case map[string]any:
		return countContentChars(c["text"]) + countContentChars(c["content"])
	}
	return 0
}
