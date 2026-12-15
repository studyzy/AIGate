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

// 本文件实现分类数据集（设计 §前置调研结论 19、§内置护栏规格 1）。
//
// 数据是两处共 60 个 JSON 文件：categories/（32 个，含 5 个上游原生的
// harm_toxic_abuse 式数组）与 policy_categories/（28 个，上游
// content_filter_data/policy_templates/*.yaml 转 JSON）。三种数据形态统一成
// categoryMatcher：普通 keywords / always_block_keywords、条件式分类、phrase_patterns。
//
// 语义逐条按预置数据口径：
//   - severity_threshold（high/medium/low）在加载期过滤词条，数字 severity 4/3→high、2→medium、1→low；
//   - * 转成 .?（匹配 0 或 1 个字符），_ 是 re.escape 不转义的普通字符，不是通配；
//   - 单词加 Unicode 词边界，多词短语走子串；大小写不敏感（词表与文本都转小写）；
//   - exceptions 在 Find 最开始判定，命中即整体跳过，优先于 always-block；
//   - 命中按插入序返回第一条，不是最长、不是全部。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	severityLow              = "low"
	severityMedium           = "medium"
	severityHigh             = "high"
	defaultSeverityThreshold = severityMedium
	defaultCategoryAction    = "block"
	// scanCheckInterval 是正常小输入下检查 ctx.Err() 的间隔（按已扫正则/句子数）。
	scanCheckInterval = 64
	// scanCheckBytes 是两次 ctx.Err() 检查之间允许累计扫过的文本字节数。
	// 大输入下一条正则本身就可能耗几毫秒，固定间隔 64 条会拖到数百毫秒才发现
	// ctx 已取消；按文本长度反推间隔，等价于「每 N 个 regex 或每 M 字节」取更密者。
	scanCheckBytes = 64 << 10
)

// scanCheck 是扫描循环里的周期性取消检查，nil 表示不检查（单分类查询/词表接口）。
type scanCheck func() error

// checkScanProgress 按迭代次数与文本规模共同决定的间隔做一次检查。
// textLen 是该轮扫描的文本字节数；小输入保持 64 次的稀疏检查，大输入逐次检查。
func checkScanProgress(check scanCheck, i, textLen int) error {
	if check == nil {
		return nil
	}
	interval := scanCheckInterval
	if textLen > 0 {
		if byBytes := scanCheckBytes / textLen; byBytes < interval {
			interval = byBytes
		}
	}
	if interval < 1 {
		interval = 1
	}
	if i%interval == 0 {
		return check()
	}
	return nil
}

var (
	// sentenceTerminators 与上游 SENTENCE_TERMINATORS 一致：条件式分类按句判定。
	sentenceTerminators = regexp.MustCompile(`[.!?]+`)
	// categoryNamePattern 与上游 _load_categories 的防穿越校验一致。
	categoryNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

	// categoryRegexpCache 缓存原样转义后的词表正则。60 个分类文件里词表大量重复
	// （inherit_from 尤其明显），重复编译会让 46 处模板引用的加载变慢。
	// regexp.Regexp 并发只读安全，与 Matcher.FindAll 的并发要求一致。
	categoryRegexpCache sync.Map // map[string]*regexp.Regexp
)

// CategoryConfig 是一次分类引用，形状与 keyword 配置的 categories 项一致。
type CategoryConfig struct {
	Category          string `json:"category"`
	Enabled           bool   `json:"enabled"`
	Action            string `json:"action"`
	SeverityThreshold string `json:"severity_threshold"`
	CategoryFile      string `json:"category_file"`
}

// categoryMatcher 是分类内的一类匹配规则。
// find 返回该类规则的第一条命中；words 返回该类规则的实际词表，供分类词表接口使用。
type categoryMatcher interface {
	find(text string, check scanCheck) (hit, severity string, ok bool, err error)
	words() []string
}

