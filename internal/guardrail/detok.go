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
	"bytes"
	"encoding/json"
	"strings"

	"aigate/internal/piimask"
)

// 令牌形态常量（与 internal/tokenvault 的格式保持一致）。
const (
	detokPrefix = "[[AIGATE_PII:"
	detokSuffix = "]]"
	// detokMaxLen 是完整令牌串的最大字节数（与 tokenvault 的 64 字节上限一致）。
	detokMaxLen = 64
)

// Detokenizer 把响应里的令牌串还原为原文。
//
// 两种模式共用同一个扫描器，只在「解析到完整令牌后怎么替换」上分叉：
//   - 正常模式：查 tokens 映射表，命中则替换为原文，未命中（伪造的、其他 scope 的、
//     已过期的）逐字保留，不猜测；
//   - 降级模式（Snapshot 失败）：不查表，把形态合法的令牌串替换为
//     [<TYPE>_REDACTED]，形态不合法的残串逐字保留。
type Detokenizer struct {
	tokens   map[string]string
	degraded bool
	// rec 是日志掩码收集器：还原出来的原文同样要登记，否则多轮会话里由历史令牌
	// 还原出的原文会原样落进响应日志/回调。可为 nil。
	rec *piimask.Recorder
}

// SetRecorder 绑定日志掩码收集器：每次还原出原文时登记进 Recorder。
func (d *Detokenizer) SetRecorder(rec *piimask.Recorder) {
	if d != nil {
		d.rec = rec
	}
}

// NewDetokenizer 用一份「令牌串 → 原文」快照构造还原器。
func NewDetokenizer(tokens map[string]string) *Detokenizer {
	return &Detokenizer{tokens: tokens}
}

// NewDegradedDetokenizer 构造降级还原器：不查映射表，按令牌自带的 TYPE 派生掩码串。
//
// 它不读 keyword 的 mask_tag 配置：Detokenizer 在 guardrail 包，mask_tag 模板在
// keyword 的 ruleset 里跨包取不到，且 mask_tag 可被配成任意模板，降级路径不该依赖它。
func NewDegradedDetokenizer() *Detokenizer {
	return &Detokenizer{degraded: true}
}

// Replace 扫描整段文本并还原令牌；返回替换后的文本与是否发生过替换。
//
// tail 是扫描结束时**可能是半个令牌**的尾部（供流式 hold 缓冲使用）；非流式调用方
// 应改用 ReplaceFinal，由它统一处理 tail。
func (d *Detokenizer) Replace(text string) (out string, tail string, changed bool) {
	return d.scan(text, false)
}

// scan 是 Replace / ReplaceJSONBytes 共用的扫描器；jsonEscape 控制替换文本是否按
// JSON 字符串上下文转义。
func (d *Detokenizer) scan(text string, jsonEscape bool) (out string, tail string, changed bool) {
	if d == nil || text == "" {
		return text, "", false
	}
	var b strings.Builder
	b.Grow(len(text))
	i := 0
	for i < len(text) {
		j := strings.Index(text[i:], detokPrefix)
		if j < 0 {
			break
		}
		start := i + j
		b.WriteString(text[i:start])
		rest := text[start:]
		k := strings.Index(rest, detokSuffix)
		if k < 0 || k+len(detokSuffix) > detokMaxLen {
			// 未闭合或超长：可能是被 chunk 切开的半个令牌。
			if len(rest) <= detokMaxLen {
				return b.String(), rest, changed
			}
			// 超过上限仍无闭合：判定不是令牌，逐字放行。
			b.WriteString(detokPrefix)
			i = start + len(detokPrefix)
			continue
		}
		cand := rest[:k+len(detokSuffix)]
		if repl, ok := d.resolve(cand, jsonEscape); ok {
			b.WriteString(repl)
			changed = true
		} else {
			b.WriteString(cand)
		}
		i = start + len(cand)
	}
	rest := text[i:]
	if n := partialPrefixLen(rest); n > 0 {
		b.WriteString(rest[:len(rest)-n])
		return b.String(), rest[len(rest)-n:], changed
	}
	b.WriteString(rest)
	return b.String(), "", changed
}

// ReplaceFinal 是非流式（整段已知）入口：尾部的半个令牌走截断兜底。
func (d *Detokenizer) ReplaceFinal(text string) (string, bool) {
	out, tail, changed := d.Replace(text)
	if tail == "" {
		return out, changed
	}
	if repl, ok := d.resolveTruncated(tail); ok {
		return out + repl, true
	}
	return out + tail, changed
}

// ReplaceJSONBytes 对整段 JSON 字节做还原，替换文本按 JSON 字符串上下文转义。
//
// 令牌串只含 [ ] : 与字母数字下划线，在 JSON 里逐字出现，因此可以安全地在字节上扫描；
// 还原出的原文可能含引号、反斜杠、换行，必须转义后再写回。
func (d *Detokenizer) ReplaceJSONBytes(body []byte) ([]byte, bool) {
	if d == nil || len(body) == 0 {
		return body, false
	}
	if !bytes.Contains(body, []byte(detokPrefix)) {
		return body, false
	}
	out, tail, changed := d.scan(string(body), true)
	if tail != "" {
		if repl, ok := d.resolveTruncatedJSON(tail); ok {
			out += repl
			changed = true
		} else {
			out += tail
		}
	}
	if changed {
		return []byte(out), true
	}
	// 整串扫描没命中：可能是 max_tokens 截断把半截令牌留在 JSON 字符串里（此时 body
	// 末尾是引号与右括号，tail 不再以令牌前缀结尾）。退回解码后逐字符串字段还原。
	return d.replaceJSONWalk(body)
}

