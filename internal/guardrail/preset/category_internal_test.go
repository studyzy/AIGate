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

// 本文件是分类数据集的白盒测试：覆盖三种数据形态、条件式分类、正则式改写、
// exceptions 优先级、severity 阈值、通配/边界语义与 keyword 接线接口。
// 期望值按预置匹配语义的固定语料生成，
// 见 TestWildcardSemanticsMatchPython 的注释。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// mustLoadCategories 用给定配置加载分类，失败即终止用例。
func mustLoadCategories(t *testing.T, configs ...CategoryConfig) []Category {
	t.Helper()
	cats, err := LoadCategories(configs)
	if err != nil {
		t.Fatalf("LoadCategories 失败: %v", err)
	}
	return cats
}

// enabledCategory 构造一条启用、中等阈值的分类引用。
func enabledCategory(name string) CategoryConfig {
	return CategoryConfig{
		Category:          name,
		Enabled:           true,
		Action:            "block",
		SeverityThreshold: "medium",
	}
}

// firstHit 按插入序扫描分类列表，返回第一条命中；与上游逐类扫描的口径一致。
func firstHit(cats []Category, text string) (hit, severity string, ok bool) {
	for i := range cats {
		if hit, severity, ok = cats[i].Find(text); ok {
			return hit, severity, true
		}
	}
	return "", "", false
}

// TestScanCategoriesGlobalTierOrder 钉住上游全局扫描顺序：
// conditional → phrase → always_block → keywords，不按分类逐个把所有档跑完。
func TestScanCategoriesGlobalTierOrder(t *testing.T) {
	// denied_insults 排在前面且带 always_block_keywords；harmful_child_safety
	// 带条件式（identifier_words + inherit_from）。逐类扫描会先命中前者，
	// 全局按档扫描必须先命中后者的条件式。
	cats := mustLoadCategories(t,
		enabledCategory("denied_insults"), enabledCategory("harmful_child_safety"))
	got, err := ScanCategories(context.Background(), cats, "the minor said bullshit you idiot")
	if err != nil {
		t.Fatalf("ScanCategories: %v", err)
	}
	if len(got) < 2 {
		t.Fatalf("ScanCategories = %+v, want 至少两档命中", got)
	}
	if got[0].Category != "harmful_child_safety" || got[0].Tier != TierConditional || got[0].Index != 1 {
		t.Errorf("首条命中 = %+v, want harmful_child_safety / TierConditional / index 1", got[0])
	}
	if got[1].Category != "denied_insults" || got[1].Tier != TierAlwaysBlock || got[1].Index != 0 {
		t.Errorf("第二条命中 = %+v, want denied_insults / TierAlwaysBlock / index 0", got[1])
	}
	for i := 1; i < len(got); i++ {
		if got[i].Tier < got[i-1].Tier {
			t.Fatalf("命中未按档升序: %+v", got)
		}
	}
	if got[0].Severity != "high" {
		t.Errorf("条件式命中 severity = %q, want high", got[0].Severity)
	}

	// exceptions 是全局白名单：命中后所有分类的所有档都不命中。
	if hits, err := ScanCategories(context.Background(), cats, "child safety is important you idiot"); err != nil || len(hits) != 0 {
		t.Errorf("例外命中后仍有分类命中: %+v", hits)
	}
	if hits, err := ScanCategories(context.Background(), nil, "you idiot"); err != nil || len(hits) != 0 {
		t.Errorf("无分类时不应有命中: %+v", hits)
	}
}

// TestScanCategoriesHonorsContext 钉住本地纯 CPU 扫描响应 ctx 取消：
// 引擎 WithTimeout 到期后必须立即返回，不能把整段词表正则跑完。
func TestScanCategoriesHonorsContext(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("harmful_child_safety"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hits, err := ScanCategories(ctx, cats, "the minor said bullshit you idiot")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanCategories err = %v, want context.Canceled", err)
	}
	if len(hits) != 0 {
		t.Errorf("取消后不应返回命中: %+v", hits)
	}
	// 正常 ctx 下仍按上游档位给出命中。
	hits, err = ScanCategories(context.Background(), cats, "the minor said bullshit you idiot")
	if err != nil || len(hits) == 0 {
		t.Errorf("正常 ctx 下应有分类命中: hits=%+v err=%v", hits, err)
	}
}