// Category 是一份加载后的分类。
type Category struct {
	// Name 是引用处用的分类名（由嵌入文件名反推，与 category_file 的原始路径无关）。
	Name string
	// DefaultAction 是生效动作：引用处 action 优先于文件自带 default_action，
	// 与上游 category_action 一致，统一成小写便于接线到 guardrail.Action。
	DefaultAction string
	// Matchers 按上游扫描顺序排列：条件式 → phrase_patterns → always_block → keywords。
	Matchers []categoryMatcher
	// tiers 与 Matchers 一一对应，标出每个 matcher 属于哪一道全局扫描档位。
	// 分类文件缺某一类数据时 Matchers 不会占位，所以不能靠下标当档位。
	tiers []CategoryTier
	// exceptions 是生效的白名单。LoadCategories 用全部已加载分类的 exceptions 合集
	// （上游 all_exceptions）；单分类查询用该文件自己的 exceptions。
	exceptions []string
}

// CategoryTier 是上游全局扫描顺序的一档（设计 §内置护栏规格 1）。
// 46 处模板引用里 32 个是条件式文件，按分类逐个扫会把这些档位的优先级打乱。
type CategoryTier int

const (
	TierConditional CategoryTier = iota
	TierPhrase
	TierAlwaysBlock
	TierKeywords
)

// CategoryHit 是某档某分类的首条命中。只带元数据，不带命中词原文：
// 该结构会流进护栏裁决与事件，原文不能进审计链路（设计 §安全要求 3）。
type CategoryHit struct {
	// Category 是分类名，Index 是它在传入分类切片里的下标（动作由引用处按它取）。
	Category string
	Index    int
	Tier     CategoryTier
	Severity string
}

// ScanCategories 按上游全局优先级跨全部分类扫描一段文本：
// conditional → phrase_patterns → always_block_keywords → keywords，
// 每一档先按分类顺序逐条判定（不是按分类逐个把所有档跑完）。
// 返回每档每分类的首条命中，顺序即上游优先级；exceptions 命中时整体不命中。
//
// 分类匹配不返回区间（Find 只有 hit/severity/ok），因此本接口也不返回 Span，
// 调用方只能据此做 block/log，不能伪造 mask 的字节偏移。
//
// 本地纯 CPU 扫描不响应 ctx/引擎超时会让 fail_closed 下一个大请求拖住一核
// 远超 deadline，因此把 ctx 传进扫描并在每个匹配器的循环里周期性检查。
func ScanCategories(ctx context.Context, cats []Category, text string) ([]CategoryHit, error) {
	if len(cats) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	check := func() error { return ctx.Err() }
	// 与 LoadCategories 的 all_exceptions 一致：白名单优先于全部匹配档位。
	// LoadCategories 会把同一份合集挂到每个分类上，去重后只判一次，避免
	// 46 个分类 × 812 条例外的重复子串扫描。
	lower := strings.ToLower(text)
	seen := make(map[string]bool)
	for i := range cats {
		for j, exception := range cats[i].exceptions {
			if err := checkScanProgress(check, j, len(text)); err != nil {
				return nil, err
			}
			if exception == "" || seen[exception] {
				continue
			}
			seen[exception] = true
			if strings.Contains(lower, exception) {
				return nil, nil
			}
		}
	}
	var hits []CategoryHit
	for tier := TierConditional; tier <= TierKeywords; tier++ {
		for i := range cats {
			for j, m := range cats[i].Matchers {
				if m == nil || j >= len(cats[i].tiers) || cats[i].tiers[j] != tier {
					continue
				}
				if err := check(); err != nil {
					return nil, err
				}
				_, severity, ok, err := m.find(text, check)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				hits = append(hits, CategoryHit{
					Category: cats[i].Name, Index: i, Tier: tier, Severity: severity,
				})
				break // 该分类在该档只取首条命中，与 Category.Find 一致
			}
		}
	}
	return hits, nil
}

// IsPlaceholderWord 报告一个词是否是模板实例化期才替换的 {{...}} 占位符。
// keyword 的 words 与分类词表共用这一判定，未替换占位符不能当真实词表。
func IsPlaceholderWord(word string) bool { return isPlaceholderWord(word) }

// Find 返回本分类的第一条命中；exceptions 命中时整体不命中。
func (c *Category) Find(text string) (hit string, severity string, ok bool) {
	if c == nil {
		return "", "", false
	}
	lower := strings.ToLower(text)
	for _, exception := range c.exceptions {
		if exception != "" && strings.Contains(lower, exception) {
			return "", "", false
		}
	}
	for _, m := range c.Matchers {
		if m == nil {
			continue
		}
		hit, severity, ok, _ = m.find(text, nil)
		if ok {
			return hit, severity, true
		}
	}
	return "", "", false
}

