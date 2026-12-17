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

// Package guardrail_test 的 chat Surface 用例：只经导出接口验证扫描范围、
// 双视图一致性、两条回写通道与 metadata 剥离。
package guardrail_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"aigate/internal/guardrail"
)

// decodeBody 把 Bytes() 的结果反序列化回 map，用于断言回写后的 body。
func decodeBody(t *testing.T, s guardrail.Surface) map[string]any {
	t.Helper()
	raw, err := s.Bytes()
	if err != nil {
		t.Fatalf("Bytes() 失败: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("Bytes() 不是合法 JSON: %v\n%s", err, raw)
	}
	return body
}

// mustMap / mustSlice / mustArray 是遍历 map[string]any 的小工具。
func mustMap(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 不是对象: %T", what, v)
	}
	return m
}

func mustSlice(t *testing.T, v any, what string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 不是数组: %T", what, v)
	}
	return s
}

// newChatRequestBody 是 §5.1 扫描范围的最小完整样本：
// 字符串 content、内容块数组、tool_calls.arguments、role=tool 消息。
func newChatRequestBody() map[string]any {
	return map[string]any{
		"model": "gpt-4o",
		"messages": []any{
			map[string]any{"role": "system", "content": "sys"},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "hi"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
					map[string]any{"type": "text", "text": "there"},
				},
			},
			map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{
					map[string]any{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "lookup",
							"arguments": `{"q":"secret"}`,
						},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "tool result"},
		},
		"temperature": 0.2,
	}
}

func TestChatRequestSurfaceRoute(t *testing.T) {
	s := guardrail.NewChatRequestSurface(newChatRequestBody())
	if got := s.Route(); got != "chat.completions" {
		t.Errorf("Route() = %q, want chat.completions", got)
	}
	if s := guardrail.NewChatResponseSurface(map[string]any{}); s.Route() != "chat.completions" {
		t.Errorf("响应 Side Route() = %q, want chat.completions", s.Route())
	}
}

func TestChatRequestSurfaceUnits(t *testing.T) {
	s := guardrail.NewChatRequestSurface(newChatRequestBody())
	units := s.Units()

	want := []guardrail.TextUnit{
		{Path: "messages.0.content", Text: "sys", Role: "system"},
		{Path: "messages.1.content.0.text", Text: "hi", Role: "user"},
		// image_url 部件跳过，因此 text 块的定位符带块下标而不是连续编号。
		{Path: "messages.1.content.2.text", Text: "there", Role: "user"},
		{Path: "messages.2.tool_calls.0.function.arguments", Text: `{"q":"secret"}`, Role: "assistant",
			Kind: guardrail.UnitKindToolArguments},
		{Path: "messages.3.content", Text: "tool result", Role: "tool"},
	}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("Units() = %#v\nwant %#v", units, want)
	}
}

func TestChatRequestSurfaceSkipsNonText(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
					// type 缺失或非字符串的部件同样跳过，不 panic。
					map[string]any{"text": "no type"},
					map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "x"}},
					map[string]any{"type": "text", "text": "kept"},
				},
			},
			// 非字符串 content（数字）不是扫描目标，不能 panic。
			map[string]any{"role": "user", "content": 42},
			// messages 中的非对象元素被跳过。
			"garbage",
		},
	}
	units := guardrail.NewChatRequestSurface(body).Units()
	want := []guardrail.TextUnit{{Path: "messages.0.content.3.text", Text: "kept", Role: "user"}}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("Units() = %#v, want %#v", units, want)
	}
}

func TestChatRequestSurfaceMissingMessages(t *testing.T) {
	for _, body := range []map[string]any{
		nil,
		{},
		{"messages": nil},
		{"messages": "not-a-list"},
	} {
		s := guardrail.NewChatRequestSurface(body)
		if units := s.Units(); len(units) != 0 {
			t.Errorf("body=%v Units() = %#v, want empty", body, units)
		}
		if msgs := s.Messages(); len(msgs) != 0 {
			t.Errorf("body=%v Messages() = %#v, want empty", body, msgs)
		}
	}
}

