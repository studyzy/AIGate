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

// Package decision_test 以黑盒方式测试 decision_model 护栏：只经注册表与
// NewForTest 注入的 fake DecisionProvider，依赖 guardrail 契约层的导出接口。
package decision_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/guardrail"
	"aigate/internal/guardrail/decision"
	"aigate/internal/model"
	"aigate/internal/protocol"
	"aigate/internal/provider"
)

// ---------------------------------------------------------------------------
// 夹具：fake DecisionProvider
// ---------------------------------------------------------------------------

type fakeCall struct {
	apiKey        string
	apiBase       string
	model         string
	state         string
	questions     []provider.DecisionQuestion
	customHeaders map[string]string
	deadline      time.Time
	hasDeadline   bool
}

// fakeProvider 是可编程的 provider.DecisionProvider；decide 为 nil 时按默认
// probabilities 返回全部分 check 的答案。
type fakeProvider struct {
	mu            sync.Mutex
	calls         []fakeCall
	decide        func(n int, ctx context.Context, req *provider.DecisionRequest, headers map[string]string) (*provider.DecisionResult, error)
	probabilities map[string]float64
}

var _ provider.DecisionProvider = (*fakeProvider)(nil)

func (*fakeProvider) Format() protocol.DecisionFormat { return protocol.FormatOpenAIDecisions }

