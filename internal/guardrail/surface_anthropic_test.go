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

// Package guardrail_test 的 Anthropic Surface 用例（设计 §5.2）：只经导出接口验证
// system 两种形态、tool_use.input 的 JSON 文本化、tool_result、响应侧扫描、两条
// 回写通道与 body 重建。
package guardrail_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"aigate/internal/guardrail"
)

// newAnthropicRequestSample 是 §5.2 扫描范围的最小完整样本：
// system blocks、字符串 content、text 块、tool_use.input、tool_result 两种形态。
func newAnthropicRequestSample() map[string]any {
	return map[string]any{
		"model":      "claude-x",
		"max_tokens": 64,
		"system": []any{
			map[string]any{"type": "text", "text": "sys-one", "cache_control": map[string]any{"type": "ephemeral"}},
			map[string]any{"type": "text", "text": "sys-two"},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "plain-text"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "before-tool"},
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_1",
						"name":  "lookup",
						"input": map[string]any{"q": "secret-key"},
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "result-text"},
					map[string]any{
						"type": "tool_result", "tool_use_id": "toolu_2",
						"content": []any{map[string]any{"type": "text", "text": "nested-result"}},
					},
				},
			},
		},
	}
}

func TestAnthropicSurfaceRoute(t *testing.T) {
	if got := guardrail.NewAnthropicRequestSurface(nil).Route(); got != "anthropic.messages" {
		t.Errorf("请求侧 Route() = %q, want anthropic.messages", got)
	}
	if got := guardrail.NewAnthropicResponseSurface(nil).Route(); got != "anthropic.messages" {
		t.Errorf("响应侧 Route() = %q, want anthropic.messages", got)
	}
}

// TestAnthropicSystemExtraction：system 为字符串 / 为 [{type:text,text}] 两种形态。
func TestAnthropicSystemExtraction(t *testing.T) {
	t.Run("字符串", func(t *testing.T) {
		body := map[string]any{
			"system": "system-secret",
			"messages": []any{
				map[string]any{"role": "user", "content": "user-secret"},
			},
		}
		s := guardrail.NewAnthropicRequestSurface(body)
		want := []guardrail.TextUnit{
			{Path: "system", Text: "system-secret", Role: "system"},
			{Path: "messages.0.content", Text: "user-secret", Role: "user"},
		}
		if got := s.Units(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Units() = %#v\nwant %#v", got, want)
		}
		wantRows := []guardrail.Message{
			{Role: "system", Content: "system-secret"},
			{Role: "user", Content: "user-secret"},
		}
		if got := s.Messages(); !reflect.DeepEqual(got, wantRows) {
			t.Fatalf("Messages() = %#v, want %#v", got, wantRows)
		}

		// 字符串 system 回写落在顶层 system 字段，其它字段不动。
		if err := s.ApplyMask([]string{"[X]", "[Y]"}); err != nil {
			t.Fatalf("ApplyMask() 失败: %v", err)
		}
		if got := body["system"]; got != "[X]" {
			t.Fatalf("system = %#v, want [X]", got)
		}
		if got := decodeBody(t, s)["system"]; got != "[X]" {
			t.Fatalf("Bytes() 后 system = %#v, want [X]", got)
		}
	})

	t.Run("内容块数组", func(t *testing.T) {
		body := newAnthropicRequestSample()
		s := guardrail.NewAnthropicRequestSurface(body)
		units := s.Units()
		want := []guardrail.TextUnit{
			{Path: "system.0.text", Text: "sys-one", Role: "system"},
			{Path: "system.1.text", Text: "sys-two", Role: "system"},
			{Path: "messages.0.content", Text: "plain-text", Role: "user"},
			{Path: "messages.1.content.0.text", Text: "before-tool", Role: "assistant"},
			{Path: "messages.1.content.1.input", Text: `{"q":"secret-key"}`, Role: "assistant",
				Kind: guardrail.UnitKindToolArguments},
			{Path: "messages.2.content.0.content", Text: "result-text", Role: "user"},
			{Path: "messages.2.content.1.content.0.text", Text: "nested-result", Role: "user"},
		}
		if !reflect.DeepEqual(units, want) {
			t.Fatalf("Units() = %#v\nwant %#v", units, want)
		}
		wantRows := []guardrail.Message{
			{Role: "system", Content: "sys-one\nsys-two"},
			{Role: "user", Content: "plain-text"},
			{Role: "assistant", Content: "before-tool"},
			{Role: "user", Content: "result-text\nnested-result"},
		}
		if got := s.Messages(); !reflect.DeepEqual(got, wantRows) {
			t.Fatalf("Messages() = %#v\nwant %#v", got, wantRows)
		}
	})

	t.Run("非文本块与脏形状跳过", func(t *testing.T) {
		body := map[string]any{
			"system": []any{
				map[string]any{"type": "image", "source": map[string]any{"data": "x"}},
				map[string]any{"text": "no-type"},
				map[string]any{"type": "text", "text": "kept"},
			},
			"messages": []any{
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text"},
					map[string]any{"type": "text", "text": 42},
					map[string]any{"type": "tool_use", "input": nil},
					map[string]any{"type": "tool_result", "content": 42},
				}},
				"garbage",
			},
		}
		units := guardrail.NewAnthropicRequestSurface(body).Units()
		want := []guardrail.TextUnit{{Path: "system.2.text", Text: "kept", Role: "system"}}
		if !reflect.DeepEqual(units, want) {
			t.Fatalf("Units() = %#v, want %#v", units, want)
		}
	})
}