// categoryKeyword 是一条词表词条；re 由 newKeywordMatcher 编译填充。
type categoryKeyword struct {
	word     string
	severity string
	re       *regexp.Regexp
}

// keywordMatcher 匹配 keywords / always_block_keywords 两类词表。
type keywordMatcher struct {
	keywords []categoryKeyword
}

// newKeywordMatcher 编译词表；空词与占位符不进入匹配器。
func newKeywordMatcher(words []categoryKeyword) *keywordMatcher {
	m := &keywordMatcher{}
	for _, w := range words {
		w.word = strings.ToLower(strings.TrimSpace(w.word))
		if w.word == "" || isPlaceholderWord(w.word) {
			continue
		}
		w.re = boundedRegexp(w.word, true)
		m.keywords = append(m.keywords, w)
	}
	return m
}

func (m *keywordMatcher) find(text string, check scanCheck) (hit, severity string, ok bool, err error) {
	lower := strings.ToLower(text)
	for i, w := range m.keywords {
		if err = checkScanProgress(check, i, len(text)); err != nil {
			return "", "", false, err
		}
		if w.re.MatchString(lower) {
			return w.word, w.severity, true, nil
		}
	}
	return "", "", false, nil
}

func (m *keywordMatcher) words() []string {
	out := make([]string, 0, len(m.keywords))
	for _, w := range m.keywords {
		out = append(out, w.word)
	}
	return out
}

// conditionalMatcher 实现 identifier_words + block_words 同句命中。
type conditionalMatcher struct {
	identifiers []string
	blockWords  []string
	// blockRE 与 blockWords 一一对应；多词短语为 nil（走子串匹配）。
	blockRE []*regexp.Regexp
}

func newConditionalMatcher(identifiers, blockWords []string) *conditionalMatcher {
	m := &conditionalMatcher{}
	for _, w := range identifiers {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" && !isPlaceholderWord(w) {
			m.identifiers = append(m.identifiers, w)
		}
	}
	for _, w := range blockWords {
		w = strings.ToLower(strings.TrimSpace(w))
		if w == "" || isPlaceholderWord(w) {
			continue
		}
		m.blockWords = append(m.blockWords, w)
		if strings.Contains(w, " ") {
			m.blockRE = append(m.blockRE, nil)
		} else {
			// 上游条件式分类用 re.escape（不把 * 转 .?）加 \b 边界。
			m.blockRE = append(m.blockRE, boundedRegexp(w, false))
		}
	}
	return m
}

func (m *conditionalMatcher) find(text string, check scanCheck) (hit, severity string, ok bool, err error) {
	for s, sentence := range sentenceTerminators.Split(text, -1) {
		if err = checkScanProgress(check, s, len(text)); err != nil {
			return "", "", false, err
		}
		sentence = strings.ToLower(strings.TrimSpace(sentence))
		if sentence == "" {
			continue
		}
		identifier := ""
		for _, w := range m.identifiers {
			if strings.Contains(sentence, w) {
				identifier = w
				break
			}
		}
		if identifier == "" {
			continue
		}
		for i, w := range m.blockWords {
			if err = checkScanProgress(check, i, len(sentence)); err != nil {
				return "", "", false, err
			}
			if m.blockRE[i] != nil {
				if !m.blockRE[i].MatchString(sentence) {
					continue
				}
			} else if !strings.Contains(sentence, w) {
				continue
			}
			return identifier + " + " + w, severityHigh, true, nil
		}
	}
	return "", "", false, nil
}

func (m *conditionalMatcher) words() []string { return m.blockWords }

// phraseMatcher 是正则式改写检测，命中严重度固定 high。
type phraseMatcher struct {
	patterns []struct {
		src string
		re  *regexp.Regexp
	}
}

func newPhraseMatcher(patterns []string) *phraseMatcher {
	m := &phraseMatcher{}
	for _, p := range patterns {
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			// 上游对非法 phrase pattern 记 warning 后跳过，不使整个分类加载失败。
			continue
		}
		m.patterns = append(m.patterns, struct {
			src string
			re  *regexp.Regexp
		}{src: p, re: re})
	}
	return m
}

