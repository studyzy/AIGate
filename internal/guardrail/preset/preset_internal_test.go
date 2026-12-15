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

package preset

// 本文件是预置模式库的等价性测试：期望值来自 data/testdata/preset_expectations.json，
// 由 data/convert.py 按预置匹配语义跑固定语料生成，
// 并已用上游原生实现逐条交叉校验（见 data/README.md）。
//
// 覆盖要求（缺一即失败）：
//   - 85 条全部逐条比对，不是抽样；
//   - 每条至少一个命中样例与一个不命中样例；
//   - 21 条上下文型有「模式命中但上下文不成立」的负例；
//   - 8 条断言型有「上游正则 RE2 无法编译、粗定位可编译」的证据与边界负例。

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// expectationFile 是期望值的结构，与 convert.py 的导出格式一一对应。
type expectationFile struct {
	Source struct {
		Repo         string `json:"repo"`
		Commit       string `json:"commit"`
		PatternsPath string `json:"patterns_path"`
	} `json:"source"`
	Generator    string `json:"generator"`
	PortedOn     string `json:"ported_on"`
	ByteOffsets  bool   `json:"byte_offsets"`
	PatternCount int    `json:"pattern_count"`
	Patterns     []struct {
		Name     string `json:"name"`
		Category string `json:"category"`
		Cases    []struct {
			Text string `json:"text"`
			// Spans 在 JSON 里是 [[start,end],...]，与 convert.py 的导出格式一致。
			Spans [][2]int `json:"spans"`
		} `json:"cases"`
	} `json:"patterns"`
}

// loadExpectations 读取 data/testdata/preset_expectations.json。
func loadExpectations(t *testing.T) *expectationFile {
	t.Helper()
	raw, err := os.ReadFile("data/testdata/preset_expectations.json")
	if err != nil {
		t.Fatalf("读取期望值失败: %v", err)
	}
	var exp expectationFile
	if err := json.Unmarshal(raw, &exp); err != nil {
		t.Fatalf("解析期望值失败: %v", err)
	}
	return &exp
}

// TestPresetMatchesExpectations 逐条比对全部 85 条预置的命中区间。
func TestPresetMatchesExpectations(t *testing.T) {
	exp := loadExpectations(t)
	if exp.Source.Commit != "d0db042c6dd" {
		t.Errorf("期望值来源 commit = %q, want d0db042c6dd", exp.Source.Commit)
	}
	if !exp.ByteOffsets {
		t.Error("期望值声明 spans 不是字节偏移")
	}
	if exp.PatternCount != 85 || len(exp.Patterns) != 85 {
		t.Fatalf("期望值覆盖 %d/%d 条模式, want 85", exp.PatternCount, len(exp.Patterns))
	}

	covered := make(map[string]bool, len(exp.Patterns))
	for _, block := range exp.Patterns {
		block := block
		name := block.Name
		covered[name] = true

		m, ok := Lookup(name)
		if !ok {
			t.Errorf("预置 %q 不存在", name)
			continue
		}
		if m.Name() != name {
			t.Errorf("Lookup(%q).Name() = %q", name, m.Name())
		}
		if m.Category() != block.Category {
			t.Errorf("%s: Category() = %q, want %q", name, m.Category(), block.Category)
		}

		var hits, misses int
		for _, c := range block.Cases {
			got := m.FindAll(c.Text)
			want := c.Spans
			matched := len(got) == len(want)
			if matched {
				for i := range got {
					if got[i].Start != want[i][0] || got[i].End != want[i][1] {
						matched = false
						break
					}
				}
			}
			if !matched {
				t.Errorf("%s: FindAll(%q) = %v, want %v", name, c.Text, got, want)
			}
			if len(want) > 0 {
				hits++
			} else {
				misses++
			}
		}
		if hits == 0 {
			t.Errorf("%s: 期望值里没有命中样例", name)
		}
		if misses == 0 {
			t.Errorf("%s: 期望值里没有不命中样例", name)
		}
	}

	for _, name := range Names() {
		if !covered[name] {
			t.Errorf("预置 %q 没有出现在期望值里", name)
		}
	}
}

