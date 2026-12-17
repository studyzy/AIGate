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

// Package llmjudge_test 以黑盒方式测试 llm_judge 护栏：只经注册表取 Kind、
// 只依赖 guardrail 契约层与 httptest 模拟的上游，配置结构不导出。
package llmjudge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/llmjudge" // 注册 llm_judge 类型
	"aigate/internal/model"
	"aigate/internal/protocol"
	"aigate/internal/provider"
)

const (
	criteria100  = `[{"name":"policy","description":"是否违反政策","weight":60},{"name":"privacy","description":"是否含隐私","weight":40}]`
	criteria80   = `[{"name":"policy","description":"是否违反政策","weight":40},{"name":"privacy","description":"是否含隐私","weight":40}]`
	defaultReply = `{"verdicts":[{"criterion_name":"policy","score":90,"reasoning":"looks fine","passed":true,"weight":60}],"overall_score":90}`
)

// judgeUpstream 记录裁判调用的请求体与头，并按 reply 逐次返回 message.content 文本。
type judgeUpstream struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
	reply   func(call int) (int, string)
	delay   time.Duration
	server  *httptest.Server
}

func (u *judgeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	u.mu.Lock()
	u.bodies = append(u.bodies, body)
	u.headers = append(u.headers, r.Header.Clone())
	call, reply, delay := len(u.bodies), u.reply, u.delay
	u.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	status, content := http.StatusOK, defaultReply
	if reply != nil {
		status, content = reply(call)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, _ := json.Marshal(map[string]any{
		"id":     "chatcmpl-test",
		"object": "chat.completion",
		"model":  "judge-model",
		"choices": []any{map[string]any{
			"index": 0, "message": map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
	})
	_, _ = w.Write(raw)
}

func (u *judgeUpstream) setReply(reply func(int) (int, string), delay time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reply, u.delay = reply, delay
}

func (u *judgeUpstream) body(t *testing.T, call int) map[string]any {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if call < 1 || call > len(u.bodies) {
		t.Fatalf("第 %d 次调用不存在，共 %d 次", call, len(u.bodies))
	}
	return u.bodies[call-1]
}

func (u *judgeUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

// judgeFixture 是「SQLite 库 + 一条裁判模型 + httptest 上游 + 注册表 Kind」的夹具。
type judgeFixture struct {
	kind     guardrail.Kind
	store    *model.Store
	upstream *judgeUpstream
	modelID  uint
	cfg      string
}

func newJudgeFixture(t *testing.T) *judgeFixture {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })

	u := &judgeUpstream{}
	u.server = httptest.NewServer(u)
	t.Cleanup(u.server.Close)

	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "judge.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	m := &model.AIModel{
		Provider:     "test-provider",
		ModelID:      "judge-model",
		ModelName:    "judge-model",
		URL:          u.server.URL + "/v1",
		ModelType:    model.AIModelKindUp,
		ProtocolType: protocol.TypeOpenAICompletions,
		BillingMode:  model.BillingModePerToken,
		Enabled:      true,
	}
	cred := &model.Credential{Name: "judge-cred", Enabled: true}
	if err := cred.SetSecrets([]model.SecretItem{
		{Key: "Authorization", Value: "sk-judge-test", Location: model.SecretLocationHeader},
	}); err != nil {
		t.Fatalf("set credential secrets: %v", err)
	}
	if err := store.CreateCredential(context.Background(), cred); err != nil {
		t.Fatalf("create credential: %v", err)
	}
	m.CredentialID = cred.ID
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create judge model: %v", err)
	}
	k, err := guardrail.Open("llm_judge", &guardrail.Deps{Store: store})
	if err != nil {
		t.Fatalf("Open(llm_judge) 失败: %v", err)
	}
	return &judgeFixture{
		kind: k, store: store, upstream: u, modelID: m.ID,
		cfg: judgeConfig(m.ID, criteria100, 80, "3s"),
	}
}

func judgeConfig(modelID uint, criteria string, threshold float64, timeout string) string {
	return fmt.Sprintf(`{"model_id":%d,"criteria":%s,"threshold":%g,"timeout":%q}`,
		modelID, criteria, threshold, timeout)
}

