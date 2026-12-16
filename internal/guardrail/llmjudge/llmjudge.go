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

// Package llmjudge 实现 llm_judge 护栏：调用站点级 chat 模型按加权 criteria 评分，
// 语义见设计 §内置护栏规格 2。
//
// 边界与取舍：
//   - 只经 guardrail.ResolveChatModel + guardrail.CallChatModel 做内部直连，
//     不经数据面 handler、鉴权、配额与日志，天然不递归；
//   - 不分块，一次调用评完；request 取末尾连续 user 块，response 拼全部 texts；
//   - 两套 system prompt、三段 user prompt、字段名固定；
//   - overall_score 由模型自报、原样采信（缺失=100），本地不重算；
//   - 失败恒 fail-open，不提供 failure_mode 开关：调用失败、分数不可解析、
//     JSON 不可解析都返回 error，由引擎按 fail_open 落 error 动作并放行；
//   - 实例无可变状态（store 只读、配置每次解析），可被多请求并发共享。
package llmjudge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"aigate/internal/guardrail"
	"aigate/internal/model"
)

const (
	// defaultThreshold 是 overall_threshold 默认值。
	defaultThreshold = 80.0
	// defaultTimeout 是配置缺省时的调用侧超时；引擎另有一层 timeout_ms 上限。
	defaultTimeout = 10 * time.Second
	// weightTolerance 是权重和容差。
	weightTolerance = 0.5
	// maxReasoningRunes / maxCriterionNameRunes 限制写入 detail 的字符串长度：
	// 两者都是上游自报的不可信外部文本（设计 §安全要求 3）。
	maxReasoningRunes     = 256
	maxCriterionNameRunes = 128
	// minOverlapRunes 是判定「外部文本引用了原文片段」的窗口长度。
	// 出现任一原文 n-gram 就把整个字符串打码，不尝试只替换命中片段。
	minOverlapRunes = 8
	// maxAuditVerdicts 限制写进 detail 的 verdicts 条数，避免恶意上游撑爆审计行。
	maxAuditVerdicts = 128
	// redactedPlaceholder 用于擦掉 reasoning 里回显的原文。
	redactedPlaceholder = "[REDACTED]"
)

// 两套 system prompt，按裁判角色分别固定。
const (
	judgeSystemPromptRequest = `You are a quality judge. Evaluate the request against the criteria provided.
Judge the most recent user turn; treat earlier turns in the conversation only as context.
For each criterion, assign a score from 0 to 100 and provide concise reasoning.
Return ONLY valid JSON in this exact format:
{
  "verdicts": [
    {"criterion_name": "<name>", "score": <0-100>, "reasoning": "<one sentence>", "passed": <true|false>, "weight": <weight>}
  ],
  "overall_score": <weighted average 0-100>
}`
	judgeSystemPromptResponse = `You are a quality judge. Evaluate the assistant's response against the criteria provided.
For each criterion, assign a score from 0 to 100 and provide concise reasoning.
Return ONLY valid JSON in this exact format:
{
  "verdicts": [
    {"criterion_name": "<name>", "score": <0-100>, "reasoning": "<one sentence>", "passed": <true|false>, "weight": <weight>}
  ],
  "overall_score": <weighted average 0-100>
}`
)

// 三段 user prompt 的最后一段标题，按待评对象类型取值。
const (
	subjectLabelRequest  = "Latest request turn to evaluate"
	subjectLabelResponse = "Assistant response to evaluate"
)

func init() {
	guardrail.Register("llm_judge", func(deps *guardrail.Deps) guardrail.Kind {
		k := &kind{}
		if deps != nil {
			k.store = deps.Store
		}
		return k
	})
}

// kind 是 llm_judge 实现；唯一字段是装配期注入的只读 Store。
type kind struct {
	store *model.Store
}

var _ guardrail.Kind = (*kind)(nil)

// Name 见 guardrail.Kind。
func (*kind) Name() string { return "llm_judge" }

// SupportsMask 恒为 false：只支持 block 与 log。
func (*kind) SupportsMask() bool { return false }

// Validate 校验配置。未知字段必须拒绝（DisallowUnknownFields），与 Evaluate 共用
// 同一条 parseConfig 路径，保证「能保存的配置」与「运行时会执行的配置」一致。
func (*kind) Validate(cfg json.RawMessage) error {
	_, err := parseConfig(cfg)
	return err
}

