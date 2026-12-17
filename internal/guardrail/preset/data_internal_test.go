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

// 本文件是预置数据的一次性完整性校验：全部计数取自预置数据的实测值
// （见 docs/plans/2026-12-14-guardrail-design.md §内置护栏规格 0 与 §前置调研结论 19），
// 用来在数据被打包或转换出错时立刻失败，而不是等到运行期少匹配几条模式。

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// mustPatterns 读取嵌入的 patterns.json，失败即终止用例。
func mustPatterns(t *testing.T) []patternEntry {
	t.Helper()
	entries, err := loadPatterns()
	if err != nil {
		t.Fatalf("加载 patterns.json 失败: %v", err)
	}
	return entries
}

// mustTemplates 读取嵌入的 policy_templates.json，失败即终止用例。
func mustTemplates(t *testing.T) templateFile {
	t.Helper()
	tmpl, err := loadTemplates()
	if err != nil {
		t.Fatalf("加载 policy_templates.json 失败: %v", err)
	}
	return tmpl
}

// mustCategoryNames 读取两处分类数据集的分类名。
func mustCategoryNames(t *testing.T) (categories, policyCategories []string) {
	t.Helper()
	categories, policyCategories, err := loadCategoryNames()
	if err != nil {
		t.Fatalf("读取分类数据集失败: %v", err)
	}
	return categories, policyCategories
}

// TestEmbeddedPatternCounts 断言 85 条模式的分布与上游一致。
func TestEmbeddedPatternCounts(t *testing.T) {
	patterns := mustPatterns(t)
	if len(patterns) != 85 {
		t.Fatalf("patterns = %d, want 85", len(patterns))
	}

	var keywordPatterns, allowWordNumbersKey, allowWordNumbersTrue, withAction, withHoldback int
	for _, p := range patterns {
		if p.KeywordPattern != "" {
			keywordPatterns++
		}
		if p.AllowWordNumbers != nil {
			allowWordNumbersKey++
			if *p.AllowWordNumbers {
				allowWordNumbersTrue++
			}
		}
		if p.Action != "" {
			withAction++
		}
		if p.HoldbackChars > 0 {
			withHoldback++
		}
	}

	if keywordPatterns != 21 {
		t.Errorf("keyword_pattern = %d, want 21", keywordPatterns)
	}
	// allow_word_numbers 有两个不同的数，必须分开断言：
	//   - 键出现 21 条（与 keyword_pattern 同一批）；
	//   - 值为 true 只有 1 条（nl_bsn_contextual），其余 20 条显式写 false。
	// 设计文档原先写「allow_word_numbers 21 条」把这两件事合并了，实际行为由布尔值决定。
	if allowWordNumbersKey != 21 {
		t.Errorf("allow_word_numbers 键出现 = %d, want 21", allowWordNumbersKey)
	}
	if allowWordNumbersTrue != 1 {
		t.Errorf("allow_word_numbers=true = %d, want 1", allowWordNumbersTrue)
	}
	// 键出现的 21 条必须恰好是带 keyword_pattern 的 21 条。
	for _, p := range patterns {
		if (p.AllowWordNumbers != nil) != (p.KeywordPattern != "") {
			t.Errorf("%s: allow_word_numbers 键出现=%v 与 keyword_pattern 存在=%v 不一致",
				p.Name, p.AllowWordNumbers != nil, p.KeywordPattern != "")
		}
	}
	if withAction != 9 {
		t.Errorf("patterns with action = %d, want 9", withAction)
	}
	if withHoldback != 1 {
		t.Errorf("patterns with streaming_holdback_chars = %d, want 1", withHoldback)
	}

	// 三类互斥性：8 条 RE2 不兼容的断言型模式里没有任何一条带 keyword_pattern。
	for _, name := range re2IncompatibleNames {
		var found bool
		for _, p := range patterns {
			if p.Name == name {
				found = true
				if p.KeywordPattern != "" {
					t.Errorf("%s: 断言型模式不应带 keyword_pattern", name)
				}
			}
		}
		if !found {
			t.Errorf("%s: 缺少这条 RE2 不兼容模式", name)
		}
	}

	// 纯正则 = 85 - 21（上下文型）= 64，其中 8 条是断言型，剩下 56 条直接走 RE2。
	assertions := map[string]bool{}
	for _, name := range re2IncompatibleNames {
		assertions[name] = true
	}
	pure := 0
	for _, p := range patterns {
		if p.KeywordPattern != "" || assertions[p.Name] {
			continue
		}
		pure++
	}
	if pure != 56 {
		t.Errorf("pure regex patterns = %d, want 56", pure)
	}
}

