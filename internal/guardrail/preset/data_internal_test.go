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

	var keywordPatterns, allowWordNumbers, withAction, withHoldback int
	for _, p := range patterns {
		if p.KeywordPattern != "" {
			keywordPatterns++
		}
		if p.AllowWordNumbers {
			allowWordNumbers++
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
	// allow_word_numbers 键出现在同一批 21 条上，但上游只有 nl_bsn_contextual 一个为 true；
	// 其余 20 条显式写 false。这里断言「值为 true」的条数，避免把字段存在数当行为开关。
	if allowWordNumbers != 1 {
		t.Errorf("allow_word_numbers=true = %d, want 1", allowWordNumbers)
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
	if len(categoryRefs) != 46 {
		t.Errorf("categories 引用 = %d, want 46", len(categoryRefs))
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

// TestEmbeddedSetExcludesNonDataFiles 断言 go:embed 的精确模式没有把脚本、许可与测试数据带进二进制。
func TestEmbeddedSetExcludesNonDataFiles(t *testing.T) {
	for _, root := range []fs.FS{presetData, categoryData} {
		err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			switch {
			case strings.HasSuffix(p, ".json"):
				return nil
			case strings.HasSuffix(p, ".py"), strings.HasSuffix(p, ".md"),
				strings.HasPrefix(d.Name(), "LICENSE"), strings.HasPrefix(p, "testdata/"):
				t.Errorf("非数据文件被打进 embed: %q", p)
			default:
				t.Errorf("意外的嵌入文件（应为 JSON）: %q", p)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("遍历嵌入数据失败: %v", err)
		}
	}
}
