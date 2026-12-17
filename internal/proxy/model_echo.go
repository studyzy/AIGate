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

// 响应体回显下游名（设计 §7「回显口径」）。
//
// 客户端请求用的是下游模型名（ai_model.name），因此响应体里的 model 字段必须
// 回显同一个名字，否则「发出 A、收回 B」会让客户端的模型校验与日志归因错位。
// 实际选中的上游 model_id 只经 X-AIGate-Routed-Model / X-AIGate-Fallback-Model 告知，
// 两条口径刻意不同，不要合并（裁决 38）。
//
// 改写方式刻意做到「只换一个字段的值」：其余字节（字段顺序、空白、数字格式）保持
// 与上游逐字一致。这既让上游透传的可信度不受影响，也避免整包重新序列化带来的
// 精度与顺序变化。

import (
	"bytes"
	"net/http"

	"aigate/internal/jsonx"
)

// rewriteJSONModelField 把 JSON 对象里 model 字段的字符串值替换为 name（见 jsonx.ReplaceModelField）。
func rewriteJSONModelField(body []byte, name string) []byte {
	return jsonx.ReplaceModelField(body, name)
}

// sseModelEchoWriter 在 SSE 流上改写每个 data: 行里的 model 字段。
//
// 上游按行下发，但 TCP 分块与应用层读取都可能把一行切成多段（Anthropic 直通就是
// 按任意块大小读的），因此这里按行缓冲：只有凑齐一整行才改写并下发。
// 没有需要改写的内容时逐字节透传，不改变时序之外的任何行为。
type sseModelEchoWriter struct {
	// ResponseWriter 承载 Header/WriteHeader 等其余语义；Write 被下面的改写覆盖。
	http.ResponseWriter
	flusher http.Flusher
	name    string
	pending []byte
}

// newSSEModelEchoWriter 包一层 SSE 改写；name 为空表示不改写（直接返回 nil）。
func newSSEModelEchoWriter(w http.ResponseWriter, flusher http.Flusher, name string) *sseModelEchoWriter {
	if name == "" || flusher == nil {
		return nil
	}
	return &sseModelEchoWriter{ResponseWriter: w, flusher: flusher, name: name}
}

// Write 缓冲未完整的行，按行改写后下发。
func (s *sseModelEchoWriter) Write(p []byte) (int, error) {
	s.pending = append(s.pending, p...)
	for {
		idx := bytes.IndexByte(s.pending, '\n')
		if idx < 0 {
			break
		}
		line := s.pending[:idx+1]
		s.pending = s.pending[idx+1:]
		if _, err := s.ResponseWriter.Write(rewriteSSEModelLine(line, s.name)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Flush 刷新底层 writer，但**不下发**尚未凑成完整行的残留字节。
//
// 关键约束：残留字节可能正是某个 data: 行的前半段（Anthropic 直通按 32 KiB 读块转发，
// 事件行跨读边界是常态）。若把它原样写出，后半段既不再以 "data: " 开头、无法改写，
// 前半段也已经泄漏了上游 model_id——这正是必须避免的。SSE 上游按行 flush，
// 所以这里等一个完整行的额外延迟约等于 0。
func (s *sseModelEchoWriter) Flush() {
	s.flusher.Flush()
}

// Finish 收尾：下发可能残留的最后一行（不含换行的末行）。
// 流已结束，此时没有「后续半行」可拼接，只能整行改写后写出。
func (s *sseModelEchoWriter) Finish() {
	if len(s.pending) > 0 {
		_, _ = s.ResponseWriter.Write(rewriteSSEModelLine(s.pending, s.name))
		s.pending = nil
	}
}

// rewriteSSEModelLine 改写一行 SSE 里的 model 字段；非 data 行与无该字段的行原样返回。
func rewriteSSEModelLine(line []byte, name string) []byte {
	const prefix = "data: "
	if !bytes.HasPrefix(line, []byte(prefix)) {
		return line
	}
	payload := line[len(prefix):]
	trailing := []byte{}
	if n := bytes.LastIndexByte(payload, '\n'); n >= 0 {
		payload, trailing = payload[:n], []byte("\n")
	}
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return line
	}
	rewritten := rewriteJSONModelField(payload, name)
	if len(rewritten) == len(payload) && bytes.Equal(rewritten, payload) {
		return line
	}
	out := make([]byte, 0, len(prefix)+len(rewritten)+len(trailing))
	out = append(out, prefix...)
	out = append(out, rewritten...)
	out = append(out, trailing...)
	return out
}