// TestExpectationCorpusSensitivity 断言期望值语料对三类已知语义缺陷有分辨力。
//
// 这是 I3 审查要求的核心验证：早期 229 条语料对「去掉 IGNORECASE / 退化为 ASCII
// \b\w\s / 间隔数字只认 0-9」三种退化完全不敏感（重算 0 差异），等于无法证明任何事。
// 现在语料里补了对应的判别用例，并且 data/convert.py 提供可复跑的注入式自检：
//
//	python3 internal/guardrail/preset/data/convert.py --verify-sensitivity
//
// Go 侧在这里守住「语料确实包含那些判别用例」的最低门槛（Python 不可用时也能发现回退）。
func TestExpectationCorpusSensitivity(t *testing.T) {
	exp := loadExpectations(t)

	// 每类缺陷至少要有若干条「能把它照出来」的用例。这里按模式名 + 特征粗筛，
	// 精确的注入验证由 convert.py --verify-sensitivity 完成。
	byName := make(map[string][]string, len(exp.Patterns))
	for _, block := range exp.Patterns {
		for _, c := range block.Cases {
			byName[block.Name] = append(byName[block.Name], c.Text)
		}
	}
	contains := func(name, substr string) bool {
		for _, text := range byName[name] {
			if strings.Contains(text, substr) {
				return true
			}
		}
		return false
	}

	// ① IGNORECASE：小写/大写变体必须出现在判别性模式的语料里。
	if !contains("passport_germany", "wlcmhzxyf") {
		t.Error("缺少 IGNORECASE 判别用例：passport_germany 的小写值")
	}
	if !contains("uoft_utorid", "ABC123") {
		t.Error("缺少 IGNORECASE 判别用例：uoft_utorid 的大写值")
	}
	if !contains("aws_access_key", "akiaiosfodnn7example") {
		t.Error("缺少 IGNORECASE 判别用例：aws_access_key 的小写值")
	}
	// ② Unicode 边界：非 ASCII 字母紧贴值时必须出现在语料里。
	if !contains("us_ssn", "café123-45-6789") {
		t.Error("缺少 Unicode 边界判别用例：us_ssn 的 café 前缀")
	}
	if !contains("au_tfn", "TFN １２３４５６７８") {
		t.Error("缺少 Unicode \\d 判别用例：au_tfn 的全角数字值")
	}
	// ③ 间隔数字判定：非 ASCII 数字出现在关键词与值之间。
	for _, probe := range []string{"TFN ①", "TFN ²", "TFN １", "TFN ٣"} {
		if !contains("au_tfn", probe) {
			t.Errorf("缺少非 ASCII 间隔数字判别用例：%q", probe)
		}
	}
}

// TestPatternActions 断言 9 条自带动作的模式与设计逐条一致。
func TestPatternActions(t *testing.T) {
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
	got := map[string]string{}
	for _, p := range mustPatterns(t) {
		if p.Action != "" {
			got[p.Name] = p.Action
		}
	}
	if len(got) != len(want) {
		t.Errorf("自带 action 的模式 = %d, want %d", len(got), len(want))
	}
	for name, action := range want {
		if got[name] != action {
			t.Errorf("%s 的 action = %q, want %q", name, got[name], action)
		}
	}
}

// TestPatternMetadataComplete 断言每条模式都有名字、正则、分类与描述（UI 与审计都依赖它们）。
func TestPatternMetadataComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range mustPatterns(t) {
		if p.Name == "" || p.Pattern == "" || p.Category == "" || p.DisplayName == "" || p.Description == "" {
			t.Errorf("模式元数据不完整: %+v", p)
		}
		if seen[p.Name] {
			t.Errorf("预置名重复: %q", p.Name)
		}
		seen[p.Name] = true
	}
}

