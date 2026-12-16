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
//

// Package decision 实现 decision_model 护栏：把每条 check 变成一道 predicate 提问，
// 经既有决策模型出站链路打分，按阈值执行 check 自带的 block / log 动作（设计 §内置护栏规格 3）。
//
// 边界：
//   - 出站只经 guardrail.ResolveDecisionModel 与 provider.GetDecisionProvider(...).Decide，
//     后者复用 internal/provider 的 SSRF 防护与上游超时链路；本包不构造裸 http.Client，
//     也不经数据面 handler 回环调用网关（§前置调研结论 2、§安全要求 1/12）；
//   - 不改写内容：SupportsMask 恒为 false，因此快照加载期允许 buffer（§6.4 类型白名单）；
//   - failure_mode 由引擎按 guardrails 表的列裁决（§失败策略优先级）：本实现把上游失败、
//     缺答案、拒答一律上报为 error，不自行放行；配置里出现该键只做取值校验；
//   - 并发安全：Kind 实例只有不可变的函数注入点与 Store 指针，Evaluate 的编译配置、
//     提问、概率累加器全部是请求内局部变量，实例被多请求共享时无共享写状态；
//   - detail 与 Reason 只放 check 名、概率与计数，绝不放待扫描原文（§安全要求 3）。
package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/provider"
)

// 配置约束与默认值（设计 §内置护栏规格 3）。
const (
	kindName = "decision_model"
	// maxChecks 与 provider.decision_convert.go 的 maxDecisionQuestions 一致。
	maxChecks = 128
	// defaultMaxInputChars / defaultTimeout / defaultThreshold 对应决策护栏的
	// max_input_chars=24000、配置示例 timeout="30s"、DecisionModelCheck.threshold=0.7。
	defaultMaxInputChars = 24000
	defaultTimeout       = 30 * time.Second
	defaultThreshold     = 0.7
	// chunkOverlapCap 是分块重叠上限；真实重叠为 min(2000, max_input_chars/4)。
	chunkOverlapCap = 2000
	// maxCheckNameRunes 防止管理员把超长文本塞进 check 名后经 detail / reason 外泄。
	maxCheckNameRunes = 128
	// maxReasonRunes 是裁决 reason 的长度上限（不回显上游或原文内容）。
	maxReasonRunes = 256
)

const (
	actionBlock = "block"
	actionLog   = "log"

	failureModeFailOpen   = "fail_open"
	failureModeFailClosed = "fail_closed"
)

func init() {
	guardrail.Register(kindName, func(deps *guardrail.Deps) guardrail.Kind {
		var store *model.Store
		if deps != nil {
			store = deps.Store
		}
		return &kind{
			store:       store,
			resolve:     guardrail.ResolveDecisionModel,
			providerFor: provider.GetDecisionProvider,
		}
	})
}

// kind 是 decision_model 护栏实现。resolve / providerFor 是注入点：生产由上面的
// 工厂装配，NewForTest 用它们注入 fake DecisionProvider 与内存中的 Resolved。
type kind struct {
	store       *model.Store
	resolve     func(context.Context, *model.Store, uint) (*model.Resolved, error)
	providerFor func(string) (provider.DecisionProvider, error)
}

var _ guardrail.Kind = (*kind)(nil)

// NewForTest 构造注入 fake DecisionProvider 的实例，供单测覆盖分块、概率聚合、
// 非 200 与拒答等路径，不依赖数据库与真实上游 HTTP。resolved 的类型仍需是决策协议，
// 因为模型类型校验属于本护栏的安全边界。
func NewForTest(dp provider.DecisionProvider, resolved *model.Resolved) guardrail.Kind {
	return &kind{
		resolve: func(context.Context, *model.Store, uint) (*model.Resolved, error) {
			if resolved == nil {
				return nil, errors.New("decision model is not resolved")
			}
			return resolved, nil
		},
		providerFor: func(string) (provider.DecisionProvider, error) {
			if dp == nil {
				return nil, errors.New("decision provider is nil")
			}
			return dp, nil
		},
	}
}

// Name 见 guardrail.Kind。
func (*kind) Name() string { return kindName }

// SupportsMask 恒为 false：只支持 block / log，运行时不会返回 ActionMask。
func (*kind) SupportsMask() bool { return false }