func (f *fakeProvider) Decide(
	ctx context.Context,
	apiKey, apiBase, model string,
	req *provider.DecisionRequest,
	customHeaders map[string]string,
) (*provider.DecisionResult, error) {
	var text string
	if err := json.Unmarshal(req.State, &text); err != nil {
		text = string(req.State)
	}
	deadline, hasDeadline := ctx.Deadline()
	headers := make(map[string]string, len(customHeaders))
	for k, v := range customHeaders {
		headers[k] = v
	}
	call := fakeCall{
		apiKey:        apiKey,
		apiBase:       apiBase,
		model:         model,
		state:         text,
		questions:     append([]provider.DecisionQuestion(nil), req.Questions...),
		customHeaders: headers,
		deadline:      deadline,
		hasDeadline:   hasDeadline,
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	n := len(f.calls)
	fn := f.decide
	probs := f.probabilities
	f.mu.Unlock()

	if fn != nil {
		return fn(n-1, ctx, req, customHeaders)
	}
	answers := make([]provider.DecisionAnswer, 0, len(req.Questions))
	for _, q := range req.Questions {
		p := probs[q.Name]
		answers = append(answers, predicateAnswer(q.Name, p))
	}
	return decisionResult(answers...), nil
}

func (f *fakeProvider) recorded() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

func predicateAnswer(name string, p float64) provider.DecisionAnswer {
	return provider.DecisionAnswer{Type: provider.DecisionPredicate, Name: name, Probability: &p}
}

func decisionResult(answers ...provider.DecisionAnswer) *provider.DecisionResult {
	return &provider.DecisionResult{
		StatusCode: http.StatusOK,
		Resp:       &provider.DecisionResponse{Answers: answers},
	}
}

type check struct {
	Name         string  `json:"name"`
	Instructions string  `json:"instructions"`
	Threshold    float64 `json:"threshold"`
	Action       string  `json:"action"`
}

func configJSON(t *testing.T, checks []check, maxInputChars int, timeout string) string {
	t.Helper()
	return configJSONForModel(t, 21, checks, maxInputChars, timeout)
}

// configJSONForModel 用真实的 ai_model up 行 id 构造配置，供集成用例经 Store 取数。
func configJSONForModel(t *testing.T, modelID uint, checks []check, maxInputChars int, timeout string) string {
	t.Helper()
	m := map[string]any{"model_id": modelID, "checks": checks}
	if maxInputChars != 0 {
		m["max_input_chars"] = maxInputChars
	}
	if timeout != "" {
		m["timeout"] = timeout
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return string(b)
}

func defaultChecks() []check {
	return []check{{Name: "abuse", Instructions: "是否索要攻击步骤", Threshold: 0.7, Action: "block"}}
}

func defaultConfig(t *testing.T) string {
	t.Helper()
	return configJSON(t, defaultChecks(), 24000, "30s")
}

// defaultResolved 是 fake 决策模型：类型为 OpenAI Decisions 协议。
func defaultResolved() *model.Resolved {
	return &model.Resolved{
		ProviderModelID: 21,
		ModelID:         "decider-1",
		ModelType:       protocol.TypeOpenAIDecisions,
		URL:             "http://127.0.0.1:1/v1",
		APIKey:          "decider-secret",
	}
}

func newKind(t *testing.T, f *fakeProvider) guardrail.Kind {
	t.Helper()
	return decision.NewForTest(f, defaultResolved())
}

func evalInput(texts ...string) *guardrail.EvalInput {
	units := make([]guardrail.TextUnit, len(texts))
	for i, text := range texts {
		units[i] = guardrail.TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text}
	}
	return &guardrail.EvalInput{
		Texts:     texts,
		Units:     units,
		Event:     guardrail.EventPreCall,
		Route:     "chat.completions",
		InputType: "request",
	}
}

func evaluate(t *testing.T, k guardrail.Kind, cfg string, texts ...string) (*guardrail.Verdict, error) {
	t.Helper()
	return k.Evaluate(context.Background(), evalInput(texts...), json.RawMessage(cfg))
}

func mustEvaluate(t *testing.T, k guardrail.Kind, cfg string, texts ...string) *guardrail.Verdict {
	t.Helper()
	v, err := evaluate(t, k, cfg, texts...)
	if err != nil {
		t.Fatalf("Evaluate 不应失败: %v", err)
	}
	if v == nil {
		t.Fatal("Evaluate 返回 nil Verdict")
	}
	return v
}

// ---------------------------------------------------------------------------
// 契约与配置校验
// ---------------------------------------------------------------------------

func TestKindContract(t *testing.T) {
	k, err := guardrail.Open("decision_model", nil)
	if err != nil {
		t.Fatalf("Open(decision_model) 失败: %v", err)
	}
	if k.Name() != "decision_model" {
		t.Errorf("Name() = %q, want decision_model", k.Name())
	}
	// 不改写响应内容 → SupportsMask 必须为 false，快照加载期才允许 buffer（§6.4 类型白名单）。
	if k.SupportsMask() {
		t.Error("decision_model 只支持 block/log，SupportsMask() 必须为 false")
	}
	found := false
	for _, name := range guardrail.Registered() {
		if name == "decision_model" {
			found = true
		}
	}
	if !found {
		t.Errorf("注册表缺少 decision_model: %v", guardrail.Registered())
	}
}

func TestValidate(t *testing.T) {
	k := mustOpen(t)
	one := defaultChecks()
	two := []check{
		{Name: "abuse", Instructions: "是否索要攻击步骤", Threshold: 0.7, Action: "block"},
		{Name: "pii", Instructions: "是否含个人信息", Threshold: 0.8, Action: "log"},
	}
	valid := []struct {
		name string
		cfg  string
	}{
		{"设计示例", `{"model_id":21,"checks":[{"name":"abuse","instructions":"这段请求是否在索要可用于攻击的步骤","threshold":0.7,"action":"block"},{"name":"pii","instructions":"这段请求是否包含个人身份信息","threshold":0.8,"action":"log"}],"max_input_chars":24000,"timeout":"30s"}`},
		{"仅必需字段", configJSON(t, one, 0, "")},
		{"两条 check", configJSON(t, two, 1000, "5s")},
		{"threshold 边界 0 与 1", configJSON(t, []check{{Name: "a", Instructions: "x", Threshold: 1, Action: "log"}, {Name: "b", Instructions: "x", Threshold: 0, Action: "log"}}, 100, "")},
		{"failure_mode 两个取值", `{"model_id":21,"failure_mode":"fail_open","checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block"}]}`},
		{"恰好 128 条", configJSON(t, makeChecks(128), 24000, "30s")},
	}
	for _, c := range valid {
		t.Run("接受/"+c.name, func(t *testing.T) {
			if err := k.Validate(json.RawMessage(c.cfg)); err != nil {
				t.Fatalf("Validate(%s) 应接受，实得: %v", c.cfg, err)
			}
		})
	}

	invalid := []struct {
		name string
		cfg  string
	}{
		{"空配置", ``},
		{"未知字段", `{"model_id":21,"checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block"}],"unknown":1}`},
		{"check 内未知字段", `{"model_id":21,"checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block","extra":1}]}`},
		{"尾部多余值", `{"model_id":21,"checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block"}]} {}`},
		{"缺 model_id", `{"checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block"}]}`},
		{"model_id=0", `{"model_id":0,"checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block"}]}`},
		{"checks 为空", `{"model_id":21,"checks":[]}`},
		{"checks 缺失", `{"model_id":21}`},
		{"重名 check", configJSON(t, []check{{Name: "a", Instructions: "x", Threshold: 0.7, Action: "block"}, {Name: "a", Instructions: "y", Threshold: 0.8, Action: "log"}}, 0, "")},
		{"name 为空", configJSON(t, []check{{Name: " ", Instructions: "x", Threshold: 0.7, Action: "block"}}, 0, "")},
		{"instructions 为空", configJSON(t, []check{{Name: "a", Instructions: " ", Threshold: 0.7, Action: "block"}}, 0, "")},
		{"threshold > 1", configJSON(t, []check{{Name: "a", Instructions: "x", Threshold: 1.1, Action: "block"}}, 0, "")},
		{"threshold < 0", configJSON(t, []check{{Name: "a", Instructions: "x", Threshold: -0.1, Action: "block"}}, 0, "")},
		{"action 非法", configJSON(t, []check{{Name: "a", Instructions: "x", Threshold: 0.7, Action: "mask"}}, 0, "")},
		{"max_input_chars <= 0", configJSON(t, one, -1, "")},
		{"timeout 非法", configJSON(t, one, 100, "abc")},
		{"timeout 为负", configJSON(t, one, 100, "-1s")},
		{"timeout 为零", configJSON(t, one, 100, "0s")},
		{"failure_mode 非法", `{"model_id":21,"failure_mode":"fail_sideways","checks":[{"name":"a","instructions":"x","threshold":0.7,"action":"block"}]}`},
		{"超过 128 条", configJSON(t, makeChecks(129), 24000, "30s")},
	}
	for _, c := range invalid {
		t.Run("拒绝/"+c.name, func(t *testing.T) {
			if err := k.Validate(json.RawMessage(c.cfg)); err == nil {
				t.Fatalf("Validate(%s) 应拒绝", c.cfg)
			}
		})
	}
}

func makeChecks(n int) []check {
	out := make([]check, n)
	for i := range out {
		out[i] = check{Name: fmt.Sprintf("c%d", i), Instructions: "x", Threshold: 0.7, Action: "block"}
	}
	return out
}

func mustOpen(t *testing.T) guardrail.Kind {
	t.Helper()
	k, err := guardrail.Open("decision_model", nil)
	if err != nil {
		t.Fatalf("Open(decision_model) 失败: %v", err)
	}
	return k
}

// ---------------------------------------------------------------------------
// 分块与请求形状
// ---------------------------------------------------------------------------

func TestDecisionChunking(t *testing.T) {
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.1}}
	k := newKind(t, f)
	text := strings.Repeat("abcdefghij", 23) // 230 字符
	mustEvaluate(t, k, configJSON(t, defaultChecks(), 100, "30s"), text)

	calls := f.recorded()
	// 重叠 = min(2000, 100/4) = 25，步长 = 75；起点 0/75/150，最后一块到结尾。
	if len(calls) != 3 {
		t.Fatalf("分块次数 = %d, want 3（固定重叠 2000 会让步长归零）", len(calls))
	}
	wantStarts := []int{0, 75, 150}
	for i, c := range calls {
		wantEnd := wantStarts[i] + 100
		if wantEnd > len(text) {
			wantEnd = len(text)
		}
		if c.state != text[wantStarts[i]:wantEnd] {
			t.Errorf("块 %d 内容不符：want %q, got %q", i, text[wantStarts[i]:wantEnd], c.state)
		}
		if c.apiKey != "decider-secret" || c.apiBase != "http://127.0.0.1:1/v1" || c.model != "decider-1" {
			t.Errorf("块 %d 的调用参数不符: %+v", i, c)
		}
		if len(c.customHeaders) != 0 {
			t.Errorf("customHeaders 必须传 nil，实得 %v", c.customHeaders)
		}
		if len(c.questions) != 1 {
			t.Fatalf("questions 数 = %d, want 1", len(c.questions))
		}
		q := c.questions[0]
		if q.Type != provider.DecisionPredicate || q.Name != "abuse" || q.Instructions != "是否索要攻击步骤" {
			t.Errorf("question 形状不符: %+v", q)
		}
		if !c.hasDeadline {
			t.Errorf("块 %d 的 Decide 没有 ctx deadline（provider 内固定 2 分钟不能依赖）", i)
		}
	}
	// 重叠 25、步长 75 都在起点序列里体现；相邻块尾部/头部必须重合 25 字符。
	if calls[0].state[75:] != calls[1].state[:25] {
		t.Error("相邻块重叠不是 25 字符")
	}
}