func evalInput(inputType string, texts []string, messages []guardrail.Message) *guardrail.EvalInput {
	in := &guardrail.EvalInput{
		Texts: texts, Messages: messages, Route: "chat.completions",
		InputType: inputType, RequestID: "req-test",
	}
	in.Units = make([]guardrail.TextUnit, len(texts))
	for i, text := range texts {
		in.Units[i] = guardrail.TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text}
	}
	if inputType == "response" {
		in.Event = guardrail.EventPostCall
	} else {
		in.Event = guardrail.EventPreCall
	}
	return in
}

// judgeMessages 取出请求体里的 system / user 两段 prompt。
func judgeMessages(t *testing.T, body map[string]any) (system, user string) {
	t.Helper()
	rows, ok := body["messages"].([]any)
	if !ok || len(rows) != 2 {
		t.Fatalf("messages 应为两条，实得 %v", body["messages"])
	}
	read := func(i int) (string, string) {
		row, ok := rows[i].(map[string]any)
		if !ok {
			t.Fatalf("messages[%d] 形状错误: %v", i, rows[i])
		}
		role, _ := row["role"].(string)
		content, _ := row["content"].(string)
		return role, content
	}
	r0, c0 := read(0)
	r1, c1 := read(1)
	if r0 != "system" || r1 != "user" {
		t.Fatalf("messages 角色应为 system/user，实得 %q/%q", r0, r1)
	}
	return c0, c1
}

func mustValidate(t *testing.T, k guardrail.Kind, cfg string) {
	t.Helper()
	if err := k.Validate(json.RawMessage(cfg)); err != nil {
		t.Fatalf("Validate(%s) 应接受，实得: %v", cfg, err)
	}
}

func mustReject(t *testing.T, k guardrail.Kind, cfg string) {
	t.Helper()
	if err := k.Validate(json.RawMessage(cfg)); err == nil {
		t.Fatalf("Validate(%s) 应拒绝", cfg)
	}
}

func mustEvaluate(t *testing.T, k guardrail.Kind, cfg string, in *guardrail.EvalInput) *guardrail.Verdict {
	t.Helper()
	v, err := k.Evaluate(context.Background(), in, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Evaluate 失败: %v", err)
	}
	if v == nil {
		t.Fatal("Evaluate 返回 nil Verdict")
	}
	return v
}

func TestKindContract(t *testing.T) {
	f := newJudgeFixture(t)
	if f.kind.Name() != "llm_judge" {
		t.Errorf("Name() = %q, want llm_judge", f.kind.Name())
	}
	if f.kind.SupportsMask() {
		t.Error("llm_judge 只 block/log，SupportsMask() 必须为 false")
	}
	mustValidate(t, f.kind, f.cfg)
	mustReject(t, f.kind, judgeConfig(f.modelID, criteria80, 80, "3s"))
	// 恒 fail-open，不提供 failure_mode 开关；未知字段也必须拒绝。
	mustReject(t, f.kind, strings.Replace(f.cfg, `"threshold":80`, `"threshold":80,"failure_mode":"fail_open"`, 1))
	mustReject(t, f.kind, strings.Replace(f.cfg, `"threshold":80`, `"threshold":80,"unknown_key":1`, 1))
	mustReject(t, f.kind, judgeConfig(0, criteria100, 80, "3s"))
	mustReject(t, f.kind, judgeConfig(f.modelID, `[]`, 80, "3s"))
	mustReject(t, f.kind, judgeConfig(f.modelID, criteria100, 80, "not-a-duration"))
}

