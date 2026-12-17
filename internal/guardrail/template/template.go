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

// Package template 把内嵌的 16 个预置策略模板映射成 AIGate 的 keyword 护栏。
//
// 边界（设计 §内置护栏规格 5、§6.3 模板路由）：
//   - 模板数据由 preset.PolicyTemplates() 提供原始字节，本包负责全部字段解释；
//   - 实例化在单个事务里批量落库：要么全建，要么整体回滚；产出恒 enabled=false
//     且不创建任何绑定，default_on 不生效（模板是「建议配置」，需管理员 review）；
//   - 命名冲突跳过并报告，不覆盖、不改名；mcp_security 定义不支持，跳过；
//   - 需要参数的两个模板在实例化时调两次 chat 模型生成三套竞品词表，
//     失败即显式失败并整体回滚。
package template

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/keyword" // 注册 keyword 类型，供配置校验复用
	"aigate/internal/guardrail/preset"
	"aigate/internal/model"
)

// 对外错误哨兵，供管理面映射 HTTP 状态码（错误文案统一为英文）。
var (
	// ErrUnknownTemplate 表示模板 id 不存在。
	ErrUnknownTemplate = errors.New("unknown policy template")
	// ErrInvalidParameter 表示必填参数缺失或不合法。
	ErrInvalidParameter = errors.New("invalid template parameter")
	// ErrEnrichment 表示 llm_enrichment 的两次 LLM 调用失败或结果为空：管理面返回 502。
	ErrEnrichment = errors.New("template llm enrichment failed")
	// ErrInstantiate 表示字段映射、配置校验或事务落库失败：管理面返回 500。
	ErrInstantiate = errors.New("template instantiation failed")
)

const (
	contentFilterKind = "content_filter"
	mcpSecurityKind   = "mcp_security"
	keywordKind       = "keyword"
	prebuiltType      = "prebuilt"
	regexType         = "regex"
	maxNameRunes      = 128
)

var (
	loadOnce sync.Once
	loaded   []policyTemplate
	loadErr  error
)

// load 首次调用时解析嵌入的模板数据；数据缺陷不做静默降级。
func load() ([]policyTemplate, error) {
	loadOnce.Do(func() {
		raw, err := preset.PolicyTemplates()
		if err != nil {
			loadErr = err
			return
		}
		loadErr = json.Unmarshal(raw, &loaded)
		if loadErr != nil {
			loadErr = fmt.Errorf("parse policy_templates.json: %w", loadErr)
		}
	})
	return loaded, loadErr
}

// loadTranslations 按语言读取并缓存展示字段覆盖（模板 id → 译文）。
// 没有覆盖文件的语言不进入缓存，避免按请求里的任意 lang 值无限增长。
func loadTranslations(lang string) (map[string]templateTranslation, error) {
	translationsMu.Lock()
	defer translationsMu.Unlock()
	if cached, ok := translations[lang]; ok {
		return cached, nil
	}
	raw, ok, err := preset.PolicyTemplatesLocalized(lang)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	var list []templateTranslation
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse policy template translations for %s: %w", lang, err)
	}
	byID := make(map[string]templateTranslation, len(list))
	for _, tr := range list {
		byID[tr.ID] = tr
	}
	translations[lang] = byID
	return byID, nil
}

// policyTemplate 是一个预置策略模板（policy_templates.json 顶层数组的一项）。
type policyTemplate struct {
	ID                   string          `json:"id"`
	Title                string          `json:"title"`
	Description          string          `json:"description"`
	Complexity           string          `json:"complexity"`
	Tags                 []string        `json:"tags"`
	EstimatedLatencyMS   int             `json:"estimated_latency_ms"`
	Guardrails           []string        `json:"guardrails"`
	GuardrailDefinitions []definition    `json:"guardrailDefinitions"`
	Parameters           []Parameter     `json:"parameters"`
	LLMEnrichment        *enrichmentSpec `json:"llm_enrichment"`
}

// Parameter 是模板的一个创建期参数（两个模板都只有必填的 brand_name）。
type Parameter struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Placeholder string `json:"placeholder"`
}

