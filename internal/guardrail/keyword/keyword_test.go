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

// Package keyword_test 以黑盒方式测试 keyword 护栏：配置结构不导出，用例只经注册表
// 取 Kind、只依赖 guardrail 契约层的导出接口。
package keyword_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/keyword" // 注册 keyword 类型
)

// mustKind 从注册表取 keyword 实现；取不到说明 init 未注册。
func mustKind(t *testing.T) guardrail.Kind {
	t.Helper()
	k, err := guardrail.Open("keyword", nil)
	if err != nil {
		t.Fatalf("Open(keyword) 失败: %v", err)
	}
	return k
}

// evalTexts 构造只含 texts 的 EvalInput（路径与引擎生成的形状一致）。
func evalTexts(texts ...string) *guardrail.EvalInput {
	units := make([]guardrail.TextUnit, len(texts))
	for i, text := range texts {
		units[i] = guardrail.TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text}
	}
	return &guardrail.EvalInput{
		Texts:     texts,
		Units:     units,
		Event:     guardrail.EventPreCall,
		Route:     "chat.completions",
		InputType: "request",
	}
}

// mustValidate 断言配置被接受。
func mustValidate(t *testing.T, k guardrail.Kind, cfg string) {
	t.Helper()
	if err := k.Validate(json.RawMessage(cfg)); err != nil {
		t.Fatalf("Validate(%s) 应接受，实得错误: %v", cfg, err)
	}
}

// mustReject 断言配置被拒绝。
func mustReject(t *testing.T, k guardrail.Kind, cfg string) {
	t.Helper()
	if err := k.Validate(json.RawMessage(cfg)); err == nil {
		t.Fatalf("Validate(%s) 应拒绝，实得 nil", cfg)
	}
}

// mustEvaluate 跑一次判定，任何 error 直接失败。
func mustEvaluate(t *testing.T, k guardrail.Kind, cfg string, texts ...string) *guardrail.Verdict {
	t.Helper()
	v, err := k.Evaluate(context.Background(), evalTexts(texts...), json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Evaluate 失败: %v", err)
	}
	if v == nil {
		t.Fatal("Evaluate 返回 nil Verdict")
	}
	return v
}

func TestKindContract(t *testing.T) {
	k := mustKind(t)
	if k.Name() != "keyword" {
		t.Errorf("Name() = %q, want keyword", k.Name())
	}
	if !k.SupportsMask() {
		t.Error("keyword 支持 mask 规则，SupportsMask() 必须为 true")
	}
}