func TestAnthropicSurfacesMissingBody(t *testing.T) {
	surfaces := []guardrail.Surface{
		guardrail.NewAnthropicRequestSurface(nil),
		guardrail.NewAnthropicResponseSurface(map[string]any{}),
	}
	for _, s := range surfaces {
		if units := s.Units(); len(units) != 0 {
			t.Errorf("Units() = %#v, want empty", units)
		}
		if rows := s.Messages(); len(rows) != 0 {
			t.Errorf("Messages() = %#v, want empty", rows)
		}
	}
	// 两条通道互斥，必须用两个独立 Surface 各试一次。
	if err := surfaces[0].ApplyMask(nil); err != nil {
		t.Errorf("ApplyMask(nil) 失败: %v", err)
	}
	if err := surfaces[1].ApplyMessages(nil); err != nil {
		t.Errorf("ApplyMessages(nil) 失败: %v", err)
	}
}

// TestAnthropicToolUseInput：input 序列化成 JSON 字符串后参与扫描；
// 回写时把脱敏文本解析回对象，保持 Anthropic 的 input 形状（不能变成字符串）。
func TestAnthropicToolUseInput(t *testing.T) {
	body := newAnthropicRequestSample()
	s := guardrail.NewAnthropicRequestSurface(body)
	units := s.Units()

	masked := make([]string, len(units))
	for i, u := range units {
		masked[i] = strings.ReplaceAll(u.Text, "secret-key", "[MASKED]")
	}
	if err := s.ApplyMask(masked); err != nil {
		t.Fatalf("ApplyMask() 失败: %v", err)
	}

	got := decodeBody(t, s)
	messages := mustSlice(t, got["messages"], "messages")
	blocks := mustSlice(t, mustMap(t, messages[1], "messages[1]")["content"], "content")
	input := mustMap(t, mustMap(t, blocks[1], "tool_use")["input"], "input")
	if input["q"] != "[MASKED]" {
		t.Fatalf("tool_use.input = %#v, want 脱敏后的对象", input)
	}
	if strings.Contains(string(mustJSON(t, got)), "secret-key") {
		t.Fatal("回写后的 body 仍含原文")
	}
	// 脱敏后两条视图都必须刷新（Units 与 Messages 都不得停在原文）。
	if got := s.Units(); !reflect.DeepEqual(got[4].Text, `{"q":"[MASKED]"}`) {
		t.Fatalf("Units()[4].Text = %q, want 脱敏后的 JSON 文本", got[4].Text)
	}
	for _, row := range s.Messages() {
		if strings.Contains(row.Content, "secret-key") {
			t.Fatalf("Messages() 未刷新: %#v", row)
		}
	}
}

// mustJSON 把 map 序列化成字节，用于「不含原文」的整体验证。
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// TestAnthropicMaskRebuildsBothBodies：mask 后 Bytes() 就是新的 rawBody；
// 从它重新解析并转换出的 OpenAI body 也只能含脱敏内容，且 cache_control 等
// 未知字段必须原样带过去。
func TestAnthropicMaskRebuildsBothBodies(t *testing.T) {
	body := map[string]any{
		"model":      "claude-x",
		"max_tokens": 64,
		"system":     "sys topsecretvalue",
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "user topsecretvalue", "cache_control": map[string]any{"type": "ephemeral"}},
			}},
		},
		"metadata": map[string]any{"guardrails": []any{"g1"}},
	}
	s := guardrail.NewAnthropicRequestSurface(body)
	units := s.Units()
	masked := make([]string, len(units))
	for i, u := range units {
		masked[i] = strings.ReplaceAll(u.Text, "topsecretvalue", "[MASKED]")
	}
	if err := s.ApplyMask(masked); err != nil {
		t.Fatalf("ApplyMask() 失败: %v", err)
	}
	if !guardrail.StripGuardrailMetadata(body) {
		t.Fatal("metadata.guardrails 未被剥离")
	}

	// 用 Surface.Bytes() 作为新的 rawBody（入口对 mask 的重建顺序）。
	rawBody, err := s.Bytes()
	if err != nil {
		t.Fatalf("Bytes() 失败: %v", err)
	}
	if strings.Contains(string(rawBody), "topsecretvalue") || strings.Contains(string(rawBody), "guardrails") {
		t.Fatalf("新 rawBody 未脱敏/未剥离控制键: %s", rawBody)
	}
	if !strings.Contains(string(rawBody), "cache_control") {
		t.Fatalf("新 rawBody 丢了 cache_control: %s", rawBody)
	}

	var reparsed map[string]any
	if err := json.Unmarshal(rawBody, &reparsed); err != nil {
		t.Fatalf("新 rawBody 不是 JSON 对象: %v", err)
	}
	// 从新 rawBody 重新构造 Surface：扫描结果必须全部是脱敏内容。
	rebuilt := guardrail.NewAnthropicRequestSurface(reparsed)
	for _, u := range rebuilt.Units() {
		if strings.Contains(u.Text, "topsecretvalue") {
			t.Fatalf("新 rawBody 的 unit 仍含原文: %#v", u)
		}
	}
	if got := rebuilt.Messages(); len(got) != 2 ||
		!strings.Contains(got[0].Content, "[MASKED]") || !strings.Contains(got[1].Content, "[MASKED]") {
		t.Fatalf("重新转换的 Messages() = %#v, want 两行脱敏内容", got)
	}
}