// templateTranslation 是某语言模板卡片展示字段的覆盖；不含护栏定义。
type templateTranslation struct {
	ID          string                 `json:"id"`
	Title       string                 `json:"title"`
	Description string                 `json:"description"`
	Complexity  string                 `json:"complexity"`
	Tags        []string               `json:"tags"`
	Parameters  []parameterTranslation `json:"parameters"`
}

type parameterTranslation struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder"`
}

var (
	translationsMu sync.Mutex
	translations   = map[string]map[string]templateTranslation{}
)

// enrichmentSpec 是模板顶层的 llm_enrichment 块；result_key 全仓无消费者，仅随数据保留。
type enrichmentSpec struct {
	Parameter string `json:"parameter"`
	Prompt    string `json:"prompt"`
	ResultKey string `json:"result_key"`
}

// definition 是模板里的一条护栏定义。
type definition struct {
	GuardrailName   string          `json:"guardrail_name"`
	GuardrailParams guardrailParams `json:"guardrail_params"`
	GuardrailInfo   map[string]any  `json:"guardrail_info"`
}

// guardrailParams 覆盖 policy_templates.json 里出现的全部 7 个键。
// default_on / on_violation 只出现在被跳过的 mcp_security 定义里。
type guardrailParams struct {
	Guardrail              string          `json:"guardrail"`
	Mode                   string          `json:"mode"`
	Patterns               []patternRef    `json:"patterns"`
	Categories             []categoryRef   `json:"categories"`
	BlockedWords           json.RawMessage `json:"blocked_words"`
	PatternRedactionFormat string          `json:"pattern_redaction_format"`
	DefaultOn              *bool           `json:"default_on"`
	OnViolation            string          `json:"on_violation"`
}

type patternRef struct {
	PatternType string `json:"pattern_type"`
	Name        string `json:"name"`
	Pattern     string `json:"pattern"`
	PatternName string `json:"pattern_name"`
	Action      string `json:"action"`
}

type categoryRef struct {
	Category          string `json:"category"`
	Enabled           bool   `json:"enabled"`
	Action            string `json:"action"`
	SeverityThreshold string `json:"severity_threshold"`
	CategoryFile      string `json:"category_file"`
}

type blockedWord struct {
	Keyword     string `json:"keyword"`
	Action      string `json:"action"`
	Description string `json:"description"`
}

// wordRule / patternRule / keywordConfig 是 keyword 护栏的配置形状，
// 字段集合必须与 keyword.Validate 的严格解码一致（多余的键会被拒绝）。
type wordRule struct {
	Value       string `json:"value"`
	Action      string `json:"action"`
	Description string `json:"description"`
}

type patternRule struct {
	Name   string `json:"name"`
	Regex  string `json:"regex"`
	Preset string `json:"preset"`
	Action string `json:"action"`
}

type keywordConfig struct {
	MaskTag    string            `json:"mask_tag,omitempty"`
	Words      []wordRule        `json:"words,omitempty"`
	Patterns   []patternRule     `json:"patterns,omitempty"`
	Categories []json.RawMessage `json:"categories,omitempty"`
}

// TemplateSummary 是 GET /admin/guardrails/templates 的一项。
type TemplateSummary struct {
	ID                 string      `json:"id"`
	Title              string      `json:"title"`
	Description        string      `json:"description"`
	Complexity         string      `json:"complexity"`
	Tags               []string    `json:"tags"`
	DefinitionCount    int         `json:"definition_count"`
	RequiresParameters bool        `json:"requires_parameters"`
	Parameters         []Parameter `json:"parameters,omitempty"`
	EstimatedLatencyMS int         `json:"estimated_latency_ms"`
	Available          bool        `json:"available"`
}

// SkippedDef 是实例化时被跳过的一条定义及其原因。
type SkippedDef struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// InstantiateResult 是批量实例化的逐条结果。
type InstantiateResult struct {
	Created []string     `json:"created"`
	Skipped []SkippedDef `json:"skipped"`
}

// List 返回全部模板在 lang 下的展示信息，顺序与内嵌数据一致；数据加载失败时返回 nil。
//
// 没有该语言的覆盖文件（或 lang 为空、en、未知值）时字段保持英文；覆盖只作用于展示字段。
//
// Available 为 false 表示模板含不支持的定义（mcp_security），实例化会跳过它。
func List(lang string) []TemplateSummary {
	templates, err := load()
	if err != nil {
		return nil
	}
	trs, err := loadTranslations(lang)
	if err != nil {
		return nil
	}
	out := make([]TemplateSummary, 0, len(templates))
	for _, t := range templates {
		out = append(out, summarize(t, trs[t.ID]))
	}
	return out
}