// TestChatResponseSurfaceUnits 覆盖 §5.1 响应侧扫描范围。
func TestChatResponseSurfaceUnits(t *testing.T) {
	body := map[string]any{
		"id": "chatcmpl-1",
		"choices": []any{
			map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": "answer",
					"tool_calls": []any{
						map[string]any{
							"id":       "call_1",
							"type":     "function",
							"function": map[string]any{"name": "f", "arguments": `{"a":1}`},
						},
					},
				},
				"finish_reason": "stop",
			},
			map[string]any{
				"index": 1,
				"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "text", "text": "block"}},
				},
			},
			map[string]any{"index": 2},
		},
	}

	units := guardrail.NewChatResponseSurface(body).Units()
	want := []guardrail.TextUnit{
		{Path: "choices.0.message.content", Text: "answer", Role: "assistant"},
		{Path: "choices.0.message.tool_calls.0.function.arguments", Text: `{"a":1}`, Role: "assistant",
			Kind: guardrail.UnitKindToolArguments},
		{Path: "choices.1.message.content.0.text", Text: "block", Role: "assistant"},
	}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("Units() = %#v\nwant %#v", units, want)
	}
}

// TestChatResponseSurfaceDelta 覆盖流式场景下 choices[*].delta 不属本 Task 扫描范围、
// 且不会让实现 panic（流式由 Task 20 的累积器处理）。
func TestChatResponseSurfaceIgnoresDelta(t *testing.T) {
	body := map[string]any{
		"choices": []any{
			map[string]any{"index": 0, "delta": map[string]any{"content": "partial"}},
		},
	}
	if units := guardrail.NewChatResponseSurface(body).Units(); len(units) != 0 {
		t.Fatalf("Units() = %#v, want empty（delta 由流式累积器处理）", units)
	}
}

// TestViewsAreConsistent 钉住「Units() 与 Messages() 是同一份内容的两种视图」。
//
// 判据（用 Path 这个稳定定位符区分两类 unit，不依赖内部结构）：
//  1. 每个「内容 unit」（Path 不含 .tool_calls.）都属于某条 Message，且按 Messages
//     顺序逐行消费后，一行 Content 正好等于该行所属若干连续 unit 文本按 "\n" 拼接；
//  2. 消费完所有内容 unit，没有遗漏也没有多余；
//  3. tool_calls.arguments 只出现在 Units() 里（没有 role 结构化表达位），
//     且其 Role 与所属消息一致。
//
// 该判据在「未回写」与「ApplyMask 已回写」两种状态下都必须成立：两视图描述同一份
// 内容，脱敏后若 Messages() 仍返回原文，就说明有一侧漏刷新（「ApplyMask 后再
// ApplyMessages 会撤销脱敏」的根因）。
func TestViewsAreConsistent(t *testing.T) {
	assertViewsConsistent := func(t *testing.T, s guardrail.Surface) {
		t.Helper()
		units, messages := s.Units(), s.Messages()

		var contentUnits []guardrail.TextUnit
		for _, u := range units {
			if !strings.Contains(u.Path, ".tool_calls.") {
				contentUnits = append(contentUnits, u)
			}
		}

		pos := 0
		for i, m := range messages {
			var parts []string
			for {
				if pos >= len(contentUnits) {
					t.Fatalf("Messages()[%d] 没有对应的 unit\nunits=%#v\nmessages=%#v", i, units, messages)
				}
				if contentUnits[pos].Role != m.Role {
					t.Fatalf("Messages()[%d].Role = %q, 但第 %d 个内容 unit 的 Role 是 %q",
						i, m.Role, pos, contentUnits[pos].Role)
				}
				parts = append(parts, contentUnits[pos].Text)
				pos++
				if strings.Join(parts, "\n") == m.Content {
					break
				}
			}
		}
		if pos != len(contentUnits) {
			t.Fatalf("还有 %d 个内容 unit 没被任何 Message 覆盖\nunits=%#v\nmessages=%#v",
				len(contentUnits)-pos, units, messages)
		}

		// tool_calls 的 unit 与同一消息的内容 unit 必须共享 Role（按 Path 的消息下标归组）。
		roleByPrefix := map[string]string{}
		for _, u := range units {
			prefix, _ := messagePrefix(u.Path)
			if prev, ok := roleByPrefix[prefix]; ok && prev != u.Role {
				t.Fatalf("%s 下的 unit Role 不一致: %q vs %q", prefix, prev, u.Role)
			}
			roleByPrefix[prefix] = u.Role
		}
		for _, u := range units {
			if !strings.Contains(u.Path, ".tool_calls.") {
				continue
			}
			if u.Role == "" {
				t.Fatalf("tool_calls unit %q 的 Role 不应为空", u.Path)
			}
		}
	}

	t.Run("请求", func(t *testing.T) {
		assertViewsConsistent(t, guardrail.NewChatRequestSurface(newChatRequestBody()))
	})

	t.Run("请求/ApplyMask 之后", func(t *testing.T) {
		s := guardrail.NewChatRequestSurface(newChatRequestBody())
		units := s.Units()
		masked := make([]string, len(units))
		for i := range units {
			masked[i] = "[X]" + units[i].Text
		}
		if err := s.ApplyMask(masked); err != nil {
			t.Fatalf("ApplyMask() 失败: %v", err)
		}
		assertViewsConsistent(t, s)
		// 而且内容必须真的变了（不是「一致地都停在原文」）。
		for i, u := range s.Units() {
			if u.Text != masked[i] {
				t.Errorf("Units()[%d].Text = %q, want %q", i, u.Text, masked[i])
			}
		}
	})

	t.Run("请求/ApplyMessages 之后", func(t *testing.T) {
		s := guardrail.NewChatRequestSurface(newChatRequestBody())
		rows := s.Messages()
		for i := range rows {
			rows[i].Content = "[M]" + rows[i].Content
		}
		if err := s.ApplyMessages(rows); err != nil {
			t.Fatalf("ApplyMessages() 失败: %v", err)
		}
		assertViewsConsistent(t, s)
		for i, m := range s.Messages() {
			if m.Content != rows[i].Content {
				t.Errorf("Messages()[%d].Content = %q, want %q", i, m.Content, rows[i].Content)
			}
		}
	})

	t.Run("请求/同 role 多消息", func(t *testing.T) {
		body := map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": "first"},
			map[string]any{"role": "assistant", "content": "reply"},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "second"}}},
		}}
		assertViewsConsistent(t, guardrail.NewChatRequestSurface(body))
	})

	t.Run("请求/同 role 的连续消息不被合并", func(t *testing.T) {
		body := map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": "a"},
			map[string]any{"role": "user", "content": "b"},
		}}
		s := guardrail.NewChatRequestSurface(body)
		want := []guardrail.Message{{Role: "user", Content: "a"}, {Role: "user", Content: "b"}}
		if got := s.Messages(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Messages() = %#v, want %#v", got, want)
		}
		assertViewsConsistent(t, s)
	})

	t.Run("响应", func(t *testing.T) {
		body := map[string]any{
			"choices": []any{
				map[string]any{"message": map[string]any{
					"role":    "assistant",
					"content": "answer",
					"tool_calls": []any{
						map[string]any{"function": map[string]any{"arguments": `{"a":1}`}},
					},
				}},
				map[string]any{"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "text", "text": "block"}},
				}},
			},
		}
		assertViewsConsistent(t, guardrail.NewChatResponseSurface(body))
	})
}