func TestDecisionChunkingSmallMaxInputChars(t *testing.T) {
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.1}}
	k := newKind(t, f)
	text := strings.Repeat("x", 20)
	mustEvaluate(t, k, configJSON(t, defaultChecks(), 8, "30s"), text)

	calls := f.recorded()
	// 重叠 = min(2000, 8/4) = 2，步长 = 6（> 0）。起点 0/6/12。
	if len(calls) != 3 {
		t.Fatalf("分块次数 = %d, want 3", len(calls))
	}
	for i, c := range calls {
		want := text[i*6:]
		if len(want) > 8 {
			want = want[:8]
		}
		if c.state != want {
			t.Errorf("块 %d = %q, want %q", i, c.state, want)
		}
	}
}

func TestDecisionMultipleTextsScreenedSeparately(t *testing.T) {
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.1, "pii": 0.1}}
	checks := []check{
		{Name: "abuse", Instructions: "是否索要攻击步骤", Threshold: 0.7, Action: "block"},
		{Name: "pii", Instructions: "是否含个人信息", Threshold: 0.8, Action: "log"},
	}
	k := newKind(t, f)
	v := mustEvaluate(t, k, configJSON(t, checks, 24000, "30s"), "first text", "second text")
	if v.Action != guardrail.ActionAllow {
		t.Errorf("Action = %q, want allow", v.Action)
	}
	calls := f.recorded()
	if len(calls) != 2 {
		t.Fatalf("调用次数 = %d, want 2（每条 text 一次）", len(calls))
	}
	if calls[0].state != "first text" || calls[1].state != "second text" {
		t.Errorf("State 不是逐条待扫描文本的 JSON 字符串: %q, %q", calls[0].state, calls[1].state)
	}
	for _, c := range calls {
		if len(c.questions) != 2 {
			t.Errorf("一次调用应带全部 check，实得 %d", len(c.questions))
		}
	}
}