// summarize 把英文模板与该语言的展示字段覆盖合成摘要；覆盖字段为空时保留英文。
func summarize(t policyTemplate, tr templateTranslation) TemplateSummary {
	title, description, complexity := t.Title, t.Description, t.Complexity
	if tr.Title != "" {
		title = tr.Title
	}
	if tr.Description != "" {
		description = tr.Description
	}
	if tr.Complexity != "" {
		complexity = tr.Complexity
	}
	tags := append([]string(nil), t.Tags...)
	if len(tr.Tags) > 0 {
		tags = append([]string(nil), tr.Tags...)
	}
	params := append([]Parameter(nil), t.Parameters...)
	for i := range params {
		for _, pt := range tr.Parameters {
			if pt.Name != params[i].Name {
				continue
			}
			if pt.Label != "" {
				params[i].Label = pt.Label
			}
			if pt.Placeholder != "" {
				params[i].Placeholder = pt.Placeholder
			}
		}
	}
	return TemplateSummary{
		ID: t.ID, Title: title, Description: description, Complexity: complexity,
		Tags: tags, DefinitionCount: len(t.GuardrailDefinitions),
		RequiresParameters: len(t.Parameters) > 0, Parameters: params,
		EstimatedLatencyMS: t.EstimatedLatencyMS, Available: templateAvailable(t),
	}
}

func templateAvailable(t policyTemplate) bool {
	for _, d := range t.GuardrailDefinitions {
		if d.GuardrailParams.Guardrail != contentFilterKind {
			return false
		}
	}
	return true
}

// createGuardrailsFn 是批量落库入口；生产路径固定为 Store.CreateGuardrails（单事务）。
type createGuardrailsFn func(context.Context, []model.Guardrail) error

// Instantiate 按 id 实例化一个模板。
//
// params 提供模板顶层 parameters 的值（如 brand_name）；modelID 只对带
// llm_enrichment 的两个模板必填，复用裁判护栏的 ResolveChatModel 校验；
// prefix 逐字加在 guardrail_name 前，可用 name_prefix 避免与既有护栏撞名。
func Instantiate(
	ctx context.Context, store *model.Store, id string, params map[string]string, modelID uint, prefix string,
) (*InstantiateResult, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: model store is not configured", ErrInstantiate)
	}
	templates, err := load()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInstantiate, err)
	}
	var found *policyTemplate
	for i := range templates {
		if templates[i].ID == id {
			found = &templates[i]
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTemplate, id)
	}
	return instantiate(ctx, store, found, params, modelID, prefix, store.CreateGuardrails)
}