// Validate 校验配置。未知字段必须拒绝（DisallowUnknownFields），尾部多余值同样拒绝。
func (*kind) Validate(cfg json.RawMessage) error {
	_, err := parseConfig(cfg)
	return err
}

// compiledCheck 是一条校验过的 check。
type compiledCheck struct {
	name         string
	instructions string
	threshold    float64
	action       guardrail.Action
}

// compiledConfig 是一次 Evaluate 使用的配置快照。
type compiledConfig struct {
	modelID       uint
	checks        []compiledCheck
	maxInputChars int
	timeout       time.Duration
}

// config 是 decision_model 的配置形状；每个合法键必须在此显式声明。
//
// model_id 指**上游** provider model（现表 provider_models，Task 11 改名 provider_models）：
// 内部直连是站点级 model_id 直连、不经下游 service_models 名（设计裁决 38）。
type config struct {
	ModelID       uint          `json:"model_id"`
	Checks        []checkConfig `json:"checks"`
	MaxInputChars int           `json:"max_input_chars"`
	Timeout       string        `json:"timeout"`
	// FailureMode 由引擎按 DB 列裁决；这里接受并校验取值，避免「能保存」与「运行期」
	// 对同一份配置有不同理解（与 keyword 的口径一致）。
	FailureMode string `json:"failure_mode"`
}

// checkConfig 的 Threshold 用指针区分「未配置」（取 0.7）与「显式 0」。
type checkConfig struct {
	Name         string   `json:"name"`
	Instructions string   `json:"instructions"`
	Threshold    *float64 `json:"threshold"`
	Action       string   `json:"action"`
}

// parseConfig 反序列化并校验配置；Validate 与 Evaluate 共用同一条路径。
func parseConfig(raw json.RawMessage) (*compiledConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: decision_model config is empty", guardrail.ErrInvalidConfig)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: invalid decision_model config: %v", guardrail.ErrInvalidConfig, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: invalid decision_model config: unexpected trailing data", guardrail.ErrInvalidConfig)
	}

	if cfg.ModelID == 0 {
		return nil, fmt.Errorf("%w: model_id is required", guardrail.ErrInvalidConfig)
	}
	switch cfg.FailureMode {
	case "", failureModeFailOpen, failureModeFailClosed:
	default:
		return nil, fmt.Errorf("%w: invalid failure_mode %q", guardrail.ErrInvalidConfig, cfg.FailureMode)
	}
	if len(cfg.Checks) == 0 {
		return nil, fmt.Errorf("%w: decision_model config needs at least one check", guardrail.ErrInvalidConfig)
	}
	if len(cfg.Checks) > maxChecks {
		return nil, fmt.Errorf("%w: decision_model config has %d checks, limit is %d",
			guardrail.ErrInvalidConfig, len(cfg.Checks), maxChecks)
	}

	out := &compiledConfig{
		modelID:       cfg.ModelID,
		checks:        make([]compiledCheck, 0, len(cfg.Checks)),
		maxInputChars: cfg.MaxInputChars,
		timeout:       defaultTimeout,
	}
	if out.maxInputChars == 0 {
		out.maxInputChars = defaultMaxInputChars
	}
	if out.maxInputChars < 0 {
		return nil, fmt.Errorf("%w: max_input_chars must be positive", guardrail.ErrInvalidConfig)
	}
	if cfg.Timeout != "" {
		d, err := time.ParseDuration(cfg.Timeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("%w: invalid timeout %q", guardrail.ErrInvalidConfig, cfg.Timeout)
		}
		out.timeout = d
	}

	seen := make(map[string]struct{}, len(cfg.Checks))
	for i := range cfg.Checks {
		c := cfg.Checks[i]
		name := strings.TrimSpace(c.Name)
		if name == "" {
			return nil, fmt.Errorf("%w: checks[%d].name is empty", guardrail.ErrInvalidConfig, i)
		}
		if utf8.RuneCountInString(name) > maxCheckNameRunes {
			return nil, fmt.Errorf("%w: checks[%d].name exceeds %d characters",
				guardrail.ErrInvalidConfig, i, maxCheckNameRunes)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("%w: duplicate check name %q", guardrail.ErrInvalidConfig, name)
		}
		seen[name] = struct{}{}
		if strings.TrimSpace(c.Instructions) == "" {
			return nil, fmt.Errorf("%w: checks[%d].instructions is empty", guardrail.ErrInvalidConfig, i)
		}
		threshold := defaultThreshold
		if c.Threshold != nil {
			threshold = *c.Threshold
		}
		if threshold < 0 || threshold > 1 {
			return nil, fmt.Errorf("%w: checks[%d].threshold must be within [0,1], got %v",
				guardrail.ErrInvalidConfig, i, threshold)
		}
		action := c.Action
		if action == "" {
			action = actionBlock // 默认动作
		}
		var verdictAction guardrail.Action
		switch action {
		case actionBlock:
			verdictAction = guardrail.ActionBlock
		case actionLog:
			verdictAction = guardrail.ActionFlag
		default:
			return nil, fmt.Errorf("%w: checks[%d].action %q is not one of block, log",
				guardrail.ErrInvalidConfig, i, action)
		}
		out.checks = append(out.checks, compiledCheck{
			name:         name,
			instructions: c.Instructions,
			threshold:    threshold,
			action:       verdictAction,
		})
	}
	return out, nil
}

