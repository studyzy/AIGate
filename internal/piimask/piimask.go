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

// Package piimask 负责日志与回调里的 PII 掩码：把护栏命中的原文片段替换成
// 「前 2 后 2 + 中间固定 4 星」的形式，既保留排障线索又不落原文。
//
// 边界：
//   - 本包只依赖标准库，不 import 任何 internal 包，因此 requestlog / callback /
//     guardrail 都可以直接用它而不产生依赖环；
//   - 它**不做检测**：掩码对象由调用方（护栏命中区间）提供，本包只负责替换；
//   - 掩码不可逆、不带实体类型、不带原文长度。
package piimask

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Mask 是掩码串：短值整体替换用它，中间段也用它。
const Mask = "****"

// keep 是长值两端各保留的字符（rune）数。
const keep = 2

// MaskValue 按 rune 掩码单个原文片段。
//
// 规则：
//   - 按 rune（字符）切分，不按字节——按字节会把中文姓名、含非 ASCII 的邮箱切成
//     半个字符，产出非法 UTF-8（JSON 序列化、ES/CLS 索引都会出问题）；
//   - rune 数 ≤ 2*keep（4）时整体替换为 Mask：否则「前 2 + 后 2」等于原文，
//     3 字姓名、4 位验证码会直接泄露；
//   - 否则保留前 keep 与后 keep 个 rune，中间固定 keep*2 个星号（固定个数，不泄漏长度）。
//
// 例：zhangsan@example.com → zh****om；张三 → ****；13800138000 → 13****00。
func MaskValue(s string) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= keep*2 {
		return Mask
	}
	var b strings.Builder
	b.Grow(len(s) + len(Mask))
	b.WriteString(string(runes[:keep]))
	b.WriteString(Mask)
	b.WriteString(string(runes[len(runes)-keep:]))
	return b.String()
}

// Recorder 收集一次请求里出现过的 PII 原文，供边缘中间件组装日志前替换。
//
// 并发安全：护栏的 mask 串行链与非 mask 并发批次共享同一个 ctx，Record 可能被
// 多个 goroutine 同时调用。
type Recorder struct {
	mu sync.Mutex
	// seen 去重，避免同一原文重复进 Replacer。
	seen map[string]struct{}
	// replacer 惰性构建：首次 Apply 时按原文长度降序生成，保证短原文不会遮住长原文
	// （strings.Replacer 在同一位置按参数顺序取首个匹配）。
	replacer *strings.Replacer
	// dirty 标记 seen 变更后 replacer 需要重建。
	dirty bool
}

// NewRecorder 创建一个空的 Recorder。
func NewRecorder() *Recorder {
	return &Recorder{seen: make(map[string]struct{})}
}

// Record 记录一个原文片段。空串直接忽略：strings.Replacer 的空 old 会在每个位置插入。
func (r *Recorder) Record(original string) {
	if r == nil || original == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = make(map[string]struct{})
	}
	if _, dup := r.seen[original]; dup {
		return
	}
	r.seen[original] = struct{}{}
	r.dirty = true
}

// Apply 把已记录的原文（含常见 JSON 转义形态）全部替换为掩码；无记录时原样返回。
//
// 一般幂等：掩码串不含任何已记录的原文；但若原文本身由星号等构成，二次 Apply 仍可能继续变化。
func (r *Recorder) Apply(s string) string {
	if r == nil || s == "" {
		return s
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seen) == 0 {
		return s
	}
	if r.dirty || r.replacer == nil {
		originals := make([]string, 0, len(r.seen))
		for o := range r.seen {
			originals = append(originals, o)
		}
		// 长的优先：Replacer 在同一位置按参数顺序取首个匹配，不排序会让短原文
		// 抢先匹配，把长原文切成两段各自掩码。
		sort.Slice(originals, func(i, j int) bool {
			if len(originals[i]) != len(originals[j]) {
				return len(originals[i]) > len(originals[j])
			}
			return originals[i] < originals[j]
		})
		// 日志/回调里记录的是原始 JSON 字节：原文可能以转义形态出现（Go 默认
		// json.Marshal 把 < > & 转成 \u003c，Python ensure_ascii 把非 ASCII 转成
		// \uXXXX，引号/反斜杠/换行也会被转义）。每种常见形态都登记，
		// 替换文本同样按对应形态转义，避免把 JSON 打断。
		type pair struct{ from, to string }
		seenPair := make(map[string]struct{}, len(originals)*4)
		var all []pair
		add := func(from, to string) {
			if from == "" {
				return
			}
			if _, dup := seenPair[from]; dup {
				return
			}
			seenPair[from] = struct{}{}
			all = append(all, pair{from: from, to: to})
		}
		for _, o := range originals {
			masked := MaskValue(o)
			add(o, masked)
			add(jsonEscapeNoHTML(o), jsonEscapeNoHTML(masked))
			add(asciiEscape(o), asciiEscape(masked))
			add(jsonEscapeHTML(o), jsonEscapeHTML(masked))
		}
		// 长的优先：Replacer 在同一位置按参数顺序取首个匹配，不排序会让短原文
		// 抢先匹配，把长原文切成两段各自掩码。
		sort.Slice(all, func(i, j int) bool {
			if len(all[i].from) != len(all[j].from) {
				return len(all[i].from) > len(all[j].from)
			}
			return all[i].from < all[j].from
		})
		pairs := make([]string, 0, len(all)*2)
		for _, pr := range all {
			pairs = append(pairs, pr.from, pr.to)
		}
		r.replacer = strings.NewReplacer(pairs...)
		r.dirty = false
	}
	return r.replacer.Replace(s)
}

// jsonEscapeNoHTML 把 s 转义成 JSON 字符串内容，不转义 < > &。
func jsonEscapeNoHTML(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return s
	}
	b := buf.Bytes()
	if len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-2])
}

// jsonEscapeHTML 是 Go 默认 json.Marshal 的转义形态（< > & 转成 \u003c 等）。
func jsonEscapeHTML(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

// asciiEscape 复刻 Python json.dumps(ensure_ascii=True) 的形态：
// 非 ASCII 字符转成 \uXXXX（含代理对），不转义 < > &。
func asciiEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		default:
			if r < 0x20 || r > 0x7e {
				if r <= 0xffff {
					fmt.Fprintf(&b, "\\u%04x", r)
				} else {
					rr := r - 0x10000
					hi := 0xd800 + (rr >> 10)
					lo := 0xdc00 + (rr & 0x3ff)
					fmt.Fprintf(&b, "\\u%04x\\u%04x", hi, lo)
				}
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Len 返回已记录的原文片段数（测试与诊断用）。
func (r *Recorder) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

type recorderKey struct{}

// WithRecorder 把 Recorder 挂到 ctx 上。ctx 里已有 Recorder 时直接复用，
// 让 callback（外层）与 requestlog（内层）共享同一份记录。
func WithRecorder(ctx context.Context, r *Recorder) context.Context {
	if existing := RecorderFrom(ctx); existing != nil {
		return ctx
	}
	if r == nil {
		r = NewRecorder()
	}
	return context.WithValue(ctx, recorderKey{}, r)
}

// RecorderFrom 返回 ctx 里的 Recorder；未启用时返回 nil（调用方据此保持原行为）。
func RecorderFrom(ctx context.Context) *Recorder {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	return r
}