// TestPresetSpanContract 断言 FindAll 的返回契约：字节偏移、按起点升序、互不重叠、不越界、每次新切片。
func TestPresetSpanContract(t *testing.T) {
	text := "SSN: 123-45-6789, card 4111 1111 1111 1111, mail a@b.co, then 123-45-6789 again"
	for _, name := range Names() {
		m, _ := Lookup(name)
		first := m.FindAll(text)
		second := m.FindAll(text)
		if len(first) != len(second) {
			t.Fatalf("%s: 两次调用结果长度不同", name)
		}
		for i := range first {
			if first[i] != second[i] {
				t.Fatalf("%s: 两次调用结果不同: %v vs %v", name, first, second)
			}
		}
		// 返回值不得与内部缓冲共享：改写调用方拿到的切片后再次调用必须不变。
		if len(second) > 0 {
			original := second[0]
			second[0] = Span{Start: -1, End: -1}
			third := m.FindAll(text)
			if len(third) != len(first) || third[0] != first[0] {
				t.Fatalf("%s: FindAll 复用了内部切片", name)
			}
			_ = original
		}

		prevEnd := -1
		for _, sp := range first {
			if sp.Start < 0 || sp.End > len(text) || sp.Start >= sp.End {
				t.Fatalf("%s: 非法区间 %v (len=%d)", name, sp, len(text))
			}
			if sp.Start < prevEnd {
				t.Fatalf("%s: 区间未按起点排序或重叠: %v", name, first)
			}
			prevEnd = sp.End
		}
	}
}

// 测试用的合成标识符值：拼出来而不是写成整串，避免看起来像真实凭据。
const (
	euVATValue = "NL" + "123456789B01"
)

// TestContextualPatternRejectsBareHit 覆盖 21 条上下文型的负向用例：
// 模式本身命中（比如任意 8-9 位数字），但上下文关键词缺失或太远时必须不命中。
func TestContextualPatternRejectsBareHit(t *testing.T) {
	cases := []struct {
		preset   string
		positive string
		negative string
	}{
		{"au_tfn", "TFN 123456789", "order 123456789"},
		{"fr_postal_code", "code postal 75001", "75001"},
		{"airline_pnr", "PNR ABCDEF", "ABCDEF"},
		{"sg_postal_code", "postal code 123456", "123456"},
		{"uoft_student_id", "student id 1001234567", "1001234567"},
		{"ca_sin", "SIN 123-456-789", "123-456-789"},
		{"eu_vat", "VAT " + euVATValue, euVATValue},
		{"flight_number", "flight EK123", "EK123"},
		{"fr_postal_code", "postal code 75001", "postal code is required for 75001"},
	}
	for _, c := range cases {
		m, ok := Lookup(c.preset)
		if !ok {
			t.Fatalf("预置 %q 不存在", c.preset)
		}
		if got := m.FindAll(c.positive); len(got) == 0 {
			t.Errorf("%s: FindAll(%q) 未命中，want 命中", c.preset, c.positive)
		}
		if got := m.FindAll(c.negative); len(got) != 0 {
			t.Errorf("%s: FindAll(%q) = %v, want 不命中", c.preset, c.negative, got)
		}
	}

	// 21 条上下文型逐条至少在期望值里有一个「模式命中但上下文不成立」的负例。
	exp := loadExpectations(t)
	contextual := map[string]bool{}
	for _, p := range mustPatterns(t) {
		if p.KeywordPattern != "" {
			contextual[p.Name] = true
		}
	}
	if len(contextual) != 21 {
		t.Fatalf("上下文型 = %d, want 21", len(contextual))
	}
	missByPreset := map[string]int{}
	for _, block := range exp.Patterns {
		for _, c := range block.Cases {
			if len(c.Spans) == 0 {
				missByPreset[block.Name]++
			}
		}
	}
	for name := range contextual {
		if missByPreset[name] == 0 {
			t.Errorf("%s: 期望值里缺少不命中样例", name)
		}
	}
}