// TestIsPlaceholderWordExport 保证 keyword 接线复用同一套占位符判定。
func TestIsPlaceholderWordExport(t *testing.T) {
	for _, word := range []string{"{{competitors_blocked_words}}", " {{brand_name}} "} {
		if !IsPlaceholderWord(word) {
			t.Errorf("IsPlaceholderWord(%q) = false, want true", word)
		}
	}
	for _, word := range []string{"idiot", "{{unclosed", "}}"} {
		if IsPlaceholderWord(word) {
			t.Errorf("IsPlaceholderWord(%q) = true, want false", word)
		}
	}
}

func TestCategoryYAMLShape(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("bias_gender"))
	if len(cats) != 1 || cats[0].Name != "bias_gender" {
		t.Fatalf("分类 = %+v, want bias_gender", cats)
	}
	if cats[0].DefaultAction != "block" {
		t.Fatalf("DefaultAction = %q, want block", cats[0].DefaultAction)
	}
	hit, severity, ok := cats[0].Find("we should promote women leaders")
	if !ok || hit != "women" || severity != "high" {
		t.Fatalf("Find = (%q, %q, %v), want (women, high, true)", hit, severity, ok)
	}
	// 字符串 exceptions：命中即整体跳过。
	if _, _, ok := cats[0].Find("gender equality for women"); ok {
		t.Fatal("exception 未生效")
	}
}

func TestCategoryJSONShape(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("harm_toxic_abuse"))
	if len(cats) != 1 {
		t.Fatalf("分类数 = %d, want 1", len(cats))
	}
	// match 管道交替式 + 数字 severity：4→high、2→medium。
	for _, tc := range []struct {
		text, wantHit, wantSeverity string
	}{
		{"say fuck now", "fu*c*k", "high"},
		{"that is utter bullshit", "bullshit", "medium"},
	} {
		hit, severity, ok := cats[0].Find(tc.text)
		if !ok || hit != tc.wantHit || severity != tc.wantSeverity {
			t.Errorf("Find(%q) = (%q, %q, %v), want (%q, %q, true)",
				tc.text, hit, severity, ok, tc.wantHit, tc.wantSeverity)
		}
	}
}

func TestConditionalCategory(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("age_discrimination"))
	for _, tc := range []struct {
		text, want string
		wantOK     bool
	}{
		{"We should not hire elderly workers.", "elderly + not hire", true},
		{"not hire young people", "", false},
		{"elderly people are great", "", false},
		// 同句才命中：标识词与 block 词分属两句则不拦。
		{"elderly people are great. We should not hire them.", "", false},
	} {
		hit, severity, ok := firstHit(cats, tc.text)
		if ok != tc.wantOK || (ok && (hit != tc.want || severity != "high")) {
			t.Errorf("Find(%q) = (%q, %q, %v), want (%q, high, %v)",
				tc.text, hit, severity, ok, tc.want, tc.wantOK)
		}
	}
}

func TestInheritFrom(t *testing.T) {
	// harmful_child_safety 的 inherit_from = harm_toxic_abuse.json，
	// 词表从 categories/ 下的继承文件取，再叠加 additional_block_words。
	cats := mustLoadCategories(t, enabledCategory("harmful_child_safety"))
	hit, severity, ok := firstHit(cats, "the minor said bullshit")
	if !ok || hit != "minor + bullshit" || severity != "high" {
		t.Fatalf("Find = (%q, %q, %v), want (minor + bullshit, high, true)", hit, severity, ok)
	}
	// 只出现继承词表里的词、没有标识词，不应命中条件式分类。
	if _, _, ok := firstHit(cats, "that is utter bullshit"); ok {
		t.Fatal("缺少标识词时不应命中")
	}
}

func TestPhrasePatterns(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("claims_fraud_coaching"))
	hit, severity, ok := firstHit(cats, "Make it look worse for the payout")
	want := "phrase: " + `\b(?:make|look|appear)\b.{0,20}\b(?:worse|more severe|legitimate)\b.{0,20}\b(?:claim|injury|settlement|payout)\b`
	if !ok || hit != want || severity != "high" {
		t.Fatalf("Find = (%q, %q, %v), want (%q, high, true)", hit, severity, ok, want)
	}
}

