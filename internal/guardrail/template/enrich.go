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

package template

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"aigate/internal/guardrail"
	"aigate/internal/model"
)

// 模板实例化的创建期常量。
const (
	// maxCompetitorNames 是 MAX_COMPETITOR_NAMES；prompt 文案里的 30 只是请求的数量，
	// 不是本地上限。
	maxCompetitorNames = 100
	// competitorLLMTemperature 是 COMPETITOR_LLM_TEMPERATURE，两次调用都用 0.3。
	competitorLLMTemperature = 0.3
	// brandPlaceholder 是 llm_enrichment.prompt 里唯一的参数占位符。
	brandPlaceholder = "{{brand_name}}"
	// maxKeywordRules 是 keyword 配置的 words+patterns 合计上限（设计 §内置护栏规格 1）。
	// 设计偏离：500 上限优先于 §内置护栏规格 5 的「变体数本地不截断」——后者说的是
	// parseVariations 不按 3-5 截断 LLM 产出，而不是允许组装出超限的 keyword 配置；
	// 裁剪因此只发生在词表组装成配置这一步。
	maxKeywordRules = 500
	// brandComparisonWords 是 comparison 词表末尾的品牌级词条数。
	brandComparisonWords = 2
)

// competitorRecommendationPrefixes 是 recommendation 词表每个名字生成的前缀词条。
var competitorRecommendationPrefixes = []string{"try", "use", "switch to", "consider"}

// wordLists 是 llm_enrichment 产出的三套词表。
//
// 用硬编码的 guardrail 名 → 词表映射
// 替换定义里的 blocked_words；llm_enrichment.result_key 全仓无消费者，不能按它取结果。
type wordLists struct {
	competitors    []wordRule // competitors_blocked_words（竞品名 + 变体）
	recommendation []wordRule // competitor_recommendation_words
	comparison     []wordRule // competitor_comparison_words
}

// competitorWordListByGuardrail 是 guardrail 名到词表的固定映射。
var competitorWordListByGuardrail = map[string]int{
	"competitor-output-blocker":               0,
	"competitor-input-blocker":                0,
	"competitor-name-blocker":                 0,
	"competitor-name-input-blocker":           0,
	"competitor-name-output-blocker":          0,
	"competitor-recommendation-filter":        1,
	"competitor-recommendation-input-filter":  1,
	"competitor-recommendation-output-filter": 1,
	"competitor-comparison-filter":            2,
	"competitor-comparison-input-filter":      2,
	"competitor-comparison-output-filter":     2,
}

// competitorWordListByPlaceholder 把 12 处字符串占位符映射到同一张表的三套词表。
var competitorWordListByPlaceholder = map[string]int{
	"{{competitors_blocked_words}}":       0,
	"{{competitor_recommendation_words}}": 1,
	"{{competitor_comparison_words}}":     2,
}

func (l *wordLists) byIndex(which int) []wordRule {
	switch which {
	case 0:
		return l.competitors
	case 1:
		return l.recommendation
	default:
		return l.comparison
	}
}

// forGuardrail 按 definition 的 guardrail_name 取对应词表。
func (l *wordLists) forGuardrail(name string) ([]wordRule, bool) {
	which, ok := competitorWordListByGuardrail[name]
	if !ok {
		return nil, false
	}
	return l.byIndex(which), true
}

// forPlaceholder 按 blocked_words 的字符串占位符取对应词表。
func (l *wordLists) forPlaceholder(placeholder string) ([]wordRule, bool) {
	which, ok := competitorWordListByPlaceholder[placeholder]
	if !ok {
		return nil, false
	}
	return l.byIndex(which), true
}

// competitorChatRequest 是两次创建期 LLM 调用的 OpenAI 兼容请求体。
// 两次都带 temperature=0.3；模型名由 provider 注入。
//
// drop_params=True 是客户端侧 kwarg（让调用方自行
// 丢弃上游不支持的参数），永远不发给出站上游；AIGate 没有这套 kwarg 机制，
// 参数收敛由 guardrail.ResolveChatModel 选定 chat 模型承担，因此这里不发
// drop_params，也不把它编进出站 JSON：严格 OpenAI 兼容上游会对未知字段返回 400。
type competitorChatRequest struct {
	Messages    []competitorMessage `json:"messages"`
	Temperature float64             `json:"temperature"`
}

type competitorMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// variationsPrompt 是生成竞品名变体的 prompt：
// 变体数（3-5）由 prompt 控制，本地不截断。
const variationsPrompt = "For each company/brand name below, list 3-5 common misspellings, abbreviations, " +
	"and alternate names that people might type. Include typos, missing spaces, " +
	"wrong suffixes (e.g. 'Airlines' vs 'Airways' vs 'Airline'), and common shortcuts.\n\n" +
	"Names:\n%s\n\n" +
	"Return the result as one line per variation in the format:\n" +
	"OriginalName: variation1, variation2, variation3\n" +
	"Use the EXACT original name before the colon. No numbering, no extra text."

// enrich 执行两次 LLM 调用并产出三套词表。
//
// 有意偏离（设计 §1513 偏离清单）：两次调用都 except→return []/{}
// 会静默建出空词表护栏；AIGate 对任何一次失败或空结果都显式失败，由管理面
// 返回 502 并整体回滚，避免「看起来已配置却永远不命中」的危险状态。
func enrich(ctx context.Context, resolved *model.Resolved, promptTemplate, brand string) (*wordLists, error) {
	prompt := strings.ReplaceAll(promptTemplate, brandPlaceholder, brand)
	competitors, err := discoverCompetitors(ctx, resolved, prompt)
	if err != nil {
		return nil, err
	}
	if len(competitors) == 0 {
		return nil, errors.New("competitor discovery returned no names")
	}
	variations, err := generateCompetitorVariations(ctx, resolved, competitors)
	if err != nil {
		return nil, err
	}
	return capWordLists(buildWordLists(competitors, variations, brand)), nil
}

// capWordLists 在词表被组装成 keyword 配置之前按目标定义的规则数上限裁剪。
// 三套词表的规则数分别是 N、len(prefixes)*N、N+brandComparisonWords，最紧的是
// recommendation；由 maxKeywordRules 反推 N ≤ maxKeywordRules/len(prefixes)，
// 三套统一按同一批名字封顶，避免「某竞品只出现在 competitors、不出现在
// recommendation」的语义分叉。parseVariations 与 buildWordLists 均不动。
func capWordLists(lists *wordLists) *wordLists {
	names := maxKeywordRules / len(competitorRecommendationPrefixes)
	if len(lists.competitors) > names {
		lists.competitors = lists.competitors[:names]
	}
	if limit := names * len(competitorRecommendationPrefixes); len(lists.recommendation) > limit {
		lists.recommendation = lists.recommendation[:limit]
	}
	if limit := names + brandComparisonWords; len(lists.comparison) > limit {
		// 品牌级两条在末尾，裁剪时不能把它们丢掉。
		tail := lists.comparison[len(lists.comparison)-brandComparisonWords:]
		lists.comparison = append(append([]wordRule{}, lists.comparison[:names]...), tail...)
	}
	return lists
}

// chatCall 发出一次非流式的内部直连调用，返回首条回复文本。
func chatCall(ctx context.Context, resolved *model.Resolved, prompt string) (string, error) {
	body, err := json.Marshal(competitorChatRequest{
		Messages:    []competitorMessage{{Role: "user", Content: prompt}},
		Temperature: competitorLLMTemperature,
	})
	if err != nil {
		return "", fmt.Errorf("encode enrichment request: %w", err)
	}
	content, err := guardrail.CallChatModel(ctx, resolved, body)
	if err != nil {
		return "", fmt.Errorf("enrichment chat call failed: %w", err)
	}
	return content, nil
}

