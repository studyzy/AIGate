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

package piimask_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"aigate/internal/piimask"
)

func TestMaskValue(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"空串", "", ""},
		{"单字符整体掩码", "a", piimask.Mask},
		{"四字符整体掩码", "abcd", piimask.Mask},
		{"三字中文名整体掩码", "张三丰", piimask.Mask},
		{"五字符边界", "abcde", "ab****de"},
		{"六字符边界", "abcdef", "ab****ef"},
		{"邮箱", "zhangsan@example.com", "zh****om"},
		{"手机号", "13800138000", "13****00"},
		{"中文长值按 rune 切", "北京市朝阳区某某街道", "北京****街道"},
		{"emoji 不被切碎", "😀😀😀😀😀", "😀😀****😀😀"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := piimask.MaskValue(tc.in)
			if got != tc.want {
				t.Fatalf("MaskValue(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("MaskValue(%q) 产出非法 UTF-8: %q", tc.in, got)
			}
		})
	}
}

// TestMaskValueDoesNotLeakLength 固定星号个数：掩码长度不随原文长度变化。
//
// 长值（>4 rune）一律是 keep + 4 星 + keep 个 rune，短值一律是 4 个星号，
// 因此只看掩码无法反推原文长度（只能区分「短/长」两档）。
func TestMaskValueDoesNotLeakLength(t *testing.T) {
	for _, in := range []string{"abcde", "abcdef", strings.Repeat("a", 500), "北京市朝阳区某某街道"} {
		got := piimask.MaskValue(in)
		if n := strings.Count(got, "*"); n != len(piimask.Mask) {
			t.Fatalf("MaskValue(%d rune) 星号数 = %d, want %d", len([]rune(in)), n, len(piimask.Mask))
		}
		if n := len([]rune(got)); n != 8 {
			t.Fatalf("MaskValue(%d rune) 掩码长度 = %d rune, want 8", len([]rune(in)), n)
		}
	}
}

// TestMaskValueNeverEqualsInput 掩码结果不得等于原文（≤4 字符由整体掩码保证）。
func TestMaskValueNeverEqualsInput(t *testing.T) {
	for _, in := range []string{"a", "ab", "abc", "abcd", "abcde", "张三", "张三丰", "😀😀😀😀"} {
		if got := piimask.MaskValue(in); got == in {
			t.Fatalf("MaskValue(%q) 泄露原文", in)
		}
	}
}

func TestRecorderApply(t *testing.T) {
	r := piimask.NewRecorder()
	if got := r.Apply("无命中"); got != "无命中" {
		t.Fatalf("空 Recorder 应原样返回, got %q", got)
	}
	r.Record("zhangsan@example.com")
	got := r.Apply("联系 zhangsan@example.com 或 zhangsan@example.com")
	want := "联系 zh****om 或 zh****om"
	if got != want {
		t.Fatalf("Apply = %q, want %q", got, want)
	}
	if strings.Contains(got, "zhangsan@example.com") {
		t.Fatal("Apply 之后仍含原文")
	}
}

// TestRecorderLongestFirst 短原文不得遮住长原文。
func TestRecorderLongestFirst(t *testing.T) {
	r := piimask.NewRecorder()
	// 故意先记短的：Replacer 按参数顺序匹配，实现必须按长度降序构建。
	r.Record("13800138000")
	r.Record("138001380001")
	got := r.Apply("号码 138001380001")
	if strings.Contains(got, "138001380001") {
		t.Fatalf("长原文未被完整掩码: %q", got)
	}
	if !strings.Contains(got, "13****01") {
		t.Fatalf("长原文掩码形态不对: %q", got)
	}
}

func TestRecorderIgnoresEmptyAndDedupe(t *testing.T) {
	r := piimask.NewRecorder()
	r.Record("")
	r.Record("abcde")
	r.Record("abcde")
	if r.Len() != 1 {
		t.Fatalf("Len = %d, want 1", r.Len())
	}
	if got := r.Apply("abcde"); got != "ab****de" {
		t.Fatalf("Apply = %q", got)
	}
}