func (m *phraseMatcher) find(text string, check scanCheck) (hit, severity string, ok bool, err error) {
	for i, p := range m.patterns {
		if err = checkScanProgress(check, i, len(text)); err != nil {
			return "", "", false, err
		}
		if p.re.MatchString(text) {
			return "phrase: " + p.src, severityHigh, true, nil
		}
	}
	return "", "", false, nil
}

func (m *phraseMatcher) words() []string { return nil }

// keywordPatternSource 实现上游 _keyword_to_regex_pattern：
// re.escape(keyword).replace(r"\*", ".?")。
// Python 的 re.escape 只转义 ASCII 特殊字符，字母/数字/下划线保持字面量；
// 因此 '_' 是普通字符，'*' 才是匹配 0 或 1 个字符的通配。
func keywordPatternSource(word string, wildcard bool) string {
	var b strings.Builder
	for _, r := range word {
		switch {
		case r == '*' && wildcard:
			b.WriteString(".?")
		case r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_'):
			b.WriteRune(r)
		case r < 0x80:
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// boundedRegexp 给单词补 Unicode 词边界。Go RE2 的 \b 只认 ASCII 词字符，
// 上游 Python \b 认 Unicode 字母/数字/下划线，故用字符类显式表达边界；
// 多词短语按上游规则走子串，不加边界。
func boundedRegexp(word string, wildcard bool) *regexp.Regexp {
	src := keywordPatternSource(word, wildcard)
	if strings.Contains(word, " ") {
		return cachedCategoryRegexp(src)
	}
	return cachedCategoryRegexp(`(?:^|[^\p{L}\p{N}_])` + src + `(?:$|[^\p{L}\p{N}_])`)
}

func cachedCategoryRegexp(src string) *regexp.Regexp {
	if cached, ok := categoryRegexpCache.Load(src); ok {
		return cached.(*regexp.Regexp)
	}
	re := regexp.MustCompile(src)
	actual, _ := categoryRegexpCache.LoadOrStore(src, re)
	return actual.(*regexp.Regexp)
}

// isPlaceholderWord 识别模板创建期才替换的 {{...}} 占位符；
// 未替换的占位符绝不能进入词表（设计 §内置护栏规格 1）。
func isPlaceholderWord(word string) bool {
	w := strings.TrimSpace(word)
	return strings.HasPrefix(w, "{{") && strings.Contains(w, "}}")
}

// severityRank / thresholdRank 实现上游 _should_apply_severity 的
// severity_order = {"low": 0, "medium": 1, "high": 2}：未知 severity 视为 low，
// 未知 threshold 视为 medium。
func severityRank(severity string) int {
	switch severity {
	case severityHigh:
		return 2
	case severityMedium:
		return 1
	default:
		return 0
	}
}

func thresholdRank(threshold string) int {
	switch strings.ToLower(threshold) {
	case severityHigh:
		return 2
	case severityLow:
		return 0
	default:
		return 1
	}
}

func shouldApplySeverity(severity, threshold string) bool {
	return severityRank(severity) >= thresholdRank(threshold)
}

// categoryFileData 是两种数据形态归一化后的分类定义。
type categoryFileData struct {
	Name                 string
	DefaultAction        string
	Keywords             []categoryKeyword
	AlwaysBlockKeywords  []categoryKeyword
	Exceptions           []string
	IdentifierWords      []string
	InheritFrom          string
	AdditionalBlockWords []string
	PhrasePatterns       []string
}

// categoryWord / categoryObject / categoryArrayEntry 是 JSON 数据的字段声明，
// 只声明分类匹配需要的字段。severity 用 RawMessage 兼容字符串与数字两种形态。
type categoryWord struct {
	Keyword  string          `json:"keyword"`
	Severity json.RawMessage `json:"severity"`
}

type categoryObject struct {
	CategoryName         string         `json:"category_name"`
	DefaultAction        string         `json:"default_action"`
	Keywords             []categoryWord `json:"keywords"`
	AlwaysBlockKeywords  []categoryWord `json:"always_block_keywords"`
	Exceptions           []string       `json:"exceptions"`
	IdentifierWords      []string       `json:"identifier_words"`
	InheritFrom          string         `json:"inherit_from"`
	AdditionalBlockWords []string       `json:"additional_block_words"`
	PhrasePatterns       []string       `json:"phrase_patterns"`
}

type categoryArrayEntry struct {
	Match    string          `json:"match"`
	Severity json.RawMessage `json:"severity"`
}

// loadCategoryFile 读取嵌入的分类文件并归一化成 categoryFileData。
func loadCategoryFile(rel string) (*categoryFileData, error) {
	raw, err := categoryData.ReadFile(dataDir + "/" + rel)
	if err != nil {
		return nil, fmt.Errorf("read category file %q: %w", rel, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("category file %q is empty", rel)
	}
	name := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	if trimmed[0] == '[' {
		return loadArrayCategoryFile(name, trimmed)
	}
	return loadObjectCategoryFile(name, trimmed)
}

// loadObjectCategoryFile 解析 YAML 转 JSON 的对象形态；上游的
// _load_category_file 对 YAML 走 CategoryConfig，severity 是字符串。
func loadObjectCategoryFile(name string, raw []byte) (*categoryFileData, error) {
	var obj categoryObject
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("parse category %q: %w", name, err)
	}
	d := &categoryFileData{
		Name:                 name,
		DefaultAction:        normalizeAction(obj.DefaultAction),
		Exceptions:           lowerNonEmpty(obj.Exceptions),
		IdentifierWords:      lowerNonEmpty(obj.IdentifierWords),
		InheritFrom:          obj.InheritFrom,
		AdditionalBlockWords: lowerNonEmpty(obj.AdditionalBlockWords),
		PhrasePatterns:       obj.PhrasePatterns,
	}
	if d.DefaultAction == "" {
		d.DefaultAction = defaultCategoryAction
	}
	for _, w := range obj.Keywords {
		d.Keywords = append(d.Keywords, categoryKeyword{
			word: strings.ToLower(w.Keyword), severity: stringSeverity(w.Severity, severityHigh),
		})
	}
	for _, w := range obj.AlwaysBlockKeywords {
		d.AlwaysBlockKeywords = append(d.AlwaysBlockKeywords, categoryKeyword{
			word: strings.ToLower(w.Keyword), severity: stringSeverity(w.Severity, severityHigh),
		})
	}
	return d, nil
}

// loadArrayCategoryFile 解析 harm_toxic_abuse 式的 JSON 数组：
// match 是管道交替式短语，severity 是 1-4 的数字，按 4/3→high、2→medium、1→low 映射；
// 上游对这种形态固定 default_action=BLOCK、exceptions=[]，逐条去重。
func loadArrayCategoryFile(name string, raw []byte) (*categoryFileData, error) {
	var entries []categoryArrayEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse category %q: %w", name, err)
	}
	d := &categoryFileData{Name: name, DefaultAction: defaultCategoryAction}
	seen := make(map[string]bool)
	for _, e := range entries {
		severity := numericSeverity(e.Severity)
		for _, phrase := range strings.Split(e.Match, "|") {
			phrase = strings.ToLower(strings.TrimSpace(phrase))
			if phrase == "" || seen[phrase] {
				continue
			}
			seen[phrase] = true
			d.Keywords = append(d.Keywords, categoryKeyword{word: phrase, severity: severity})
		}
	}
	return d, nil
}

func stringSeverity(raw json.RawMessage, fallback string) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.ToLower(s)
	}
	return fallback
}