// TestAnthropicResponseSurfaceUnits：响应侧扫 content[*].text 与 content[*].input。
func TestAnthropicResponseSurfaceUnits(t *testing.T) {
	body := map[string]any{
		"type": "message", "role": "assistant",
		"content": []any{
			map[string]any{"type": "text", "text": "answer-secret"},
			map[string]any{"type": "tool_use", "id": "toolu_1", "input": map[string]any{"q": "arg-secret"}},
			map[string]any{"type": "thinking", "thinking": "ignored"},
			map[string]any{"type": "text", "text": "tail"},
		},
	}
	s := guardrail.NewAnthropicResponseSurface(body)
	want := []guardrail.TextUnit{
		{Path: "content.0.text", Text: "answer-secret", Role: "assistant"},
		{Path: "content.1.input", Text: `{"q":"arg-secret"}`, Role: "assistant",
			Kind: guardrail.UnitKindToolArguments},
		{Path: "content.3.text", Text: "tail", Role: "assistant"},
	}
	if got := s.Units(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Units() = %#v\nwant %#v", got, want)
	}
	wantRows := []guardrail.Message{{Role: "assistant", Content: "answer-secret\ntail"}}
	if got := s.Messages(); !reflect.DeepEqual(got, wantRows) {
		t.Fatalf("Messages() = %#v, want %#v", got, wantRows)
	}

	units := want
	masked := make([]string, len(units))
	for i, u := range units {
		masked[i] = strings.ReplaceAll(u.Text, "-secret", "[X]")
	}
	if err := s.ApplyMask(masked); err != nil {
		t.Fatalf("ApplyMask() 失败: %v", err)
	}
	got := decodeBody(t, s)
	content := mustSlice(t, got["content"], "content")
	if mustMap(t, content[0], "content[0]")["text"] != "answer[X]" {
		t.Fatalf("content[0].text = %#v, want answer[X]", content[0])
	}
	if got := mustMap(t, mustMap(t, content[1], "content[1]")["input"], "input")["q"]; got != "arg[X]" {
		t.Fatalf("content[1].input.q = %#v, want arg[X]", got)
	}
	// 非文本块（thinking）原样保留。
	if mustMap(t, content[2], "content[2]")["thinking"] != "ignored" {
		t.Fatalf("非文本块被改写: %#v", content[2])
	}
}

// TestAnthropicWriteChannelsAreExclusive：两条回写通道互斥，且结构化回写
// 只改该行文本，不丢 cache_control 与非文本块。
func TestAnthropicWriteChannelsAreExclusive(t *testing.T) {
	body := newAnthropicRequestSample()
	s := guardrail.NewAnthropicRequestSurface(body)
	rows := s.Messages()
	for i := range rows {
		rows[i].Content = "[M]" + rows[i].Content
	}
	if err := s.ApplyMessages(rows); err != nil {
		t.Fatalf("ApplyMessages() 失败: %v", err)
	}
	if err := s.ApplyMask(make([]string, len(s.Units()))); err == nil {
		t.Fatal("结构化通道之后仍允许 ApplyMask（会撤销脱敏）")
	}
	got := decodeBody(t, s)
	system := mustSlice(t, got["system"], "system")
	if mustMap(t, system[0], "system[0]")["text"] != "[M]sys-one\nsys-two" {
		t.Fatalf("system[0].text = %#v, want 合并后的内容", system[0])
	}
	if _, ok := mustMap(t, system[0], "system[0]")["cache_control"]; !ok {
		t.Fatal("结构化回写丢了 cache_control")
	}
	if got := mustMap(t, system[1], "system[1]")["text"]; got != "" {
		t.Fatalf("system[1].text = %#v, want 空串（其余文本块合并）", got)
	}
	for _, row := range s.Messages() {
		if !strings.HasPrefix(row.Content, "[M]") {
			t.Fatalf("Messages() 未刷新: %#v", row)
		}
	}
}