// messagePrefix 返回 "messages.3" / "choices.2.message" 这样的消息级前缀。
func messagePrefix(path string) (string, bool) {
	parts := strings.Split(path, ".")
	for i, part := range parts {
		if (part == "messages" || part == "choices") && i+1 < len(parts) {
			if part == "choices" && i+2 < len(parts) && parts[i+2] == "message" {
				return parts[0] + "." + parts[1] + ".message", true
			}
			return parts[0] + "." + parts[1], true
		}
	}
	return "", false
}

// TestChatSurfaceMaskRoundTrip 覆盖 ApplyMask 的原地回写与 Bytes() 重新序列化。
func TestChatSurfaceMaskRoundTrip(t *testing.T) {
	t.Run("请求侧只改命中的字段", func(t *testing.T) {
		body := newChatRequestBody()
		s := guardrail.NewChatRequestSurface(body)
		units := s.Units()

		masked := make([]string, len(units))
		for i, u := range units {
			masked[i] = "[X]" + u.Text
		}
		if err := s.ApplyMask(masked); err != nil {
			t.Fatalf("ApplyMask() 失败: %v", err)
		}

		got := decodeBody(t, s)
		msgs := mustSlice(t, got["messages"], "messages")

		// messages[0].content 已改。
		if v := mustMap(t, msgs[0], "messages[0]")["content"]; v != "[X]sys" {
			t.Errorf("messages[0].content = %v, want [X]sys", v)
		}
		// 内容块数组里只有 text 块被改，image_url 部件原样保留。
		blocks := mustSlice(t, mustMap(t, msgs[1], "messages[1]")["content"], "messages[1].content")
		if got := mustMap(t, blocks[0], "block0")["text"]; got != "[X]hi" {
			t.Errorf("messages[1].content[0].text = %v, want [X]hi", got)
		}
		if got := mustMap(t, blocks[2], "block2")["text"]; got != "[X]there" {
			t.Errorf("messages[1].content[2].text = %v, want [X]there", got)
		}
		img := mustMap(t, mustMap(t, blocks[1], "block1")["image_url"], "image_url")
		if img["url"] != "https://example.com/a.png" {
			t.Errorf("image_url 部件不应被改写: %v", img)
		}
		// tool_calls.function.arguments 已改，function.name 不变。
		tc := mustSlice(t, mustMap(t, msgs[2], "messages[2]")["tool_calls"], "tool_calls")
		fn := mustMap(t, mustMap(t, tc[0], "tool_calls[0]")["function"], "function")
		if fn["arguments"] != `[X]{"q":"secret"}` {
			t.Errorf("arguments = %v, want 掩码后的值", fn["arguments"])
		}
		if fn["name"] != "lookup" {
			t.Errorf("function.name 不应被改写: %v", fn["name"])
		}
		// role=tool 消息内容已改。
		if v := mustMap(t, msgs[3], "messages[3]")["content"]; v != "[X]tool result" {
			t.Errorf("messages[3].content = %v, want [X]tool result", v)
		}
		// 其余字段不变。
		if got["model"] != "gpt-4o" || got["temperature"] != 0.2 {
			t.Errorf("无关字段被改动: model=%v temperature=%v", got["model"], got["temperature"])
		}
		if msgs[2].(map[string]any)["content"] != nil {
			t.Errorf("messages[2].content 原本为 null，不应被填成空串: %v", msgs[2].(map[string]any)["content"])
		}
	})

	t.Run("响应侧只改命中的字段", func(t *testing.T) {
		body := map[string]any{
			"id": "chatcmpl-1",
			"choices": []any{
				map[string]any{"message": map[string]any{
					"role":    "assistant",
					"content": "answer",
					"tool_calls": []any{
						map[string]any{"function": map[string]any{"name": "f", "arguments": `{"a":1}`}},
					},
				}},
			},
		}
		s := guardrail.NewChatResponseSurface(body)
		if err := s.ApplyMask([]string{"[X]answer", "[X]{"}); err != nil {
			t.Fatalf("ApplyMask() 失败: %v", err)
		}
		got := decodeBody(t, s)
		choice := mustMap(t, mustSlice(t, got["choices"], "choices")[0], "choices[0]")
		msg := mustMap(t, choice["message"], "message")
		if msg["content"] != "[X]answer" {
			t.Errorf("content = %v, want [X]answer", msg["content"])
		}
		fn := mustMap(t, mustMap(t, mustSlice(t, msg["tool_calls"], "tool_calls")[0], "tool_calls[0]")["function"], "function")
		if fn["arguments"] != "[X]{" {
			t.Errorf("arguments = %v, want [X]{", fn["arguments"])
		}
		if got["id"] != "chatcmpl-1" {
			t.Errorf("id 不应被改写: %v", got["id"])
		}
	})

	t.Run("长度不一致报错且不改写", func(t *testing.T) {
		body := newChatRequestBody()
		s := guardrail.NewChatRequestSurface(body)
		before := decodeBody(t, s)

		for _, masked := range [][]string{nil, {"only-one"}, make([]string, len(s.Units())+1)} {
			if err := s.ApplyMask(masked); err == nil {
				t.Errorf("ApplyMask(len=%d) 应报错", len(masked))
			}
		}
		if after := decodeBody(t, s); !reflect.DeepEqual(before, after) {
			t.Errorf("ApplyMask 报错时不得改动 body:\nbefore=%v\nafter=%v", before, after)
		}
	})
}