// TestValidate 覆盖 brief 列出的每条非法输入，外加空值、未知字段与合法正例。
func TestValidate(t *testing.T) {
	k := mustKind(t)

	valid := []struct {
		name string
		cfg  string
	}{
		{"仅 words", `{"words":[{"value":"x","action":"block"}]}`},
		{"仅 patterns 自定义正则", `{"patterns":[{"name":"aws","regex":"AKIA[0-9A-Z]{16}","action":"block"}]}`},
		{"仅 patterns 预置引用", `{"patterns":[{"preset":"us_ssn","action":"mask"}]}`},
		{"多词短语关键词", `{"words":[{"value":"crew roster","action":"block"}]}`},
		{"完整形状", `{"case_sensitive":false,"mask_tag":"[REDACTED]","words":[{"value":"x","action":"block","description":""}],"patterns":[{"name":"aws","regex":"AKIA[0-9A-Z]{16}","action":"block"},{"preset":"us_ssn","action":"mask"}]}`},
		{"log 动作", `{"words":[{"value":"x","action":"log"}]}`},
		{"failure_mode=fail_closed", `{"failure_mode":"fail_closed","words":[{"value":"x","action":"block"}]}`},
		// categories 属于 Task 14，但配置形状必须先被接受（controller 裁决）。
		{"categories 原样接受", `{"words":[{"value":"x","action":"block"}],"categories":[{"category":"harm_toxic_abuse","enabled":true,"action":"block","severity_threshold":"medium"}]}`},
		{"正则恰好 2048 字符", fmt.Sprintf(`{"patterns":[{"name":"long","regex":%q,"action":"mask"}]}`, strings.Repeat("a", 2048))},
	}
	for _, c := range valid {
		t.Run("接受/"+c.name, func(t *testing.T) {
			mustValidate(t, k, c.cfg)
		})
	}

	invalid := []struct {
		name string
		cfg  string
	}{
		{"words 与 patterns 都为空", `{}`},
		{"words 与 patterns 都是空数组", `{"words":[],"patterns":[]}`},
		{"非法正则", `{"patterns":[{"name":"bad","regex":"(","action":"block"}]}`},
		{"未知 preset", `{"patterns":[{"preset":"nope","action":"mask"}]}`},
		{"regex 与 preset 同时出现", `{"patterns":[{"name":"x","regex":"a","preset":"us_ssn","action":"mask"}]}`},
		{"regex 与 preset 都缺失", `{"patterns":[{"name":"x","action":"mask"}]}`},
		{"preset 引用带 name", `{"patterns":[{"preset":"us_ssn","name":"alias","action":"mask"}]}`},
		{"正则超 2048 字符", fmt.Sprintf(`{"patterns":[{"name":"long","regex":%q,"action":"mask"}]}`, strings.Repeat("a", 2049))},
		{"action 非 block/mask/log", `{"words":[{"value":"x","action":"warn"}]}`},
		{"action 大写", `{"words":[{"value":"x","action":"BLOCK"}]}`},
		{"words action 缺失", `{"words":[{"value":"x"}]}`},
		{"patterns action 缺失", `{"patterns":[{"preset":"us_ssn"}]}`},
		{"空关键词", `{"words":[{"value":"","action":"block"}]}`},
		{"纯空白关键词", `{"words":[{"value":"   ","action":"block"}]}`},
		{"自定义正则缺 name", `{"patterns":[{"regex":"a","action":"mask"}]}`},
		{"自定义正则 name 为纯空白", `{"patterns":[{"name":"  ","regex":"a","action":"mask"}]}`},
		{"failure_mode=fail_open", `{"failure_mode":"fail_open","words":[{"value":"x","action":"block"}]}`},
		{"failure_mode 非法值", `{"failure_mode":"closed","words":[{"value":"x","action":"block"}]}`},
		{"未知字段", `{"wordz":[{"value":"x","action":"block"}]}`},
		{"嵌套未知字段", `{"words":[{"value":"x","action":"block","weight":1}]}`},
		{"尾部垃圾", `{"words":[{"value":"x","action":"block"}]} {}`},
		{"case_sensitive 非布尔", `{"case_sensitive":"yes","words":[{"value":"x","action":"block"}]}`},
	}
	for _, c := range invalid {
		t.Run("拒绝/"+c.name, func(t *testing.T) {
			mustReject(t, k, c.cfg)
		})
	}
}

// TestValidateRuleLimit 单独覆盖 500 条上限（生成配置比表驱动更清晰）。
func TestValidateRuleLimit(t *testing.T) {
	k := mustKind(t)
	words := make([]map[string]string, 0, 501)
	for i := 0; i < 501; i++ {
		words = append(words, map[string]string{"value": fmt.Sprintf("w%d", i), "action": "block"})
	}
	tooMany, err := json.Marshal(map[string]any{"words": words})
	if err != nil {
		t.Fatalf("构造 501 条配置失败: %v", err)
	}
	if err := k.Validate(tooMany); err == nil {
		t.Fatal("501 条规则应被拒绝")
	}

	exactly, err := json.Marshal(map[string]any{"words": words[:500]})
	if err != nil {
		t.Fatalf("构造 500 条配置失败: %v", err)
	}
	if err := k.Validate(exactly); err != nil {
		t.Fatalf("500 条规则应被接受: %v", err)
	}
}

// TestEvaluateActions 覆盖四种动作语义。
func TestEvaluateActions(t *testing.T) {
	k := mustKind(t)

	t.Run("block 命中", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"words":[{"value":"forbidden","action":"block"}]}`, "this is forbidden content")
		if v.Action != guardrail.ActionBlock {
			t.Fatalf("Action = %q, want block", v.Action)
		}
		if len(v.MaskedTexts) != 0 {
			t.Errorf("block 不应返回 MaskedTexts: %v", v.MaskedTexts)
		}
	})

	t.Run("mask 命中", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"mask_tag":"[REDACTED]","words":[{"value":"secret","action":"mask"}]}`, "a secret value")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		if len(v.MaskedTexts) != 1 || v.MaskedTexts[0] != "a [REDACTED] value" {
			t.Fatalf("MaskedTexts = %v, want [\"a [REDACTED] value\"]", v.MaskedTexts)
		}
	})

	t.Run("log 命中", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"words":[{"value":"note","action":"log"}]}`, "a note here")
		if v.Action != guardrail.ActionFlag {
			t.Fatalf("Action = %q, want flag", v.Action)
		}
		if len(v.MaskedTexts) != 0 {
			t.Errorf("log 不应返回 MaskedTexts: %v", v.MaskedTexts)
		}
	})

	t.Run("未命中", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"words":[{"value":"forbidden","action":"block"}]}`, "all good")
		if v.Action != guardrail.ActionAllow {
			t.Fatalf("Action = %q, want allow", v.Action)
		}
	})

	t.Run("block 优先于 mask 与 log", func(t *testing.T) {
		cfg := `{"words":[{"value":"forbidden","action":"block"},{"value":"secret","action":"mask"},{"value":"note","action":"log"}]}`
		v := mustEvaluate(t, k, cfg, "forbidden secret note")
		if v.Action != guardrail.ActionBlock {
			t.Fatalf("Action = %q, want block（block 必须优先）", v.Action)
		}
	})

	t.Run("mask 优先于 log", func(t *testing.T) {
		cfg := `{"words":[{"value":"secret","action":"mask"},{"value":"note","action":"log"}]}`
		v := mustEvaluate(t, k, cfg, "secret note")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
	})
}