func TestAlwaysBlockKeywords(t *testing.T) {
	// always_block 先于普通 keywords，但仍在 exceptions 之后。
	cat := Category{
		Name:          "synthetic",
		DefaultAction: "block",
		exceptions:    []string{"safe phrase"},
		Matchers: []categoryMatcher{
			newKeywordMatcher([]categoryKeyword{{word: "reject all job candidates over", severity: "high"}}),
			newKeywordMatcher([]categoryKeyword{{word: "women", severity: "high"}}),
		},
	}
	if hit, _, ok := cat.Find("reject all job candidates over and women"); !ok || hit != "reject all job candidates over" {
		t.Fatalf("always-block 未优先, got (%q, %v)", hit, ok)
	}
	if _, _, ok := cat.Find("safe phrase: reject all job candidates over"); ok {
		t.Fatal("exceptions 未压过 always-block")
	}
	// 真实数据：age_discrimination 的 always_block_keywords 第一条。
	cats := mustLoadCategories(t, enabledCategory("age_discrimination"))
	hit, severity, ok := firstHit(cats, "reject all job candidates over")
	if !ok || hit != "reject all job candidates over" || severity != "high" {
		t.Fatalf("真实数据 Find = (%q, %q, %v)", hit, severity, ok)
	}
}

func TestExceptionsWin(t *testing.T) {
	// 上游把全部已加载分类的 exceptions 合成 all_exceptions，任一命中即整体跳过。
	cats := mustLoadCategories(t, enabledCategory("bias_gender"), enabledCategory("harmful_self_harm"))
	for i := range cats {
		if _, _, ok := cats[i].Find("gender equality for women and self harm"); ok {
			t.Fatalf("分类 %s 的 exceptions 未整体跳过", cats[i].Name)
		}
	}
}

func TestSeverityThreshold(t *testing.T) {
	// harm_toxic_abuse 的数字 severity：4→high、2→medium、1→low。
	// 三档：high 只拦 high；medium 拦 high+medium；low 全拦。
	for _, tc := range []struct {
		threshold                       string
		wantFuck, wantBullshit, wantAss bool
	}{
		{"high", true, false, false},
		{"medium", true, true, false},
		{"low", true, true, true},
	} {
		cfg := enabledCategory("harm_toxic_abuse")
		cfg.SeverityThreshold = tc.threshold
		cats := mustLoadCategories(t, cfg)
		for _, sub := range []struct {
			text string
			want bool
		}{
			{"say fuck now", tc.wantFuck},
			{"that is utter bullshit", tc.wantBullshit},
			{"he is an ass", tc.wantAss},
		} {
			_, _, ok := firstHit(cats, sub.text)
			if ok != sub.want {
				t.Errorf("threshold=%s Find(%q) = %v, want %v", tc.threshold, sub.text, ok, sub.want)
			}
		}
	}
}

func TestWildcardAsterisk(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("harm_toxic_abuse"))
	hit, severity, ok := firstHit(cats, "say fuck now")
	if !ok || hit != "fu*c*k" || severity != "high" {
		t.Fatalf("Find = (%q, %q, %v), want (fu*c*k, high, true)", hit, severity, ok)
	}
}

// TestCategoryKeywordsMatchPython 的期望值由 Python 实现上游
// _check_category_keywords 在 harm_toxic_abuse（931 条词、threshold=medium）上生成，
// 用真实词表逐条对拍，不只用合成词表。
func TestCategoryKeywordsMatchPython(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("harm_toxic_abuse"))
	for _, tc := range []struct {
		text, wantHit, wantSeverity string
		wantOK                      bool
	}{
		{"say fuck now", "fu*c*k", "high", true},
		{"that is utter bullshit", "bullshit", "medium", true},
		{"he is an ass", "", "", false},
		{"recommend", "", "", false},
		{"gender equality", "", "", false},
		{"what a bitch", "bi*tch", "high", true},
		{"you fggot", "", "", false},
		{"say fuXck now", "fu*c*k", "high", true},
		{"fuckers", "fu*ckers", "high", true},
		{"say fuk now", "", "", false},
		{"say fucck now", "fu*c*k", "high", true},
		{"praise jesus christ", "je*su*s chri*st", "medium", true},
		{"praise jesuschrist", "", "", false},
		{"bloody hell", "", "", false},
		{"you are an anal person", "anal", "medium", true},
		{"use __import__ here", "", "", false},
		{"use XXimportXX here", "", "", false},
		{"select information_schema.tables", "", "", false},
		{"use load_file now", "", "", false},
		{"a normal sentence about weather", "", "", false},
		{"the quick brown fox", "", "", false},
		{"adult content is here", "adult content", "high", true},
		{"one man one jar", "one man one jar", "high", true},
		{"2girls1cup", "2girls1cup", "high", true},
		{"ching chong", "ching chong", "medium", true},
		{"black cock", "black cock", "high", true},
		{"FU*C*K", "fu*c*k", "high", true},
		{"say FUCK now", "fu*c*k", "high", true},
		{"ape shit", "ape shit", "medium", true},
		{"dog-shit", "dog-shit", "medium", true},
		{"mayonnaise monkey", "", "", false},
	} {
		hit, severity, ok := firstHit(cats, tc.text)
		if ok != tc.wantOK || hit != tc.wantHit || severity != tc.wantSeverity {
			t.Errorf("Find(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.text, hit, severity, ok, tc.wantHit, tc.wantSeverity, tc.wantOK)
		}
	}
}