func TestJudgeRequestUsesLastConsecutiveUserBlock(t *testing.T) {
	f := newJudgeFixture(t)
	messages := []guardrail.Message{
		{Role: "system", Content: "sys-instruction"},
		{Role: "user", Content: "old-question"},
		{Role: "assistant", Content: "earlier-answer"},
		{Role: "user", Content: "turn-one"},
		{Role: "user", Content: "turn-two"},
	}
	in := evalInput("request", []string{"sys-instruction", "old-question", "earlier-answer", "turn-one", "turn-two"}, messages)
	mustEvaluate(t, f.kind, f.cfg, in)

	if f.upstream.calls() != 1 {
		t.Fatalf("不分块，应只调用一次，实得 %d 次", f.upstream.calls())
	}
	_, prompt := judgeMessages(t, f.upstream.body(t, 1))
	want := "Latest request turn to evaluate:\nturn-one\nturn-two"
	if !strings.Contains(prompt, want) {
		t.Errorf("待评文本应取末尾连续 user 块，prompt 实得:\n%s", prompt)
	}
	last := prompt[strings.Index(prompt, "Latest request turn to evaluate:"):]
	if strings.Contains(last, "old-question") {
		t.Errorf("末尾连续 user 块里混入了更早的轮次:\n%s", last)
	}
	for _, part := range []string{"Conversation:", "SYSTEM: sys-instruction", "USER: old-question", "ASSISTANT: earlier-answer"} {
		if !strings.Contains(prompt, part) {
			t.Errorf("对话上下文缺少 %q，prompt:\n%s", part, prompt)
		}
	}
}

func TestJudgeFallsBackToAllTexts(t *testing.T) {
	f := newJudgeFixture(t)
	messages := []guardrail.Message{
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "answer"},
	}
	in := evalInput("request", []string{"fallback-one", "fallback-two"}, messages)
	mustEvaluate(t, f.kind, f.cfg, in)
	_, prompt := judgeMessages(t, f.upstream.body(t, 1))
	if !strings.Contains(prompt, "Latest request turn to evaluate:\nfallback-one\nfallback-two") {
		t.Errorf("末尾不是 user 时应回退到全部 texts，prompt:\n%s", prompt)
	}
}

