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
	"strings"
	"testing"
)

func chatFrame(content string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"content": content},
		}},
	})
	return "data: " + string(b) + "\n\n"
}

func concatTexts(t *testing.T, frames string) string {
	t.Helper()
	var sb strings.Builder
	for _, line := range strings.Split(frames, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			continue
		}
		choices, _ := obj["choices"].([]any)
		for _, raw := range choices {
			choice, _ := raw.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			if s, ok := delta["content"].(string); ok {
				sb.WriteString(s)
			}
		}
	}
	return sb.String()
}

func TestStreamRewriterChatAcrossFrames(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	// 令牌被切在两个 SSE 帧之间。
	out1 := rw.Write([]byte(chatFrame("hi [[AIGATE_PII:EMAIL_ADD")))
	if len(out1) != 0 {
		t.Fatalf("未闭合的帧应被暂缓，got %q", out1)
	}
	out2 := rw.Write([]byte(chatFrame("RESS:3f9a1c2b4d5e6f70]]!")))
	out2 = append(out2, rw.Write(nil)...)
	out2 = append(out2, rw.Finish()...)
	got := concatTexts(t, string(out1)+string(out2))
	if got != "hi zhangsan@example.com!" {
		t.Fatalf("跨帧还原失败: %q", got)
	}
	if strings.Contains(string(out1)+string(out2), "[[AIGATE_PII:") {
		t.Fatal("输出残留令牌串")
	}
}

func TestStreamRewriterChatSingleFrame(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	out := rw.Write([]byte(chatFrame("hi " + detokTok1)))
	out = append(out, rw.Finish()...)
	if got := concatTexts(t, string(out)); got != "hi zhangsan@example.com" {
		t.Fatalf("单帧还原失败: %q", got)
	}
}

func TestStreamRewriterNonTargetFrameVerbatim(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	frame := "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
	out := rw.Write([]byte(frame))
	if string(out) != frame {
		t.Fatalf("非目标帧应逐字节原样转发:\n got %q\nwant %q", out, frame)
	}
}

func TestStreamRewriterPreservesBigNumbersAndHTML(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	frame := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a<b&c " + detokTok1 + "\"}}],\"sequence_number\":12345678901234567890}\n\n"
	out := string(rw.Write([]byte(frame)))
	out += string(rw.Finish())
	if !strings.Contains(out, "12345678901234567890") {
		t.Fatalf("大整数精度丢失: %s", out)
	}
	if !strings.Contains(out, "a<b&c zhangsan@example.com") {
		t.Fatalf("HTML 字符被转义或文本丢失: %s", out)
	}
}

func TestStreamRewriterAnthropic(t *testing.T) {
	rw := NewStreamRewriter("anthropic.messages", testDetok())
	delta := "{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x " + detokTok1 + "\"}}"
	out := rw.Write([]byte("event: content_block_delta\ndata: " + delta + "\n\n"))
	out = append(out, rw.Finish()...)
	if !strings.Contains(string(out), "x zhangsan@example.com") {
		t.Fatalf("Anthropic 还原失败: %s", out)
	}
}

func TestStreamRewriterResponsesDoneEvent(t *testing.T) {
	rw := NewStreamRewriter("responses", testDetok())
	// done 事件携带完整文本，必须独立整串还原。
	done := "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"text\":\"full " + detokTok1 + "\"}\n\n"
	out := rw.Write([]byte(done))
	out = append(out, rw.Finish()...)
	if !strings.Contains(string(out), "full zhangsan@example.com") {
		t.Fatalf("Responses done 事件未还原: %s", out)
	}
}

func TestStreamRewriterResponsesCompleted(t *testing.T) {
	rw := NewStreamRewriter("responses", testDetok())
	payload := "{\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"full " + detokTok1 + "\"}]}]}}"
	out := rw.Write([]byte("event: response.completed\ndata: " + payload + "\n\n"))
	out = append(out, rw.Finish()...)
	if !strings.Contains(string(out), "full zhangsan@example.com") {
		t.Fatalf("Responses completed 未还原: %s", out)
	}
}

func TestStreamRewriterDiscard(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	_ = rw.Write([]byte(chatFrame("hi [[AIGATE_PII:EMAIL_ADD")))
	rw.Discard()
	if out := rw.Finish(); len(out) != 0 {
		t.Fatalf("Discard 后不应再输出: %q", out)
	}
}