// replaceJSONWalk 解码 JSON 后逐个字符串字段做 ReplaceFinal（含截断兜底），再重编码。
//
// 仅在整串扫描没有任何替换时才走这条路，正常路径保留原有序列化格式。
func (d *Detokenizer) replaceJSONWalk(body []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return body, false
	}
	changed := false
	var walk func(any) any
	walk = func(x any) any {
		switch v := x.(type) {
		case string:
			if repl, hit := d.ReplaceFinal(v); hit {
				changed = true
				return repl
			}
			return v
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
			return v
		case map[string]any:
			for k := range v {
				v[k] = walk(v[k])
			}
			return v
		default:
			return x
		}
	}
	root = walk(root)
	if !changed {
		return body, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return body, false
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

// resolve 把一个形态完整的令牌串解析成替换文本。
//
// jsonEscape 为真时，替换文本按 JSON 字符串上下文转义（用于整段 body 的字节扫描）。
func (d *Detokenizer) resolve(cand string, jsonEscape bool) (string, bool) {
	var repl string
	switch {
	case d.degraded:
		typ, ok := tokenTypeOf(cand)
		if !ok {
			return "", false
		}
		repl = "[" + typ + "_REDACTED]"
	default:
		orig, ok := d.tokens[cand]
		if !ok {
			return "", false
		}
		// 还原出的原文同样登记日志掩码，覆盖「历史令牌被复述」的场景。
		if d.rec != nil {
			d.rec.Record(orig)
		}
		repl = orig
	}
	if jsonEscape {
		return jsonStringEscape(repl), true
	}
	return repl, true
}

// resolveTruncated 处理 max_tokens 截断留下的半截令牌。
//
// 规则（借鉴 LiteLLM 的 _unmask_pii_text）：仅当 tail 是某个已知令牌的**前缀**、
// 且重叠长度 ≥ min(20, len(token)/2) 时才还原为原文；否则逐字保留。
// 重叠阈值用来压低误判（多个令牌共享前缀时）。
func (d *Detokenizer) resolveTruncated(tail string) (string, bool) {
	if d == nil || d.degraded || tail == "" {
		return "", false
	}
	// 必须唯一匹配：同类型多个令牌共享 [[AIGATE_PII:EMAIL: 前缀，若只看 HasPrefix
	// 会随机返回同会话其他实体的原文（遍历 map 顺序还是随机的）。
	var match string
	var matched int
	for token := range d.tokens {
		if strings.HasPrefix(token, tail) {
			matched++
			if matched > 1 {
				return "", false
			}
			match = token
		}
	}
	if matched != 1 {
		return "", false
	}
	// 重叠必须覆盖到随机 ID 段的有效部分，只截在类型名之后不足以唯一确认。
	typ, ok := tokenTypeOf(match)
	if !ok {
		return "", false
	}
	idStart := len(detokPrefix) + len(typ) + 1
	minOverlap := len(match) / 2
	if minOverlap > 20 {
		minOverlap = 20
	}
	if len(tail) < minOverlap || len(tail) < idStart+4 {
		return "", false
	}
	if d.rec != nil {
		d.rec.Record(d.tokens[match])
	}
	return d.tokens[match], true
}

// resolveTruncatedJSON 是 resolveTruncated 的 JSON 转义版本。
func (d *Detokenizer) resolveTruncatedJSON(tail string) (string, bool) {
	repl, ok := d.resolveTruncated(tail)
	if !ok {
		return "", false
	}
	return jsonStringEscape(repl), true
}

// tokenTypeOf 从形态完整的令牌串里取出 TYPE；形态不合法返回 false。
func tokenTypeOf(cand string) (string, bool) {
	if !strings.HasPrefix(cand, detokPrefix) || !strings.HasSuffix(cand, detokSuffix) {
		return "", false
	}
	inner := cand[len(detokPrefix) : len(cand)-len(detokSuffix)]
	idx := strings.LastIndex(inner, ":")
	if idx <= 0 || idx == len(inner)-1 {
		return "", false
	}
	typ := inner[:idx]
	if typ == "" || len(typ) > 32 {
		return "", false
	}
	for _, r := range typ {
		if !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '_' {
			return "", false
		}
	}
	return typ, true
}

// partialPrefixLen 返回 rest 结尾处「detokPrefix 的真前缀」的长度；没有则返回 0。
func partialPrefixLen(rest string) int {
	max := len(detokPrefix) - 1
	if len(rest) < max {
		max = len(rest)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(rest, detokPrefix[:n]) {
			return n
		}
	}
	return 0
}

// jsonStringEscape 把 s 转义成可直接写进 JSON 字符串字面量的形式（不含外层引号）。
func jsonStringEscape(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		// json.Marshal 对 string 不会失败；万一失败，退回原样（调用方仍会下发原文）。
		return s
	}
	return string(encoded[1 : len(encoded)-1])
}