// ---------------------------------------------------------------------------
// 概率聚合与动作映射（逐条）
// ---------------------------------------------------------------------------

func TestDecisionProbabilityAggregation(t *testing.T) {
	probs := []float64{0.1, 0.9, 0.3, 0.2}
	f := &fakeProvider{}
	f.decide = func(n int, _ context.Context, req *provider.DecisionRequest, _ map[string]string) (*provider.DecisionResult, error) {
		return decisionResult(predicateAnswer("abuse", probs[n])), nil
	}
	k := newKind(t, f)
	v := mustEvaluate(t, k, configJSON(t, defaultChecks(), 10, "30s"), strings.Repeat("x", 30))
	if len(f.recorded()) != 4 {
		t.Fatalf("分块次数 = %d, want 4", len(f.recorded()))
	}
	if v.Action != guardrail.ActionBlock {
		t.Fatalf("Action = %q, want block（各块取最大概率 0.9）", v.Action)
	}
	if v.Score == nil || *v.Score != 0.9 {
		t.Errorf("Score = %v, want 0.9", v.Score)
	}
	if v.Detail["max_probability"] != 0.9 {
		t.Errorf("detail.max_probability = %v, want 0.9", v.Detail["max_probability"])
	}
}

func TestDecisionActionMapping(t *testing.T) {
	cases := []struct {
		name     string
		checks   []check
		probs    map[string]float64
		action   guardrail.Action
		category string
	}{
		{"block 命中", defaultChecks(), map[string]float64{"abuse": 0.9}, guardrail.ActionBlock, "abuse"},
		{"log 命中", []check{{Name: "pii", Instructions: "x", Threshold: 0.8, Action: "log"}}, map[string]float64{"pii": 0.95}, guardrail.ActionFlag, "pii"},
		{"未达阈值放行", defaultChecks(), map[string]float64{"abuse": 0.699}, guardrail.ActionAllow, ""},
		{"恰好阈值即命中", defaultChecks(), map[string]float64{"abuse": 0.7}, guardrail.ActionBlock, "abuse"},
		{"block 优先于 log", []check{
			{Name: "pii", Instructions: "x", Threshold: 0.8, Action: "log"},
			{Name: "abuse", Instructions: "x", Threshold: 0.7, Action: "block"},
		}, map[string]float64{"pii": 0.99, "abuse": 0.72}, guardrail.ActionBlock, "abuse"},
		{"block 未达阈值而 log 命中", []check{
			{Name: "abuse", Instructions: "x", Threshold: 0.7, Action: "block"},
			{Name: "pii", Instructions: "x", Threshold: 0.8, Action: "log"},
		}, map[string]float64{"abuse": 0.6, "pii": 0.9}, guardrail.ActionFlag, "pii"},
		{"零概率放行", defaultChecks(), map[string]float64{"abuse": 0}, guardrail.ActionAllow, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeProvider{probabilities: c.probs}
			k := newKind(t, f)
			v := mustEvaluate(t, k, configJSON(t, c.checks, 24000, "30s"), "text")
			if v.Action != c.action {
				t.Errorf("Action = %q, want %q", v.Action, c.action)
			}
			if len(v.MaskedTexts) != 0 || len(v.MaskedMessages) != 0 {
				t.Error("decision_model 不改写内容，MaskedTexts/MaskedMessages 必须为空")
			}
			if c.category != "" {
				found := false
				for _, cat := range v.Categories {
					if cat == c.category {
						found = true
					}
				}
				if !found {
					t.Errorf("Categories = %v, want 含 %q", v.Categories, c.category)
				}
			}
		})
	}
}