func TestStreamRewriterPartialFrameSplit(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	frame := chatFrame("hi " + detokTok1)
	// 任意字节位置切碎喂入。
	var out []byte
	for i := 0; i < len(frame); i++ {
		out = append(out, rw.Write([]byte(frame[i:i+1]))...)
	}
	out = append(out, rw.Finish()...)
	if got := concatTexts(t, string(out)); got != "hi zhangsan@example.com" {
		t.Fatalf("逐字节切分还原失败: %q", got)
	}
}

func TestStreamRewriterNilSafe(t *testing.T) {
	var rw *StreamRewriter
	if out := rw.Write([]byte("abc")); string(out) != "abc" {
		t.Fatalf("nil rewriter 应原样返回")
	}
}

// TestStreamRewriterPreservesFrameSeparators 重编码后帧仍以空行结尾、帧数不变。
func TestStreamRewriterPreservesFrameSeparators(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	frame1 := chatFrame("hi " + detokTok1)
	frame2 := "event: ping\ndata: {}\n\n"
	out := string(rw.Write([]byte(frame1 + frame2)))
	out += string(rw.Finish())
	if !strings.HasSuffix(out, "\n\n") {
		t.Fatalf("输出未以空行结尾: %q", out)
	}
	if n := strings.Count(out, "\n\n"); n < 2 {
		t.Fatalf("帧数丢失（空行分隔符数 %d）: %q", n, out)
	}
	if !strings.Contains(out, "hi zhangsan@example.com") {
		t.Fatalf("文本未还原: %q", out)
	}
}

// TestStreamRewriterChannelIsolation 不同通道的暂缓帧不得互相合并/串写。
func TestStreamRewriterChannelIsolation(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	// content 尾部是普通 "["，会触发 hold。
	content, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "hello ["}}}})
	out1 := rw.Write([]byte("data: " + string(content) + "\n\n"))
	if len(out1) != 0 {
		t.Fatalf("content 帧应被暂缓: %q", out1)
	}
	// 下一帧是 tool_calls 参数通道：不得与 content 合并，也不得被清空。
	args, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": "{\"a\":1}"}}}}}}})
	out2 := rw.Write([]byte("data: " + string(args) + "\n\n"))
	out2 = append(out2, rw.Finish()...)
	if !strings.Contains(string(out2), "{\\\"a\\\":1}") && !strings.Contains(string(out2), "{\"a\":1}") {
		t.Fatalf("arguments 帧丢失或被串写: %s", out2)
	}
	if !strings.Contains(string(out1)+string(out2), "hello [") {
		t.Fatalf("content 内容丢失: %q", string(out1)+string(out2))
	}
}

// TestStreamRewriterNonDeltaDoesNotFlush 非 delta 帧（ping）不冲刷暂缓帧，跨帧令牌仍能还原。
func TestStreamRewriterNonDeltaDoesNotFlush(t *testing.T) {
	rw := NewStreamRewriter("anthropic.messages", testDetok())
	part1 := "{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi [[AIGATE_PII:EMAIL_ADD\"}}"
	part2 := "{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"RESS:3f9a1c2b4d5e6f70]]!\"}}"
	var out []byte
	out = append(out, rw.Write([]byte("event: content_block_delta\ndata: "+part1+"\n\n"))...)
	out = append(out, rw.Write([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))...)
	out = append(out, rw.Write([]byte("event: content_block_delta\ndata: "+part2+"\n\n"))...)
	out = append(out, rw.Finish()...)
	if !strings.Contains(string(out), "zhangsan@example.com") {
		t.Fatalf("ping 冲刷导致跨帧令牌未还原: %s", out)
	}
}

// TestStreamRewriterOverflowRecovers 单帧超限只跳过该帧，后续正常帧仍能还原。
func TestStreamRewriterOverflowRecovers(t *testing.T) {
	rw := NewStreamRewriter("chat.completions", testDetok())
	huge := make([]byte, streamRewriteMaxFrameBytes+16)
	for i := range huge {
		huge[i] = 'x'
	}
	_ = rw.Write(huge)
	out := rw.Write([]byte(chatFrame("hi " + detokTok1)))
	out = append(out, rw.Finish()...)
	if !strings.Contains(string(out), "hi zhangsan@example.com") {
		t.Fatalf("超限后应恢复还原: %s", out)
	}
}
