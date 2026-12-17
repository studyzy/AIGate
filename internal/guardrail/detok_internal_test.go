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
	"testing"
)

const (
	detokTok1 = "[[AIGATE_PII:EMAIL_ADDRESS:3f9a1c2b4d5e6f70]]"
	detokTok2 = "[[AIGATE_PII:PHONE:0011223344556677]]"
)

func testDetok() *Detokenizer {
	return NewDetokenizer(map[string]string{
		detokTok1: "zhangsan@example.com",
		detokTok2: "13800138000",
	})
}

func TestDetokReplace(t *testing.T) {
	d := testDetok()
	out, changed := d.ReplaceFinal("联系 " + detokTok1 + " 或 " + detokTok2)
	if !changed {
		t.Fatal("应发生替换")
	}
	want := "联系 zhangsan@example.com 或 13800138000"
	if out != want {
		t.Fatalf("ReplaceFinal = %q, want %q", out, want)
	}
}

func TestDetokUnknownTokenKept(t *testing.T) {
	d := testDetok()
	unknown := "[[AIGATE_PII:EMAIL_ADDRESS:0000000000000000]]"
	out, changed := d.ReplaceFinal("x " + unknown + " y")
	if changed || out != "x "+unknown+" y" {
		t.Fatalf("未知令牌应原样保留，got %q changed=%v", out, changed)
	}
}

func TestDetokOriginalContainingTokenNotRescanned(t *testing.T) {
	d := NewDetokenizer(map[string]string{
		detokTok1: "a[[" + detokTok2 + "]]b",
		detokTok2: "should-not-appear",
	})
	out, _ := d.ReplaceFinal(detokTok1)
	if out != "a[["+detokTok2+"]]b" {
		t.Fatalf("替换结果被二次扫描: %q", out)
	}
}

func TestDetokDegraded(t *testing.T) {
	d := NewDegradedDetokenizer()
	out, changed := d.ReplaceFinal("x " + detokTok1 + " y [[AIGATE_PII:bad:zz]] z")
	if !changed {
		t.Fatal("降级还原器应发生替换")
	}
	want := "x [EMAIL_ADDRESS_REDACTED] y [[AIGATE_PII:bad:zz]] z"
	if out != want {
		t.Fatalf("降级结果 = %q, want %q", out, want)
	}
}

func TestDetokJSONBytesEscapesReplacement(t *testing.T) {
	d := NewDetokenizer(map[string]string{detokTok1: "a\"b\\c\nd"})
	body := []byte("{\"text\":\"hi " + detokTok1 + "\"}")
	out, changed := d.ReplaceJSONBytes(body)
	if !changed {
		t.Fatal("应发生替换")
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("替换后不是合法 JSON: %v, body=%s", err, out)
	}
	if parsed["text"] != "hi a\"b\\c\nd" {
		t.Fatalf("转义不正确: %q", parsed["text"])
	}
}

func TestDetokPrefixSplit(t *testing.T) {
	d := testDetok()
	part1 := "abc[[AIGATE_PII:EMAIL_ADD"
	out1, tail1, _ := d.Replace(part1)
	if tail1 == "" || out1 != "abc" {
		t.Fatalf("前半段应保留 tail: out=%q tail=%q", out1, tail1)
	}
	out2, changed := d.ReplaceFinal(tail1 + "RESS:3f9a1c2b4d5e6f70]]def")
	if !changed {
		t.Fatal("拼接后应发生替换")
	}
	if out2 != "zhangsan@example.com"+"def" {
		t.Fatalf("拼接还原失败: %q", out2)
	}
}

func TestDetokTruncatedTokenFallback(t *testing.T) {
	d := testDetok()
	truncated := detokTok1[:len(detokTok1)-8]
	out, changed := d.ReplaceFinal("见 " + truncated)
	if !changed || out != "见 zhangsan@example.com" {
		t.Fatalf("截断兜底失败: %q changed=%v", out, changed)
	}
}

func TestDetokUnknownPrefixNotReplaced(t *testing.T) {
	d := testDetok()
	out, changed := d.ReplaceFinal("见 [[AIGATE_PII:")
	if changed || out != "见 [[AIGATE_PII:" {
		t.Fatalf("过短前缀不应触发截断兜底: %q changed=%v", out, changed)
	}
}

func TestDetokNilSafe(t *testing.T) {
	var d *Detokenizer
	if out, changed := d.ReplaceFinal("x"); changed || out != "x" {
		t.Fatalf("nil Detokenizer 应原样返回")
	}
	if out, _ := d.ReplaceJSONBytes([]byte("{}")); string(out) != "{}" {
		t.Fatal("nil ReplaceJSONBytes 应原样返回")
	}
}

func TestDetokTruncatedAmbiguousNotRestored(t *testing.T) {
	other := "[[AIGATE_PII:EMAIL_ADDRESS:aaaaaaaaaaaaaaaa]]"
	d := NewDetokenizer(map[string]string{
		detokTok1: "zhangsan@example.com",
		other:     "lisi@example.com",
	})
	// 截断在类型名之后：两个 EMAIL 令牌共享此前缀，不得猜。
	tail := detokTok1[:len("[[AIGATE_PII:EMAIL_ADDRESS:")]
	out, changed := d.ReplaceFinal("见 " + tail)
	if changed {
		t.Fatalf("歧义截断不应还原: %q", out)
	}
	if out != "见 "+tail {
		t.Fatalf("应原样保留: %q", out)
	}
}

func TestDetokTruncatedUniqueWithID(t *testing.T) {
	other := "[[AIGATE_PII:EMAIL_ADDRESS:aaaaaaaaaaaaaaaa]]"
	d := NewDetokenizer(map[string]string{
		detokTok1: "zhangsan@example.com",
		other:     "lisi@example.com",
	})
	tail := detokTok1[:len(detokTok1)-6] // ID 段已有足够字符，唯一匹配
	out, changed := d.ReplaceFinal("见 " + tail)
	if !changed || out != "见 zhangsan@example.com" {
		t.Fatalf("唯一截断应还原: %q changed=%v", out, changed)
	}
}

func TestDetokJSONWalkTruncated(t *testing.T) {
	d := testDetok()
	// JSON 合法、但字符串值里的令牌被 max_tokens 截断（body 末尾是引号与右括号）。
	trunc := detokTok1[:len(detokTok1)-6]
	body := []byte("{\"text\":\"hi " + trunc + "\"}")
	out, changed := d.ReplaceJSONBytes(body)
	if !changed {
		t.Fatal("非流式 JSON 截断兜底未生效")
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("不是合法 JSON: %v %s", err, out)
	}
	if parsed["text"] != "hi zhangsan@example.com" {
		t.Fatalf("截断兜底结果 = %q", parsed["text"])
	}
}
