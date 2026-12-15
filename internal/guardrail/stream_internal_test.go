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

// 本文件是流式 SSE 累积器与响应侧流式模式裁决的白盒用例（设计 §5.4、§与// 实现的对账第 6/7 条）。白盒是因为 NewAccumulator 返回的解析器选择、8 MiB 截断
// 与 Engine.StreamModeFor 的快照期白名单都只在包内可见。

import (
	"context"
	"strings"
	"testing"

	"aigate/internal/model"
)

const (
	chatSSEFrames = `data: {"choices":[{"delta":{"content":"hel"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"lo"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}` + "\n\n" +
		`data: [DONE]` + "\n\n"
	anthropicSSEFrames = `event: content_block_delta` + "\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		`event: content_block_delta` + "\n" +
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}` + "\n\n" +
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n"
	responsesSSEFrames = `event: response.output_text.delta` + "\n" +
		`data: {"type":"response.output_text.delta","delta":"he"}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"llo"}` + "\n\n" +
		`data: {"type":"response.completed","response":{}}` + "\n\n"
)

func writeSSE(t *testing.T, acc *StreamAccumulator, chunks ...string) {
	t.Helper()
	for _, chunk := range chunks {
		n, err := acc.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", chunk, n, err, len(chunk))
		}
	}
}

func assertTexts(t *testing.T, acc *StreamAccumulator, want ...string) {
	t.Helper()
	got := acc.Texts()
	if len(got) != len(want) {
		t.Fatalf("Texts() = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Texts() = %q, want %q", got, want)
		}
	}
}

// TestAccumulateChatSSE：choices[*].delta.content 与 tool_calls.function.arguments
// 都按通道拼接，跨帧的敏感串才能被完整扫描。
func TestAccumulateChatSSE(t *testing.T) {
	acc := NewAccumulator("chat.completions")()
	writeSSE(t, acc, chatSSEFrames)
	assertTexts(t, acc, "hello", `{"a":1}`)
	msgs := acc.Messages()
	if len(msgs) != 1 || msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "hello") ||
		!strings.Contains(msgs[0].Content, `{"a":1}`) {
		t.Fatalf("Messages() = %+v, want 一条 assistant 消息含全部文本", msgs)
	}
}

// TestAccumulateAnthropicSSE：content_block_delta 的 delta.text 与
// input_json_delta 的 partial_json；event:/无关事件不产生文本。
func TestAccumulateAnthropicSSE(t *testing.T) {
	acc := NewAccumulator("anthropic.messages")()
	writeSSE(t, acc, anthropicSSEFrames)
	assertTexts(t, acc, "hi", `{"x":1}`)
}

// TestAccumulateResponsesSSE：response.output_text.delta 的 delta 字段。
func TestAccumulateResponsesSSE(t *testing.T) {
	acc := NewAccumulator("responses")()
	writeSSE(t, acc, responsesSSEFrames)
	assertTexts(t, acc, "hello")
}

// TestAccumulatorHandlesSplitFrames：一次 Write 只到半帧，下一次补全；
// 帧尾没有换行的残留也必须在 Texts() 时被冲刷。
func TestAccumulatorHandlesSplitFrames(t *testing.T) {
	acc := NewAccumulator("chat.completions")()
	frame := `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"
	writeSSE(t, acc, frame[:12], frame[12:30], frame[30:])
	assertTexts(t, acc, "hello")

	tail := NewAccumulator("responses")()
	writeSSE(t, tail, `data: {"type":"response.output_text.delta","delta":"tail"}`)
	assertTexts(t, tail, "tail")
}

// TestNewAccumulatorSelectsRouteParser：三个入口各选各的解析器，且写出路径别名
// （/v1/... 与 chat/messages/responses 简写）同样命中。
func TestNewAccumulatorSelectsRouteParser(t *testing.T) {
	cases := []struct {
		route  string
		frames string
		want   []string
	}{
		{"chat.completions", chatSSEFrames, []string{"hello", `{"a":1}`}},
		{"/v1/chat/completions", chatSSEFrames, []string{"hello", `{"a":1}`}},
		{"anthropic.messages", anthropicSSEFrames, []string{"hi", `{"x":1}`}},
		{"/v1/messages", anthropicSSEFrames, []string{"hi", `{"x":1}`}},
		{"responses", responsesSSEFrames, []string{"hello"}},
		{"/v1/responses", responsesSSEFrames, []string{"hello"}},
	}
	for _, c := range cases {
		acc := NewAccumulator(c.route)()
		writeSSE(t, acc, c.frames)
		assertTexts(t, acc, c.want...)
	}
	// 用错解析器会拿到空文本：这条反向断言钉住「按写出路径选」而不是统一解析。
	for _, c := range cases {
		if strings.Contains(c.route, "responses") {
			continue // Responses 解析器本来就吃这些帧
		}
		other := NewAccumulator(c.route)()
		writeSSE(t, other, responsesSSEFrames)
		assertTexts(t, other)
	}
}

