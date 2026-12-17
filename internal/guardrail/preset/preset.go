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

// Package preset 是网关内嵌的预置模式库：85 条预置
// 正则模式，以及 16 个预置策略模板与 60 个分类数据集。
//
// 边界（见 docs/plans/2026-12-14-guardrail-design.md §内置护栏规格 0）：
//   - 本包只负责加载预置数据、按名字解析 Matcher 并给出命中区间；不实现 keyword 护栏本身；
//   - 预置名与上游 patterns.json 的 name 逐字一致，便于对照上游更新；
//   - 数据在编译期由 go:embed 嵌入（精确模式），YAML 已在移植时一次性转成 JSON，
//     运行期不引入 YAML 依赖；convert.py 只随仓库分发、不参与构建。
package preset

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
)

// presetData 是模式库与策略模板，用精确模式嵌入：
// 不能写成 //go:embed .，否则会把 convert.py、LICENSE.third-party-data、README.md 与
// testdata/ 一并打进二进制（data_internal_test.go 对此有断言）。
//
//go:embed data/patterns.json data/policy_templates.json data/policy_templates_zh.json
var presetData embed.FS

// categoryData 是两处分类数据集，同样用精确模式嵌入。
//
//go:embed data/categories/*.json data/policy_categories/*.json
var categoryData embed.FS

// 两处分类数据集的目录名。分类数据分散在两个目录里
// （content_filter_data/categories 与 content_filter_data/policy_templates），
// 移植后统一成 JSON，目录名保持一致，运行时因此不需要再做路径映射。
const (
	// dataDir 是嵌入数据的根目录（相对包目录）。
	dataDir = "data"

	categoriesDir       = "categories"
	policyCategoriesDir = "policy_categories"
)

// Span 是一个命中区间，按 UTF-8 字节偏移给出，左闭右开。
type Span struct {
	Start int
	End   int
}

// Matcher 是预置模式的统一抽象。
type Matcher interface {
	// Name 返回预置名，与预置数据的 name 一致。
	Name() string
	// Category 返回分类（"PII Patterns" / "Credential Patterns" / ...），用于审计与展示。
	Category() string
	// DefaultAction 返回该预置自带的动作（如 "MASK" / "BLOCK"），空串表示由引用处决定。
	// 9 条模式自带动作：模式级动作在加载期就定死，优先于引用处配置。
	DefaultAction() string
	// Description 返回 patterns.json 的 description 原文，供 /kinds 与 /presets 展示。
	Description() string
	// Contextual 报告该预置是否带 keyword_pattern 上下文约束（21 条）。
	// 管理面与 WebUI 必须用它判定，不要再按具体实现类型名反射。
	Contextual() bool
	// FindAll 返回命中区间（字节偏移，左闭右开），按 Start 升序且互不重叠。
	// 实现必须并发安全：返回值每次都是新切片，不得复用内部缓冲。
	FindAll(text string) []Span
}

// builtin 是全部预置名的 Matcher 索引与排序后的名字列表，由 load 在首次调用时填充。
var (
	loadOnce       sync.Once
	loadErr        error
	matchersByName map[string]Matcher
	sortedNames    []string
)

// load 在首次调用时解析嵌入数据并构造全部 Matcher。
// 数据错误（JSON 非法、正则不可编译、同名重复）一律 panic：这属于构建期数据缺陷，
// 在进程启动时暴露优于运行期静默降级，与 guardrail.Register 重复注册 panic 同一口径。
func load() {
	loadOnce.Do(func() {
		matchersByName, sortedNames, loadErr = buildAll()
		if loadErr != nil {
			panic("preset: " + loadErr.Error())
		}
	})
}