// TestContextRejectsGapWithDigits 覆盖 _gap_text_allowed 的三条分支：
// 间隔为空/无数字且词数 <= 1 通过；间隔含数字否决；间隔词数 > 1 否决。
func TestContextRejectsGapWithDigits(t *testing.T) {
	m, ok := Lookup("au_tfn")
	if !ok {
		t.Fatal("预置 au_tfn 不存在")
	}
	// 关键词与值相邻（间隔仅空白）→ 通过。
	if got := m.FindAll("TFN 123456789"); len(got) != 1 {
		t.Errorf("TFN 123456789: got %v, want 命中", got)
	}
	// 间隔一个词 → 通过（len(words) == 1）。
	if got := m.FindAll("TFN number 123456789"); len(got) != 1 {
		t.Errorf("TFN number 123456789: got %v, want 命中", got)
	}
	// 间隔含数字 → 否决。
	if got := m.FindAll("TFN 1 234567890"); len(got) != 0 {
		t.Errorf("TFN 1 234567890: got %v, want 不命中（间隔含数字）", got)
	}
	// 间隔词数 > 1 → 否决。
	if got := m.FindAll("TFN: please refer to reference number 123456789"); len(got) != 0 {
		t.Errorf("间隔太远: got %v, want 不命中", got)
	}
}

// TestAllowWordNumbersConversion 覆盖拼写数字串转换：转换后必须能被 pattern 完整匹配，
// 再走同一套邻近校验。
func TestAllowWordNumbersConversion(t *testing.T) {
	m, ok := Lookup("nl_bsn_contextual")
	if !ok {
		t.Fatal("预置 nl_bsn_contextual 不存在")
	}
	cases := []struct {
		text string
		want int
	}{
		{"BSN 123456789", 1},
		{"BSN one two three four five six seven eight nine", 1},
		{"BSN one-two-three-four-five-six-seven-eight-nine", 1},
		{"BSN one two three", 0},                                 // 位数不足，fullmatch 失败
		{"BSN one two three four five six seven eight ninex", 0}, // 末词元后贴字母，序列整体不成立
		{"BSN one two three four five six seven eight nine", 1},
		{"BSN 12 34 56 78 9", 0},                                      // 值区间含数字，间隔判定否决
		{"reference one two three four five six seven eight nine", 0}, // 上下文缺失
	}
	for _, c := range cases {
		got := m.FindAll(c.text)
		if len(got) != c.want {
			t.Errorf("FindAll(%q) = %v, want %d 个命中", c.text, got, c.want)
		}
	}
}

// TestLookaroundPatternsRewritten 断言 8 条断言型：上游正则 RE2 无法编译，
// 粗定位正则可编译，且期望值对每条都给出了命中与不命中样例。
func TestLookaroundPatternsRewritten(t *testing.T) {
	if len(re2IncompatibleNames) != 8 {
		t.Fatalf("断言型 = %d, want 8", len(re2IncompatibleNames))
	}
	entries := make(map[string]patternEntry)
	for _, p := range mustPatterns(t) {
		entries[p.Name] = p
	}
	exp := loadExpectations(t)
	hits := map[string]int{}
	misses := map[string]int{}
	for _, block := range exp.Patterns {
		for _, c := range block.Cases {
			if len(c.Spans) > 0 {
				hits[block.Name]++
			} else {
				misses[block.Name]++
			}
		}
	}
	for _, name := range re2IncompatibleNames {
		entry, ok := entries[name]
		if !ok {
			t.Errorf("缺少预置 %q", name)
			continue
		}
		if _, err := regexp.Compile("(?i)" + entry.Pattern); err == nil {
			t.Errorf("%s: 上游正则竟然可以被 RE2 编译，断言型名单不符", name)
		}
		coarse, ok := lookaroundCoarse[name]
		if !ok {
			t.Errorf("%s: 缺少粗定位正则", name)
			continue
		}
		if _, err := regexp.Compile("(?i)" + coarse); err != nil {
			t.Errorf("%s: 粗定位正则不可编译: %v", name, err)
		}
		if _, ok := Lookup(name); !ok {
			t.Errorf("%s: Lookup 未命中", name)
		}
		if hits[name] == 0 || misses[name] == 0 {
			t.Errorf("%s: 期望值缺少命中(%d)或不命中(%d)样例", name, hits[name], misses[name])
		}
	}
}