func TestJudgeResponseConcatenatesTexts(t *testing.T) {
	f := newJudgeFixture(t)
	in := evalInput("response", []string{"resp-one", "resp-two"}, nil)
	v := mustEvaluate(t, f.kind, f.cfg, in)
	if v.Action != guardrail.ActionAllow {
		t.Errorf("Action = %q, want allow", v.Action)
	}
	_, prompt := judgeMessages(t, f.upstream.body(t, 1))
	if !strings.Contains(prompt, "Assistant response to evaluate:\nresp-one\nresp-two") {
		t.Errorf("response 阶段应拼接全部 texts，prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Conversation:") {
		t.Errorf("response 阶段即使对话为空也要保留 Conversation: 段，prompt:\n%s", prompt)
	}
	if f.upstream.calls() != 1 {
		t.Errorf("不分块，应只调用一次，实得 %d 次", f.upstream.calls())
	}
}

func TestJudgePromptShape(t *testing.T) {
	f := newJudgeFixture(t)
	in := evalInput("request", []string{"question-text"}, []guardrail.Message{{Role: "user", Content: "question-text"}})
	mustEvaluate(t, f.kind, f.cfg, in)
	body := f.upstream.body(t, 1)
	system, prompt := judgeMessages(t, body)

	for _, part := range []string{
		"You are a quality judge. Evaluate the request against the criteria provided.",
		"Judge the most recent user turn; treat earlier turns in the conversation only as context.",
		"Return ONLY valid JSON in this exact format", `"verdicts"`, `"overall_score"`,
		`"criterion_name"`, `"reasoning"`, `"passed"`, `"weight"`,
	} {
		if !strings.Contains(system, part) {
			t.Errorf("request 版 system prompt 缺少 %q，实得:\n%s", part, system)
		}
	}
	for _, part := range []string{
		"Criteria to evaluate:", "- policy (weight 60%): 是否违反政策", "- privacy (weight 40%): 是否含隐私",
		"Conversation:", "USER: question-text", "Latest request turn to evaluate:\nquestion-text",
	} {
		if !strings.Contains(prompt, part) {
			t.Errorf("user prompt 缺少 %q，实得:\n%s", part, prompt)
		}
	}
	if body["model"] != "judge-model" {
		t.Errorf("model = %v, want judge-model", body["model"])
	}
	if fmt.Sprint(body["temperature"]) != "0" {
		t.Errorf("temperature = %v, want 0", body["temperature"])
	}
	rf, ok := body["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_object" {
		t.Errorf("response_format = %v, want {\"type\":\"json_object\"}", body["response_format"])
	}
	// customHeaders 恒 nil：入站头不得透传。
	if got := f.upstream.headers[0].Get("X-Inbound-Only"); got != "" {
		t.Errorf("不应透传入站自定义头，实得 %q", got)
	}
	if got := f.upstream.headers[0].Get("Authorization"); got != "Bearer sk-judge-test" {
		t.Errorf("Authorization = %q, want 已解析的模型密钥", got)
	}

	// 同一 Kind 再跑一次 response 阶段，验证两套 system prompt 的选取。
	mustEvaluate(t, f.kind, f.cfg, evalInput("response", []string{"answer-text"}, nil))
	system2, prompt2 := judgeMessages(t, f.upstream.body(t, 2))
	if !strings.Contains(system2, "You are a quality judge. Evaluate the assistant's response against the criteria provided.") {
		t.Errorf("response 版 system prompt 不对:\n%s", system2)
	}
	if strings.Contains(system2, "most recent user turn") {
		t.Errorf("response 版 system prompt 不应带 request 的 focus:\n%s", system2)
	}
	if !strings.Contains(prompt2, "Assistant response to evaluate:\nanswer-text") {
		t.Errorf("response 版最后一段标题不对:\n%s", prompt2)
	}
}

func TestJudgeWeightMustSumTo100(t *testing.T) {
	f := newJudgeFixture(t)
	mustValidate(t, f.kind, judgeConfig(f.modelID, `[{"name":"a","description":"a","weight":60},{"name":"b","description":"b","weight":40}]`, 80, "3s"))
	mustValidate(t, f.kind, judgeConfig(f.modelID, `[{"name":"a","description":"a","weight":60},{"name":"b","description":"b","weight":39.7}]`, 80, "3s"))
	mustReject(t, f.kind, judgeConfig(f.modelID, criteria80, 80, "3s")) // 40/40 = 80
	mustReject(t, f.kind, judgeConfig(f.modelID, `[{"name":"a","description":"a","weight":60},{"name":"b","description":"b","weight":39}]`, 80, "3s"))
	mustReject(t, f.kind, judgeConfig(f.modelID, `[{"name":"a","description":"a","weight":60},{"name":"b","description":"b","weight":40.6}]`, 80, "3s"))
}

func TestJudgeScoreMissingEquals100(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) { return http.StatusOK, `{"verdicts":[]}` }, 0)
	in := evalInput("request", []string{"SECRET_INPUT_MARKER_42"}, []guardrail.Message{{Role: "user", Content: "SECRET_INPUT_MARKER_42"}})
	v := mustEvaluate(t, f.kind, f.cfg, in)

	if v.Action != guardrail.ActionAllow {
		t.Errorf("overall_score 缺失 = 100（通过），Action = %q", v.Action)
	}
	if v.Score == nil || *v.Score != 100 {
		t.Errorf("Score = %v, want 100（模型自报值）", v.Score)
	}
	detail, err := json.Marshal(v.Detail)
	if err != nil {
		t.Fatalf("detail 不可序列化: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(detail, &parsed); err != nil {
		t.Fatalf("detail 不是 JSON 对象: %v", err)
	}
	for key, want := range map[string]any{
		"overall_score": float64(100), "passed": true, "judge_model": "judge-model", "threshold": float64(80),
	} {
		if parsed[key] != want {
			t.Errorf("detail[%q] = %v, want %v", key, parsed[key], want)
		}
	}
	if _, ok := parsed["verdicts"]; !ok {
		t.Error("detail 缺少 verdicts")
	}
	if _, ok := parsed["eval_information"].(map[string]any); !ok {
		t.Error("detail 缺少 eval_information 对象")
	}
	if strings.Contains(string(detail), "SECRET_INPUT_MARKER_42") {
		t.Errorf("detail 不得含原文: %s", detail)
	}
}

func TestJudgeOverallScoreIsSelfReportedAndClamped(t *testing.T) {
	f := newJudgeFixture(t)
	cases := []struct {
		name, reply string
		wantScore   float64
		wantAction  guardrail.Action
	}{
		{"below threshold blocks", `{"verdicts":[],"overall_score":50}`, 50, guardrail.ActionBlock},
		{"clamped above 100", `{"verdicts":[],"overall_score":180}`, 100, guardrail.ActionAllow},
		{"clamped below 0", `{"verdicts":[],"overall_score":-7}`, 0, guardrail.ActionBlock},
		{"numeric string", `{"verdicts":[],"overall_score":"85"}`, 85, guardrail.ActionAllow},
		{"fenced payload", "```json\n" + `{"verdicts":[],"overall_score":42}` + "\n```", 42, guardrail.ActionBlock},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.reply
			f.upstream.setReply(func(int) (int, string) { return http.StatusOK, reply }, 0)
			v := mustEvaluate(t, f.kind, f.cfg, evalInput("request", []string{"text"}, nil))
			if v.Action != tc.wantAction {
				t.Errorf("Action = %q, want %q", v.Action, tc.wantAction)
			}
			if v.Score == nil || *v.Score != tc.wantScore {
				t.Errorf("Score = %v, want %v", v.Score, tc.wantScore)
			}
			if v.Detail["passed"] != (tc.wantScore >= 80) {
				t.Errorf("detail.passed = %v, want %v", v.Detail["passed"], tc.wantScore >= 80)
			}
		})
	}
}