// instantiate 是 Instantiate 的可注入落库路径版本，供同包白盒测试制造事务中途失败。
func instantiate(
	ctx context.Context, store *model.Store, tmpl *policyTemplate, params map[string]string,
	modelID uint, prefix string, create createGuardrailsFn,
) (*InstantiateResult, error) {
	values, err := resolveParameters(tmpl, params)
	if err != nil {
		return nil, err
	}

	// enrichment 必须在落库之前完成：两次 LLM 调用任一失败即整体不创建，
	// 避免「护栏看起来已配置、词表却永远为空」的危险状态（设计 §内置护栏规格 5）。
	var lists *wordLists
	if tmpl.LLMEnrichment != nil {
		brand := values[tmpl.LLMEnrichment.Parameter]
		resolved, err := guardrail.ResolveChatModel(ctx, store, modelID)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve enrichment model: %w", ErrInvalidParameter, err)
		}
		lists, err = enrich(ctx, resolved, tmpl.LLMEnrichment.Prompt, brand)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrEnrichment, err)
		}
	}

	if utf8.RuneCountInString(prefix) > maxNameRunes {
		return nil, fmt.Errorf("%w: name_prefix exceeds %d characters", ErrInvalidParameter, maxNameRunes)
	}
	existing, err := store.ListGuardrails(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: list existing guardrails: %v", ErrInstantiate, err)
	}
	taken := make(map[string]bool, len(existing)+len(tmpl.GuardrailDefinitions))
	for i := range existing {
		taken[existing[i].Name] = true
	}
	impl, err := guardrail.Open(keywordKind, &guardrail.Deps{Store: store})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInstantiate, err)
	}

	result := &InstantiateResult{Created: []string{}, Skipped: []SkippedDef{}}
	rows := make([]model.Guardrail, 0, len(tmpl.GuardrailDefinitions))
	for i := range tmpl.GuardrailDefinitions {
		d := tmpl.GuardrailDefinitions[i]
		name := prefix + d.GuardrailName
		if utf8.RuneCountInString(name) > maxNameRunes {
			return nil, fmt.Errorf("%w: guardrail name %q exceeds %d characters", ErrInstantiate, name, maxNameRunes)
		}
		if d.GuardrailParams.Guardrail != contentFilterKind {
			result.Skipped = append(result.Skipped, SkippedDef{
				Name: name, Reason: "unsupported guardrail " + d.GuardrailParams.Guardrail,
			})
			continue
		}
		if taken[name] {
			result.Skipped = append(result.Skipped, SkippedDef{Name: name, Reason: "name already exists"})
			continue
		}
		cfg, hooks, err := buildConfig(&d, values, lists)
		if err != nil {
			return nil, fmt.Errorf("%w: definition %q: %v", ErrInstantiate, name, err)
		}
		// 所有配置都过一次 Kind.Validate：纯分类定义（46 处）由 fix-wiring 的
		// categories 分支接线（keyword.compileCategories + preset.ScanCategories）
		// 支持，Validate 已能接受 categories 作为唯一规则来源。跳过它只会让非法
		// 配置落库，等管理员启用后在 buildEntry 变 invalid → 全站 503。
		if err := impl.Validate(cfg); err != nil {
			return nil, fmt.Errorf("%w: definition %q has invalid keyword config: %v", ErrInstantiate, name, err)
		}
		encoded, err := json.Marshal(hooks)
		if err != nil {
			return nil, fmt.Errorf("%w: encode event_hooks: %v", ErrInstantiate, err)
		}
		rows = append(rows, model.Guardrail{
			Name: name, Kind: keywordKind, Enabled: false, EventHooks: string(encoded),
			Action: "block", FailureMode: "fail_closed", StreamMode: "observe",
			TimeoutMS: 5000, Config: string(cfg),
		})
		taken[name] = true
		result.Created = append(result.Created, name)
	}
	if len(rows) > 0 {
		if err := create(ctx, rows); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInstantiate, err)
		}
	}
	return result, nil
}

// resolveParameters 校验必填参数，并把 llm_enrichment 引用的参数一并归一。
func resolveParameters(tmpl *policyTemplate, params map[string]string) (map[string]string, error) {
	values := make(map[string]string, len(params)+1)
	for k, v := range params {
		values[k] = strings.TrimSpace(v)
	}
	for _, p := range tmpl.Parameters {
		if p.Required && values[p.Name] == "" {
			return nil, fmt.Errorf("%w: parameter %q is required", ErrInvalidParameter, p.Name)
		}
	}
	if tmpl.LLMEnrichment != nil && values[tmpl.LLMEnrichment.Parameter] == "" {
		return nil, fmt.Errorf("%w: parameter %q is required", ErrInvalidParameter, tmpl.LLMEnrichment.Parameter)
	}
	return values, nil
}