// buildAll 解析数据并返回按名字索引的 Matcher 与已排序的名字列表。
func buildAll() (map[string]Matcher, []string, error) {
	entries, err := loadPatterns()
	if err != nil {
		return nil, nil, err
	}

	byName := make(map[string]Matcher, len(entries))
	for _, e := range entries {
		m, err := newMatcher(e)
		if err != nil {
			return nil, nil, err
		}
		if _, dup := byName[e.Name]; dup {
			return nil, nil, fmt.Errorf("duplicate preset name %q", e.Name)
		}
		byName[e.Name] = m
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	return byName, names, nil
}

// Lookup 按预置名取 Matcher；名字不存在时返回 false，不做模糊匹配或兜底。
func Lookup(name string) (Matcher, bool) {
	load()
	m, ok := matchersByName[name]
	return m, ok
}

// Names 返回全部预置名，按字典序排序。
func Names() []string {
	load()
	out := make([]string, len(sortedNames))
	copy(out, sortedNames)
	return out
}

// re2IncompatibleNames 是 85 条里 8 条 Go RE2 无法编译的模式：正则含负向先行/后行断言
// （`(?!` / `(?<!` / `(?<=`）。按 2026-12-14 裁决，这 8 条改写为「RE2 粗定位 + Go 边界校验」，
// 实现见 lookaround.go；名字在此集中声明，供三类模式的分类与数据校验共用。
var re2IncompatibleNames = []string{
	"us_ssn_no_dash",
	"openai_api_key",
	"anthropic_api_key",
	"gemini_api_key",
	"ipv6",
	"fr_phone",
	"uae_phone",
	"sg_phone",
}

// patternEntry 是 patterns.json 里的一条模式定义。
// 这里只声明数据校验与统计用得到的字段；Matcher 的构造见 re2.go / context.go / lookaround.go。
type patternEntry struct {
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Pattern        string `json:"pattern"`
	Category       string `json:"category"`
	Description    string `json:"description"`
	Action         string `json:"action"`
	KeywordPattern string `json:"keyword_pattern"`
	// AllowWordNumbers 用指针区分「键缺失」与「显式 false」：
	// 上游 21 条上下文型都写了这个键，但只有 nl_bsn_contextual 为 true，其余 20 条
	// 显式写 false。数据完整性测试要能同时断言「键出现 21」与「值为 true 的 1 条」，
	// 用 bool 会把两者混为一谈。nil 表示键缺失。
	AllowWordNumbers *bool `json:"allow_word_numbers"`
	HoldbackChars    int   `json:"streaming_holdback_chars"`
}

// patternsFile 是 patterns.json 的顶层结构。
type patternsFile struct {
	Patterns []patternEntry `json:"patterns"`
}

// templateFile 是 policy_templates.json 的顶层结构（顶层是数组）。
type templateFile []policyTemplate

// policyTemplate 只声明本包做数据校验需要的字段，其余字段留待模板实现解析。
type policyTemplate struct {
	ID                   string                `json:"id"`
	Title                string                `json:"title"`
	Guardrails           []string              `json:"guardrails"`
	Complexity           string                `json:"complexity"`
	GuardrailDefinitions []guardrailDefinition `json:"guardrailDefinitions"`
}

// guardrailDefinition 是模板里的一条护栏定义。
type guardrailDefinition struct {
	GuardrailName   string          `json:"guardrail_name"`
	GuardrailParams guardrailParams `json:"guardrail_params"`
	GuardrailInfo   map[string]any  `json:"guardrail_info"`
}

// guardrailParams 是护栏定义的参数块，只声明数据校验与统计需要的键。
type guardrailParams struct {
	Guardrail              string          `json:"guardrail"`
	Mode                   string          `json:"mode"`
	Patterns               []patternRef    `json:"patterns"`
	Categories             []categoryRef   `json:"categories"`
	BlockedWords           json.RawMessage `json:"blocked_words"`
	PatternRedactionFormat string          `json:"pattern_redaction_format"`
}

// patternRef 是模板里对模式的一次引用：prebuilt 引用预置名，regex 是自定义正则。
type patternRef struct {
	PatternType string `json:"pattern_type"`
	Name        string `json:"name"`
	Pattern     string `json:"pattern"`
	PatternName string `json:"pattern_name"`
	Action      string `json:"action"`
}

// categoryRef 是模板里对分类数据集的一次引用。
type categoryRef struct {
	Category          string `json:"category"`
	Enabled           bool   `json:"enabled"`
	Action            string `json:"action"`
	SeverityThreshold string `json:"severity_threshold"`
	CategoryFile      string `json:"category_file"`
}

// loadPatterns 读取并反序列化嵌入的 patterns.json。
func loadPatterns() ([]patternEntry, error) {
	raw, err := presetData.ReadFile(dataDir + "/patterns.json")
	if err != nil {
		return nil, fmt.Errorf("read patterns.json: %w", err)
	}
	var f patternsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse patterns.json: %w", err)
	}
	if len(f.Patterns) == 0 {
		return nil, fmt.Errorf("patterns.json contains no patterns")
	}
	return f.Patterns, nil
}

