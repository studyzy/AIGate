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

// 本文件实现流式响应的两件事（设计 §5.4）：
//   - StreamAccumulator：按写出路径解析原始 SSE 字节，累积响应侧文本与结构化消息；
//   - Engine.StreamModeFor：把本次请求的生效护栏折成 off / observe / buffer 三值，
//     其中 buffer 的判据是快照期的类型白名单（effectiveStreamMode），不是
//     Kind.SupportsMask()——http 类是否改写由远端响应决定，快照期无法静态判定。
//
// 只有标准库依赖；累积有 8 MiB 上限，超限后不再解析，绝不无限缓冲拖垮进程。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// GuardrailStreamBufferMaxBytes 是流式缓冲上限（设计 §5.4：8 MiB）。
const GuardrailStreamBufferMaxBytes = 8 << 20

// 流式模式的对外取值；与 engine.go 的进程内常量同源，避免两套字面值。
const (
	StreamModeOff     = streamModeOff
	StreamModeObserve = streamModeObserve
	StreamModeBuffer  = streamModeBuffer
)

// sseParser 从一个 SSE data 帧里抽出文本片段；channel 是拼接通道的稳定键，
// 同一通道的片段按到达顺序连成一个完整文本（跨帧的敏感串必须能整体命中）。
type sseParser func(data map[string]any, add func(channel, text string))

// NewAccumulator 按写出路径选解析器，返回一个「每次请求造一个新累加器」的工厂。
//
// 三个入口的写出形态（设计 §5.4 的写出路径表）：chat 是 OpenAI chat SSE，
// Anthropic 直通与转换都产出 Anthropic SSE，Responses 直通与经 messages 都产出
// Responses SSE。路由别名（/v1/... 与简写）一并归一化。
func NewAccumulator(route string) func() *StreamAccumulator {
	parse := sseParserForRoute(route)
	return func() *StreamAccumulator {
		return &StreamAccumulator{
			route: route,
			parse: parse,
			index: make(map[string]int, 4),
			segs:  make([]string, 0, 2),
		}
	}
}

// sseParserForRoute 归一化写出路径并选择解析器。
func sseParserForRoute(route string) sseParser {
	r := strings.ToLower(strings.TrimSpace(route))
	switch {
	case strings.Contains(r, "responses"):
		return parseResponsesSSE
	case strings.Contains(r, "anthropic"), strings.Contains(r, "messages"):
		return parseAnthropicSSE
	default:
		return parseChatSSE
	}
}

// StreamAccumulator 吃原始 SSE 字节并累积响应侧文本。它不是 io.Writer 的语义
// 拷贝：超限后照常吞掉入参（返回 len(p), nil），但不再保留任何内容。
type StreamAccumulator struct {
	route string
	parse sseParser

	line []byte // 未完成的一行（跨 Write 的半帧）
	data []byte // 当前事件的 data 字段（多行 data 用 \n 连接）

	segs  []string       // 每个拼接通道一个文本
	index map[string]int // channel → segs 下标

	total     int  // 已接纳的字节数（恒 <= GuardrailStreamBufferMaxBytes）
	truncated bool // 是否因超限而停止累积
}

// Write 吞掉原始 SSE 字节；只解析完整行，残缺行留到下一次 Write 或 Texts()。
func (a *StreamAccumulator) Write(p []byte) (int, error) {
	n := len(p)
	if a.truncated {
		return n, nil
	}
	if a.total+n > GuardrailStreamBufferMaxBytes {
		// 真正截断：丢弃这次写入的全部内容并停止解析（含尚未闭合的半帧）。
		a.total = GuardrailStreamBufferMaxBytes
		a.truncated = true
		a.line = nil
		a.data = nil
		return n, nil
	}
	a.total += n
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			a.line = append(a.line, p...)
			break
		}
		if len(a.line) > 0 {
			a.line = append(a.line, p[:i]...)
			a.consumeLine(a.line)
			a.line = nil
		} else {
			a.consumeLine(p[:i])
		}
		p = p[i+1:]
	}
	return n, nil
}