// buildConfig 把一条 guardrail_params 定义映射成 keyword 配置与事件钩子。
//
// 占位符替换先于字段映射：14 处 blocked_words 里 12 处是字符串占位符，
// 未替换的占位符绝不能当成真实词表（设计 §内置护栏规格 1）。
func buildConfig(d *definition, values map[string]string, lists *wordLists) (json.RawMessage, []string, error) {
	lp := d.GuardrailParams
	var hooks []string
	switch lp.Mode {
	case "pre_call", "post_call":
		hooks = []string{lp.Mode}
	default:
		return nil, nil, fmt.Errorf("unsupported mode %q", lp.Mode)
	}

	cfg := keywordConfig{MaskTag: lp.PatternRedactionFormat}
	for _, p := range lp.Patterns {
		action, err := ruleAction(p.Action)
		if err != nil {
			return nil, nil, fmt.Errorf("pattern %q: %v", p.PatternName, err)
		}
		switch p.PatternType {
		case prebuiltType:
			if p.PatternName == "" {
				return nil, nil, errors.New("prebuilt pattern has no pattern_name")
			}
			if _, ok := preset.Lookup(p.PatternName); !ok {
				return nil, nil, fmt.Errorf("unknown preset %q", p.PatternName)
			}
			cfg.Patterns = append(cfg.Patterns, patternRule{Preset: p.PatternName, Action: action})
		case regexType:
			cfg.Patterns = append(cfg.Patterns, patternRule{Name: p.Name, Regex: p.Pattern, Action: action})
		default:
			return nil, nil, fmt.Errorf("unsupported pattern_type %q", p.PatternType)
		}
	}
	words, err := resolveBlockedWords(d, values, lists)
	if err != nil {
		return nil, nil, err
	}
	// 目标定义的规则数上限：词表已在 capWordLists 按最紧的定义封顶，这里再按
	// 本定义已有的 patterns 数兜底，保证 words+patterns 不超过 500 条上限。
	if budget := maxKeywordRules - len(cfg.Patterns); budget < len(words) {
		if budget < 0 {
			budget = 0
		}
		words = words[:budget]
	}
	cfg.Words = words
	for _, c := range lp.Categories {
		action, err := ruleAction(c.Action)
		if err != nil {
			return nil, nil, fmt.Errorf("category %q: %v", c.Category, err)
		}
		entry := categoryRef{
			Category: c.Category, Enabled: c.Enabled, Action: action,
			SeverityThreshold: c.SeverityThreshold, CategoryFile: c.CategoryFile,
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil, nil, fmt.Errorf("encode category %q: %v", c.Category, err)
		}
		cfg.Categories = append(cfg.Categories, raw)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("encode keyword config: %v", err)
	}
	return raw, hooks, nil
}

// resolveBlockedWords 先按 guardrail_name 命中硬编码的「名字 → 词表」表，
// 再处理字符串占位符，最后替换数组里的 {{brand_name}}。
func resolveBlockedWords(d *definition, values map[string]string, lists *wordLists) ([]wordRule, error) {
	if lists != nil {
		if words, ok := lists.forGuardrail(d.GuardrailName); ok {
			return words, nil
		}
	}
	raw := d.GuardrailParams.BlockedWords
	if len(raw) == 0 {
		return nil, nil
	}
	var placeholder string
	if err := json.Unmarshal(raw, &placeholder); err == nil {
		if !strings.HasPrefix(placeholder, "{{") || !strings.HasSuffix(placeholder, "}}") {
			return nil, fmt.Errorf("blocked_words string %q is not a placeholder", placeholder)
		}
		if lists == nil {
			return nil, fmt.Errorf("blocked_words placeholder %q has no enrichment word list", placeholder)
		}
		words, ok := lists.forPlaceholder(placeholder)
		if !ok {
			return nil, fmt.Errorf("unknown blocked_words placeholder %q", placeholder)
		}
		return words, nil
	}
	var entries []blockedWord
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("decode blocked_words: %v", err)
	}
	out := make([]wordRule, 0, len(entries))
	for _, e := range entries {
		value := substitute(e.Keyword, values)
		if strings.Contains(value, "{{") {
			return nil, fmt.Errorf("blocked_words keyword %q has an unmatched placeholder", e.Keyword)
		}
		action, err := ruleAction(e.Action)
		if err != nil {
			return nil, fmt.Errorf("blocked word %q: %v", e.Keyword, err)
		}
		out = append(out, wordRule{
			Value: value, Action: action, Description: substitute(e.Description, values),
		})
	}
	return out, nil
}

// substitute 把 {{key}} 换成模板参数值；未知键保留原样，由调用方判定为硬错误。
func substitute(s string, values map[string]string) string {
	for k, v := range values {
		s = strings.ReplaceAll(s, "{{"+k+"}}", v)
	}
	return s
}

// ruleAction 把 BLOCK / MASK 折成 keyword 的规则级动作。
func ruleAction(s string) (string, error) {
	switch strings.ToUpper(s) {
	case "BLOCK":
		return "block", nil
	case "MASK":
		return "mask", nil
	default:
		return "", fmt.Errorf("unsupported action %q", s)
	}
}