// Evaluate 逐条扫描文本、分块发出决策调用，再按 check 的最大概率给出裁决。
//
// 失败一律返回 error，由引擎按该护栏的 failure_mode 裁决（默认 fail_closed）：
// 配置错、模型不可用、Decide 出错、StatusCode != 200、答案缺失或拒答都走这条通道。
func (k *kind) Evaluate(ctx context.Context, in *guardrail.EvalInput, cfgRaw json.RawMessage) (*guardrail.Verdict, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: decision_model guardrail requires an eval input", guardrail.ErrInvalidConfig)
	}
	cfg, err := parseConfig(cfgRaw)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	resolved, err := k.resolve(ctx, k.store, cfg.modelID)
	if err != nil {
		return nil, fmt.Errorf("resolve decision model %d: %w", cfg.modelID, err)
	}
	if resolved == nil {
		return nil, fmt.Errorf("resolve decision model %d: nil result", cfg.modelID)
	}
	// 防御性复核：ResolveDecisionModel 已校验 Enabled 与决策协议类型，
	// 但 GetDecisionProvider 只按 model_type 分发，这里再钉住一次，避免护栏错发到 chat 模型。
	if !provider.IsDecisionModelType(resolved.ModelType) {
		return nil, fmt.Errorf("%w: model %d is not a decision model type (%q)",
			guardrail.ErrInvalidConfig, cfg.modelID, resolved.ModelType)
	}
	dp, err := k.providerFor(resolved.ModelType)
	if err != nil {
		return nil, fmt.Errorf("get decision provider: %w", err)
	}
	if dp == nil {
		return nil, errors.New("decision provider is nil")
	}

	questions := make([]provider.DecisionQuestion, len(cfg.checks))
	for i, c := range cfg.checks {
		questions[i] = provider.DecisionQuestion{
			Type:         provider.DecisionPredicate,
			Name:         c.name,
			Instructions: c.instructions,
		}
	}
	maxProb := make([]float64, len(cfg.checks))
	seen := make([]bool, len(cfg.checks))
	chunkCount := 0

	for _, text := range in.Texts {
		// 空白文本没有可判定的内容，跳过。
		if strings.TrimSpace(text) == "" {
			continue
		}
		for _, chunk := range chunkText(text, cfg.maxInputChars) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// State 是待扫描文本（分块）的 JSON 字符串；OpenAI 侧会被解成 input，
			// System One 侧会被解成 state。
			state, err := json.Marshal(chunk)
			if err != nil {
				return nil, fmt.Errorf("encode decision state: %w", err)
			}
			req := &provider.DecisionRequest{
				Model:     resolved.ModelID,
				State:     state,
				Questions: questions,
			}
			// Decide 内部固定 2 分钟超时且不带 timeout 参数，必须在调用侧收紧。
			callCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
			result, err := dp.Decide(callCtx, resolved.APIKey, resolved.URL, resolved.ModelID, req, nil)
			cancel()
			chunkCount++
			if err != nil {
				return nil, fmt.Errorf("decision model call failed: %w", err)
			}
			// 非 200 时 provider 返回 err == nil 且 Resp == nil，只看 err 会把 4xx/5xx 当成功。
			if result == nil || result.StatusCode != http.StatusOK || result.Resp == nil {
				status := 0
				if result != nil {
					status = result.StatusCode
				}
				return nil, fmt.Errorf("decision model call returned status %d", status)
			}
			if err := aggregate(cfg.checks, result.Resp.Answers, maxProb, seen); err != nil {
				return nil, err
			}
		}
	}
	if chunkCount == 0 {
		return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
	}
	for i, ok := range seen {
		if !ok {
			return nil, fmt.Errorf("decision model call returned no answer for check %q", cfg.checks[i].name)
		}
	}

	var blocked, flagged, hits []string
	decisive := 0.0
	for i, c := range cfg.checks {
		if maxProb[i] < c.threshold {
			continue
		}
		hits = append(hits, c.name)
		if c.action == guardrail.ActionBlock {
			blocked = append(blocked, c.name)
			if maxProb[i] > decisive {
				decisive = maxProb[i]
			}
		} else {
			flagged = append(flagged, c.name)
		}
	}
	if len(blocked) == 0 {
		decisive = 0
		for i, c := range cfg.checks {
			if c.action == guardrail.ActionFlag && maxProb[i] >= c.threshold && maxProb[i] > decisive {
				decisive = maxProb[i]
			}
		}
	}

	probabilities := make(map[string]float64, len(cfg.checks))
	overall := 0.0
	for i, c := range cfg.checks {
		probabilities[c.name] = maxProb[i]
		if maxProb[i] > overall {
			overall = maxProb[i]
		}
	}
	verdict := &guardrail.Verdict{
		Action:     guardrail.ActionAllow,
		Categories: hits,
		Detail: map[string]any{
			"checks":          hits,
			"probabilities":   probabilities,
			"chunk_count":     chunkCount,
			"max_probability": overall,
		},
	}
	switch {
	case len(blocked) > 0:
		verdict.Action = guardrail.ActionBlock
		verdict.Reason = truncateReason(fmt.Sprintf(
			"decision model guardrail blocked content: check %q reached its threshold", blocked[0]))
		verdict.Score = &decisive
	case len(flagged) > 0:
		verdict.Action = guardrail.ActionFlag
		verdict.Reason = truncateReason(fmt.Sprintf(
			"decision model guardrail flagged content: check %q reached its threshold", flagged[0]))
		verdict.Score = &decisive
	}
	return verdict, nil
}