func numericSeverity(raw json.RawMessage) string {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return severityMedium
	}
	switch n {
	case 4, 3:
		return severityHigh
	case 1:
		return severityLow
	default:
		return severityMedium
	}
}

func lowerNonEmpty(words []string) []string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			out = append(out, w)
		}
	}
	return out
}

func normalizeAction(action string) string { return strings.ToLower(strings.TrimSpace(action)) }

// filterKeywords 按阈值过滤词条，保留数据里的插入序。
func filterKeywords(words []categoryKeyword, threshold string) []categoryKeyword {
	out := make([]categoryKeyword, 0, len(words))
	for _, w := range words {
		if shouldApplySeverity(w.severity, threshold) {
			out = append(out, w)
		}
	}
	return out
}

// inheritedBlockWords 实现 _load_conditional_category 的 inherit_from：
// 去扩展名后用 find_category_file（只搜 categories/）定位，取满足阈值的 keywords。
func inheritedBlockWords(inheritFrom, threshold string) []string {
	base := strings.TrimSuffix(strings.TrimSuffix(inheritFrom, ".json"), ".yaml")
	if !categoryNamePattern.MatchString(base) {
		return nil
	}
	rel, ok := resolveCategoryFile(categoryRef{Category: base})
	if !ok {
		return nil
	}
	data, err := loadCategoryFile(rel)
	if err != nil {
		return nil
	}
	var out []string
	for _, w := range data.Keywords {
		if shouldApplySeverity(w.severity, threshold) {
			out = append(out, w.word)
		}
	}
	return out
}