// loadTemplates 读取并反序列化嵌入的 policy_templates.json。
func loadTemplates() (templateFile, error) {
	raw, err := presetData.ReadFile(dataDir + "/policy_templates.json")
	if err != nil {
		return nil, fmt.Errorf("read policy_templates.json: %w", err)
	}
	var t templateFile
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("parse policy_templates.json: %w", err)
	}
	return t, nil
}

// loadCategoryNames 返回两处分类数据集的分类名（由文件名反推），各自按字典序排序。
//
// categories/ 下 32 个文件里 27 个是 YAML、5 个是 JSON，转换后统一成 <category>.json；
// policy_categories/ 下 28 个文件全部来自上游 content_filter_data/policy_templates/*.yaml。
func loadCategoryNames() (categories, policyCategories []string, err error) {
	read := func(dir string) ([]string, error) {
		entries, err := fs.ReadDir(categoryData, dataDir+"/"+dir)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", dir, err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			names = append(names, strings.TrimSuffix(e.Name(), path.Ext(e.Name())))
		}
		sort.Strings(names)
		return names, nil
	}
	if categories, err = read(categoriesDir); err != nil {
		return nil, nil, err
	}
	if policyCategories, err = read(policyCategoriesDir); err != nil {
		return nil, nil, err
	}
	return categories, policyCategories, nil
}

// resolveCategoryFile 定位一个分类引用对应的嵌入文件路径。
//
// 带 category_file 的引用在数据打包阶段已被归一化成相对路径
// （policy_categories/X.json 或 categories/X.json），这里只做存在性判断；
// 不带的按分类名去 categories/ 找同名文件——按分类名只搜
// categories/ 的行为一致（policy_templates/ 下只能通过显式 category_file 生效）。
func resolveCategoryFile(ref categoryRef) (string, bool) {
	if ref.CategoryFile != "" {
		embedded := dataDir + "/" + ref.CategoryFile
		if _, err := fs.Stat(categoryData, embedded); err == nil {
			return ref.CategoryFile, true
		}
		return "", false
	}
	candidate := dataDir + "/" + categoriesDir + "/" + ref.Category + ".json"
	if _, err := fs.Stat(categoryData, candidate); err == nil {
		return categoriesDir + "/" + ref.Category + ".json", true
	}
	return "", false
}

// LookupCategory 按分类名（嵌入文件名）取一份加载好的分类；名字不存在时返回 false。
// 单分类查询只用该文件自己的 exceptions，不套用跨分类的白名单合集。
func LookupCategory(name string) (Category, bool) {
	byName, _ := categoryRegistry()
	cat, ok := byName[name]
	return cat, ok
}

// CategoryNames 返回两处分类数据集里全部 60 个分类名，按字典序排序。
func CategoryNames() []string {
	_, names := categoryRegistry()
	out := make([]string, len(names))
	copy(out, names)
	return out
}

// CategoryWords 返回分类的有效词表，供 keyword 的 categories 分支接线使用。
// 参数可以是分类名，也可以是归一化后的 category_file 路径（如
// "policy_categories/sg_pdpa_do_not_call.json"）；
// 完整匹配语义（通配、边界、severity、exceptions）请用 LoadCategories + Category.Find。
func CategoryWords(category string) ([]string, error) {
	return categoryWordsFor(category)
}