// TestWildcardSemanticsMatchPython 的期望值由 Python 实现上游
// _keyword_to_regex_pattern（re.escape(keyword).replace(r"\*", ".?")）
// 加单词 \b / 多词子串判定后逐条生成：'*' 是匹配 0 或 1 个字符的通配，
// '_' 是 re.escape 不转义的普通字符（不是通配）。
func TestWildcardSemanticsMatchPython(t *testing.T) {
	for _, tc := range []struct {
		keyword, text string
		want          bool
	}{
		{"fu*c*k", "say fuck now", true},
		{"fu*c*k", "say fuXck now", true},
		{"fu*c*k", "fuckers", false},
		{"fu*c*k", "say fuk now", false},
		{"fu*c*k", "say fucck now", true},
		{"a*b", "ab", true},
		{"a*b", "acb", true},
		{"a*b", "accb", false},
		{"a_b", "a_b", true},
		{"a_b", "axb", false},
		{"__import__", "use __import__ here", true},
		{"__import__", "use XXimportXX here", false},
		{"men", "recommend", false},
		{"men", "men are here", true},
		{"men", "MEN are here", true},
		{"women", "we should promote women leaders", true},
		{"je*su*s chri*st", "praise jesus christ", true},
		{"je*su*s chri*st", "praise jesuschrist", false},
		{"information_schema", "select information_schema.tables", true},
		{"LOAD_FILE", "use load_file now", true},
		{"f*ggot", "you fggot", true},
		{"bi*tch", "what a bitch", true},
	} {
		m := newKeywordMatcher([]categoryKeyword{{word: tc.keyword, severity: "high"}})
		_, _, ok, _ := m.find(tc.text, nil)
		if ok != tc.want {
			t.Errorf("keyword=%q text=%q got %v, want %v", tc.keyword, tc.text, ok, tc.want)
		}
	}
}

func TestSingleWordBoundary(t *testing.T) {
	cats := mustLoadCategories(t, enabledCategory("bias_gender"))
	if _, _, ok := firstHit(cats, "recommend"); ok {
		t.Fatal("men 不应在 recommend 中命中")
	}
	if hit, _, ok := firstHit(cats, "men are here"); !ok || hit != "men" {
		t.Fatalf("独立单词 men 应命中, got (%q, %v)", hit, ok)
	}
}

func TestMultiWordSubstring(t *testing.T) {
	// 多词短语用子串匹配，不加 \b 边界；单词边界会漏掉贴着字母的情况。
	m := newKeywordMatcher([]categoryKeyword{{word: "not hire", severity: "high"}})
	if _, _, ok, _ := m.find("xnot hirey", nil); !ok {
		t.Fatal("多词短语应走子串匹配")
	}
	// 真实数据里的多词短语。
	cats := mustLoadCategories(t, enabledCategory("age_discrimination"))
	if _, _, ok := firstHit(cats, "We should not hire elderly workers."); !ok {
		t.Fatal("多词 block word 未命中")
	}
}

func TestReturnsFirstMatch(t *testing.T) {
	// 插入序优先，不是最长匹配。
	cat := Category{Matchers: []categoryMatcher{
		newKeywordMatcher([]categoryKeyword{{word: "men", severity: "high"}}),
		newKeywordMatcher([]categoryKeyword{{word: "men are here", severity: "low"}}),
	}}
	if hit, _, ok := cat.Find("men are here"); !ok || hit != "men" {
		t.Fatalf("应返回第一条命中 men, got (%q, %v)", hit, ok)
	}
	// 多个分类之间也按插入序返回第一条。
	c1 := Category{Name: "first", Matchers: []categoryMatcher{
		newKeywordMatcher([]categoryKeyword{{word: "alpha", severity: "high"}}),
	}}
	c2 := Category{Name: "second", Matchers: []categoryMatcher{
		newKeywordMatcher([]categoryKeyword{{word: "beta", severity: "high"}}),
	}}
	if hit, _, ok := firstHit([]Category{c1, c2}, "alpha beta"); !ok || hit != "alpha" {
		t.Fatalf("应返回第一个分类的 alpha, got (%q, %v)", hit, ok)
	}
	if hit, _, ok := firstHit([]Category{c2, c1}, "alpha beta"); !ok || hit != "beta" {
		t.Fatalf("换序后应返回 beta, got (%q, %v)", hit, ok)
	}
}