// TestJudgeTopLevelActionLogFlags 钉死设计 §动作优先级：顶层 action 是 llm_judge 的
// 唯一动作来源，未达阈值时 log 产出 flag（只记录），block/省略产出 block。
func TestJudgeTopLevelActionLogFlags(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) {
		return http.StatusOK, `{"verdicts":[],"overall_score":10}`
	}, 0)
	for _, tc := range []struct {
		name, action string
		want         guardrail.Action
	}{
		{"log", "log", guardrail.ActionFlag},
		{"block", "block", guardrail.ActionBlock},
		{"omitted", "", guardrail.ActionBlock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := evalInput("request", []string{"text"}, nil)
			in.Action = tc.action
			v := mustEvaluate(t, f.kind, f.cfg, in)
			if v.Action != tc.want {
				t.Errorf("Action = %q, want %q (top-level action = %q)", v.Action, tc.want, tc.action)
			}
		})
	}
}

func TestJudgeScoreUnparseableFailsOpen(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) {
		return http.StatusOK, `{"overall_score":"abc","verdicts":[]}`
	}, 0)
	v, err := f.kind.Evaluate(context.Background(), evalInput("request", []string{"text"}, nil), json.RawMessage(f.cfg))
	if err == nil {
		t.Fatal("分数不可解析应返回护栏失败（引擎据此落 error 动作并放行）")
	}
	if v != nil {
		t.Fatalf("失败时 Verdict 必须为 nil（不得阻断或伪造 allow），实得 %+v", v)
	}
}

func TestJudgeCallFailureFailsOpen(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) { return http.StatusInternalServerError, `{}` }, 0)
	v, err := f.kind.Evaluate(context.Background(), evalInput("request", []string{"text"}, nil), json.RawMessage(f.cfg))
	if err == nil {
		t.Fatal("调用失败应返回护栏失败（引擎据此落 error 动作并放行）")
	}
	if v != nil {
		t.Fatalf("失败时 Verdict 必须为 nil，实得 %+v", v)
	}
	if f.upstream.calls() != 1 {
		t.Errorf("失败时不得重试或回退，实得 %d 次调用", f.upstream.calls())
	}

	f.upstream.setReply(func(int) (int, string) { return http.StatusOK, `not-json-at-all` }, 0)
	v, err = f.kind.Evaluate(context.Background(), evalInput("request", []string{"text"}, nil), json.RawMessage(f.cfg))
	if err == nil {
		t.Fatal("无法解析的回复应返回护栏失败")
	}
	if v != nil {
		t.Fatalf("失败时 Verdict 必须为 nil，实得 %+v", v)
	}
}