// TestAccumulatorTruncatesAtMaxBytes：8 MiB 上限必须真的截断，不许无限缓冲。
func TestAccumulatorTruncatesAtMaxBytes(t *testing.T) {
	if GuardrailStreamBufferMaxBytes != 8<<20 {
		t.Fatalf("GuardrailStreamBufferMaxBytes = %d, want %d", GuardrailStreamBufferMaxBytes, 8<<20)
	}
	acc := NewAccumulator("chat.completions")()
	chunk := []byte(strings.Repeat("x", 64<<10))
	for i := 0; i < GuardrailStreamBufferMaxBytes/len(chunk); i++ {
		if _, err := acc.Write(chunk); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if acc.Bytes() != GuardrailStreamBufferMaxBytes || acc.Overflow() {
		t.Fatalf("恰好到达上限: Bytes()=%d Overflow()=%v, want 8MiB / false", acc.Bytes(), acc.Overflow())
	}
	if _, err := acc.Write([]byte(`data: {"choices":[{"delta":{"content":"after-cap"}}]}` + "\n\n")); err != nil {
		t.Fatalf("Write over cap: %v", err)
	}
	if !acc.Overflow() || acc.Bytes() != GuardrailStreamBufferMaxBytes {
		t.Fatalf("超限后: Bytes()=%d Overflow()=%v, want 8MiB / true", acc.Bytes(), acc.Overflow())
	}
	assertTexts(t, acc) // 超限后的帧必须被丢弃，不能继续累积
}

// TestStreamModeForOffIsOnlyZeroCoverage：off 只过滤 post_call + 流式；
// logging_only 不受其管，pre_call 对所有流式请求照常执行（Task 4 复查裁决 A）。
func TestStreamModeForOffIsOnlyZeroCoverage(t *testing.T) {
	store := newEngineTestStore(t)
	k := registerEngineKind(t, &engineTestKind{name: "stream_off_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "off-g", Kind: k.name, Enabled: true, StreamMode: streamModeOff,
		EventHooks: `["pre_call","post_call"]`,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)
	e := newLoadedEngine(t, store)

	m := testMeta()
	m.Stream = true
	if got := e.StreamModeFor(m); got != streamModeOff {
		t.Fatalf("StreamModeFor(off) = %q, want off", got)
	}
	m.Event = EventPostCall
	if _, err := e.After(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("After: %v", err)
	}
	if got := k.evalN.Load(); got != 0 {
		t.Errorf("off 的流式 post_call 不应执行, 调用次数 = %d", got)
	}
	// 非流式 post_call 照常执行，证明「off 只过滤 post_call + 流式」。
	m.Stream = false
	if _, err := e.After(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("非流式 After: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("非流式 post_call 应执行, 调用次数 = %d, want 1", got)
	}
	m.Stream = true
	m.Event = EventPreCall
	if _, err := e.Before(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 2 {
		t.Errorf("pre_call 对所有流式请求照常执行, 调用次数 = %d, want 2", got)
	}
}

// TestStreamModeForLoggingOnlyNotGovernedByOff：即使 post_call 护栏是 off，
// 只要还有 logging_only 护栏，响应侧仍须观察（off 是三值里唯一零覆盖的语义）。
func TestStreamModeForLoggingOnlyNotGovernedByOff(t *testing.T) {
	store := newEngineTestStore(t)
	k := registerEngineKind(t, &engineTestKind{name: "stream_logging_probe"}, "")
	post := seedGuardrail(t, store, model.Guardrail{
		Name: "off-post", Kind: k.name, Enabled: true, StreamMode: streamModeOff,
		EventHooks: `["post_call"]`,
	})
	log := seedGuardrail(t, store, model.Guardrail{
		Name: "off-logging", Kind: k.name, Enabled: true, StreamMode: streamModeOff,
		EventHooks: `["logging_only"]`,
	})
	bindGuardrail(t, store, post, model.GuardrailScopeSite, 0)
	bindGuardrail(t, store, log, model.GuardrailScopeSite, 0)
	e := newLoadedEngine(t, store)

	m := testMeta()
	m.Stream = true
	if got := e.StreamModeFor(m); got != streamModeObserve {
		t.Fatalf("StreamModeFor = %q, want observe（logging_only 不归 off 管）", got)
	}
	// 引擎的 filterEvent 同样只按 post_call + 流式过滤 off。
	m.Event = EventLoggingOnly
	if _, err := e.After(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("logging_only: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("logging_only 不受 stream_mode=off 管, 调用次数 = %d, want 1", got)
	}
}

// TestStreamModeForBufferUsesKindWhitelist：buffer 的判据是类型白名单，
// 不是 SupportsMask()；Responses 入口只支持 observe（设计 §5.4）。
func TestStreamModeForBufferUsesKindWhitelist(t *testing.T) {
	store := newEngineTestStore(t)
	// keyword 可能改写：buffer 降级 observe（无需注册实现，未注册条目仍带运行态）。
	keyword := seedGuardrail(t, store, model.Guardrail{
		Name: "buffer-keyword", Kind: "keyword", Enabled: true, StreamMode: streamModeBuffer,
		EventHooks: `["post_call"]`,
	})
	bindGuardrail(t, store, keyword, model.GuardrailScopeSite, 0)
	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Stream = true
	if got := e.StreamModeFor(m); got != streamModeObserve {
		t.Fatalf("keyword+buffer 的 StreamModeFor = %q, want observe", got)
	}
	if got := e.RuntimeState(keyword).EffectiveStreamMode; got != streamModeObserve {
		t.Fatalf("keyword 的有效模式 = %q, want observe", got)
	}

	judge := seedGuardrail(t, store, model.Guardrail{
		Name: "buffer-judge", Kind: "llm_judge", Enabled: true, StreamMode: streamModeBuffer,
		EventHooks: `["post_call"]`,
	})
	bindGuardrail(t, store, judge, model.GuardrailScopeSite, 0)
	if err := e.Reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := e.RuntimeState(judge).EffectiveStreamMode; got != streamModeBuffer {
		t.Fatalf("llm_judge 的有效模式 = %q, want buffer", got)
	}
	if got := e.StreamModeFor(m); got != streamModeBuffer {
		t.Fatalf("llm_judge+buffer 的 StreamModeFor = %q, want buffer", got)
	}
	m.Route = "responses"
	if got := e.StreamModeFor(m); got != streamModeObserve {
		t.Fatalf("Responses 入口的 StreamModeFor = %q, want observe", got)
	}
}