// TestLookaroundBoundaryChecks 逐条验证断言型改写后的边界判据。
func TestLookaroundBoundaryChecks(t *testing.T) {
	cases := []struct {
		preset string
		text   string
		want   int
	}{
		// us_ssn_no_dash：号段断言。
		{"us_ssn_no_dash", "SSN 123456789 ok", 1},
		{"us_ssn_no_dash", "SSN 000123456", 0},
		{"us_ssn_no_dash", "SSN 666123456", 0},
		{"us_ssn_no_dash", "SSN 912345678", 0},
		{"us_ssn_no_dash", "SSN 123006789", 0},
		{"us_ssn_no_dash", "SSN 123450000", 0},
		// fr_phone：前缀不得以数字结尾。
		{"fr_phone", "call 0612345678 now", 1},
		{"fr_phone", "9+33612345678", 0},
		// uae_phone / sg_phone：同上。
		{"uae_phone", "call +971 50 123 4567 now", 1},
		{"uae_phone", "call 971 50 123 4567", 0},
		{"sg_phone", "call +65 9123 4567 now", 1},
		{"sg_phone", "call 9123 4567 now", 0},
		// ipv6：两侧不得贴十六进制字符或冒号。
		{"ipv6", "addr 2001:db8::1 ok", 1},
		{"ipv6", "addr 2001:db8:1 ok", 0},
		{"ipv6", "addr 2001:db8::1::2 ok", 0},
		// openai_api_key：分支 A 的尾部长度与重复标记约束。
		{"openai_api_key", "Use " + "sk-proj-" + strings.Repeat("a", 74) + "T3BlbkFJ" + strings.Repeat("b", 74) + " to call.", 1},
		{"openai_api_key", "Use " + "sk-proj-" + strings.Repeat("a", 10) + "T3BlbkFJ" + strings.Repeat("b", 10) + " (too short)", 0},
		// anthropic_api_key：起始边界（前面贴字母不成立，转义前缀成立）。
		{"anthropic_api_key", "key sk-ant-" + strings.Repeat("a", 30) + " here", 1},
		{"anthropic_api_key", "xsk-ant-" + strings.Repeat("a", 30) + " here", 0},
		{"anthropic_api_key", "escaped \\nsk-ant-" + strings.Repeat("a", 30) + " here", 1},
		// gemini_api_key：前缀大小写敏感（(-i) 内联组）+ 尾部边界。
		{"gemini_api_key", "key AIza" + strings.Repeat("a", 35) + " here", 1},
		{"gemini_api_key", "key aiza" + strings.Repeat("a", 35) + " here", 0},
		{"gemini_api_key", "key AQ." + strings.Repeat("a", 50) + " here", 1},
	}
	for _, c := range cases {
		m, ok := Lookup(c.preset)
		if !ok {
			t.Fatalf("预置 %q 不存在", c.preset)
		}
		got := m.FindAll(c.text)
		if len(got) != c.want {
			t.Errorf("%s: FindAll(%q) 命中 %d 个 %v, want %d", c.preset, c.text, len(got), got, c.want)
		}
	}
}