// TestEmbeddedTemplateCounts 断言 16 个模板、90 条定义与两类分布。
func TestEmbeddedTemplateCounts(t *testing.T) {
	templates := mustTemplates(t)
	if len(templates) != 16 {
		t.Fatalf("templates = %d, want 16", len(templates))
	}

	var (
		definitions        int
		contentFilter      int
		mcpSecurity        int
		preCall            int
		postCall           int
		prebuiltRefs       = map[string]bool{}
		customRegexes      int
		blockedWordsBlocks int
		redactionFormats   int
		categoryRefs       []categoryRef
	)
	for _, tmpl := range templates {
		if tmpl.ID == "" || tmpl.Title == "" {
			t.Errorf("模板元数据不完整: %+v", tmpl)
		}
		for _, def := range tmpl.GuardrailDefinitions {
			definitions++
			switch def.GuardrailParams.Guardrail {
			case "content_filter":
				contentFilter++
			case "mcp_security":
				mcpSecurity++
			default:
				t.Errorf("未知 guardrail 类型: %q", def.GuardrailParams.Guardrail)
			}
			switch def.GuardrailParams.Mode {
			case "pre_call":
				preCall++
			case "post_call":
				postCall++
			default:
				t.Errorf("未知 mode: %q", def.GuardrailParams.Mode)
			}
			for _, ref := range def.GuardrailParams.Patterns {
				switch ref.PatternType {
				case "prebuilt":
					prebuiltRefs[ref.PatternName] = true
				case "regex":
					customRegexes++
				default:
					t.Errorf("未知 pattern_type: %q", ref.PatternType)
				}
			}
			if def.GuardrailParams.BlockedWords != nil {
				blockedWordsBlocks++
			}
			if def.GuardrailParams.PatternRedactionFormat != "" {
				redactionFormats++
			}
			categoryRefs = append(categoryRefs, def.GuardrailParams.Categories...)
		}
	}

	if definitions != 90 {
		t.Errorf("guardrailDefinitions = %d, want 90", definitions)
	}
	if contentFilter != 89 || mcpSecurity != 1 {
		t.Errorf("guardrail 分布 = %d content_filter + %d mcp_security, want 89 + 1", contentFilter, mcpSecurity)
	}
	if preCall != 83 || postCall != 7 {
		t.Errorf("mode 分布 = %d pre_call + %d post_call, want 83 + 7", preCall, postCall)
	}
	if len(prebuiltRefs) != 73 {
		t.Errorf("被模板引用的 prebuilt 名 = %d, want 73", len(prebuiltRefs))
	}
	if customRegexes != 2 {
		t.Errorf("自定义 regex = %d, want 2", customRegexes)
	}
	if blockedWordsBlocks != 14 {
		t.Errorf("blocked_words 出现 = %d, want 14", blockedWordsBlocks)
	}
	if redactionFormats != 31 {
		t.Errorf("pattern_redaction_format 出现 = %d, want 31", redactionFormats)
	}
	if len(categoryRefs) != 46 {
		t.Errorf("categories 引用 = %d, want 46", len(categoryRefs))
	}

	// category_file 的三项计数：29 处引用带该字段，其中 24 处指向 policy_categories/、
	// 5 处指向 categories/。分开断言是必要的：5 条指向 categories/ 的引用即使丢掉
	// category_file 也会经「按分类名去 categories/ 找同名文件」的回退路径解析成功，
	// 只看「能否解析」发现不了 29→24 的退化。
	var categoryFileTotal, categoryFilePolicy, categoryFileCategories int
	for _, ref := range categoryRefs {
		if ref.CategoryFile == "" {
			continue
		}
		categoryFileTotal++
		switch {
		case strings.HasPrefix(ref.CategoryFile, policyCategoriesDir+"/"):
			categoryFilePolicy++
		case strings.HasPrefix(ref.CategoryFile, categoriesDir+"/"):
			categoryFileCategories++
		default:
			t.Errorf("分类 %q 的 category_file 前缀不是已知目录: %q", ref.Category, ref.CategoryFile)
		}
	}
	if categoryFileTotal != 29 {
		t.Errorf("category_file 总数 = %d, want 29", categoryFileTotal)
	}
	if categoryFilePolicy != 24 {
		t.Errorf("指向 %s/ 的 category_file = %d, want 24", policyCategoriesDir, categoryFilePolicy)
	}
	if categoryFileCategories != 5 {
		t.Errorf("指向 %s/ 的 category_file = %d, want 5", categoriesDir, categoryFileCategories)
	}

	// 73 个 prebuilt 名必须全部存在于 patterns.json。
	known := map[string]bool{}
	for _, p := range mustPatterns(t) {
		known[p.Name] = true
	}
	for name := range prebuiltRefs {
		if !known[name] {
			t.Errorf("模板引用了不存在的 prebuilt 名: %q", name)
		}
	}
}

// TestEmbeddedCategoryDataCounts 断言 60 个分类文件与 37 个被引用分类名全部可解析。
func TestEmbeddedCategoryDataCounts(t *testing.T) {
	categories, policyCategories := mustCategoryNames(t)
	if len(categories) != 32 {
		t.Errorf("categories = %d, want 32", len(categories))
	}
	if len(policyCategories) != 28 {
		t.Errorf("policy_categories = %d, want 28", len(policyCategories))
	}
	if total := len(categories) + len(policyCategories); total != 60 {
		t.Errorf("分类文件合计 = %d, want 60", total)
	}

	// 分类名由文件名反推，必须是纯净的标识符，避免运行时再做大小写或分隔符映射。
	identifier := regexp.MustCompile(`^[a-z0-9_]+$`)
	for _, group := range [][]string{categories, policyCategories} {
		for _, name := range group {
			if !identifier.MatchString(name) {
				t.Errorf("分类文件名不是合法标识符: %q", name)
			}
		}
	}

	// 37 个被模板引用的分类名必须在两处数据里都能解析到。
	referenced := map[string]bool{}
	for _, tmpl := range mustTemplates(t) {
		for _, def := range tmpl.GuardrailDefinitions {
			for _, ref := range def.GuardrailParams.Categories {
				referenced[ref.Category] = true
				if ref.CategoryFile != "" {
					// 归一化后不应再出现上游路径或 YAML 扩展名。
					if strings.Contains(ref.CategoryFile, "/content_filter_data/") || strings.HasSuffix(ref.CategoryFile, ".yaml") {
						t.Errorf("分类 %q 的 category_file 未归一化: %q", ref.Category, ref.CategoryFile)
					}
				}
				if _, ok := resolveCategoryFile(ref); !ok {
					t.Errorf("分类 %q 无法解析到数据文件 (category_file=%q)", ref.Category, ref.CategoryFile)
				}
			}
		}
	}
	if len(referenced) != 37 {
		t.Errorf("被模板引用的分类名 = %d, want 37", len(referenced))
	}
}