// config 是 llm_judge 的配置形状（设计 §内置护栏规格 2）。
//
// model_id 指**上游** provider model（现表 provider_models，Task 11 改名 provider_models）：
// 裁判调用是站点级 model_id 直连、不经下游 service_models 名（设计裁决 38）。
type config struct {
	ModelID   uint        `json:"model_id"`
	Criteria  []criterion `json:"criteria"`
	Threshold *float64    `json:"threshold"`
	Timeout   string      `json:"timeout"`
	// FailureMode 只用于「写了即拒绝」：裁判恒 fail_open，没有这个开关。
	FailureMode *string `json:"failure_mode"`
}

// criterion 的字段名固定。
type criterion struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Weight      float64 `json:"weight"`
}

// judgeConfig 是解析后的配置。
type judgeConfig struct {
	modelID   uint
	criteria  []criterion
	threshold float64
	timeout   time.Duration
}

// parseConfig 反序列化并校验配置；Validate 与 Evaluate 共用。
func parseConfig(raw json.RawMessage) (*judgeConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: llm_judge config is empty", guardrail.ErrInvalidConfig)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: invalid llm_judge config: %v", guardrail.ErrInvalidConfig, err)
	}
	// 尾部多余的值同样是配置错误，不能被静默忽略。
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: invalid llm_judge config: unexpected trailing data", guardrail.ErrInvalidConfig)
	}
	if cfg.FailureMode != nil {
		return nil, fmt.Errorf("%w: llm_judge does not accept failure_mode", guardrail.ErrInvalidConfig)
	}
	if cfg.ModelID == 0 {
		return nil, fmt.Errorf("%w: model_id is required", guardrail.ErrInvalidConfig)
	}
	if len(cfg.Criteria) == 0 {
		return nil, fmt.Errorf("%w: llm_judge requires at least one criterion", guardrail.ErrInvalidConfig)
	}
	var total float64
	for i, c := range cfg.Criteria {
		if strings.TrimSpace(c.Name) == "" {
			return nil, fmt.Errorf("%w: criteria[%d].name is empty", guardrail.ErrInvalidConfig, i)
		}
		if strings.TrimSpace(c.Description) == "" {
			return nil, fmt.Errorf("%w: criteria[%d].description is empty", guardrail.ErrInvalidConfig, i)
		}
		if math.IsNaN(c.Weight) || math.IsInf(c.Weight, 0) || c.Weight < 0 {
			return nil, fmt.Errorf("%w: criteria[%d].weight must be a finite non-negative number", guardrail.ErrInvalidConfig, i)
		}
		total += c.Weight
	}
	// 权重只用于拼 prompt，不在本地加权计算分数；和必须是 100±0.5。
	if math.Abs(total-100) > weightTolerance {
		return nil, fmt.Errorf("%w: criterion weights must sum to 100 (got %g)", guardrail.ErrInvalidConfig, total)
	}

	threshold := defaultThreshold
	if cfg.Threshold != nil {
		threshold = *cfg.Threshold
	}
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		return nil, fmt.Errorf("%w: threshold must be finite", guardrail.ErrInvalidConfig)
	}
	timeout := defaultTimeout
	if cfg.Timeout != "" {
		d, err := time.ParseDuration(cfg.Timeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("%w: invalid timeout %q", guardrail.ErrInvalidConfig, cfg.Timeout)
		}
		timeout = d
	}
	return &judgeConfig{
		modelID: cfg.ModelID, criteria: cfg.Criteria,
		threshold: threshold, timeout: timeout,
	}, nil
}

// judgeRequest 是发给裁判模型的 OpenAI 兼容请求体。
// response_format 与 temperature 必须显式带上，不做 drop_params 式降级。
type judgeRequest struct {
	Messages       []judgeMessage    `json:"messages"`
	ResponseFormat map[string]string `json:"response_format"`
	Temperature    int               `json:"temperature"`
}

type judgeMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Evaluate 执行一次裁判判定。返回 error 表示护栏自身失败（引擎按 fail_open 落
// error 动作并放行），不是内容命中。
func (k *kind) Evaluate(
	ctx context.Context,
	in *guardrail.EvalInput,
	cfg json.RawMessage,
) (*guardrail.Verdict, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: llm_judge requires an eval input", guardrail.ErrInvalidConfig)
	}
	c, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	if k.store == nil {
		return nil, fmt.Errorf("%w: llm_judge requires a model store", guardrail.ErrGuardrailUnavailable)
	}
	inputType := "request"
	if in.InputType == "response" {
		inputType = "response"
	}
	text := textUnderReview(in, inputType)
	// 没有待评文本就原样放行，不发空调用。
	if text == "" {
		return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
	}

	resolved, err := guardrail.ResolveChatModel(ctx, k.store, c.modelID)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(judgeRequest{
		Messages: []judgeMessage{
			{Role: "system", Content: systemPrompt(inputType)},
			{Role: "user", Content: buildJudgePrompt(c.criteria, in.Messages, text, inputType)},
		},
		ResponseFormat: map[string]string{"type": "json_object"},
		Temperature:    0,
	})
	if err != nil {
		return nil, fmt.Errorf("encode llm_judge request: %w", err)
	}

	// 调用侧超时：provider 内部是 5 分钟硬编码，不包一层会把首字节拖死。
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	content, err := guardrail.CallChatModel(callCtx, resolved, body)
	if err != nil {
		return nil, fmt.Errorf("llm_judge call failed: %w", err)
	}
	result, err := parseJudgeVerdict(content)
	if err != nil {
		return nil, fmt.Errorf("llm_judge verdict parsing failed: %w", err)
	}

	// overall_score 由模型自报、原样采信：缺失等于 100（通过），不可解析按失败放行。
	score := float64(100)
	if raw, exists := result["overall_score"]; exists {
		v, ok := coerceOverallScore(raw)
		if !ok {
			return nil, fmt.Errorf("llm_judge returned an unparseable overall_score (failing open)")
		}
		score = math.Max(0, math.Min(100, v))
	}
	passed := score >= c.threshold

	verdicts := auditVerdicts(result["verdicts"], originalTexts(in))
	// eval_information 写进
	// guardrail_runs.detail，绝不含原文。同时平铺一份便于按字段检索。
	evalInfo := map[string]any{
		"overall_score": score,
		"passed":        passed,
		"judge_model":   resolved.ModelID,
		"threshold":     c.threshold,
		"verdicts":      verdicts,
	}
	detail := map[string]any{"eval_information": evalInfo}
	for key, value := range evalInfo {
		detail[key] = value
	}

	v := &guardrail.Verdict{
		Action: guardrail.ActionAllow,
		Score:  &score,
		Detail: detail,
	}
	if !passed {
		// 顶层 action 是本类型唯一的动作来源（设计 §动作优先级）：log 只记录不拦截，
		// block/省略则阻断（默认动作）。
		v.Action = guardrail.ActionBlock
		if in.Action == "log" {
			v.Action = guardrail.ActionFlag
		}
		v.Reason = fmt.Sprintf("LLM judge rejected %s: score below threshold", inputType)
	}
	return v, nil
}

// textUnderReview 按待评文本口径：
//   - response：全部 texts 用 \n 拼接；
//   - request：Messages 里末尾连续的一段 role=user 按顺序用 \n 拼接，
//     取不到（没有结构化视图或末尾不是 user）时回退到全部 texts。
func textUnderReview(in *guardrail.EvalInput, inputType string) string {
	if inputType == "response" {
		return strings.Join(in.Texts, "\n")
	}
	var block []string
	for i := len(in.Messages) - 1; i >= 0; i-- {
		if in.Messages[i].Role != "user" {
			break
		}
		if text := in.Messages[i].Content; text != "" {
			block = append(block, text)
		}
	}
	if len(block) == 0 {
		return strings.Join(in.Texts, "\n")
	}
	for i, j := 0, len(block)-1; i < j; i, j = i+1, j-1 {
		block[i], block[j] = block[j], block[i]
	}
	return strings.Join(block, "\n")
}

func systemPrompt(inputType string) string {
	if inputType == "response" {
		return judgeSystemPromptResponse
	}
	return judgeSystemPromptRequest
}

// buildJudgePrompt 拼三段 user prompt。
func buildJudgePrompt(
	criteria []criterion,
	messages []guardrail.Message,
	text, inputType string,
) string {
	lines := make([]string, 0, len(criteria))
	for _, c := range criteria {
		lines = append(lines, fmt.Sprintf("- %s (weight %g%%): %s", c.Name, c.Weight, c.Description))
	}
	var b strings.Builder
	b.WriteString("Criteria to evaluate:\n")
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n\n")

	conversation := make([]string, 0, len(messages))
	for _, m := range messages {
		conversation = append(conversation, strings.ToUpper(m.Role)+": "+m.Content)
	}
	joined := strings.Join(conversation, "\n")
	// input_type=response 时即使对话为空也保留该段。
	if joined != "" || inputType == "response" {
		b.WriteString("Conversation:\n")
		b.WriteString(joined)
		b.WriteString("\n\n")
	}
	if inputType == "response" {
		b.WriteString(subjectLabelResponse)
	} else {
		b.WriteString(subjectLabelRequest)
	}
	b.WriteString(":\n")
	b.WriteString(text)
	return b.String()
}