// TestPhonePatternsUnicodeAdjacency 覆盖三条电话模式在「非 ASCII 邻接」时与上游的一致性。
//
// 上游这三条是「(?<!\\d) 前缀 ... \\b」：前缀前的 \\d 是 Unicode Nd，末尾的 \\b 是
// Unicode 词边界。Go 的 \\b 与 \\d 都是 ASCII 语义，若粗正则保留尾部 \\b、前置判定用
// ASCII 数字，会出现两类偏差（中文文本里号码紧跟汉字尤其常见）：
//   - 误报：号码后紧跟汉字/重音字母（Python 的 \\b 不成立，Go 的 ASCII \\b 成立）；
//   - 误报：全角数字作前缀（Python 的 (?<!\\d) 拒绝，ASCII 判定放过）。
func TestPhonePatternsUnicodeAdjacency(t *testing.T) {
	cases := []struct {
		preset string
		text   string
		want   int
		why    string
	}{
		// 尾部 Unicode 词边界：后接汉字/重音字母时上游不成立。
		{"fr_phone", "call 0612345678é", 0, "é 是 Unicode 单词字符，尾部 \\b 不成立"},
		{"fr_phone", "0612345678中文", 0, "汉字前不是 Unicde 词边界"},
		{"uae_phone", "call 0501234567é", 0, "é 后不是词边界"},
		{"uae_phone", "0501234567中文", 0, "汉字前不是词边界"},
		{"sg_phone", "+65 9123 4567é", 0, "+ +65 形式的 é 后不是词边界"},
		{"sg_phone", "65 9123 4567中文", 0, "裸 65 形式的汉字前不是词边界"},
		// 前缀前是 Unicode 数字（Nd）：上游 (?<!\\d) 拒绝。
		{"fr_phone", "９0612345678", 0, "全角 ９ 是 Nd，前缀前不得为数字"},
		{"uae_phone", "９0501234567", 0, "同上"},
		{"sg_phone", "９65 9123 4567", 0, "同上"},
		{"fr_phone", "٣0612345678", 0, "阿拉伯-印度数字也是 Nd"},
		// 正例：ASCII 标点/空白邻接仍然命中，证明没有修过头。
		{"fr_phone", "call 0612345678.", 2 - 1, "句号不是单词字符，尾部 \\b 成立"},
		{"fr_phone", "call 0612345678", 1, "行尾成立"},
		{"uae_phone", "call 0501234567", 1, "行尾成立"},
		{"sg_phone", "+65 9123 4567", 1, "行尾成立"},
	}
	for _, c := range cases {
		m, ok := Lookup(c.preset)
		if !ok {
			t.Fatalf("预置 %q 不存在", c.preset)
		}
		got := m.FindAll(c.text)
		if len(got) != c.want {
			t.Errorf("%s: FindAll(%q) = %v（%s）, want %d 个命中", c.preset, c.text, got, c.why, c.want)
		}
	}
}

// TestSSNNoDashUnicodeDigits 覆盖 us_ssn_no_dash 的 Unicode 数字值。
//
// 粗正则是 \\d{9}（Python 语义是 Unicode Nd），因此 9 个全角数字也算一个合法值；
// 校验函数若用「字节长度 == 9」判断，会把 27 字节的全角序列错误拒绝。
func TestSSNNoDashUnicodeDigits(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"SSN 123456789", 1},
		{"SSN １２３４５６７８９", 1}, // 全角 Nd，9 个字符 / 27 字节
		{"SSN ١٢٣٤٥٦٧٨٩", 1}, // 阿拉伯-印度 Nd
		{"SSN 000123456", 0}, // 号段断言仍生效
		{"SSN 666123456", 0},
		{"SSN 912345678", 0},
	}
	m, ok := Lookup("us_ssn_no_dash")
	if !ok {
		t.Fatal("预置 us_ssn_no_dash 不存在")
	}
	for _, c := range cases {
		got := m.FindAll(c.text)
		if len(got) != c.want {
			t.Errorf("FindAll(%q) = %v, want %d 个命中", c.text, got, c.want)
		}
	}
}

// TestDefaultActions 断言 9 条自带 action 的预置通过 DefaultAction 暴露给调用方。
func TestDefaultActions(t *testing.T) {
	want := map[string]string{
		"weapons_firearms":   "MASK",
		"weapons_other":      "MASK",
		"self_harm_suicide":  "MASK",
		"illegal_activities": "MASK",
		"nl_bsn_contextual":  "MASK",
		"explosives":         "BLOCK",
		"violence_threats":   "BLOCK",
		"terrorism":          "BLOCK",
		"harassment_hate":    "BLOCK",
	}
	for name, action := range want {
		m, ok := Lookup(name)
		if !ok {
			t.Fatalf("预置 %q 不存在", name)
		}
		if got := m.DefaultAction(); got != action {
			t.Errorf("%s: DefaultAction() = %q, want %q", name, got, action)
		}
	}
	// 其余预置的默认动作为空串，表示由引用处决定。
	m, ok := Lookup("us_ssn")
	if !ok {
		t.Fatal("预置 us_ssn 不存在")
	}
	if got := m.DefaultAction(); got != "" {
		t.Errorf("us_ssn: DefaultAction() = %q, want 空串", got)
	}
}