// consumeLine 处理一行：空行结束事件，data: 行累积载荷，其余（event:/id:/注释）忽略。
func (a *StreamAccumulator) consumeLine(line []byte) {
	line = bytes.TrimSuffix(line, []byte{'\r'})
	if len(line) == 0 {
		a.flushEvent()
		return
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(a.data) > 0 {
		a.data = append(a.data, '\n')
	}
	a.data = append(a.data, payload...)
}

// flushEvent 解析当前事件的 data 载荷并交给路径解析器。
func (a *StreamAccumulator) flushEvent() {
	if len(a.data) == 0 {
		return
	}
	var data map[string]any
	if json.Unmarshal(a.data, &data) == nil && data != nil {
		a.parse(data, a.add)
	}
	a.data = nil
}

// add 把片段拼到它的通道上，而非把每个 delta 当成一条独立文本。
func (a *StreamAccumulator) add(channel, text string) {
	if text == "" {
		return
	}
	if i, ok := a.index[channel]; ok {
		a.segs[i] += text
		return
	}
	a.index[channel] = len(a.segs)
	a.segs = append(a.segs, text)
}

// Texts 冲刷残留帧并返回累积文本的副本（顺序稳定）。
func (a *StreamAccumulator) Texts() []string {
	if len(a.line) > 0 {
		line := a.line
		a.line = nil
		a.consumeLine(line)
	}
	a.flushEvent()
	out := make([]string, 0, len(a.segs))
	for _, text := range a.segs {
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// Messages 返回 role 结构化视图：流式响应是一整条 assistant 消息，
// 内容按 Texts 的顺序拼接（裁判护栏响应侧拼全部 texts，远程护栏收 structured_messages）。
func (a *StreamAccumulator) Messages() []Message {
	texts := a.Texts()
	if len(texts) == 0 {
		return nil
	}
	return []Message{{Role: "assistant", Content: strings.Join(texts, "\n")}}
}

// Bytes 报告已接纳的字节数（上限内）。
func (a *StreamAccumulator) Bytes() int { return a.total }

// Overflow 报告是否因 8 MiB 上限停止累积。
func (a *StreamAccumulator) Overflow() bool { return a.truncated }

// Route 报告累加器的写出路径（便于数据面断言解析器选择）。
func (a *StreamAccumulator) Route() string { return a.route }

// parseChatSSE：choices[*].delta.content 与 tool_calls[*].function.arguments。
func parseChatSSE(data map[string]any, add func(channel, text string)) {
	choices, _ := data["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if text, ok := delta["content"].(string); ok {
			add("content", text)
		}
		calls, _ := delta["tool_calls"].([]any)
		for j, c := range calls {
			call, _ := c.(map[string]any)
			fn, _ := call["function"].(map[string]any)
			args, _ := fn["arguments"].(string)
			add(fmt.Sprintf("tool_calls.%g.arguments", floatIndex(call["index"], j)), args)
		}
	}
}

// parseAnthropicSSE：content_block_delta 的 delta.text 与 input_json_delta.partial_json。
func parseAnthropicSSE(data map[string]any, add func(channel, text string)) {
	if typ, _ := data["type"].(string); typ != "content_block_delta" {
		return
	}
	delta, _ := data["delta"].(map[string]any)
	switch sub, _ := delta["type"].(string); sub {
	case "text_delta":
		text, _ := delta["text"].(string)
		add("content", text)
	case "input_json_delta":
		part, _ := delta["partial_json"].(string)
		add(fmt.Sprintf("input_json_delta.%g", floatIndex(data["index"], 0)), part)
	}
}

// parseResponsesSSE：response.output_text.delta 的 delta 字段。
func parseResponsesSSE(data map[string]any, add func(channel, text string)) {
	if typ, _ := data["type"].(string); typ != "response.output_text.delta" {
		return
	}
	text, _ := data["delta"].(string)
	add("content", text)
}

// floatIndex 取 SSE 帧里的数字下标（JSON 数字是 float64），缺失时用兜底序号。
func floatIndex(v any, fallback int) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return float64(fallback)
}

// streamBufferRoute 报告该入口是否支持 buffer（设计 §5.4：buffer 只支持 chat 与
// messages；Responses 的 response.created 必须首字节立即发送，只支持 observe）。
func streamBufferRoute(route string) bool {
	r := strings.ToLower(strings.TrimSpace(route))
	switch {
	case strings.Contains(r, "responses"):
		return false
	case strings.Contains(r, "anthropic"), strings.Contains(r, "messages"),
		strings.Contains(r, "chat"):
		return true
	default:
		// 未知路由按 chat 的保守缺省：缓冲到流结束再放行，不提前泄露字节。
		return true
	}
}

// StreamModeFor 把本次请求的响应侧流式模式折成三值（设计 §5.4）。
//
// 判据只看快照里对该请求生效的护栏：只要有一条 post_call 护栏的**有效**模式是
// buffer 且入口支持缓冲，就是 buffer；全部响应侧护栏都是 off 才是 off；其余为 observe。
// 三个细节与 §5.4 对齐：
//   - off 只过滤 post_call + 流式；logging_only 不受它管（引擎的 filterEvent 同理）；
//   - pre_call 护栏不参与响应侧模式裁决，它们对所有流式请求照常执行；
//   - buffer 降级是 effectiveStreamMode 的类型白名单结论，不在这里用 SupportsMask 重算。
//
// 点名了未知护栏时按 observe 直通：错误由执行期（pre_call）暴露，不该让模式裁决
// 提前把响应改成 buffer 或吞掉该错误。
func (e *Engine) StreamModeFor(m Meta) string {
	if !m.Stream {
		return streamModeBuffer // 非流式恒缓冲：After 在首字节前完成
	}
	refs, err := e.current().resolve(m)
	if err != nil {
		return streamModeObserve
	}
	mode := streamModeOff
	for _, ref := range refs {
		entry := ref.entry
		// 与 filterEvent 的 unknownStage 兜底一致：完全无法解析 hooks 的坏条目
		// 必须能流到执行期 503，不能被模式裁决静默丢弃。
		post := entry.allowsEvent(EventPostCall) || (entry.invalid && len(entry.hooks) == 0)
		logging := entry.allowsEvent(EventLoggingOnly)
		if !post && !logging {
			continue
		}
		eff := entry.effectiveStreamMode
		if eff == "" {
			eff = streamModeObserve
		}
		if logging && eff == streamModeOff {
			eff = streamModeObserve // logging_only 不归 off 管
		}
		if post && eff == streamModeBuffer {
			if streamBufferRoute(m.Route) {
				return streamModeBuffer
			}
			eff = streamModeObserve // Responses 入口只支持 observe
		}
		if eff == streamModeOff {
			continue
		}
		mode = streamModeObserve
	}
	return mode
}