// buildCategory 按引用配置从嵌入文件构造一份分类。
func buildCategory(cfg CategoryConfig, rel string) (Category, *categoryFileData, error) {
	data, err := loadCategoryFile(rel)
	if err != nil {
		return Category{}, nil, err
	}
	threshold := cfg.SeverityThreshold
	if threshold == "" {
		threshold = defaultSeverityThreshold
	}
	action := normalizeAction(cfg.Action)
	if action == "" {
		action = normalizeAction(data.DefaultAction)
	}
	if action == "" {
		action = defaultCategoryAction
	}
	cat := Category{
		Name:          cfg.Category,
		DefaultAction: action,
		exceptions:    append([]string(nil), data.Exceptions...),
	}
	add := func(tier CategoryTier, m categoryMatcher) {
		cat.Matchers = append(cat.Matchers, m)
		cat.tiers = append(cat.tiers, tier)
	}
	if len(data.IdentifierWords) > 0 && (data.InheritFrom != "" || len(data.AdditionalBlockWords) > 0) {
		blockWords := inheritedBlockWords(data.InheritFrom, threshold)
		blockWords = append(blockWords, data.AdditionalBlockWords...)
		add(TierConditional, newConditionalMatcher(data.IdentifierWords, blockWords))
	}
	if len(data.PhrasePatterns) > 0 {
		add(TierPhrase, newPhraseMatcher(data.PhrasePatterns))
	}
	if words := filterKeywords(data.AlwaysBlockKeywords, threshold); len(words) > 0 {
		add(TierAlwaysBlock, newKeywordMatcher(words))
	}
	if words := filterKeywords(data.Keywords, threshold); len(words) > 0 {
		add(TierKeywords, newKeywordMatcher(words))
	}
	return cat, data, nil
}

// resolveCategoryConfigFile 支持 category_file 显式路径与按分类名默认回退两种解析。
func resolveCategoryConfigFile(cfg CategoryConfig) (string, bool) {
	if cfg.CategoryFile != "" {
		return resolveCategoryFilePath(cfg.CategoryFile)
	}
	return resolveCategoryFile(categoryRef{Category: cfg.Category})
}

// resolveCategoryFilePath 先按归一化后的相对路径精确查找；找不到时按上游
// _resolve_category_file_path 的「逐步缩短后缀」思路，用文件名在两处目录里找
// 同名 .json，兼容模板原始长路径与 .yaml 后缀。路径始终限制在嵌入 FS 内。
func resolveCategoryFilePath(file string) (string, bool) {
	if !safeCategoryFilePath(file) {
		return "", false
	}
	if rel, ok := resolveCategoryFile(categoryRef{CategoryFile: file}); ok {
		return rel, true
	}
	base := strings.TrimSuffix(path.Base(file), path.Ext(file)) + ".json"
	if !fs.ValidPath(base) {
		return "", false
	}
	for _, dir := range []string{policyCategoriesDir, categoriesDir} {
		rel := dir + "/" + base
		if _, err := fs.Stat(categoryData, dataDir+"/"+rel); err == nil {
			return rel, true
		}
	}
	return "", false
}

func safeCategoryFilePath(file string) bool {
	return file != "" && !strings.HasPrefix(file, "/") && !strings.Contains(file, "..") &&
		!strings.Contains(file, "\\") && fs.ValidPath(file)
}