// embeddedDataPathOK 判断一个嵌入路径是否属于允许的数据集。
// 抽成纯函数是为了可测：testdata/ 与 convert.py 本来就不在 embed 里，若把判定直接写进
// WalkDir 回调，那些排除分支永远走不到、也就无法验证（审查 M1 指出的不可达断言）。
func embeddedDataPathOK(p string) error {
	if !strings.HasSuffix(p, ".json") {
		return fmt.Errorf("意外的嵌入文件（应为 JSON）: %q", p)
	}
	// 注意嵌入 FS 内的路径带 data/ 前缀，因此这里必须匹配 data/testdata/。
	if strings.HasPrefix(p, dataDir+"/testdata/") {
		return fmt.Errorf("测试数据被打进 embed: %q", p)
	}
	return nil
}

// TestEmbeddedSetExcludesNonDataFiles 断言 go:embed 的精确模式没有把脚本、许可与测试数据带进二进制。
func TestEmbeddedSetExcludesNonDataFiles(t *testing.T) {
	found := map[string]bool{}
	for _, root := range []fs.FS{presetData, categoryData} {
		err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			found[p] = true
			if err := embeddedDataPathOK(p); err != nil {
				t.Error(err)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("遍历嵌入数据失败: %v", err)
		}
	}

	// 逐项断言：应当被嵌入的都在，且已知的非数据文件都不在。
	for _, want := range []string{
		"data/patterns.json", "data/policy_templates.json", "data/policy_templates_zh.json",
	} {
		if !found[want] {
			t.Errorf("嵌入数据缺少 %q", want)
		}
	}
	for _, unwanted := range []string{
		"data/convert.py", "data/LICENSE.third-party-data", "data/README.md",
		"data/testdata/preset_expectations.json",
	} {
		if found[unwanted] {
			t.Errorf("非数据文件被打进 embed: %q", unwanted)
		}
	}
	if want := 3 + 32 + 28; len(found) != want {
		t.Errorf("嵌入文件数 = %d, want %d", len(found), want)
	}
}

// TestPolicyTemplatesLocalized 断言中文覆盖可按 zh-CN 读取，其他语言明确返回“无覆盖”。
func TestPolicyTemplatesLocalized(t *testing.T) {
	raw, ok, err := PolicyTemplatesLocalized("zh-CN")
	if err != nil || !ok {
		t.Fatalf("PolicyTemplatesLocalized(zh-CN) = ok:%v err:%v", ok, err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("解析中文覆盖文件失败: %v", err)
	}
	if len(items) != 16 {
		t.Fatalf("中文覆盖条目 = %d, want 16", len(items))
	}
	if _, ok, err := PolicyTemplatesLocalized("en"); err != nil || ok {
		t.Fatalf("PolicyTemplatesLocalized(en) = ok:%v err:%v, want 无覆盖", ok, err)
	}
}

// TestEmbeddedDataPathPredicate 验证排除判据本身（那些分支在真实 embed 集合里走不到）。
func TestEmbeddedDataPathPredicate(t *testing.T) {
	for _, p := range []string{
		"data/patterns.json",
		"data/policy_templates.json",
		"data/policy_templates_zh.json",
		"data/categories/harm_toxic_abuse.json",
		"data/policy_categories/sg_pdpa_data_transfer.json",
	} {
		if err := embeddedDataPathOK(p); err != nil {
			t.Errorf("%q 应被接受，却报错: %v", p, err)
		}
	}
	for _, p := range []string{
		"data/convert.py",
		"data/LICENSE.third-party-data",
		"data/README.md",
		"data/testdata/preset_expectations.json",
		"data/categories/notes.txt",
	} {
		if err := embeddedDataPathOK(p); err == nil {
			t.Errorf("%q 应被拒绝，却通过了", p)
		}
	}
}