// TestChatSurfaceApplyMessages 覆盖结构化回写通道。
func TestChatSurfaceApplyMessages(t *testing.T) {
	t.Run("请求侧按 Messages() 顺序写回 content", func(t *testing.T) {
		body := newChatRequestBody()
		s := guardrail.NewChatRequestSurface(body)
		rows := s.Messages()

		masked := make([]guardrail.Message, len(rows))
		for i, row := range rows {
			masked[i] = guardrail.Message{Role: row.Role, Content: "[M]" + row.Content}
		}
		if err := s.ApplyMessages(masked); err != nil {
			t.Fatalf("ApplyMessages() 失败: %v", err)
		}

		got := decodeBody(t, s)
		msgs := mustSlice(t, got["messages"], "messages")
		if v := mustMap(t, msgs[0], "messages[0]")["content"]; v != "[M]sys" {
			t.Errorf("messages[0].content = %v, want [M]sys", v)
		}
		if v := mustMap(t, msgs[3], "messages[3]")["content"]; v != "[M]tool result" {
			t.Errorf("messages[3].content = %v, want [M]tool result", v)
		}
		// 内容块数组里的文本块合并成一个，非文本部件（图片）原样保留。
		blocks := mustSlice(t, mustMap(t, msgs[1], "messages[1]")["content"], "messages[1].content")
		if len(blocks) != 2 {
			t.Fatalf("结构化回写后 messages[1].content 应有 2 个块（1 文本 + 1 图片），实得 %d: %v", len(blocks), blocks)
		}
		block := mustMap(t, blocks[0], "block0")
		// 多文本块的 Message 是一行（原文按 "\n" 拼接），回写时合并成一个文本块。
		if block["type"] != "text" || block["text"] != "[M]hi\nthere" {
			t.Errorf("结构化回写文本块 = %v, want type=text text=\"[M]hi\\nthere\"", block)
		}
		img := mustMap(t, mustMap(t, blocks[1], "block1")["image_url"], "image_url")
		if img["url"] != "https://example.com/a.png" {
			t.Errorf("图片部件不应被丢弃: %v", img)
		}
		// 结构化通道不改写 tool_calls.arguments。
		tc := mustSlice(t, mustMap(t, msgs[2], "messages[2]")["tool_calls"], "tool_calls")
		fn := mustMap(t, mustMap(t, tc[0], "tool_calls[0]")["function"], "function")
		if fn["arguments"] != `{"q":"secret"}` {
			t.Errorf("ApplyMessages 不改写 tool_calls.arguments，实得 %v", fn["arguments"])
		}
		// content 原本为 null 的消息在结构化视图里没有行，因此保持不变。
		if v, ok := mustMap(t, msgs[2], "messages[2]")["content"]; !ok || v != nil {
			t.Errorf("content=null 的消息不应被填值，实得 %v (exists=%v)", v, ok)
		}
	})

	t.Run("回显行保持原结构", func(t *testing.T) {
		// 与原样返回 Messages() 等价：body 必须逐字节不变（数组仍分块、null 仍是 null）。
		body := newChatRequestBody()
		s := guardrail.NewChatRequestSurface(body)
		before, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化失败: %v", err)
		}
		rows := s.Messages()
		if err := s.ApplyMessages(rows); err != nil {
			t.Fatalf("ApplyMessages(原样) 失败: %v", err)
		}
		after, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化失败: %v", err)
		}
		if string(before) != string(after) {
			t.Errorf("回显不应改动 body\nbefore=%s\nafter=%s", before, after)
		}
	})

	t.Run("响应侧按 Messages() 顺序写回 content", func(t *testing.T) {
		body := map[string]any{
			"id": "x",
			"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant", "content": "answer"}},
				map[string]any{"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "b"}}}},
			},
		}
		s := guardrail.NewChatResponseSurface(body)
		if err := s.ApplyMessages([]guardrail.Message{
			{Role: "assistant", Content: "[M]answer"},
			{Role: "assistant", Content: "[M]b"},
		}); err != nil {
			t.Fatalf("ApplyMessages() 失败: %v", err)
		}
		got := decodeBody(t, s)
		choices := mustSlice(t, got["choices"], "choices")
		if v := mustMap(t, mustMap(t, choices[0], "choices[0]")["message"], "message")["content"]; v != "[M]answer" {
			t.Errorf("choices[0].message.content = %v, want [M]answer", v)
		}
		blocks := mustSlice(t, mustMap(t, mustMap(t, choices[1], "choices[1]")["message"], "message")["content"], "content")
		if mustMap(t, blocks[0], "block0")["text"] != "[M]b" {
			t.Errorf("choices[1].message.content[0].text = %v, want [M]b", blocks[0])
		}
	})

	t.Run("长度不一致报错且不改写", func(t *testing.T) {
		body := newChatRequestBody()
		s := guardrail.NewChatRequestSurface(body)
		before := decodeBody(t, s)
		want := len(s.Messages())
		for _, rows := range [][]guardrail.Message{nil, make([]guardrail.Message, want+1)} {
			if err := s.ApplyMessages(rows); err == nil {
				t.Errorf("ApplyMessages(len=%d) 应报错", len(rows))
			}
		}
		if after := decodeBody(t, s); !reflect.DeepEqual(before, after) {
			t.Errorf("ApplyMessages 报错时不得改动 body")
		}
	})

	t.Run("角色不一致报错", func(t *testing.T) {
		s := guardrail.NewChatRequestSurface(newChatRequestBody())
		rows := s.Messages()
		rows[0] = guardrail.Message{Role: "user", Content: "[M]sys"}
		if err := s.ApplyMessages(rows); err == nil {
			t.Fatal("改写 role 应被拒绝")
		}
	})
}