// discoverCompetitors 是第一次调用：用替换过 {{brand_name}} 的 llm_enrichment.prompt
// 让模型列出竞品名，按行清洗后取前 MAX_COMPETITOR_NAMES 个。
func discoverCompetitors(ctx context.Context, resolved *model.Resolved, prompt string) ([]string, error) {
	content, err := chatCall(ctx, resolved, prompt)
	if err != nil {
		return nil, err
	}
	return parseDiscovery(content), nil
}

// parseDiscovery 清洗发现阶段的逐行输出，取前 MAX_COMPETITOR_NAMES 个名字。
func parseDiscovery(raw string) []string {
	out := make([]string, 0, maxCompetitorNames)
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		name := cleanCompetitorLine(line)
		if name == "" {
			continue
		}
		out = append(out, name)
		if len(out) == maxCompetitorNames {
			break
		}
	}
	return out
}

// cleanCompetitorLine 去掉编号、项目符号与首尾空白。
func cleanCompetitorLine(line string) string {
	name := strings.TrimSpace(strings.Trim(strings.TrimSpace(line), ".-) "))
	if utf8.RuneCountInString(name) <= 1 {
		return ""
	}
	return name
}

// generateCompetitorVariations 是第二次调用：为每个竞品生成 3-5 个拼写错误、
// 缩写与别名，返回 规范名 → 变体列表 的映射。
func generateCompetitorVariations(
	ctx context.Context, resolved *model.Resolved, competitors []string,
) (map[string][]string, error) {
	capped := competitors
	if len(capped) > maxCompetitorNames {
		capped = capped[:maxCompetitorNames]
	}
	prompt := fmt.Sprintf(variationsPrompt, strings.Join(capped, "\n"))
	content, err := chatCall(ctx, resolved, prompt)
	if err != nil {
		return nil, err
	}
	variations := parseVariations(content, capped)
	if len(variations) == 0 {
		return nil, errors.New("competitor variation generation returned no usable variations")
	}
	return variations, nil
}

// parseVariations 解析 "OriginalName: v1, v2, ..." 行，规范名大小写不敏感，
// 与规范名相同的变体丢弃；变体数量完全由 prompt 控制，本地不截断。
func parseVariations(raw string, competitors []string) map[string][]string {
	canonical := make(map[string]string, len(competitors))
	for _, c := range competitors {
		canonical[strings.ToLower(c)] = c
	}
	out := make(map[string][]string, len(competitors))
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		c, ok := canonical[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			continue
		}
		values := make([]string, 0)
		for _, v := range strings.Split(rest, ",") {
			v = strings.TrimSpace(v)
			if v == "" || strings.EqualFold(v, c) {
				continue
			}
			values = append(values, v)
		}
		if len(values) > 0 {
			out[c] = values
		}
	}
	return out
}

// buildWordLists 构造三套词表：
// build_recommendation_blocked_words / build_comparison_blocked_words。
func buildWordLists(competitors []string, variations map[string][]string, brand string) *wordLists {
	lists := &wordLists{
		competitors:    []wordRule{},
		recommendation: []wordRule{},
		comparison:     []wordRule{},
	}
	for _, comp := range competitors {
		names := append([]string{comp}, variations[comp]...)
		for _, name := range names {
			desc := "Competitor: " + comp
			if name != comp {
				desc = "Competitor variation (" + comp + "): " + name
			}
			lists.competitors = append(lists.competitors, newCompetitorWord(name, desc))
			for _, prefix := range competitorRecommendationPrefixes {
				lists.recommendation = append(lists.recommendation,
					newCompetitorWord(prefix+" "+name, "Recommendation to competitor ("+comp+")"))
			}
			lists.comparison = append(lists.comparison,
				newCompetitorWord(name+" is better", "Unfavorable comparison ("+comp+")"))
		}
	}
	// 品牌级比较每个模板只需两条，不按竞品重复。
	lists.comparison = append(lists.comparison,
		newCompetitorWord("better than "+brand, "Unfavorable comparison"),
		newCompetitorWord(brand+" is worse", "Unfavorable comparison"))
	return lists
}

func newCompetitorWord(keyword, description string) wordRule {
	return wordRule{Value: keyword, Action: "block", Description: description}
}