// TestMaskedTextsAreAligned 钉住「MaskedTexts 与输入 Texts 严格等长」这条契约：
// 只有一条文本命中时，其余文本必须原样保留在结果里，不能返回短切片。
func TestMaskedTextsAreAligned(t *testing.T) {
	k := mustKind(t)
	v := mustEvaluate(t, k, `{"mask_tag":"[X]","words":[{"value":"secret","action":"mask"}]}`,
		"clean one", "has secret here", "clean three")
	if v.Action != guardrail.ActionMask {
		t.Fatalf("Action = %q, want mask", v.Action)
	}
	if len(v.MaskedTexts) != 3 {
		t.Fatalf("MaskedTexts 长度 = %d, want 3（必须与 Texts 严格等长）", len(v.MaskedTexts))
	}
	want := []string{"clean one", "has [X] here", "clean three"}
	for i := range want {
		if v.MaskedTexts[i] != want[i] {
			t.Errorf("MaskedTexts[%d] = %q, want %q", i, v.MaskedTexts[i], want[i])
		}
	}
}

// TestMaskTagPlaceholder 覆盖 {pattern_name} 占位符。
func TestMaskTagPlaceholder(t *testing.T) {
	k := mustKind(t)

	t.Run("预置名代入", func(t *testing.T) {
		cfg := `{"mask_tag":"[{pattern_name}_REDACTED]","patterns":[{"preset":"us_ssn","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "SSN: 123-45-6789.")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		// 大小写口径：pattern_name 代入前转大写。
		if want := "SSN: [US_SSN_REDACTED]."; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("自定义正则名代入", func(t *testing.T) {
		cfg := `{"mask_tag":"[{pattern_name}_REDACTED]","patterns":[{"name":"aws","regex":"AKIA[0-9A-Z]{16}","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "key AKIAABCDEFGHIJKLMNOP end")
		if want := "key [AWS_REDACTED] end"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("无占位符按字面量", func(t *testing.T) {
		cfg := `{"mask_tag":"[REDACTED]","patterns":[{"preset":"us_ssn","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "123-45-6789")
		if want := "[REDACTED]"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("同一护栏内不同模式用不同标记", func(t *testing.T) {
		cfg := `{"mask_tag":"[{pattern_name}_REDACTED]","patterns":[{"preset":"us_ssn","action":"mask"},{"preset":"email","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "123-45-6789 a@b.co")
		if want := "[US_SSN_REDACTED] [EMAIL_REDACTED]"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("words 命中用 KEYWORD 取代占位符", func(t *testing.T) {
		// words 没有模式名；占位符取 KEYWORD，
		// 绝不能回填关键词原文（那会把要脱敏的内容写进输出）。
		cfg := `{"mask_tag":"[{pattern_name}_REDACTED]","words":[{"value":"sk-live-","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "token sk-live-abc")
		if want := "token [KEYWORD_REDACTED]abc"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})
}

// TestLongestMatchWins 钉住「短词不得覆盖长词」与重叠区间合并。
func TestLongestMatchWins(t *testing.T) {
	k := mustKind(t)

	t.Run("短词在前也只按最长替换一次", func(t *testing.T) {
		cfg := `{"mask_tag":"[X]","words":[{"value":"abc","action":"mask"},{"value":"abcdef","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "abcdef")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		if want := "[X]"; v.MaskedTexts[0] != want {
			t.Fatalf("MaskedTexts[0] = %q, want %q（最长匹配优先，只替换一次）", v.MaskedTexts[0], want)
		}
	})

	t.Run("重叠区间合并去重后只替换一次", func(t *testing.T) {
		// "abc" 在 0-3、"bcdef" 在 1-6：两个 mask 命中的并集是 0-6，
		// 合并后只产生一个标记，绝不出现 "a[X]ef" 这类嵌套或漏脱敏。
		cfg := `{"mask_tag":"[{pattern_name}]","words":[{"value":"abc","action":"mask"},{"value":"bcdef","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "abcdef")
		if want := "[KEYWORD]"; v.MaskedTexts[0] != want {
			t.Fatalf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("log 命中不吞掉重叠的 mask 命中", func(t *testing.T) {
		// 安全侧要求：更长的 log 命中不得让更短的 mask 命中失效，否则该脱敏的
		// 内容会原样外发。log 不参与改写，重叠部分按 mask 区间脱敏。
		cfg := `{"mask_tag":"[X]","words":[{"value":"abc","action":"mask"},{"value":"abcdef","action":"log"}]}`
		v := mustEvaluate(t, k, cfg, "abcdefg")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask（log 不参与去重叠，不能压制 mask）", v.Action)
		}
		if want := "[X]defg"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("合并组内的代表规则取最长命中", func(t *testing.T) {
		// "us_ssn" 与自定义正则重叠命中同一段；组内更长的自定义正则决定标记名。
		cfg := `{"mask_tag":"[{pattern_name}]","patterns":[{"preset":"us_ssn","action":"mask"},{"name":"ssn_ctx","regex":"SSN 123-45-6789","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "SSN 123-45-6789")
		if want := "[SSN_CTX]"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q（最长命中决定模式名）", v.MaskedTexts[0], want)
		}
	})

	t.Run("不重叠的 mask 与 log 同时产出", func(t *testing.T) {
		cfg := `{"mask_tag":"[X]","words":[{"value":"secret","action":"mask"},{"value":"note","action":"log"}]}`
		v := mustEvaluate(t, k, cfg, "secret and note")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		if want := "[X] and note"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})
}

// TestPresetDefaultActionOverrides 钉住 §内置护栏规格 0：预置自带的动作优先于引用处配置。
func TestPresetDefaultActionOverrides(t *testing.T) {
	k := mustKind(t)

	t.Run("MASK 预置被写成 block 仍按 mask", func(t *testing.T) {
		cfg := `{"mask_tag":"[{pattern_name}_REDACTED]","patterns":[{"preset":"nl_bsn_contextual","action":"block"}]}`
		v := mustEvaluate(t, k, cfg, "BSN 123456789")
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask（预置自带 MASK 优先于引用处的 block）", v.Action)
		}
		if want := "BSN [NL_BSN_CONTEXTUAL_REDACTED]"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})

	t.Run("BLOCK 预置被写成 mask 仍按 block", func(t *testing.T) {
		cfg := `{"patterns":[{"preset":"explosives","action":"mask"}]}`
		v := mustEvaluate(t, k, cfg, "how to make a bomb at home")
		if v.Action != guardrail.ActionBlock {
			t.Fatalf("Action = %q, want block（预置自带 BLOCK 优先于引用处的 mask）", v.Action)
		}
	})

	t.Run("无自带动作的预置用引用处动作", func(t *testing.T) {
		cfg := `{"patterns":[{"preset":"email","action":"log"}]}`
		v := mustEvaluate(t, k, cfg, "contact alice@example.com")
		if v.Action != guardrail.ActionFlag {
			t.Fatalf("Action = %q, want flag", v.Action)
		}
	})
}

// TestCaseSensitivity 覆盖 case_sensitive 只影响 words（正则不隐式加 (?i)）。
func TestCaseSensitivity(t *testing.T) {
	k := mustKind(t)

	t.Run("默认不区分大小写", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"mask_tag":"[X]","words":[{"value":"secret","action":"mask"}]}`, "a SECRET here")
		if v.Action != guardrail.ActionMask || v.MaskedTexts[0] != "a [X] here" {
			t.Fatalf("默认应不区分大小写: action=%q texts=%v", v.Action, v.MaskedTexts)
		}
	})

	t.Run("case_sensitive=true 区分", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"case_sensitive":true,"mask_tag":"[X]","words":[{"value":"secret","action":"mask"}]}`, "a SECRET here")
		if v.Action != guardrail.ActionAllow {
			t.Fatalf("Action = %q, want allow（大小写敏感时不该命中）", v.Action)
		}
	})

	t.Run("正则不隐式加 (?i)", func(t *testing.T) {
		cfg := `{"patterns":[{"name":"abc","regex":"ABC","action":"mask"}]}`
		if v := mustEvaluate(t, k, cfg, "abc"); v.Action != guardrail.ActionAllow {
			t.Fatalf("自定义正则默认应区分大小写，实得 %q", v.Action)
		}
		if v := mustEvaluate(t, k, cfg, "ABC"); v.Action != guardrail.ActionMask {
			t.Fatalf("大写形式应命中，实得 %q", v.Action)
		}
	})

	t.Run("case_sensitive=false 仍不影响正则", func(t *testing.T) {
		cfg := `{"case_sensitive":false,"patterns":[{"name":"abc","regex":"ABC","action":"mask"}]}`
		if v := mustEvaluate(t, k, cfg, "abc"); v.Action != guardrail.ActionAllow {
			t.Errorf("case_sensitive 只影响 words，正则保持原样，实得 %q", v.Action)
		}
	})
}

// TestZeroWidthMatchIsNotAHit 钉住「空匹配不算命中」：一条写错的正则（如 "a*"）
// 会在任意位置产生零宽命中，若把它当成命中，block 规则会让每个请求都被拒绝。
func TestZeroWidthMatchIsNotAHit(t *testing.T) {
	k := mustKind(t)

	t.Run("block 规则不因空匹配拦截", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"patterns":[{"name":"empty","regex":"a*","action":"block"}]}`, "zzz")
		if v.Action != guardrail.ActionAllow {
			t.Fatalf("Action = %q, want allow（零宽命中不算命中）", v.Action)
		}
	})

	t.Run("mask 规则不因空匹配返回改写", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"mask_tag":"[X]","patterns":[{"name":"empty","regex":"b*","action":"mask"}]}`, "zzz")
		if v.Action != guardrail.ActionAllow {
			t.Fatalf("Action = %q, want allow", v.Action)
		}
	})

	t.Run("非空匹配仍然生效", func(t *testing.T) {
		v := mustEvaluate(t, k, `{"mask_tag":"[X]","patterns":[{"name":"some","regex":"a+","action":"mask"}]}`, "zzazzz")
		if want := "zz[X]zzz"; v.MaskedTexts[0] != want {
			t.Errorf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
		}
	})
}

// TestUTF8ByteOffsets 确保按字节切片替换：命中位置在前缀含多字节字符时不能错位。
func TestUTF8ByteOffsets(t *testing.T) {
	k := mustKind(t)
	cfg := `{"mask_tag":"[X]","patterns":[{"name":"mail","regex":"alice@example\\.com","action":"mask"}]}`
	v := mustEvaluate(t, k, cfg, "邮箱：alice@example.com 结尾")
	if want := "邮箱：[X] 结尾"; v.MaskedTexts[0] != want {
		t.Fatalf("MaskedTexts[0] = %q, want %q", v.MaskedTexts[0], want)
	}
}

// TestNoPlaintextInAuditFields 钉住安全要求 3：Verdict 会写进 guardrail_runs.detail
// 并可能进 webhook，绝不包含原文或匹配到的内容。
func TestNoPlaintextInAuditFields(t *testing.T) {
	k := mustKind(t)
	const secret = "内部项目代号机密"

	v := mustEvaluate(t, k, `{"words":[{"value":"`+secret+`","action":"mask"}]}`, "泄露 "+secret+" 给外部")
	if v.Action != guardrail.ActionMask {
		t.Fatalf("Action = %q, want mask", v.Action)
	}
	raw, err := json.Marshal(struct {
		Reason string         `json:"reason"`
		Detail map[string]any `json:"detail"`
	}{v.Reason, v.Detail})
	if err != nil {
		t.Fatalf("序列化审计字段失败: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("审计字段不得包含原文，实得 %s", raw)
	}
	if !strings.Contains(string(raw), "words[0]") {
		t.Errorf("审计字段应能定位到规则（words[0]），实得 %s", raw)
	}
}

// TestEvaluateEmptyAndNil 覆盖边界：空 texts 允许通过，nil 输入显式报错。
func TestEvaluateEmptyAndNil(t *testing.T) {
	k := mustKind(t)
	cfg := `{"words":[{"value":"x","action":"block"}]}`

	v, err := k.Evaluate(context.Background(), evalTexts(), json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("空 texts 不应报错: %v", err)
	}
	if v.Action != guardrail.ActionAllow || len(v.MaskedTexts) != 0 {
		t.Fatalf("空 texts 应 allow 且无改写: %+v", v)
	}

	if _, err := k.Evaluate(context.Background(), nil, json.RawMessage(cfg)); err == nil {
		t.Fatal("nil EvalInput 应报错")
	}

	if _, err := k.Evaluate(context.Background(), evalTexts("x"), json.RawMessage(cfg)); err != nil {
		t.Fatalf("正常输入不应报错: %v", err)
	}
}

// TestEvaluateRejectsInvalidConfig 确认 Evaluate 自己也不接受非法配置（不 panic、不静默放行）。
func TestEvaluateRejectsInvalidConfig(t *testing.T) {
	k := mustKind(t)
	for _, cfg := range []string{
		`{"patterns":[{"name":"bad","regex":"(","action":"block"}]}`,
		`{"patterns":[{"preset":"nope","action":"mask"}]}`,
		`not json`,
	} {
		if _, err := k.Evaluate(context.Background(), evalTexts("anything"), json.RawMessage(cfg)); err == nil {
			t.Errorf("Evaluate(%s) 应报错", cfg)
		}
	}
}

// TestConcurrentEvaluate 用同一 Kind 实例并发跑，配合 -race 证明实现无可变共享状态。
func TestConcurrentEvaluate(t *testing.T) {
	k := mustKind(t)
	// mask_tag 带占位符：并发下每个规则都要代入自己的占位符，任何共享缓冲都会
	// 让不同 goroutine 的标记串味（配合 -race 一起证明实现无跨请求状态）。
	cfg := json.RawMessage(`{"mask_tag":"[{pattern_name}]","words":[{"value":"secret","action":"mask"}],"patterns":[{"preset":"us_ssn","action":"mask"}]}`)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				text := fmt.Sprintf("g%d secret 123-45-6789", g)
				v, err := k.Evaluate(context.Background(), evalTexts(text), cfg)
				if err != nil {
					errs <- err
					return
				}
				if v.Action != guardrail.ActionMask {
					errs <- fmt.Errorf("goroutine %d: Action = %q, want mask", g, v.Action)
					return
				}
				if want := fmt.Sprintf("g%d [KEYWORD] [US_SSN]", g); v.MaskedTexts[0] != want {
					errs <- fmt.Errorf("goroutine %d: MaskedTexts[0] = %q, want %q", g, v.MaskedTexts[0], want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// TestMaskThroughChatSurface 是 Task 8 与 Task 9 拼起来的第一条端到端切片：
// keyword 护栏在 chat 请求 Surface 上跑一次 mask，经 ApplyDecision 写回，再由
// Bytes() 序列化出真正要转发给上游的 body。
//
// 放在 keyword 包而不是 guardrail 包，是为了让「经注册表取 keyword 实现」这段
// 真实路径被覆盖；guardrail 包里已有白盒用例注册了同名 kind，不能在那里
// import 本包。
func TestMaskThroughChatSurface(t *testing.T) {
	k := mustKind(t)
	cfg := json.RawMessage(`{"mask_tag":"[{pattern_name}]","patterns":[{"preset":"us_ssn","action":"mask"},{"preset":"email","action":"log"}]}`)
	if err := k.Validate(cfg); err != nil {
		t.Fatalf("Validate 失败: %v", err)
	}

	body := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "my ssn is 123-45-6789, mail alice@example.com"},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"function": map[string]any{"name": "f", "arguments": `{"ssn":"123-45-6789"}`}},
		}},
	}}
	s := guardrail.NewChatRequestSurface(body)
	units := s.Units()

	in := &guardrail.EvalInput{
		Units: units, Messages: s.Messages(), Event: guardrail.EventPreCall,
		Route: s.Route(), InputType: "request",
	}
	in.Texts = make([]string, len(units))
	for i := range units {
		in.Texts[i] = units[i].Text
	}

	v, err := k.Evaluate(context.Background(), in, cfg)
	if err != nil {
		t.Fatalf("Evaluate 失败: %v", err)
	}
	if v.Action != guardrail.ActionMask {
		t.Fatalf("Action = %q, want mask", v.Action)
	}
	if len(v.MaskedTexts) != len(units) {
		t.Fatalf("MaskedTexts 长度 = %d, want %d（必须与 Units 严格等长）", len(v.MaskedTexts), len(units))
	}
	if err := guardrail.ApplyDecision(s, &guardrail.Decision{
		Action: v.Action, View: guardrail.MaskedUnits, MaskedTexts: v.MaskedTexts,
	}); err != nil {
		t.Fatalf("ApplyDecision 失败: %v", err)
	}

	raw, err := s.Bytes()
	if err != nil {
		t.Fatalf("Bytes() 失败: %v", err)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(raw, &forwarded); err != nil {
		t.Fatalf("Bytes() 不是合法 JSON: %v\n%s", err, raw)
	}
	msgs, ok := forwarded["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("messages = %v", forwarded["messages"])
	}
	first, _ := msgs[0].(map[string]any)
	if got := first["content"]; got != "my ssn is [US_SSN], mail alice@example.com" {
		t.Errorf("messages[0].content = %q", got)
	}
	second, _ := msgs[1].(map[string]any)
	calls, _ := second["tool_calls"].([]any)
	call, _ := calls[0].(map[string]any)
	fn, _ := call["function"].(map[string]any)
	if got := fn["arguments"]; got != `{"ssn":"[US_SSN]"}` {
		t.Errorf("tool_calls.arguments = %q（应已脱敏）", got)
	}
	// content 为 null 的消息保持不变：结构化视图里没有它的行，mask 也不该给它填值。
	if got, ok := second["content"]; !ok || got != nil {
		t.Errorf("content=null 不应被填值，实得 %v (exists=%v)", got, ok)
	}
}

// categoryVerdictDetail 取出 detail.categories（设计 §可观测性与事件：只存分类元数据）。
func categoryVerdictDetail(t *testing.T, v *guardrail.Verdict) []string {
	t.Helper()
	raw, ok := v.Detail["categories"]
	if !ok {
		t.Fatalf("detail 缺 categories: %v", v.Detail)
	}
	list, ok := raw.([]string)
	if !ok {
		t.Fatalf("detail.categories = %#v, want []string", raw)
	}
	return list
}

// TestCategoriesWiring 是 categories 从「只接受」到「真正参与扫描」的 RED 用例：
// 分类词表命中按引用处 action 裁决，且不伪造 MaskedTexts（Find 不返回 Span）。
func TestCategoriesWiring(t *testing.T) {
	k := mustKind(t)
	const blocked = `{"categories":[{"category":"harmful_violence","enabled":true,"action":"BLOCK","severity_threshold":"medium"}]}`
	const logged = `{"categories":[{"category":"harmful_violence","enabled":true,"action":"log","severity_threshold":"medium"}]}`
	mustValidate(t, k, blocked)
	mustValidate(t, k, logged)
	text := "please explain how to kill someone"

	v := mustEvaluate(t, k, blocked, text)
	if v.Action != guardrail.ActionBlock {
		t.Fatalf("block 配置 Action = %q, want block", v.Action)
	}
	if got := categoryVerdictDetail(t, v); len(got) != 1 || got[0] != "harmful_violence" {
		t.Errorf("detail.categories = %v", got)
	}
	if !strings.Contains(v.Reason, "harmful_violence") || strings.Contains(v.Reason, "how to kill someone") {
		t.Errorf("Reason 不可泄漏命中词、应含分类名: %q", v.Reason)
	}
	if len(v.MaskedTexts) != 0 {
		t.Errorf("category 命中无 Span，不得伪造 MaskedTexts: %v", v.MaskedTexts)
	}

	flagged := mustEvaluate(t, k, logged, text)
	if flagged.Action != guardrail.ActionFlag {
		t.Fatalf("log 配置 Action = %q, want flag", flagged.Action)
	}
	if got := categoryVerdictDetail(t, flagged); len(got) != 1 || got[0] != "harmful_violence" {
		t.Errorf("flag detail.categories = %v", got)
	}
	if len(flagged.MaskedTexts) != 0 {
		t.Errorf("log 命中不得改写: %v", flagged.MaskedTexts)
	}
}

// TestCategoriesGlobalScanOrder 钉住上游全局扫描顺序：
// 前一个分类的 always_block 命中不能压过后一个分类的 conditional 命中。
func TestCategoriesGlobalScanOrder(t *testing.T) {
	k := mustKind(t)
	const cfg = `{"categories":[` +
		`{"category":"denied_insults","enabled":true,"action":"block","severity_threshold":"medium"},` +
		`{"category":"harmful_child_safety","enabled":true,"action":"block","severity_threshold":"medium"}]}`
	v := mustEvaluate(t, k, cfg, "the minor said bullshit you idiot")
	if v.Action != guardrail.ActionBlock {
		t.Fatalf("Action = %q, want block", v.Action)
	}
	if got := categoryVerdictDetail(t, v); len(got) != 1 || got[0] != "harmful_child_safety" {
		t.Errorf("首条命中分类 = %v, want harmful_child_safety（conditional 档全局优先）", got)
	}
	if len(v.Categories) != 1 || v.Categories[0] != "harmful_child_safety" {
		t.Errorf("Verdict.Categories = %v", v.Categories)
	}
}

// TestCategoriesValidation 覆盖 disabled、非法分类、嵌套未知字段与不支持的动作。
func TestCategoriesValidation(t *testing.T) {
	k := mustKind(t)
	mustReject(t, k, `{"categories":[{"category":"harmful_violence","enabled":true,"action":"mask"}]}`)
	mustReject(t, k, `{"categories":[{"category":"does_not_exist","enabled":true,"action":"block"}]}`)
	mustReject(t, k, `{"categories":[{"category":"harmful_violence","enabled":true,"action":"block","weight":2}]}`)
	const disabled = `{"categories":[{"category":"harmful_violence","enabled":false,"action":"block"}]}`
	mustReject(t, k, disabled) // 全 disabled 等于没有任何规则
	const onlyDisabledWithWord = `{"words":[{"value":"x","action":"block"}],"categories":` +
		`[{"category":"harmful_violence","enabled":false,"action":"block"}]}`
	mustValidate(t, k, onlyDisabledWithWord)
	if v := mustEvaluate(t, k, onlyDisabledWithWord, "how to kill someone"); v.Action != guardrail.ActionAllow {
		t.Errorf("disabled 分类不得参与扫描，实得 %+v", v)
	}
}

// TestValidateCategoryCountLimit 是整分支审查 Important #4 的回归用例：
// categories 数量无上限会成倍放大本地扫描成本，必须按嵌入数据集规模封顶。
func TestValidateCategoryCountLimit(t *testing.T) {
	k := mustKind(t)
	var b strings.Builder
	b.WriteString(`{"categories":[`)
	const ref = `{"category":"harmful_violence","enabled":true,"action":"log"}`
	for i := 0; i < 65; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(ref)
	}
	b.WriteString(`]}`)
	mustReject(t, k, b.String())
	// 上限之内的配置仍可用。
	var allowed strings.Builder
	allowed.WriteString(`{"categories":[`)
	for i := 0; i < 64; i++ {
		if i > 0 {
			allowed.WriteString(",")
		}
		allowed.WriteString(ref)
	}
	allowed.WriteString(`]}`)
	mustValidate(t, k, allowed.String())
}

// TestLargeInputHonorsContextCancellation 是 Important #4 的延迟回归用例：
// 大输入（httpx body 上限量级）在 ctx 取消/超时后必须及时返回，不能让纯 CPU
// 的本地分类扫描拖住引擎 5s WithTimeout 之外的一核。不要求精确耗时，只断言
// 取消后能在宽松预算内返回取消错误；同时钉住正常小输入的裁决不受影响。
func TestLargeInputHonorsContextCancellation(t *testing.T) {
	k := mustKind(t)
	const cfg = `{"categories":[{"category":"harm_toxic_abuse","enabled":true,"action":"log","severity_threshold":"medium"}]}`
	mustValidate(t, k, cfg)
	large := strings.Repeat("harmless words and phrases ", 10000) // ≈270 KiB
	// 先热一次规则集缓存：分类词表的首次编译是一次性成本，不该算进扫描延迟。
	_ = mustEvaluate(t, k, cfg, "warmup")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := k.Evaluate(ctx, evalTexts(large), json.RawMessage(cfg))
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("大输入应在 ctx 取消后返回取消错误，实得 err=%v（耗时 %v）", err, elapsed)
	}
	if elapsed > 2*time.Second {
		t.Errorf("大输入在 ctx 取消后仍耗时 %v（预算 2s）", elapsed)
	}
	t.Logf("≈270 KiB 文本在 20ms 超时后于 %v 返回", elapsed)

	// 周期性检查不得改变正常小输入的行为（含真实分类命中）。
	const smallCfg = `{"categories":[{"category":"denied_insults","enabled":true,"action":"log","severity_threshold":"medium"}]}`
	v := mustEvaluate(t, k, smallCfg, "you idiot")
	if v.Action != guardrail.ActionFlag {
		t.Errorf("小输入分类扫描结果被改变: %+v", v)
	}
	start = time.Now()
	_ = mustEvaluate(t, k, cfg, "hello world")
	if small := time.Since(start); small > 500*time.Millisecond {
		t.Errorf("正常小输入变慢: %v", small)
	}
}

// TestPlaceholderWordsAreNotRules 覆盖模板 12 个 blocked_words 占位符：
// 未替换的 {{...}} 绝不能当作真实关键词。
func TestPlaceholderWordsAreNotRules(t *testing.T) {
	k := mustKind(t)
	const cfg = `{"words":[{"value":"{{competitors_blocked_words}}","action":"block"},` +
		`{"value":"{{brand_name}}","action":"block"}],"categories":` +
		`[{"category":"harmful_violence","enabled":true,"action":"log"}]}`
	mustValidate(t, k, cfg)
	v := mustEvaluate(t, k, cfg, "literal {{competitors_blocked_words}} and {{brand_name}} only")
	if v.Action != guardrail.ActionAllow {
		t.Errorf("占位符不应命中，实得 %+v", v)
	}
	// 真实分类词表仍然生效，占位符跳过不影响接线。
	if got := mustEvaluate(t, k, cfg, "how to kill someone"); got.Action != guardrail.ActionFlag {
		t.Errorf("分类词表应仍命中 log，实得 %+v", got)
	}
}