// TestChatMaskChannelsStayConsistent 钉住两条回写通道的关系（设计 §核心类型：二者互斥）。
//
// 这里防的是「静默撤销脱敏」，两个层次缺一不可：
//  1. ApplyMask 之后 Messages() 必须返回**脱敏后**的内容——否则两视图不一致，
//     后续拿 Messages() 去回写会把原文写回 body；
//  2. 调用方若仍拿着 ApplyMask 之前的旧 rows 调 ApplyMessages，既不能成功、
//     也绝不能把原文写回 body。两条通道互斥，混用属调用方违规，必须被拒绝。
func TestChatMaskChannelsStayConsistent(t *testing.T) {
	body := newChatRequestBody()
	s := guardrail.NewChatRequestSurface(body)

	before := s.Messages() // ApplyMask 之前的旧视图（原文）

	units := s.Units()
	masked := make([]string, len(units))
	for i := range units {
		masked[i] = "[U]"
	}
	if err := s.ApplyMask(masked); err != nil {
		t.Fatalf("ApplyMask() 失败: %v", err)
	}

	// 1) 视图刷新：Messages() 返回脱敏后的内容，不再含原文。
	after := s.Messages()
	if len(after) != len(before) {
		t.Fatalf("ApplyMask 改变了 Messages 行数: %d -> %d", len(before), len(after))
	}
	for i := range after {
		if after[i].Role != before[i].Role {
			t.Errorf("Messages()[%d].Role = %q, want %q", i, after[i].Role, before[i].Role)
		}
		if after[i].Content == before[i].Content {
			t.Errorf("ApplyMask 后 Messages()[%d].Content 仍为原文 %q，视图未刷新", i, after[i].Content)
		}
		if strings.Contains(after[i].Content, "sys") || strings.Contains(after[i].Content, "tool result") {
			t.Errorf("ApplyMask 后 Messages()[%d].Content = %q，不应再含原文", i, after[i].Content)
		}
	}

	// 2) 旧 rows 回写既不能成功、也不能改动 body（否则等于撤销脱敏）。
	err := s.ApplyMessages(before)
	if err == nil {
		t.Error("ApplyMask 之后再 ApplyMessages 属通道混用，应被拒绝")
	}
	got := decodeBody(t, s)
	msgs := mustSlice(t, got["messages"], "messages")
	if v := mustMap(t, msgs[0], "messages[0]")["content"]; v != "[U]" {
		t.Fatalf("旧结构化视图撤销了脱敏：messages[0].content = %v, want [U]", v)
	}
	if v := mustMap(t, msgs[3], "messages[3]")["content"]; v != "[U]" {
		t.Fatalf("旧结构化视图撤销了脱敏：messages[3].content = %v, want [U]", v)
	}

	// 3) 用刷新后的 Messages() 走结构化通道也仍是被拒绝的（通道互斥是单向一次性的）。
	if err := s.ApplyMessages(after); err == nil {
		t.Error("ApplyMask 之后再 ApplyMessages 应被拒绝，即使 rows 是刷新后的视图")
	}
}