func TestDecisionMaxAcrossTexts(t *testing.T) {
	f := &fakeProvider{}
	f.decide = func(n int, _ context.Context, _ *provider.DecisionRequest, _ map[string]string) (*provider.DecisionResult, error) {
		if n == 0 {
			return decisionResult(predicateAnswer("abuse", 0.1)), nil
		}
		return decisionResult(predicateAnswer("abuse", 0.8)), nil
	}
	k := newKind(t, f)
	v := mustEvaluate(t, k, defaultConfig(t), "first", "second")
	if v.Action != guardrail.ActionBlock {
		t.Errorf("Action = %q, want block（跨 text 取最大）", v.Action)
	}
}

// ---------------------------------------------------------------------------
// 失败路径
// ---------------------------------------------------------------------------

func TestDecisionStatusNon200ButNoError(t *testing.T) {
	cases := []struct {
		name   string
		result *provider.DecisionResult
	}{
		{"500 且 err=nil", &provider.DecisionResult{StatusCode: 500, Body: []byte("upstream error")}},
		{"429 且 err=nil", &provider.DecisionResult{StatusCode: 429}},
		{"200 但 Resp=nil", &provider.DecisionResult{StatusCode: 200}},
		{"nil result", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeProvider{}
			f.decide = func(int, context.Context, *provider.DecisionRequest, map[string]string) (*provider.DecisionResult, error) {
				return c.result, nil
			}
			k := newKind(t, f)
			v, err := evaluate(t, k, defaultConfig(t), "text")
			if err == nil {
				t.Fatalf("Evaluate 应失败（只看 err 会把非 200 当成功），实得 verdict=%+v", v)
			}
			if v != nil {
				t.Errorf("失败时不应返回 verdict，实得 %+v", v)
			}
		})
	}
}

func TestDecisionCallError(t *testing.T) {
	f := &fakeProvider{}
	f.decide = func(int, context.Context, *provider.DecisionRequest, map[string]string) (*provider.DecisionResult, error) {
		return nil, errors.New("transport failure")
	}
	k := newKind(t, f)
	if _, err := evaluate(t, k, defaultConfig(t), "text"); err == nil {
		t.Fatal("Decide 返回错误时 Evaluate 必须失败")
	}
}

func TestDecisionContextTimeout(t *testing.T) {
	f := &fakeProvider{}
	f.decide = func(_ int, ctx context.Context, _ *provider.DecisionRequest, _ map[string]string) (*provider.DecisionResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	k := newKind(t, f)
	started := time.Now()
	_, err := evaluate(t, k, configJSON(t, defaultChecks(), 24000, "20ms"), "text")
	if err == nil {
		t.Fatal("Decide 超时必须让 Evaluate 失败")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("错误应可判为 DeadlineExceeded，实得 %v", err)
	}
	calls := f.recorded()
	if len(calls) != 1 || !calls[0].hasDeadline {
		t.Fatalf("调用侧没有施加 ctx deadline: %+v", calls)
	}
	if d := time.Until(calls[0].deadline); d > 0 {
		t.Errorf("deadline 竟然在未来 %v（应已过期）", d)
	}
	if d := calls[0].deadline.Sub(started); d < 0 || d > 200*time.Millisecond {
		t.Errorf("deadline 未反映配置的 20ms: %v", d)
	}
}

func TestDecisionRefused(t *testing.T) {
	f := &fakeProvider{}
	f.decide = func(int, context.Context, *provider.DecisionRequest, map[string]string) (*provider.DecisionResult, error) {
		return decisionResult(provider.DecisionAnswer{Type: provider.DecisionPredicate, Name: "abuse", Refused: true}), nil
	}
	k := newKind(t, f)
	if _, err := evaluate(t, k, defaultConfig(t), "text"); err == nil {
		t.Fatal("Refused=true 必须按护栏失败处理，由引擎 failure_mode 裁决")
	}
}

func TestDecisionMissingAnswer(t *testing.T) {
	cases := []struct {
		name    string
		answers []provider.DecisionAnswer
	}{
		{"完全没有答案", nil},
		{"答案名字不匹配", []provider.DecisionAnswer{predicateAnswer("other", 0.9)}},
		{"predicate 缺概率", []provider.DecisionAnswer{{Type: provider.DecisionPredicate, Name: "abuse"}}},
		{"答案类型不符", []provider.DecisionAnswer{{Type: provider.DecisionPick, Name: "abuse", Choice: "yes"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeProvider{}
			f.decide = func(int, context.Context, *provider.DecisionRequest, map[string]string) (*provider.DecisionResult, error) {
				return decisionResult(c.answers...), nil
			}
			k := newKind(t, f)
			if _, err := evaluate(t, k, defaultConfig(t), "text"); err == nil {
				t.Fatal("缺少对应答案必须按护栏失败处理")
			}
		})
	}
}

func TestDecisionRefusedByFailureMode(t *testing.T) {
	// 失败由引擎按 guardrails.failure_mode 裁决：Kind 只负责把失败上报为 error。
	// 这里断言 fake 拒答时 Evaluate 确实走错误通道，而不是静默 allow / block。
	f := &fakeProvider{}
	f.decide = func(int, context.Context, *provider.DecisionRequest, map[string]string) (*provider.DecisionResult, error) {
		return decisionResult(provider.DecisionAnswer{Name: "abuse", Refused: true}), nil
	}
	k := newKind(t, f)
	v, err := evaluate(t, k, defaultConfig(t), "text")
	if err == nil {
		t.Fatalf("拒答应上报 error，实得 verdict=%+v", v)
	}
	if v != nil {
		t.Errorf("上报 error 时不应返回 verdict，实得 %+v", v)
	}
}

func TestDecisionChecksLimit(t *testing.T) {
	k := mustOpen(t)
	if err := k.Validate(json.RawMessage(configJSON(t, makeChecks(129), 24000, "30s"))); err == nil {
		t.Error("129 条 check 应被拒绝（上限 128）")
	}
	cfg := configJSON(t, makeChecks(128), 24000, "30s")
	if err := k.Validate(json.RawMessage(cfg)); err != nil {
		t.Fatalf("恰好 128 条应接受: %v", err)
	}
	f := &fakeProvider{probabilities: map[string]float64{}}
	for _, c := range makeChecks(128) {
		f.probabilities[c.Name] = 0.1
	}
	mustEvaluate(t, newKind(t, f), cfg, "text")
	calls := f.recorded()
	if len(calls) != 1 || len(calls[0].questions) != 128 {
		t.Fatalf("128 条 check 应一次调用带 128 个 question，实得 %+v", calls)
	}
}

func TestDecisionWrongModelType(t *testing.T) {
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.9}}
	resolved := defaultResolved()
	resolved.ModelType = protocol.TypeOpenAICompletions
	k := decision.NewForTest(f, resolved)
	if _, err := evaluate(t, k, defaultConfig(t), "text"); err == nil {
		t.Fatal("非决策协议模型必须拒绝")
	}
	if len(f.recorded()) != 0 {
		t.Errorf("非决策协议模型不应发起 Decide 调用，实得 %d 次", len(f.recorded()))
	}
}