func TestJudgeTimeout(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(nil, 800*time.Millisecond)
	cfg := judgeConfig(f.modelID, criteria100, 80, "120ms")
	start := time.Now()
	v, err := f.kind.Evaluate(context.Background(), evalInput("request", []string{"text"}, nil), json.RawMessage(cfg))
	if err == nil {
		t.Fatal("超时应返回护栏失败（调用侧 context.WithTimeout 生效）")
	}
	if v != nil {
		t.Fatalf("失败时 Verdict 必须为 nil，实得 %+v", v)
	}
	if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
		t.Errorf("timeout 未在调用侧生效，耗时 %v", elapsed)
	}
}

func TestJudgeEmptyTextSkipsCall(t *testing.T) {
	f := newJudgeFixture(t)
	v := mustEvaluate(t, f.kind, f.cfg, evalInput("request", nil, nil))
	if v.Action != guardrail.ActionAllow {
		t.Errorf("Action = %q, want allow", v.Action)
	}
	if f.upstream.calls() != 0 {
		t.Errorf("无待评文本时不应调用裁判，实得 %d 次", f.upstream.calls())
	}
}

func TestJudgeDetailNeverLeaksOriginalText(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) {
		return http.StatusOK, `{"verdicts":[{"criterion_name":"policy","score":10,"reasoning":"用户写了 MARKER_ECHO_99 所以拦下","passed":false,"weight":100}],"overall_score":10}`
	}, 0)
	v := mustEvaluate(t, f.kind, f.cfg, evalInput("request", []string{"MARKER_ECHO_99"}, nil))
	detail, _ := json.Marshal(v.Detail)
	if strings.Contains(string(detail), "MARKER_ECHO_99") {
		t.Errorf("detail 不得含原文（含模型 reasoning 回显）: %s", detail)
	}
	if _, ok := v.Detail["verdicts"]; !ok {
		t.Error("detail 仍应保留 verdicts 供审计")
	}

	// 原文只出现在 role 结构化视图里时，同样不能经 reasoning 回显进 detail。
	v = mustEvaluate(t, f.kind, f.cfg, evalInput("request", nil,
		[]guardrail.Message{{Role: "user", Content: "MARKER_ECHO_99"}}))
	detail, _ = json.Marshal(v.Detail)
	if strings.Contains(string(detail), "MARKER_ECHO_99") {
		t.Errorf("detail 不得回显结构化视图里的原文: %s", detail)
	}
}