// LoadCategories 按配置顺序加载分类；disabled 跳过，非法名字或找不到文件直接报错。
// 返回值的 exceptions 是全部已加载分类的白名单合集，与上游 all_exceptions 一致。
func LoadCategories(configs []CategoryConfig) ([]Category, error) {
	cats := make([]Category, 0, len(configs))
	var allExceptions []string
	for _, cfg := range configs {
		if !cfg.Enabled {
			continue
		}
		if !categoryNamePattern.MatchString(cfg.Category) {
			return nil, fmt.Errorf("invalid category name %q", cfg.Category)
		}
		rel, ok := resolveCategoryConfigFile(cfg)
		if !ok {
			return nil, fmt.Errorf("category file not found for %q", cfg.Category)
		}
		cat, data, err := buildCategory(cfg, rel)
		if err != nil {
			return nil, fmt.Errorf("load category %q: %w", cfg.Category, err)
		}
		cats = append(cats, cat)
		allExceptions = append(allExceptions, data.Exceptions...)
	}
	for i := range cats {
		cats[i].exceptions = append([]string(nil), allExceptions...)
	}
	return cats, nil
}

var (
	categoryRegistryOnce    sync.Once
	categoryRegistryErr     error
	categoriesByName        map[string]Category
	sortedCategoryNamesList []string
)

// categoryRegistry 首次调用时解析两处全部 60 个分类文件；数据缺陷 panic，
// 与 load() 的构建期数据校验口径一致。
func categoryRegistry() (map[string]Category, []string) {
	categoryRegistryOnce.Do(func() {
		categoriesByName, sortedCategoryNamesList, categoryRegistryErr = buildCategoryRegistry()
		if categoryRegistryErr != nil {
			panic("preset: " + categoryRegistryErr.Error())
		}
	})
	return categoriesByName, sortedCategoryNamesList
}

func buildCategoryRegistry() (map[string]Category, []string, error) {
	categories, policyCategories, err := loadCategoryNames()
	if err != nil {
		return nil, nil, err
	}
	byName := make(map[string]Category, len(categories)+len(policyCategories))
	var names []string
	for _, group := range []struct {
		dir   string
		names []string
	}{{categoriesDir, categories}, {policyCategoriesDir, policyCategories}} {
		for _, name := range group.names {
			rel := group.dir + "/" + name + ".json"
			cat, _, err := buildCategory(CategoryConfig{
				Category: name, Enabled: true, SeverityThreshold: defaultSeverityThreshold,
			}, rel)
			if err != nil {
				return nil, nil, fmt.Errorf("parse %q: %w", rel, err)
			}
			byName[name] = cat
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return byName, names, nil
}

// categoryWordsFor 是 CategoryWords 的实现：接受分类名或显式 category_file 路径，
// 返回去重后的有效词表，供 keyword 的 categories 分支接线使用。
func categoryWordsFor(nameOrFile string) ([]string, error) {
	var rel, name string
	if strings.Contains(nameOrFile, "/") {
		if !safeCategoryFilePath(nameOrFile) {
			return nil, fmt.Errorf("invalid category file %q", nameOrFile)
		}
		file, ok := resolveCategoryFilePath(nameOrFile)
		if !ok {
			return nil, fmt.Errorf("category file not found %q", nameOrFile)
		}
		rel = file
		name = strings.TrimSuffix(path.Base(file), path.Ext(file))
	} else {
		name = strings.TrimSuffix(nameOrFile, ".json")
		if !categoryNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid category name %q", nameOrFile)
		}
		file, ok := resolveCategoryFile(categoryRef{Category: name})
		if !ok {
			// 便捷接口额外兼容 policy_categories/ 下的同名文件；
			// LoadCategories 的默认回退仍严格只搜 categories/。
			file = policyCategoriesDir + "/" + name + ".json"
			if _, err := fs.Stat(categoryData, dataDir+"/"+file); err != nil {
				return nil, fmt.Errorf("category file not found for %q", nameOrFile)
			}
		}
		rel = file
	}
	cat, _, err := buildCategory(CategoryConfig{
		Category: name, Enabled: true, SeverityThreshold: defaultSeverityThreshold,
	}, rel)
	if err != nil {
		return nil, err
	}
	return collectCategoryWords(cat), nil
}

// collectCategoryWords 按 matcher 顺序汇总词表，去重并跳过占位符。
func collectCategoryWords(cat Category) []string {
	var out []string
	seen := make(map[string]bool)
	for _, m := range cat.Matchers {
		if m == nil {
			continue
		}
		for _, w := range m.words() {
			if w == "" || isPlaceholderWord(w) || seen[w] {
				continue
			}
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}