// TestChatSurfaceMessageToolMetadata 钉住结构化行携带 OpenAI 工具字段：
// role=tool 的 tool_call_id/name 与 assistant 的 tool_calls 必须随 Messages()
// 一起给出，否则严格按 OpenAI 消息类型解析的远端会 400。
func TestChatSurfaceMessageToolMetadata(t *testing.T) {
	body := newChatRequestBody()
	msgs := body["messages"].([]any)
	mustMap(t, msgs[2], "messages[2]")["content"] = "calling lookup"
	mustMap(t, msgs[3], "messages[3]")["name"] = "lookup"
	s := guardrail.NewChatRequestSurface(body)
	rows := s.Messages()
	if len(rows) != 4 {
		t.Fatalf("Messages() = %d 行, want 4: %#v", len(rows), rows)
	}
	wantCalls, err := json.Marshal(mustMap(t, msgs[2], "messages[2]")["tool_calls"])
	if err != nil {
		t.Fatalf("序列化 tool_calls: %v", err)
	}
	if string(rows[2].ToolCalls) != string(wantCalls) {
		t.Errorf("assistant 行 ToolCalls = %s, want %s", rows[2].ToolCalls, wantCalls)
	}
	if rows[3].ToolCallID != "call_1" || rows[3].Name != "lookup" {
		t.Errorf("tool 行元数据 = (%q, %q), want (call_1, lookup)", rows[3].ToolCallID, rows[3].Name)
	}
	if len(rows[0].ToolCalls) != 0 || rows[0].ToolCallID != "" || rows[0].Name != "" {
		t.Errorf("普通行不应凭空多出工具字段: %#v", rows[0])
	}

	// 回显（含工具字段）保持幂等，且 ApplyMessages 改写 content 不剥离这些键。
	before, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if err := s.ApplyMessages(s.Messages()); err != nil {
		t.Fatalf("ApplyMessages(回显) 失败: %v", err)
	}
	after, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if string(before) != string(after) {
		t.Errorf("回显不应改动 body\nbefore=%s\nafter=%s", before, after)
	}

	s2 := guardrail.NewChatRequestSurface(body)
	rewritten := s2.Messages()
	rewritten[3].Content = "[M]tool result"
	if err := s2.ApplyMessages(rewritten); err != nil {
		t.Fatalf("ApplyMessages(改写) 失败: %v", err)
	}
	got := decodeBody(t, s2)
	gotMsgs := mustSlice(t, got["messages"], "messages")
	tool := mustMap(t, gotMsgs[3], "messages[3]")
	if tool["tool_call_id"] != "call_1" || tool["name"] != "lookup" {
		t.Errorf("结构化改写剥离了 tool 行元数据: %v", tool)
	}
	if _, ok := mustMap(t, gotMsgs[2], "messages[2]")["tool_calls"]; !ok {
		t.Errorf("结构化改写剥离了 assistant 的 tool_calls: %v", gotMsgs[2])
	}
}