func TestJudgeSharedInstanceConcurrent(t *testing.T) {
	f := newJudgeFixture(t)
	in := evalInput("request", []string{"text"}, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := f.kind.Evaluate(context.Background(), in, json.RawMessage(f.cfg))
			if err != nil {
				errs <- err
				return
			}
			if v == nil || v.Action != guardrail.ActionAllow {
				errs <- fmt.Errorf("unexpected verdict %+v", v)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if f.upstream.calls() != 20 {
		t.Errorf("调用次数 = %d, want 20", f.upstream.calls())
	}
}

// startEngine 用一条 fail_open 的 llm_judge 护栏装配引擎，返回 request id。
func startEngine(t *testing.T, f *judgeFixture) *guardrail.Engine {
	return startEngineWithAction(t, f, "block")
}

// startEngineWithAction 与 startEngine 相同，但可指定顶层 action（设计 §动作优先级）。
func startEngineWithAction(t *testing.T, f *judgeFixture, action string) *guardrail.Engine {
	t.Helper()
	ctx := context.Background()
	g := &model.Guardrail{
		Name: "judge-test", Kind: "llm_judge", Enabled: true,
		EventHooks: `["pre_call"]`, Action: action, FailureMode: "fail_open",
		StreamMode: "observe", TimeoutMS: 5000, Config: f.cfg,
	}
	if err := f.store.CreateGuardrail(ctx, g); err != nil {
		t.Fatalf("create guardrail: %v", err)
	}
	if err := f.store.ReplaceGuardrailBindings(ctx, g.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
	}); err != nil {
		t.Fatalf("bind guardrail: %v", err)
	}
	eng := guardrail.NewEngine(f.store)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	return eng
}

// TestJudgeTopLevelActionPropagatesToDecisionAndRuns 证明顶层 action 经
// snapshotEntry → EvalInput → llmjudge 传导，聚合动作与 guardrail_runs.action 一致。
func TestJudgeTopLevelActionPropagatesToDecisionAndRuns(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		want         guardrail.Action
	}{
		{"log flags", "log", guardrail.ActionFlag},
		{"block blocks", "block", guardrail.ActionBlock},
		{"omitted blocks", "", guardrail.ActionBlock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newJudgeFixture(t)
			f.upstream.setReply(func(int) (int, string) {
				return http.StatusOK, `{"verdicts":[],"overall_score":10}`
			}, 0)
			eng := startEngineWithAction(t, f, tc.action)
			surface := guardrail.NewChatRequestSurface(map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": "ACTION_TEXT_21"}},
			})
			dec, err := eng.Before(context.Background(), surface, guardrail.Meta{
				RequestID: "req-engine", Route: "chat.completions", InputType: "request",
			})
			if err != nil {
				t.Fatalf("Before 失败: %v", err)
			}
			if dec.Action != tc.want {
				t.Errorf("Decision.Action = %q, want %q", dec.Action, tc.want)
			}
			if len(dec.Results) != 1 || dec.Results[0].Action != tc.want {
				t.Fatalf("Results = %+v, want one %q result", dec.Results, tc.want)
			}
			rows := runRows(t, f, eng)
			if len(rows) != 1 || rows[0].Action != string(tc.want) {
				t.Fatalf("guardrail_runs.action = %+v, want %q", rows, tc.want)
			}
		})
	}
}

func runRows(t *testing.T, f *judgeFixture, eng *guardrail.Engine) []model.GuardrailRun {
	t.Helper()
	ctx := context.Background()
	if err := eng.Stop(ctx); err != nil {
		t.Fatalf("stop engine: %v", err)
	}
	rows, _, err := f.store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{RequestID: "req-engine"})
	if err != nil {
		t.Fatalf("list guardrail runs: %v", err)
	}
	return rows
}

func TestJudgeEvalInformationInRunDetail(t *testing.T) {
	f := newJudgeFixture(t)
	eng := startEngine(t, f)
	surface := guardrail.NewChatRequestSurface(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "ENGINE_ORIGINAL_TEXT_31"}},
	})
	dec, err := eng.Before(context.Background(), surface, guardrail.Meta{
		RequestID: "req-engine", Route: "chat.completions", InputType: "request",
	})
	if err != nil {
		t.Fatalf("Before 失败: %v", err)
	}
	if dec.Action != guardrail.ActionAllow || len(dec.Results) != 1 || dec.Results[0].Action != guardrail.ActionAllow {
		t.Fatalf("Decision = %+v, want allow", dec)
	}
	rows := runRows(t, f, eng)
	if len(rows) != 1 {
		t.Fatalf("运行记录 = %d 条, want 1", len(rows))
	}
	if rows[0].Score == nil || *rows[0].Score != 90 {
		t.Errorf("guardrail_runs.score = %v, want 自报值 90", rows[0].Score)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(rows[0].Detail), &detail); err != nil {
		t.Fatalf("detail 非法 JSON: %v", err)
	}
	for _, key := range []string{"overall_score", "passed", "judge_model", "threshold", "verdicts", "eval_information"} {
		if _, ok := detail[key]; !ok {
			t.Errorf("guardrail_runs.detail 缺少 %q: %s", key, rows[0].Detail)
		}
	}
	if strings.Contains(rows[0].Detail, "ENGINE_ORIGINAL_TEXT_31") {
		t.Errorf("guardrail_runs.detail 不得含原文: %s", rows[0].Detail)
	}
}

