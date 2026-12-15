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

// Package guardrail_test 的 Responses Surface 用例：只经导出接口验证 §5.3 的扫描范围、
// 两种视图、两条回写通道，以及「mask 只原地改写 reqBody、不额外调转换器」这条约束。
package guardrail_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"aigate/internal/guardrail"
)

// responsesInputArrayBody 是 §5.3 请求侧扫描范围的最小完整样本：
// instructions、message（content 字符串 / input_text 块）、function_call、
// function_call_output，外加一个不参与扫描的 input_image 部件。
func responsesInputArrayBody() map[string]any {
	return map[string]any{
		"model":             "gpt-4o",
		"instructions":      "system hint",
		"max_output_tokens": float64(512),
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hello secret"},
			map[string]any{
				"type": "message", "role": "assistant",
				"content": []any{
					map[string]any{"type": "input_image", "image_url": "https://example.com/a.png"},
					map[string]any{"type": "input_text", "text": "reply secret"},
					map[string]any{"type": "input_text", "text": "more secret"},
				},
			},
			map[string]any{"type": "function_call", "call_id": "call_1", "arguments": `{"q":"secret"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "tool secret"},
		},
	}
}

func TestResponsesInstructionsUnit(t *testing.T) {
	s := guardrail.NewResponsesRequestSurface(responsesInputArrayBody())
	if got := s.Route(); got != "responses" {
		t.Fatalf("Route() = %q, want responses", got)
	}
	units := s.Units()
	if len(units) == 0 || units[0].Path != "instructions" || units[0].Text != "system hint" {
		t.Fatalf("首个 unit = %#v, want instructions/system hint", units[0])
	}
	// instructions 不属于任何消息（TextUnit 的契约：Role 为空）。
	if units[0].Role != "" {
		t.Fatalf("instructions unit.Role = %q, want empty", units[0].Role)
	}
	if s := guardrail.NewResponsesResponseSurface(map[string]any{}); s.Route() != "responses" {
		t.Fatal("响应侧 Route() 也必须是 responses")
	}
}

func TestResponsesInputString(t *testing.T) {
	body := map[string]any{
		"instructions": "system hint",
		"input":        "whole input secret",
	}
	s := guardrail.NewResponsesRequestSurface(body)
	want := []guardrail.TextUnit{
		{Path: "instructions", Text: "system hint", Role: ""},
		{Path: "input", Text: "whole input secret", Role: "user"},
	}
	if got := s.Units(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Units() = %#v\nwant %#v", got, want)
	}
	if got := s.Messages(); !reflect.DeepEqual(got, []guardrail.Message{{Role: "user", Content: "whole input secret"}}) {
		t.Fatalf("Messages() = %#v, want 单条 user 行", got)
	}

	masked := []string{"system hint", "[MASKED]"}
	if err := s.ApplyMask(masked); err != nil {
		t.Fatalf("ApplyMask: %v", err)
	}
	if got := s.Units(); !reflect.DeepEqual(got, []guardrail.TextUnit{
		{Path: "instructions", Text: "system hint", Role: ""},
		{Path: "input", Text: "[MASKED]", Role: "user"},
	}) {
		t.Fatalf("回写后 Units() = %#v", got)
	}
	if body["input"] != "[MASKED]" {
		t.Fatalf("reqBody.input = %#v, want 原地改写为 [MASKED]", body["input"])
	}
}

func TestResponsesInputArray(t *testing.T) {
	s := guardrail.NewResponsesRequestSurface(responsesInputArrayBody())
	want := []guardrail.TextUnit{
		{Path: "instructions", Text: "system hint", Role: ""},
		{Path: "input.0.content", Text: "hello secret", Role: "user"},
		{Path: "input.1.content.1.text", Text: "reply secret", Role: "assistant"},
		{Path: "input.1.content.2.text", Text: "more secret", Role: "assistant"},
		{Path: "input.2.arguments", Text: `{"q":"secret"}`, Role: "assistant",
			Kind: guardrail.UnitKindToolArguments},
		{Path: "input.3.output", Text: "tool secret", Role: "tool"},
	}
	if got := s.Units(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Units() = %#v\nwant %#v", got, want)
	}
	wantRows := []guardrail.Message{
		{Role: "user", Content: "hello secret"},
		{Role: "assistant", Content: "reply secret\nmore secret"},
		{Role: "tool", Content: "tool secret"},
	}
	if got := s.Messages(); !reflect.DeepEqual(got, wantRows) {
		t.Fatalf("Messages() = %#v\nwant %#v", got, wantRows)
	}
}

// TestResponsesMaskOnlyMutatesReqBody 钉住设计 §5.3 的入口胶水约束：
// mask 只原地改写调用方传入的 reqBody，绝不额外调用 Responses ⇄ chat 转换器
// （三条转发路径各自从 reqBody 派生 body，再调一次转换器就是双重转换）。
// 本包没有转换器，故断言「改写后 body 仍是 Responses 形状且 Bytes() 只是重新序列化」；
// 上游实际收到的形状由 internal/proxy 的集成用例 TestResponsesMaskUpstreamSeesMasked 断言。
func TestResponsesMaskOnlyMutatesReqBody(t *testing.T) {
	body := responsesInputArrayBody()
	s := guardrail.NewResponsesRequestSurface(body)
	units := s.Units()
	masked := make([]string, len(units))
	for i := range masked {
		masked[i] = "[MASKED]"
	}
	if err := s.ApplyMask(masked); err != nil {
		t.Fatalf("ApplyMask: %v", err)
	}

	// 原地改写：同一个 map 里的每一处文本都变了，其它键保持原样。
	input, ok := body["input"].([]any)
	if !ok {
		t.Fatalf("reqBody.input 类型被改写: %T", body["input"])
	}
	first, _ := input[0].(map[string]any)
	if first["content"] != "[MASKED]" {
		t.Fatalf("reqBody.input[0].content = %#v, want [MASKED]", first["content"])
	}
	call, _ := input[2].(map[string]any)
	if call["arguments"] != "[MASKED]" {
		t.Fatalf("reqBody.input[2].arguments = %#v, want [MASKED]", call["arguments"])
	}
	if body["model"] != "gpt-4o" || body["max_output_tokens"] != float64(512) {
		t.Fatalf("无关字段被改写: %#v", body)
	}

	// 没有转换器参与：body 里既没有 chat 的 messages，也没有丢掉 Responses 的 input/instructions。
	raw, err := s.Bytes()
	if err != nil {
		t.Fatalf("Bytes(): %v", err)
	}
	wantBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	if string(raw) != string(wantBytes) {
		t.Fatalf("Bytes() 不是 reqBody 的重新序列化（疑似被转换）:\n got %s\nwant %s", raw, wantBytes)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Bytes() 不是合法 JSON: %v", err)
	}
	if _, exists := out["messages"]; exists {
		t.Fatalf("Bytes() 出现 chat messages 键，说明额外调了转换器: %s", raw)
	}
	if _, exists := out["input"]; !exists {
		t.Fatalf("Bytes() 丢了 Responses input: %s", raw)
	}
	if !strings.Contains(string(raw), "[MASKED]") {
		t.Fatalf("Bytes() 未带上脱敏文本: %s", raw)
	}
}

func TestResponsesResponseUnits(t *testing.T) {
	body := map[string]any{
		"id": "resp_1",
		"output": []any{
			map[string]any{
				"type": "message", "role": "assistant",
				"content": []any{
					map[string]any{"type": "output_text", "text": "native answer"},
					map[string]any{"type": "refusal", "refusal": "no"},
				},
			},
		},
	}
	s := guardrail.NewResponsesResponseSurface(body)
	want := []guardrail.TextUnit{
		{Path: "output.0.content.0.text", Text: "native answer", Role: "assistant"},
	}
	if got := s.Units(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Units() = %#v\nwant %#v", got, want)
	}
	if got := s.Messages(); !reflect.DeepEqual(got, []guardrail.Message{{Role: "assistant", Content: "native answer"}}) {
		t.Fatalf("Messages() = %#v", got)
	}
	if err := s.ApplyMask([]string{"[MASKED]"}); err != nil {
		t.Fatalf("ApplyMask: %v", err)
	}
	output := body["output"].([]any)
	item := output[0].(map[string]any)
	parts := item["content"].([]any)
	if parts[0].(map[string]any)["text"] != "[MASKED]" {
		t.Fatalf("响应侧 mask 未原地回写: %#v", parts[0])
	}
	if len(parts) != 2 {
		t.Fatalf("非文本块不应被删除: %#v", parts)
	}
}

// TestResponsesWriteChannelsExclusive 断言两条回写通道互斥，且结构化通道只改消息内容。
func TestResponsesWriteChannelsExclusive(t *testing.T) {
	body := responsesInputArrayBody()
	s := guardrail.NewResponsesRequestSurface(body)
	rows := s.Messages()
	rows[0].Content = "[STRUCTURED]"
	if err := s.ApplyMessages(rows); err != nil {
		t.Fatalf("ApplyMessages: %v", err)
	}
	input := body["input"].([]any)
	if input[0].(map[string]any)["content"] != "[STRUCTURED]" {
		t.Fatalf("结构化回写未落到 reqBody: %#v", input[0])
	}
	units := s.Units()
	masked := make([]string, len(units))
	if err := s.ApplyMask(masked); err == nil {
		t.Fatal("已走结构化通道后 ApplyMask 必须报错（两条通道互斥）")
	}
	if got := s.Messages()[0].Content; got != "[STRUCTURED]" {
		t.Fatalf("回写后 Messages()[0].Content = %q, want [STRUCTURED]", got)
	}
}

func TestResponsesMaskLengthMismatchRejected(t *testing.T) {
	body := responsesInputArrayBody()
	s := guardrail.NewResponsesRequestSurface(body)
	if err := s.ApplyMask([]string{"only-one"}); err == nil {
		t.Fatal("长度不一致时必须报错")
	}
	if got := body["input"].([]any)[0].(map[string]any)["content"]; got != "hello secret" {
		t.Fatalf("长度不一致的回写不得改动 body: %#v", got)
	}
}

func TestResponsesNilBodyIsEmptySurface(t *testing.T) {
	for _, s := range []guardrail.Surface{
		guardrail.NewResponsesRequestSurface(nil),
		guardrail.NewResponsesResponseSurface(nil),
	} {
		if len(s.Units()) != 0 || len(s.Messages()) != 0 {
			t.Fatalf("空 body 应产出空 Surface: %#v / %#v", s.Units(), s.Messages())
		}
	}
}