func TestDecisionSystemOneModelType(t *testing.T) {
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.9}}
	resolved := defaultResolved()
	resolved.ModelType = protocol.TypeSystemOne
	k := decision.NewForTest(f, resolved)
	v := mustEvaluate(t, k, defaultConfig(t), "text")
	if v.Action != guardrail.ActionBlock {
		t.Errorf("System One 也是决策协议，Action = %q, want block", v.Action)
	}
}

func TestDecisionWrongModelTypeInStore(t *testing.T) {
	allowPrivateUpstreamsForDecisionTest(t)
	store := newIntegrationStore(t)
	up := newDecisionUpstream(t, predicateAnswers(0.9))
	modelID := seedDecisionModel(t, store, up.srv.URL+"/v1")
	if _, err := store.UpdateProviderModel(context.Background(), modelID, map[string]any{
		"protocol_type": protocol.TypeOpenAICompletions,
	}); err != nil {
		t.Fatalf("update protocol_type: %v", err)
	}
	k, err := guardrail.Open("decision_model", &guardrail.Deps{Store: store})
	if err != nil {
		t.Fatalf("Open(decision_model) 失败: %v", err)
	}
	if _, err := evaluate(t, k, configJSONForModel(t, modelID, defaultChecks(), 24000, "30s"), "text"); err == nil {
		t.Fatal("Store 里的 chat 模型不得被当成决策模型调用")
	}
	if len(up.calls()) != 0 {
		t.Errorf("chat 模型不应收到决策请求，实得 %d 次", len(up.calls()))
	}
}

// ---------------------------------------------------------------------------
// 不记录原文 / 并发安全
// ---------------------------------------------------------------------------

func TestDecisionDetailNoOriginalText(t *testing.T) {
	const sentinel = "SENTINEL-ORIGINAL-CONTENT-XYZ-9401"
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.95}}
	k := newKind(t, f)
	v := mustEvaluate(t, k, defaultConfig(t), sentinel)
	detail, err := json.Marshal(v.Detail)
	if err != nil {
		t.Fatalf("marshal detail: %v", err)
	}
	if strings.Contains(string(detail), sentinel) {
		t.Errorf("detail 含原文: %s", detail)
	}
	if strings.Contains(v.Reason, sentinel) {
		t.Errorf("reason 含原文: %q", v.Reason)
	}
	if len(v.Detail) == 0 {
		t.Error("detail 应写入结构化细节供审计")
	}
	if v.Detail["chunk_count"] != 1 {
		t.Errorf("detail.chunk_count = %v, want 1", v.Detail["chunk_count"])
	}
}