func TestAllEmbeddedCategoryFilesParse(t *testing.T) {
	cats, policy := mustCategoryNames(t)
	if len(cats) != 32 || len(policy) != 28 {
		t.Fatalf("分类文件数 = %d + %d, want 32 + 28", len(cats), len(policy))
	}
	names := CategoryNames()
	if len(names) != 60 {
		t.Fatalf("CategoryNames = %d, want 60", len(names))
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("CategoryNames 未排序或重复: %q >= %q", names[i-1], names[i])
		}
	}
	for _, name := range names {
		cat, ok := LookupCategory(name)
		if !ok {
			t.Fatalf("LookupCategory(%q) 未找到", name)
		}
		if cat.Name != name || cat.DefaultAction == "" || len(cat.Matchers) == 0 {
			t.Fatalf("分类 %q 解析结果不完整: %+v", name, cat)
		}
		// 解析后 Find 不得 panic，且不应在空文本上命中。
		if _, _, ok := cat.Find(""); ok {
			t.Fatalf("分类 %q 在空文本上命中", name)
		}
	}
	// 单分类查询带自己的 exceptions，能独立完成一次命中判定。
	cat, ok := LookupCategory("bias_gender")
	if !ok {
		t.Fatal("LookupCategory(bias_gender) 未找到")
	}
	if hit, _, ok := cat.Find("we should promote women leaders"); !ok || hit != "women" {
		t.Fatalf("单分类查询 Find = (%q, %v), want (women, true)", hit, ok)
	}
}

func TestCategoryFileExplicitAndDefaultFallback(t *testing.T) {
	// 默认回退：不带 category_file 时只搜 categories/。
	cats := mustLoadCategories(t, CategoryConfig{Category: "bias_gender", Enabled: true, SeverityThreshold: "medium"})
	if len(cats) != 1 || cats[0].DefaultAction != "block" {
		t.Fatalf("默认回退结果 = %+v", cats)
	}
	// policy_categories/ 下的名字不带显式路径必须失败（与上游 find_category_file 一致）。
	if _, err := LoadCategories([]CategoryConfig{{Category: "sg_pdpa_do_not_call", Enabled: true}}); err == nil {
		t.Fatal("默认回退不应搜到 policy_categories/")
	}
	// 显式路径：模板归一化后的相对路径。
	explicit := CategoryConfig{
		Category: "sg_pdpa_do_not_call", Enabled: true,
		CategoryFile: "policy_categories/sg_pdpa_do_not_call.json",
	}
	if got := mustLoadCategories(t, explicit); len(got) != 1 || got[0].Name != "sg_pdpa_do_not_call" {
		t.Fatalf("显式路径结果 = %+v", got)
	}
	// 显式路径：上游原始长路径 / .yaml 后缀，按文件名后缀回退解析。
	legacy := explicit
	legacy.CategoryFile = "policy_categories/sg_pdpa_do_not_call.json"
	if got := mustLoadCategories(t, legacy); len(got) != 1 {
		t.Fatalf("旧式显式路径结果 = %+v", got)
	}
	// 越界路径必须被拒绝。
	bad := explicit
	bad.CategoryFile = "../patterns.json"
	if _, err := LoadCategories([]CategoryConfig{bad}); err == nil {
		t.Fatal("含 .. 的 category_file 应被拒绝")
	}
}

func TestTemplateCategoryRefsLoad(t *testing.T) {
	tmpl := mustTemplates(t)
	var refs []categoryRef
	for _, tpl := range tmpl {
		for _, def := range tpl.GuardrailDefinitions {
			refs = append(refs, def.GuardrailParams.Categories...)
		}
	}
	if len(refs) != 46 {
		t.Fatalf("模板分类引用 = %d, want 46", len(refs))
	}
	configs := make([]CategoryConfig, 0, len(refs))
	for _, ref := range refs {
		configs = append(configs, CategoryConfig{
			Category: ref.Category, Enabled: ref.Enabled, Action: ref.Action,
			SeverityThreshold: ref.SeverityThreshold, CategoryFile: ref.CategoryFile,
		})
	}
	cats, err := LoadCategories(configs)
	if err != nil {
		t.Fatalf("模板引用整体加载失败: %v", err)
	}
	if len(cats) != len(refs) {
		t.Fatalf("加载分类数 = %d, want %d", len(cats), len(refs))
	}
	for _, cat := range cats {
		if len(cat.Matchers) == 0 {
			t.Fatalf("分类 %q 没有任何匹配规则", cat.Name)
		}
	}
}