// TestRecorderApplyIdempotent 重复 Apply 不应二次掩码。
func TestRecorderApplyIdempotent(t *testing.T) {
	r := piimask.NewRecorder()
	r.Record("zhangsan@example.com")
	once := r.Apply("zhangsan@example.com")
	twice := r.Apply(once)
	if once != twice {
		t.Fatalf("Apply 不幂等: %q vs %q", once, twice)
	}
}

func TestRecorderConcurrent(t *testing.T) {
	r := piimask.NewRecorder()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r.Record(strings.Repeat("x", i%8+5))
			_ = r.Apply("x")
		}(i)
	}
	wg.Wait()
	if r.Len() == 0 {
		t.Fatal("并发 Record 后 Len 为 0")
	}
}

func TestNilRecorderIsNoop(t *testing.T) {
	var r *piimask.Recorder
	r.Record("abcde")
	if got := r.Apply("abcde"); got != "abcde" {
		t.Fatalf("nil Recorder 应原样返回, got %q", got)
	}
	if r.Len() != 0 {
		t.Fatal("nil Recorder Len 应为 0")
	}
}

func TestWithRecorderReusesExisting(t *testing.T) {
	outer := piimask.NewRecorder()
	ctx := piimask.WithRecorder(context.Background(), outer)
	if piimask.RecorderFrom(ctx) != outer {
		t.Fatal("RecorderFrom 未返回外层 Recorder")
	}
	inner := piimask.NewRecorder()
	ctx2 := piimask.WithRecorder(ctx, inner)
	if piimask.RecorderFrom(ctx2) != outer {
		t.Fatal("已有 Recorder 时应复用而不是新建")
	}
}

func TestRecorderFromMissing(t *testing.T) {
	if piimask.RecorderFrom(context.Background()) != nil {
		t.Fatal("未启用时应返回 nil")
	}
	//nolint:staticcheck // 显式覆盖 nil ctx 的防御分支。
	if piimask.RecorderFrom(nil) != nil {
		t.Fatal("nil ctx 应返回 nil")
	}
}

func TestRecorderMasksJSONEscapedForms(t *testing.T) {
	// Python ensure_ascii 形态：中文写成 \uXXXX。
	r := piimask.NewRecorder()
	r.Record("北京市朝阳区")
	body := "{\"a\":\"\\u5317\\u4eac\\u5e02\\u671d\\u9633\\u533a\"}"
	got := r.Apply(body)
	// 掩码保留前 2 与后 2 个字符，所以 \u5317\u4eac 与 \u9633\u533a 会保留；
	// 被掩掉的中间段（市朝 = \u5e02\u671d）不得再出现。
	if strings.Contains(got, "\\u5e02\\u671d") || strings.Contains(got, "北京市朝阳区") {
		t.Fatalf("ensure_ascii 形态未被掩码: %q", got)
	}
	if !strings.Contains(got, "****") {
		t.Fatalf("掩码结果缺少星号: %q", got)
	}

	// Go 默认 json.Marshal 形态：& 写成 \u0026。
	r2 := piimask.NewRecorder()
	r2.Record("a&b@x.com")
	body2 := "{\"a\":\"a\\u0026b@x.com\"}"
	got2 := r2.Apply(body2)
	if strings.Contains(got2, "a\\u0026b@x.com") || strings.Contains(got2, "a&b@x.com") {
		t.Fatalf("HTML 转义形态未被掩码: %q", got2)
	}
	if !strings.Contains(got2, "****") {
		t.Fatalf("掩码结果缺少星号: %q", got2)
	}

	// 引号/反斜杠转义形态。
	r3 := piimask.NewRecorder()
	r3.Record("a\"b\"c")
	got3 := r3.Apply("{\"a\":\"a\\\"b\\\"c\"}")
	if strings.Contains(got3, "a\\\"b\\\"c") {
		t.Fatalf("引号转义形态未被掩码: %q", got3)
	}
}