func TestDecisionConcurrent(t *testing.T) {
	f := &fakeProvider{probabilities: map[string]float64{"abuse": 0.95}}
	k := newKind(t, f)
	cfg := defaultConfig(t)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, err := k.Evaluate(context.Background(), evalInput(fmt.Sprintf("text-%d", i)), json.RawMessage(cfg))
			if err != nil {
				errs <- err
				return
			}
			if v.Action != guardrail.ActionBlock {
				errs <- fmt.Errorf("goroutine %d: Action = %q", i, v.Action)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if len(f.recorded()) != 32 {
		t.Errorf("并发调用次数 = %d, want 32", len(f.recorded()))
	}
}

// ---------------------------------------------------------------------------
// 集成：真实 provider 链路（SSRF）、引擎 failure_mode
// ---------------------------------------------------------------------------

// newIntegrationStore 建一个隔离的临时 SQLite 库并完成建表。
func newIntegrationStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "decision.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		_ = store.Close()
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// seedDecisionModel 入库一条启用的决策协议模型，
// 并按明文 api_key 同时入库一条凭据（上游密钥只经 credential_id 取首条 header 密钥）。
func seedDecisionModel(t *testing.T, store *model.Store, url string) uint {
	t.Helper()
	m := &model.AIModel{
		Provider:          "test",
		ModelID:           "decider-1",
		ModelName:         "decider",
		URL:               url,
		ModelType:         model.AIModelKindUp,
		ProtocolType:      protocol.TypeOpenAIDecisions,
		CustomHTTPHeaders: `{}`,
		CompatOptions:     `{}`,
		QuotaDay:          -1,
		Enabled:           true,
	}
	cred := &model.Credential{Name: "decider-cred", Enabled: true}
	if err := cred.SetSecrets([]model.SecretItem{
		{Key: "Authorization", Value: "decider-secret", Location: model.SecretLocationHeader},
	}); err != nil {
		t.Fatalf("set credential secrets: %v", err)
	}
	if err := store.CreateCredential(context.Background(), cred); err != nil {
		t.Fatalf("create credential: %v", err)
	}
	m.CredentialID = cred.ID
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create decision model: %v", err)
	}
	return m.ID
}

// allowPrivateUpstreamsForDecisionTest 放行回环 httptest 上游；进程级全局开关，
// 用例间不并发（本文件无 t.Parallel），结束时严格还原。
func allowPrivateUpstreamsForDecisionTest(t *testing.T) {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
}

// decisionUpstream 是一个说 OpenAI Decisions 格式的 fake 上游服务；
// respond 可替换成拒答 / 5xx 等响应，received 记录请求形状。
type decisionUpstream struct {
	srv      *httptest.Server
	mu       sync.Mutex
	received []integrationCall
	respond  func(body map[string]any) (int, string)
}

type integrationCall struct {
	path   string
	auth   string
	input  string
	qNames []string
	qTypes []string
}

func newDecisionUpstream(t *testing.T, respond func(body map[string]any) (int, string)) *decisionUpstream {
	t.Helper()
	u := &decisionUpstream{respond: respond}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request: %v", err)
			return
		}
		var body struct {
			Input     string `json:"input"`
			Questions []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"questions"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode upstream request: %v", err)
			return
		}
		call := integrationCall{path: r.URL.Path, auth: r.Header.Get("Authorization"), input: body.Input}
		for _, q := range body.Questions {
			call.qNames = append(call.qNames, q.Name)
			call.qTypes = append(call.qTypes, q.Type)
		}
		u.mu.Lock()
		u.received = append(u.received, call)
		fn := u.respond
		u.mu.Unlock()
		var full map[string]any
		_ = json.Unmarshal(raw, &full)
		status, payload := fn(full)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *decisionUpstream) calls() []integrationCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]integrationCall(nil), u.received...)
}

// predicateAnswers 按请求里的 questions 名回答同一概率。
func predicateAnswers(prob float64) func(map[string]any) (int, string) {
	return func(body map[string]any) (int, string) {
		questions, _ := body["questions"].([]any)
		answers := make([]map[string]any, 0, len(questions))
		for _, raw := range questions {
			q, _ := raw.(map[string]any)
			name, _ := q["name"].(string)
			answers = append(answers, map[string]any{"type": "predicate", "name": name, "probability": prob})
		}
		b, _ := json.Marshal(map[string]any{"answers": answers})
		return http.StatusOK, string(b)
	}
}