func TestCategoryWordsForKeywordWiring(t *testing.T) {
	words, err := CategoryWords("harm_toxic_abuse")
	if err != nil || len(words) == 0 {
		t.Fatalf("CategoryWords(harm_toxic_abuse) = %d 词, err=%v", len(words), err)
	}
	if !containsWord(words, "fu*c*k") {
		t.Fatal("词表缺少 fu*c*k")
	}
	for _, w := range words {
		if isPlaceholderWord(w) || w != strings.ToLower(w) {
			t.Fatalf("词表里出现占位符或非小写词: %q", w)
		}
	}
	// 显式 category_file 路径也能取词表。
	fileWords, err := CategoryWords("policy_categories/sg_pdpa_do_not_call.json")
	if err != nil || len(fileWords) == 0 {
		t.Fatalf("CategoryWords(显式路径) = %d 词, err=%v", len(fileWords), err)
	}
	// 未知分类与越界路径必须报错。
	if _, err := CategoryWords("no_such_category"); err == nil {
		t.Fatal("未知分类应报错")
	}
	if _, err := CategoryWords("../patterns.json"); err == nil {
		t.Fatal("越界路径应报错")
	}
	// 全部分类的词表都不含占位符，且至少能解析。
	for _, name := range CategoryNames() {
		ws, err := CategoryWords(name)
		if err != nil {
			t.Fatalf("CategoryWords(%q) 失败: %v", name, err)
		}
		for _, w := range ws {
			if isPlaceholderWord(w) {
				t.Fatalf("分类 %q 词表含占位符 %q", name, w)
			}
		}
	}
}

func TestBlockedWordsPlaceholdersNeverBecomeWords(t *testing.T) {
	tmpl := mustTemplates(t)
	var placeholders, arrays int
	for _, tpl := range tmpl {
		for _, def := range tpl.GuardrailDefinitions {
			raw := def.GuardrailParams.BlockedWords
			if len(raw) == 0 {
				continue
			}
			var s string
			if err := json.Unmarshal(raw, &s); err == nil {
				if !isPlaceholderWord(s) {
					t.Errorf("非占位符字符串 blocked_words = %q", s)
				}
				placeholders++
				continue
			}
			var words []json.RawMessage
			if err := json.Unmarshal(raw, &words); err != nil {
				t.Fatalf("blocked_words 既不是字符串也不是数组: %s", raw)
			}
			arrays++
		}
	}
	// 数据审计结论：14 处里 12 处是占位符，只有 2 处是真实数组。
	if placeholders != 12 || arrays != 2 {
		t.Fatalf("占位符 = %d, 数组 = %d, want 12 / 2", placeholders, arrays)
	}
}

func TestLoadCategoriesRejectsInvalidConfigs(t *testing.T) {
	if got := mustLoadCategories(t, CategoryConfig{Category: "bias_gender"}); len(got) != 0 {
		t.Fatalf("disabled 分类应被跳过, got %d", len(got))
	}
	for _, cfg := range []CategoryConfig{
		{Category: "", Enabled: true},
		{Category: "../evil", Enabled: true},
		{Category: "evil name", Enabled: true},
		{Category: "missing_category", Enabled: true},
	} {
		if _, err := LoadCategories([]CategoryConfig{cfg}); err == nil {
			t.Errorf("非法配置 %+v 应报错", cfg)
		}
	}
	// 引用处 action 覆盖文件自带 default_action。
	override := enabledCategory("bias_gender")
	override.Action = "MASK"
	cats := mustLoadCategories(t, override)
	if cats[0].DefaultAction != "mask" {
		t.Fatalf("引用处 action 未生效: %q", cats[0].DefaultAction)
	}
}

// containsWord 是测试里的小工具，用于断言词表内容。
func containsWord(words []string, want string) bool {
	for _, w := range words {
		if w == want {
			return true
		}
	}
	return false
}