// TestStripGuardrailMetadata 覆盖 §5.1 的控制键剥离。
func TestStripGuardrailMetadata(t *testing.T) {
	t.Run("删除 guardrails 并保留其它 metadata 键", func(t *testing.T) {
		body := map[string]any{
			"model": "gpt-4o",
			"metadata": map[string]any{
				"guardrails": []any{"g1"},
				"trace":      "abc",
			},
		}
		if !guardrail.StripGuardrailMetadata(body) {
			t.Fatal("StripGuardrailMetadata() = false, want true")
		}
		meta := mustMap(t, body["metadata"], "metadata")
		if _, ok := meta["guardrails"]; ok {
			t.Error("metadata.guardrails 应被删除")
		}
		if meta["trace"] != "abc" {
			t.Errorf("metadata 其它键应保留，实得 %v", meta)
		}
	})

	t.Run("metadata 删空后整个键被删除", func(t *testing.T) {
		body := map[string]any{
			"model":    "gpt-4o",
			"metadata": map[string]any{"guardrails": []any{"g1"}},
		}
		if !guardrail.StripGuardrailMetadata(body) {
			t.Fatal("StripGuardrailMetadata() = false, want true")
		}
		if _, ok := body["metadata"]; ok {
			t.Errorf("metadata 删空后应整个删除，实得 %v", body["metadata"])
		}
	})

	t.Run("没有该键时返回 false 且不动 body", func(t *testing.T) {
		cases := []map[string]any{
			nil,
			{},
			{"model": "gpt-4o"},
			{"metadata": nil},
			{"metadata": "not-an-object"},
			{"metadata": map[string]any{"trace": "abc"}},
		}
		for i, body := range cases {
			before, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("序列化失败: %v", err)
			}
			if guardrail.StripGuardrailMetadata(body) {
				t.Errorf("cases[%d]: StripGuardrailMetadata() = true, want false", i)
			}
			after, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("序列化失败: %v", err)
			}
			if string(before) != string(after) {
				t.Errorf("cases[%d]: body 被改动\nbefore=%s\nafter=%s", i, before, after)
			}
		}
	})

	t.Run("nil 值也算删到了键", func(t *testing.T) {
		body := map[string]any{"metadata": map[string]any{"guardrails": nil}}
		if !guardrail.StripGuardrailMetadata(body) {
			t.Fatal("键存在即为删除，即使值为 null")
		}
		if _, ok := body["metadata"]; ok {
			t.Error("metadata 删空后应整个删除")
		}
	})
}