// aggregate 把一次调用的答案解析成各 check 的概率，并跨分块取最大值。
// 任何一条 check 缺答案、类型不对或拒答都按护栏失败上报（由 failure_mode 裁决）。
func aggregate(
	checks []compiledCheck,
	answers []provider.DecisionAnswer,
	maxProb []float64,
	seen []bool,
) error {
	byName := make(map[string]provider.DecisionAnswer, len(answers))
	for _, a := range answers {
		if _, dup := byName[a.Name]; !dup {
			byName[a.Name] = a
		}
	}
	for i, c := range checks {
		a, ok := byName[c.name]
		if !ok {
			return fmt.Errorf("decision model call returned no answer for check %q", c.name)
		}
		if a.Refused {
			return fmt.Errorf("decision model refused to answer check %q", c.name)
		}
		p := a.Probability
		if p == nil {
			p = a.Noul // System One 的 noul 与 predicate 概率同义
		}
		if a.Type != provider.DecisionPredicate || p == nil {
			return fmt.Errorf("decision model call returned no predicate probability for check %q", c.name)
		}
		if !seen[i] || *p > maxProb[i] {
			maxProb[i] = *p
			seen[i] = true
		}
	}
	return nil
}

// chunkText 按固定块长与重叠分块：块长 maxChars，重叠
// min(2000, maxChars/4)，步长 maxChars - 重叠恒为正（小 max_input_chars 也不会死循环）。
// 用 rune 切分，避免非 ASCII 文本被切成非法 UTF-8。
func chunkText(text string, maxChars int) []string {
	runes := []rune(text)
	if len(runes) <= maxChars {
		return []string{text}
	}
	overlap := maxChars / 4
	if overlap > chunkOverlapCap {
		overlap = chunkOverlapCap
	}
	step := maxChars - overlap
	var out []string
	for start := 0; start < len(runes)-maxChars+step; start += step {
		end := start + maxChars
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, string(runes[start:end]))
	}
	return out
}

// truncateReason 把裁决 reason 限长；它只含 check 名等配置内容，不放上游文本。
func truncateReason(reason string) string {
	if utf8.RuneCountInString(reason) <= maxReasonRunes {
		return reason
	}
	return string([]rune(reason)[:maxReasonRunes])
}