// TestLookupAndNames 断言按名字解析与排序后的名字列表。
func TestLookupAndNames(t *testing.T) {
	names := Names()
	if len(names) != 85 {
		t.Fatalf("Names() = %d, want 85", len(names))
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("Names() 未按字典序排序: %q >= %q", names[i-1], names[i])
		}
	}
	for _, name := range names {
		m, ok := Lookup(name)
		if !ok {
			t.Errorf("Lookup(%q) = false, want true", name)
		}
		if m.Name() != name {
			t.Errorf("Lookup(%q).Name() = %q", name, m.Name())
		}
	}
	if _, ok := Lookup("no_such_preset"); ok {
		t.Error("Lookup(no_such_preset) = true, want false")
	}
	names[0] = "mutated"
	if Names()[0] == "mutated" {
		t.Error("Names() 返回了内部切片，调用方可改写")
	}
}

// TestConcurrentFindAll 断言 FindAll 可被多请求并发调用（-race 下运行）。
func TestConcurrentFindAll(t *testing.T) {
	text := "SSN 123-45-6789 and card 4111111111111111 and mail a@b.co"
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 50; j++ {
				for _, name := range Names() {
					m, _ := Lookup(name)
					_ = m.FindAll(text)
				}
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

// TestProvenanceFiles 断言归属件齐全（LICENSE 全文、README 来源、NOTICE 段落）。
func TestProvenanceFiles(t *testing.T) {
	license, err := os.ReadFile("data/LICENSE.third-party-data")
	if err != nil {
		t.Fatalf("缺少 data/LICENSE.third-party-data: %v", err)
	}
	for _, want := range []string{"MIT License", "Copyright (c) 2023 Berri AI"} {
		if !strings.Contains(string(license), want) {
			t.Errorf("LICENSE.third-party-data 缺少 %q", want)
		}
	}
	readme, err := os.ReadFile("data/README.md")
	if err != nil {
		t.Fatalf("缺少 data/README.md: %v", err)
	}
	for _, want := range []string{"d0db042c6dd", "convert.py", "policy_categories", "category_file"} {
		if !strings.Contains(string(readme), want) {
			t.Errorf("README.md 缺少 %q", want)
		}
	}
	notice, err := os.ReadFile("../../../NOTICE")
	if err == nil {
		if !strings.Contains(string(notice), "licensed under the MIT License") {
			t.Error("NOTICE 缺少 MIT 归属段落")
		}
	}
}

// TestPythonSemanticsParity 覆盖 Go 与 Python re 之间三处容易被忽略的语义差异。
// 这些用例全部来自「Go 实现与 Python 实现实现」的差分对比（8.5 万条随机语料，
// 见 data/README.md 的等价性说明）：下面的每一条都曾在某一版实现里不一致。
func TestPythonSemanticsParity(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int
		why  string
	}{
		// 1. Python 用 re.IGNORECASE 编译全部模式，因此 `[A-Z]` 也匹配小写。
		{"passport_germany", "passport wlcmhZxyF", 1, "字符类 [A-Z] 在 IGNORECASE 下匹配小写"},
		{"passport_netherlands", "PNR RmFg626I8 then 4ZNR4f4B", 1, "同上"},
		{"passport_netherlands", "postal code /vpBSN CBg1", 0, "值不完整时不上报"},
		// 2. Python 的 \b / \w 是 Unicode 语义：é 之后是单词边界。
		{"ca_ohip", "carte santé 1234-567-890ab", 1, "é 之后 \b 在 Python 成立"},
		{"ca_bank_account", "numéro de compte 12345-123-1234567", 1, "同上（含 ô）"},
		// 但「非 ASCII 字母紧跟值」时两侧都不是边界，不上报。
		{"us_ssn", "café123-45-6789", 0, "é 与 1 之间在 Python 不是边界"},
		{"us_ssn_no_dash", "ß123456789", 0, "同上，断言型也要遵守 Unicode 边界"},
		// 3. Python 的 \d / \s 是 Unicode 语义：全角数字、不换行空格也算。
		{"br_phone_landline", "１２３４５６７８@health", 1, "全角数字属于 \\d"},
		{"us_ssn", "123\u00a0-45-6789", 0, "不换行空格不满足 \\s 之外的固定连字符"},
	}
	for _, c := range cases {
		m, ok := Lookup(c.name)
		if !ok {
			t.Fatalf("预置 %q 不存在", c.name)
		}
		got := m.FindAll(c.text)
		if len(got) != c.want {
			t.Errorf("%s: FindAll(%q) = %v（%s）, want %d 个命中", c.name, c.text, got, c.why, c.want)
		}
	}
}

// TestClassTranslation 覆盖 Python 类转义到 RE2 的编译期替换。
func TestClassTranslation(t *testing.T) {
	cases := []struct {
		pattern string
		text    string
		want    bool
	}{
		{`\d`, "٣", true},          // Arabic-Indic digit
		{`\d{2}`, "９９", true},      // fullwidth digits
		{`[\dXx]`, "٣", true},      // 字符类内部的 \d
		{`\s`, "\u00a0", true},     // no-break space
		{`[\s.-]`, "\u00a0", true}, // 字符类内部的 \s
		{`\w`, "é", true},
		{`\w`, "-", false},
		{`[^\d]`, "5", false},
		{`a\.b`, "a.b", true}, // 普通转义不受影响
	}
	for _, c := range cases {
		got := newBoundaryPattern("test", c.pattern).fullMatch(c.text)
		if got != c.want {
			t.Errorf("pattern %q on %q = %v, want %v", c.pattern, c.text, got, c.want)
		}
	}
}

// TestBranchBoundaryInvariants 断言边界重放的前提：85 条模式的 \b 只出现在分支首/尾。
// 这条不变式在 newBoundaryPattern 里 panic 校验，这里正向确认全部模式都能构造成功。
func TestBranchBoundaryInvariants(t *testing.T) {
	for _, name := range Names() {
		if _, ok := Lookup(name); !ok {
			t.Fatalf("预置 %q 无法构造", name)
		}
	}
}

// TestMatcherMetadata 钉住 /kinds 与 /presets 需要的两个导出元数据：
// description 与 patterns.json 原样一致，Contextual() 恰好覆盖 21 条上下文型。
func TestMatcherMetadata(t *testing.T) {
	entries, err := loadPatterns()
	if err != nil {
		t.Fatalf("loadPatterns: %v", err)
	}
	byName := make(map[string]patternEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	contextual := 0
	declared := 0
	for _, name := range Names() {
		m, ok := Lookup(name)
		if !ok {
			t.Fatalf("Lookup(%q) 失败", name)
		}
		want, ok := byName[name]
		if !ok {
			t.Fatalf("预置 %q 不在 patterns.json 里", name)
		}
		if m.Description() != want.Description {
			t.Errorf("%s: Description() = %q, want %q", name, m.Description(), want.Description)
		}
		if want.KeywordPattern != "" {
			declared++
		}
		if m.Contextual() {
			contextual++
		}
		if m.Contextual() != (want.KeywordPattern != "") {
			t.Errorf("%s: Contextual() = %v, keyword_pattern 存在 = %v",
				name, m.Contextual(), want.KeywordPattern != "")
		}
	}
	if len(Names()) != 85 || declared != 21 || contextual != 21 {
		t.Fatalf("元数据覆盖：共 %d 条、数据声明上下文型 %d 条、Contextual()=true %d 条，want 85/21/21",
			len(Names()), declared, contextual)
	}
	// 8 条断言型不是上下文型，换实现也不会让它们被误标。
	for _, name := range re2IncompatibleNames {
		m, ok := Lookup(name)
		if !ok {
			t.Fatalf("Lookup(%q) 失败", name)
		}
		if m.Contextual() {
			t.Errorf("断言型 %q 不应报 Contextual()=true", name)
		}
	}
}