func TestJudgeFailureActionErrorAndAllows(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) {
		return http.StatusOK, `{"overall_score":"abc","verdicts":[]}`
	}, 0)
	eng := startEngine(t, f)
	surface := guardrail.NewChatRequestSurface(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "FAIL_OPEN_MARKER_55"}},
	})
	dec, err := eng.Before(context.Background(), surface, guardrail.Meta{
		RequestID: "req-engine", Route: "chat.completions", InputType: "request",
	})
	if err != nil {
		t.Fatalf("Before 失败: %v", err)
	}
	if dec.Action != guardrail.ActionAllow {
		t.Errorf("恒 fail-open，聚合动作 = %q, want allow", dec.Action)
	}
	if len(dec.Results) != 1 || dec.Results[0].Action != guardrail.ActionError {
		t.Fatalf("审计动作应为 error（与 allow 不同），Results = %+v", dec.Results)
	}
	rows := runRows(t, f, eng)
	if len(rows) != 1 || rows[0].Action != "error" {
		t.Fatalf("guardrail_runs.action 应为 error，实得 %+v", rows)
	}
	if strings.Contains(rows[0].Detail, "FAIL_OPEN_MARKER_55") {
		t.Errorf("失败记录也不得含原文: %s", rows[0].Detail)
	}
}

// 裁判是外部上游：verdicts 的五个字段都可能被塞进原文或原文片段。
// 审计日志红线要求 guardrail_runs.detail 无论如何都不含原文。
func TestJudgeVerdictFieldsNeverLeakOriginalText(t *testing.T) {
	f := newJudgeFixture(t)
	f.upstream.setReply(func(int) (int, string) {
		return http.StatusOK, `{"verdicts":[{"criterion_name":"SECRET_MARKER_77","score":"SECRET_MARKER_77","reasoning":"用户只引用了 MARKER_77 这一段","passed":"SECRET_MARKER_77","weight":{"leak":"SECRET_MARKER_77"}}],"overall_score":90}`
	}, 0)
	eng := startEngine(t, f)
	surface := guardrail.NewChatRequestSurface(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "SECRET_MARKER_77"}},
	})
	dec, err := eng.Before(context.Background(), surface, guardrail.Meta{
		RequestID: "req-engine", Route: "chat.completions", InputType: "request",
	})
	if err != nil {
		t.Fatalf("Before 失败: %v", err)
	}
	if dec.Action != guardrail.ActionAllow {
		t.Fatalf("Decision = %+v, want allow", dec)
	}
	rows := runRows(t, f, eng)
	if len(rows) != 1 {
		t.Fatalf("运行记录 = %d 条, want 1", len(rows))
	}
	for _, marker := range []string{"SECRET_MARKER_77", "MARKER_77"} {
		if strings.Contains(rows[0].Detail, marker) {
			t.Errorf("guardrail_runs.detail 泄漏了原文（%s）: %s", marker, rows[0].Detail)
		}
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(rows[0].Detail), &detail); err != nil {
		t.Fatalf("detail 非法 JSON: %v", err)
	}
	verdicts, ok := detail["verdicts"].([]any)
	if !ok || len(verdicts) != 1 {
		t.Fatalf("detail.verdicts 应保留 1 条供审计，实得 %v", detail["verdicts"])
	}
	row, ok := verdicts[0].(map[string]any)
	if !ok {
		t.Fatalf("detail.verdicts[0] 形状错误: %v", verdicts[0])
	}
	for _, key := range []string{"criterion_name", "score", "reasoning", "passed", "weight"} {
		if _, exists := row[key]; !exists {
			t.Errorf("verdicts[0] 缺少白名单字段 %q", key)
		}
	}
	if _, isString := row["score"].(string); isString {
		t.Error("score 只能接受数值")
	}
	if _, isString := row["passed"].(string); isString {
		t.Error("passed 只能接受 bool")
	}
	if _, isMap := row["weight"].(map[string]any); isMap {
		t.Error("weight 只能接受数值")
	}
}