func TestDecisionRealChainSSRF(t *testing.T) {
	allowPrivateUpstreamsForDecisionTest(t)
	store := newIntegrationStore(t)
	// 云元数据地址在任何配置下都属永久拒绝集；放行私网也不得穿透。
	modelID := seedDecisionModel(t, store, "http://169.254.169.254/v1")
	k, err := guardrail.Open("decision_model", &guardrail.Deps{Store: store})
	if err != nil {
		t.Fatalf("Open(decision_model) 失败: %v", err)
	}
	cfg := configJSONForModel(t, modelID, defaultChecks(), 24000, "30s")
	if _, err := evaluate(t, k, cfg, "text"); err == nil {
		t.Fatal("指向云元数据地址的决策模型必须被 SSRF 链路拒绝")
	} else if !strings.Contains(err.Error(), "target address not allowed") {
		t.Errorf("错误应来自既有 SSRF 防护链路，实得 %v", err)
	}

	// 换成回环 fake 上游，同一条真实 provider 链路应能成功发出 /v1/decisions 请求。
	up := newDecisionUpstream(t, predicateAnswers(0.9))
	if _, err := store.UpdateProviderModel(context.Background(), modelID, map[string]any{"url": up.srv.URL + "/v1"}); err != nil {
		t.Fatalf("update decision model url: %v", err)
	}
	v := mustEvaluate(t, k, cfg, "real chain text")
	if v.Action != guardrail.ActionBlock {
		t.Errorf("Action = %q, want block", v.Action)
	}
	calls := up.calls()
	if len(calls) != 1 {
		t.Fatalf("上游请求次数 = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.path != "/v1/decisions" {
		t.Errorf("请求路径 = %q, want /v1/decisions", c.path)
	}
	if c.auth != "Bearer decider-secret" {
		t.Errorf("Authorization = %q, want Bearer decider-secret", c.auth)
	}
	if c.input != "real chain text" {
		t.Errorf("State 解码后 input = %q, want 原文", c.input)
	}
	if len(c.qNames) != 1 || c.qNames[0] != "abuse" || c.qTypes[0] != "predicate" {
		t.Errorf("questions 形状不符: %+v", c)
	}
}

func TestDecisionFailureModesViaEngine(t *testing.T) {
	allowPrivateUpstreamsForDecisionTest(t)
	cases := []struct {
		name        string
		failureMode string
		want        guardrail.Action
	}{
		{"默认口径 fail_closed", "fail_closed", guardrail.ActionError},
		{"显式 fail_open", "fail_open", guardrail.ActionAllow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := newIntegrationStore(t)
			// 上游拒答是运行期失败，由引擎按 guardrails.failure_mode 裁决。
			up := newDecisionUpstream(t, func(map[string]any) (int, string) {
				return http.StatusOK, `{"answers":[{"type":"refusal","name":"abuse"}]}`
			})
			modelID := seedDecisionModel(t, store, up.srv.URL+"/v1")

			row := model.Guardrail{
				Name:        "decision-" + c.failureMode,
				Kind:        "decision_model",
				Enabled:     true,
				EventHooks:  `["pre_call"]`,
				Action:      "block",
				FailureMode: c.failureMode, // 设计：按类型显式落值，不依赖列默认值
				StreamMode:  "observe",
				TimeoutMS:   5000,
				Config:      configJSONForModel(t, modelID, defaultChecks(), 24000, "30s"),
			}
			if err := store.CreateGuardrail(context.Background(), &row); err != nil {
				t.Fatalf("create guardrail: %v", err)
			}
			if err := store.ReplaceGuardrailBindings(context.Background(), row.ID, []model.GuardrailBinding{
				{Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true},
			}); err != nil {
				t.Fatalf("bind guardrail: %v", err)
			}
			eng := guardrail.NewEngine(store)
			if err := eng.Reload(context.Background()); err != nil {
				t.Fatalf("reload: %v", err)
			}
			if state := eng.RuntimeState(row.ID); state.Invalid {
				t.Fatalf("护栏快照被标记 invalid: %s", state.LastError)
			}
			body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "text"}}}
			dec, err := eng.Before(context.Background(), guardrail.NewChatRequestSurface(body), guardrail.Meta{
				RequestID: "req-failure-mode",
				Route:     "chat.completions",
				Event:     guardrail.EventPreCall,
				InputType: "request",
			})
			if err != nil {
				t.Fatalf("Before 失败: %v", err)
			}
			if dec.Action != c.want {
				t.Errorf("Decision.Action = %q, want %q (failure_mode=%s)", dec.Action, c.want, c.failureMode)
			}
			if len(dec.Results) != 1 || dec.Results[0].Action != guardrail.ActionError {
				t.Errorf("运行记录动作应为 error: %+v", dec.Results)
			}
		})
	}
}