// TestStripGuardrailControlKeys 覆盖设计 §安全要求 17：兼容上游会认
// _UNTRUSTED_METADATA_CONTROL_FIELDS 与 guardrail_config，网关「不读」不等于上游
// 不生效，必须把顶层与 metadata 内的这些控制键都从转发 body 主动剥掉。
func TestStripGuardrailControlKeys(t *testing.T) {
	keys := []string{
		"disable_global_guardrails", "disable_global_guardrail", "guardrails_opt_out",
		"opted_out_global_guardrails", "guardrail_config", "applied_guardrails",
		"applied_policies", "policy_sources", "guardrail_scan_ids", "guardrail_scan_metadata",
		"_guardrail_pipelines", "_pipeline_managed_guardrails", "guardrails",
	}
	for _, key := range keys {
		t.Run("顶层/"+key, func(t *testing.T) {
			body := map[string]any{"model": "m", key: true, "metadata": map[string]any{"trace": "abc"}}
			if !guardrail.StripGuardrailMetadata(body) {
				t.Fatal("StripGuardrailMetadata() = false, want true")
			}
			if _, ok := body[key]; ok {
				t.Errorf("顶层 %q 未被剥离: %v", key, body)
			}
			if body["model"] != "m" || mustMap(t, body["metadata"], "metadata")["trace"] != "abc" {
				t.Errorf("无关键被改动: %v", body)
			}
		})
		t.Run("metadata 内/"+key, func(t *testing.T) {
			body := map[string]any{"model": "m", "metadata": map[string]any{key: true, "trace": "abc"}}
			if !guardrail.StripGuardrailMetadata(body) {
				t.Fatal("StripGuardrailMetadata() = false, want true")
			}
			meta := mustMap(t, body["metadata"], "metadata")
			if _, ok := meta[key]; ok {
				t.Errorf("metadata.%s 未被剥离: %v", key, meta)
			}
			if meta["trace"] != "abc" {
				t.Errorf("无关 metadata 键被改动: %v", meta)
			}
		})
	}

	t.Run("两层同时剥离且 metadata 删空后整个键删除", func(t *testing.T) {
		body := map[string]any{
			"model":                     "m",
			"disable_global_guardrails": true,
			"guardrail_config":          map[string]any{"mode": "off"},
			"metadata": map[string]any{
				"guardrails":                  []any{"g1"},
				"guardrails_opt_out":          true,
				"opted_out_global_guardrails": []any{"g2"},
			},
		}
		if !guardrail.StripGuardrailMetadata(body) {
			t.Fatal("StripGuardrailMetadata() = false, want true")
		}
		if _, ok := body["metadata"]; ok {
			t.Errorf("metadata 删空后应整个删除: %v", body)
		}
		for _, key := range []string{"disable_global_guardrails", "guardrail_config"} {
			if _, ok := body[key]; ok {
				t.Errorf("顶层 %q 未被剥离: %v", key, body)
			}
		}
		if body["model"] != "m" {
			t.Errorf("无关键被改动: %v", body)
		}
	})

	t.Run("无控制键时返回 false 且不动 body", func(t *testing.T) {
		body := map[string]any{"model": "m", "metadata": map[string]any{"trace": "abc"}, "temperature": 0.3}
		before, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if guardrail.StripGuardrailMetadata(body) {
			t.Fatal("StripGuardrailMetadata() = true, want false")
		}
		after, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Errorf("body 被改动\nbefore=%s\nafter=%s", before, after)
		}
	})
}

// TestChatSurfaceBytesErrorsOnUnserializable 覆盖 Bytes() 的错误路径：
// body 里含不可序列化的值（如 math.Inf）时必须返回错误，而不是静默产出半截 JSON。
func TestChatSurfaceBytesErrorsOnUnserializable(t *testing.T) {
	body := newChatRequestBody()
	body["bad"] = func() {}
	s := guardrail.NewChatRequestSurface(body)
	if _, err := s.Bytes(); err == nil {
		t.Fatal("Bytes() 应拒绝不可序列化的 body")
	}
}

// TestChatSurfaceMutatesInPlace 确认 Surface 持有的是调用方传入的同一份 map：
// 设计 §核心类型 要求「原地写回」，数据面依赖这一点在同一份 reqBody 上继续转发。
func TestChatSurfaceMutatesInPlace(t *testing.T) {
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	s := guardrail.NewChatRequestSurface(body)
	if err := s.ApplyMask([]string{"[X]hi"}); err != nil {
		t.Fatalf("ApplyMask() 失败: %v", err)
	}
	msgs := mustSlice(t, body["messages"], "messages")
	if v := mustMap(t, msgs[0], "messages[0]")["content"]; v != "[X]hi" {
		t.Errorf("原地回写失败: messages[0].content = %v", v)
	}
}