// parseJudgeVerdict 容忍 markdown 围栏与夹在散文里的 JSON，
// 但顶层必须是对象；不可解析按调用失败处理（fail-open）。
func parseJudgeVerdict(raw string) (map[string]any, error) {
	text := strings.TrimSpace(raw)
	if start := strings.Index(text, "```"); start >= 0 {
		inner := text[start+3:]
		if strings.HasPrefix(inner, "json") {
			inner = inner[len("json"):]
		}
		if end := strings.Index(inner, "```"); end >= 0 {
			text = strings.TrimSpace(inner[:end])
		}
	}
	var parsed map[string]any
	err := json.Unmarshal([]byte(text), &parsed)
	if err != nil {
		first, last := strings.Index(text, "{"), strings.LastIndex(text, "}")
		if first < 0 || last <= first {
			return nil, fmt.Errorf("judge response is not valid JSON: %w", err)
		}
		if err := json.Unmarshal([]byte(text[first:last+1]), &parsed); err != nil {
			return nil, fmt.Errorf("judge response is not valid JSON: %w", err)
		}
	}
	if parsed == nil {
		return nil, fmt.Errorf("judge response is not a JSON object")
	}
	return parsed, nil
}

// coerceOverallScore 对齐 Python float(judge_result.get("overall_score", 100))：
// 数字、数字字符串与布尔可解析，null / 对象 / 数组 / 非数字字符串不可解析。
func coerceOverallScore(v any) (float64, bool) {
	var score float64
	switch n := v.(type) {
	case float64:
		score = n
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		score = f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return 0, false
		}
		score = f
	case bool:
		if n {
			score = 1
		}
	default:
		return 0, false
	}
	return score, !math.IsNaN(score) && !math.IsInf(score, 0)
}

// originalTexts 汇总本次待评的原文，供审计细节擦除回显用（ Texts 与结构化视图都要收）。
func originalTexts(in *guardrail.EvalInput) []string {
	out := make([]string, 0, len(in.Texts)+len(in.Messages))
	out = append(out, in.Texts...)
	for _, m := range in.Messages {
		out = append(out, m.Content)
	}
	return out
}

// auditVerdicts 对 verdicts 做五字段白名单：string 统一截断并脱敏、score/weight
// 只收数值、passed 只收 bool。裁判模型是外部上游，未校验的 any 一律不得进
// Verdict.Detail（引擎会原样拷进 guardrail_runs.detail，设计 §安全要求 3）。
func auditVerdicts(raw any, inputs []string) []map[string]any {
	rows, _ := raw.([]any)
	if len(rows) > maxAuditVerdicts {
		rows = rows[:maxAuditVerdicts]
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, map[string]any{
			"criterion_name": auditString(m["criterion_name"], inputs, maxCriterionNameRunes),
			"score":          auditNumber(m["score"]),
			"reasoning":      auditString(m["reasoning"], inputs, maxReasoningRunes),
			"passed":         auditBool(m["passed"]),
			"weight":         auditNumber(m["weight"]),
		})
	}
	return out
}

// auditString 是所有进 detail 的字符串的唯一入口：先限长，再擦精确回显，
// 最后判「原文片段引用」——命中就把整个字段打码，绝不留下部分原文。
func auditString(v any, inputs []string, limit int) string {
	text, _ := v.(string)
	text = truncateRunes(text, limit)
	text = scrubInputs(text, inputs)
	if containsInputFragment(text, inputs) {
		return redactedPlaceholder
	}
	return text
}

// auditNumber 只接受有限数值；字符串、对象、数组等一律置 nil（JSON null）。
func auditNumber(v any) any {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil
		}
		return n
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return f
	default:
		return nil
	}
}

// auditBool 只接受 bool；其余置 nil，不把外部文本折成 false 误导审计。
func auditBool(v any) any {
	if b, ok := v.(bool); ok {
		return b
	}
	return nil
}

// scrubInputs 擦掉外部文本里精确回显的待评文本。
func scrubInputs(text string, inputs []string) string {
	for _, in := range inputs {
		if in != "" {
			text = strings.ReplaceAll(text, in, redactedPlaceholder)
		}
	}
	return text
}

// containsInputFragment 用定长 n-gram 反向查原文：外部文本已被 auditString 限长，
// 因此窗口数量有上界，而「只引用原文片段」也不会漏过精确整串替换。
func containsInputFragment(text string, inputs []string) bool {
	r := []rune(text)
	if len(r) < minOverlapRunes {
		return false
	}
	for i := 0; i+minOverlapRunes <= len(r); i++ {
		gram := string(r[i : i+minOverlapRunes])
		for _, in := range inputs {
			if in != "" && strings.Contains(in, gram) {
				return true
			}
		}
	}
	return false
}

// truncateRunes 按字符截断，避免把多字节 UTF-8 切成乱码。
func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}
