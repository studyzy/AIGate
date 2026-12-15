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

// Package httpguard_test 以黑盒方式测试通用远程 HTTP 护栏：经注册表取 Kind，
// 用 httptest 模拟通用远程护栏服务，只依赖 guardrail 契约层的导出接口。
package httpguard_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/httpguard" // 注册 http 类型
	"aigate/internal/model"
	"aigate/internal/provider"
)

// TestMain 打开私网/回环放行：httptest 服务在 127.0.0.1 上，否则 SSRF 防护会拦掉测试请求。
// SSRF 拒绝用例自己临时收紧开关并在结束时恢复。
func TestMain(m *testing.M) {
	provider.SetAllowPrivateUpstreams(true)
	os.Exit(m.Run())
}

// mustKind 从注册表取 http 实现。
func mustKind(t *testing.T, store *model.Store) guardrail.Kind {
	t.Helper()
	k, err := guardrail.Open("http", &guardrail.Deps{Store: store})
	if err != nil {
		t.Fatalf("Open(http) 失败: %v", err)
	}
	return k
}

// remote 起一个返回固定响应体的远端护栏服务，返回其 endpoint 与收到的请求记录。
func remote(t *testing.T, response string) (string, *capturedRequest) {
	t.Helper()
	cap := &capturedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("远端收到的请求体不是合法 JSON: %v", err)
		}
		cap.mu.Lock()
		cap.body = body
		cap.header = r.Header.Clone()
		cap.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, response)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/guard/evaluate", cap
}

type capturedRequest struct {
	mu     sync.Mutex
	body   map[string]any
	header http.Header
}

func (c *capturedRequest) snapshot() (map[string]any, http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body, c.header.Clone()
}

// configFor 用给定 endpoint 构造最小合法配置。
func configFor(endpoint string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"url":%q,"timeout":"2s"}`, endpoint))
}

// input 构造带 Units 的 EvalInput（与引擎生成的形状一致）。
func input(texts ...string) *guardrail.EvalInput {
	units := make([]guardrail.TextUnit, len(texts))
	for i, text := range texts {
		units[i] = guardrail.TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text, Role: "user"}
	}
	return &guardrail.EvalInput{
		Texts:     texts,
		Units:     units,
		Event:     guardrail.EventPreCall,
		Route:     "chat.completions",
		InputType: "request",
		RequestID: "req-1",
		Model:     "gpt-test",
	}
}

// evaluate 跑一次判定，远端或护栏自身失败直接用例失败。
func evaluate(t *testing.T, k guardrail.Kind, cfg json.RawMessage, in *guardrail.EvalInput) *guardrail.Verdict {
	t.Helper()
	v, err := k.Evaluate(context.Background(), in, cfg)
	if err != nil {
		t.Fatalf("Evaluate 失败: %v", err)
	}
	if v == nil {
		t.Fatal("Evaluate 返回 nil Verdict")
	}
	return v
}

// TestActionMapping 逐条钉住设计 §内置护栏规格 4 的动作映射表（含反直觉的 NONE + texts 改写）。
func TestActionMapping(t *testing.T) {
	k := mustKind(t, nil)

	cases := []struct {
		name       string
		response   string
		wantAction guardrail.Action
		wantTexts  []string
		wantReason string
	}{
		{
			name:       "BLOCKED 阻断且 reason 取 blocked_reason",
			response:   `{"action":"BLOCKED","blocked_reason":"policy hit"}`,
			wantAction: guardrail.ActionBlock,
			wantReason: "policy hit",
		},
		{
			name:       "BLOCKED 缺省 reason",
			response:   `{"action":"BLOCKED"}`,
			wantAction: guardrail.ActionBlock,
			wantReason: "Content violates policy",
		},
		{
			name:       "NONE + texts 会改写",
			response:   `{"action":"NONE","texts":["[REDACTED]","keep"]}`,
			wantAction: guardrail.ActionMask,
			wantTexts:  []string{"[REDACTED]", "keep"},
		},
		{
			name:       "GUARDRAIL_INTERVENED + texts 会改写",
			response:   `{"action":"GUARDRAIL_INTERVENED","texts":["[REDACTED]","keep"]}`,
			wantAction: guardrail.ActionMask,
			wantTexts:  []string{"[REDACTED]", "keep"},
		},
		{
			name:       "action 键缺失等价 NONE，仍按字段改写",
			response:   `{"texts":["[REDACTED]","keep"]}`,
			wantAction: guardrail.ActionMask,
			wantTexts:  []string{"[REDACTED]", "keep"},
		},
		{
			name:       "action 键缺失且无改写内容等价 NONE",
			response:   `{}`,
			wantAction: guardrail.ActionAllow,
		},
		{
			name:       "未知取值按非阻断处理且仍按字段改写",
			response:   `{"action":"WHATEVER","texts":["[REDACTED]","keep"]}`,
			wantAction: guardrail.ActionMask,
			wantTexts:  []string{"[REDACTED]", "keep"},
		},
		{
			name:       "未知取值且无改写内容只记录",
			response:   `{"action":"WHATEVER"}`,
			wantAction: guardrail.ActionFlag,
		},
		{
			name:       "声明介入但 texts 与 structured_messages 都缺失 → flag",
			response:   `{"action":"GUARDRAIL_INTERVENED"}`,
			wantAction: guardrail.ActionFlag,
		},
		{
			name:       "BLOCKED 时改写结果丢弃",
			response:   `{"action":"BLOCKED","texts":["[REDACTED]","keep"]}`,
			wantAction: guardrail.ActionBlock,
			wantReason: "Content violates policy",
		},
		{
			name:       "BLOCKED + 不等长 texts 仍阻断（非 BLOCKED 才判硬失败）",
			response:   `{"action":"BLOCKED","blocked_reason":"policy hit","texts":["only-one"]}`,
			wantAction: guardrail.ActionBlock,
			wantReason: "policy hit",
		},
		{
			name:       "BLOCKED + tool_calls 仍阻断",
			response:   `{"action":"BLOCKED","tool_calls":[{"id":"call_1"}]}`,
			wantAction: guardrail.ActionBlock,
			wantReason: "Content violates policy",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			endpoint, _ := remote(t, c.response)
			v := evaluate(t, k, configFor(endpoint), input("secret", "keep"))
			if v.Action != c.wantAction {
				t.Fatalf("Action = %q, want %q", v.Action, c.wantAction)
			}
			if c.wantReason != "" && v.Reason != c.wantReason {
				t.Errorf("Reason = %q, want %q", v.Reason, c.wantReason)
			}
			if len(v.MaskedTexts) != len(c.wantTexts) {
				t.Fatalf("MaskedTexts = %v, want %v", v.MaskedTexts, c.wantTexts)
			}
			for i := range c.wantTexts {
				if v.MaskedTexts[i] != c.wantTexts[i] {
					t.Errorf("MaskedTexts[%d] = %q, want %q", i, v.MaskedTexts[i], c.wantTexts[i])
				}
			}
			if len(v.MaskedMessages) != 0 {
				t.Errorf("MaskedMessages = %v, want 空（回写通道互斥）", v.MaskedMessages)
			}
		})
	}
}

// TestUntrustedReasonNotInDetail 断言 blocked_reason 只进 Reason（且截断），
// detail 只存命中分类与裁决（设计 §安全要求 3）。
func TestUntrustedReasonNotInDetail(t *testing.T) {
	longReason := strings.Repeat("绝密原文", 600)
	endpoint, _ := remote(t, fmt.Sprintf(`{"action":"BLOCKED","blocked_reason":%q}`, longReason))
	k := mustKind(t, nil)
	v := evaluate(t, k, configFor(endpoint), input("secret"))
	if v.Action != guardrail.ActionBlock {
		t.Fatalf("Action = %q, want block", v.Action)
	}
	if got := len([]rune(v.Reason)); got != 1024 {
		t.Errorf("Reason 长度 = %d rune, want 1024（不可信外部文本先截断）", got)
	}
	raw, err := json.Marshal(v.Detail)
	if err != nil {
		t.Fatalf("序列化 Detail: %v", err)
	}
	if strings.Contains(string(raw), "绝密") || strings.Contains(string(raw), "blocked_reason") {
		t.Errorf("Detail 只能存分类/裁决，实得 %s", raw)
	}
	if v.Detail["remote_action"] != "blocked" || v.Detail["outcome"] != "block" {
		t.Errorf("Detail = %v", v.Detail)
	}
}

// TestIgnoredResponseFields 钉住原样段表的「忽略」分支：
// images / stream_holdback_chars 无写回目标；tools 因 v1 未发送而忽略——
// 已知差异：远端把 tools 写回 data["tools"] 的能力本设计放弃。
func TestIgnoredResponseFields(t *testing.T) {
	k := mustKind(t, nil)
	endpoint, _ := remote(t, `{"action":"NONE","images":["data:image/png;base64,AAA"],"tools":[{"type":"function"}],"stream_holdback_chars":42}`)
	v := evaluate(t, k, configFor(endpoint), input("hello"))
	if v.Action != guardrail.ActionAllow {
		t.Errorf("Action = %q, want allow（tools 被忽略是已知差异，不得判失败）", v.Action)
	}
	if len(v.MaskedTexts) != 0 || len(v.MaskedMessages) != 0 {
		t.Errorf("不应有改写: %+v", v)
	}
}

// TestIntervenedStructuredRewrite 覆盖 GUARDRAIL_INTERVENED 的第二种回写通道。
func TestIntervenedStructuredRewrite(t *testing.T) {
	k := mustKind(t, nil)
	endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"user","content":"[REDACTED]"}]}`)
	in := input("call secret")
	in.Messages = []guardrail.Message{{Role: "user", Content: "call secret"}}
	v := evaluate(t, k, configFor(endpoint), in)
	if v.Action != guardrail.ActionMask {
		t.Fatalf("Action = %q, want mask", v.Action)
	}
	want := []guardrail.Message{{Role: "user", Content: "[REDACTED]"}}
	if !reflect.DeepEqual(v.MaskedMessages, want) {
		t.Errorf("MaskedMessages = %v, want %v", v.MaskedMessages, want)
	}
}

func TestKindContract(t *testing.T) {
	k := mustKind(t, nil)
	if k.Name() != "http" {
		t.Errorf("Name() = %q, want http", k.Name())
	}
	if !k.SupportsMask() {
		t.Error("http 可能经 texts/structured_messages 回写，SupportsMask() 必须为 true")
	}
	if !containsString(guardrail.Registered(), "http") {
		t.Errorf("Registered() = %v, 应含 http", guardrail.Registered())
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestValidate 覆盖配置校验：合法形状、未知字段、自指 URL、超时与并发上限。
func TestValidate(t *testing.T) {
	k := mustKind(t, nil)
	valid := []string{
		`{"url":"https://guard.example.com/guard/evaluate"}`,
		`{"url":"http://127.0.0.1:8080/guard","credential_id":3,"header_secrets":{"Authorization":"api_key"},"headers":{"X-Tenant":"aigate"},"timeout":"3s","max_concurrency":8}`,
		`{"url":"https://guard.example.com/guard","timeout":"1500ms","max_concurrency":1,"failure_mode":"fail_open"}`,
		`{"url":"https://guard.example.com/v2/evaluate"}`,
	}
	for _, cfg := range valid {
		if err := k.Validate(json.RawMessage(cfg)); err != nil {
			t.Errorf("Validate(%s) 应接受，实得 %v", cfg, err)
		}
	}
	invalid := []string{
		``,
		`{}`,
		`{"url":"https://guard.example.com/guard","unknown":1}`,
		`{"url":"ftp://guard.example.com/guard"}`,
		`{"url":"https://guard.example.com/v1/chat/completions"}`,
		`{"url":"https://guard.example.com/v1"}`,
		`{"url":"https://guard.example.com/guard","timeout":"nope"}`,
		`{"url":"https://guard.example.com/guard","timeout":"0s"}`,
		`{"url":"https://guard.example.com/guard","max_concurrency":-1}`,
		`{"url":"https://guard.example.com/guard","max_concurrency":1000}`,
		`{"url":"https://guard.example.com/guard","header_secrets":{"Authorization":"api_key"}}`,
		`{"url":"https://guard.example.com/guard","headers":{"Bad Name":"x"}}`,
		`{"url":"https://guard.example.com/guard","headers":{"X":"bad\nvalue"}}`,
		`{"url":"https://guard.example.com/guard","failure_mode":"fail_sideways"}`,
		`{"url":"https://guard.example.com/guard"} {"extra":true}`,
	}
	for _, cfg := range invalid {
		if err := k.Validate(json.RawMessage(cfg)); err == nil {
			t.Errorf("Validate(%s) 应拒绝，实得 nil", cfg)
		}
	}
}

// TestURLNotSelfDataPlane 同时钉住配置校验与运行期解析两条路径。
func TestURLNotSelfDataPlane(t *testing.T) {
	k := mustKind(t, nil)
	cfg := json.RawMessage(`{"url":"http://127.0.0.1:9999/v1/chat/completions"}`)
	if err := k.Validate(cfg); err == nil {
		t.Fatal("指向 /v1/* 的配置应被拒绝")
	}
	if _, err := k.Evaluate(context.Background(), input("x"), cfg); err == nil {
		t.Fatal("运行期遇到 /v1/* 配置也应失败，不能发起递归调用")
	}
}

// TestRequestContract 断言请求体字段名与通用远程护栏契约一致。
func TestRequestContract(t *testing.T) {
	endpoint, cap := remote(t, `{"action":"NONE"}`)
	k := mustKind(t, nil)
	cfg := json.RawMessage(fmt.Sprintf(
		`{"url":%q,"headers":{"X-Tenant":"aigate"}}`, endpoint))
	in := input("hello", "world")
	in.Messages = []guardrail.Message{{Role: "system", Content: "hi"}, {Role: "user", Content: "hello"}}
	in.Event = guardrail.EventPostCall
	in.InputType = "response"
	in.UserID, in.GroupID = 12, 3
	evaluate(t, k, cfg, in)
	body, header := cap.snapshot()

	wantKeys := []string{
		"input_type", "litellm_call_id", "litellm_trace_id", "texts",
		"structured_messages", "request_data", "litellm_version", "model",
	}
	for _, key := range wantKeys {
		if _, ok := body[key]; !ok {
			t.Errorf("请求体缺字段 %q: %v", key, body)
		}
	}
	if got := body["input_type"]; got != "response" {
		t.Errorf("input_type = %v, want response", got)
	}
	if got := body["litellm_call_id"]; got != "req-1" {
		t.Errorf("litellm_call_id = %v, want req-1", got)
	}
	if got := body["litellm_trace_id"]; got != "req-1" {
		t.Errorf("litellm_trace_id = %v, want req-1", got)
	}
	if got := body["model"]; got != "gpt-test" {
		t.Errorf("model = %v, want gpt-test", got)
	}
	if got, _ := body["litellm_version"].(string); got == "" {
		t.Error("litellm_version 不应为空")
	}
	if got := body["texts"]; !reflect.DeepEqual(got, []any{"hello", "world"}) {
		t.Errorf("texts = %v", got)
	}
	wantRows := []any{
		map[string]any{"role": "system", "content": "hi"},
		map[string]any{"role": "user", "content": "hello"},
	}
	if got := body["structured_messages"]; !reflect.DeepEqual(got, wantRows) {
		t.Errorf("structured_messages = %v, want %v", got, wantRows)
	}
	data, _ := body["request_data"].(map[string]any)
	if data["user_api_key_user_id"] != "12" || data["user_api_key_team_id"] != "3" {
		t.Errorf("request_data = %v", data)
	}
	if _, ok := data["user_api_key_hash"]; !ok {
		t.Errorf("request_data 缺 user_api_key_hash: %v", data)
	}
	if got := header.Get("X-Tenant"); got != "aigate" {
		t.Errorf("X-Tenant = %q, want aigate", got)
	}
	if got := header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	// 入站鉴权头不能泄漏给第三方护栏。
	if got := header.Get("Authorization"); got != "" {
		t.Errorf("不应把入站 Authorization 透传给远端，实得 %q", got)
	}
}

// isHardFailure 判定裁决会被引擎判为契约违约（normalizeVerdict 的 hardFail 通道）。
func isHardFailure(v *guardrail.Verdict) bool {
	switch v.Action {
	case guardrail.ActionAllow, guardrail.ActionFlag, guardrail.ActionMask, guardrail.ActionBlock, guardrail.ActionError:
		return false
	}
	return strings.HasPrefix(string(v.Action), "unappliable_response: ")
}

// TestTextsLengthMismatchHardFails 是动作表外的硬失败：即使 fail_open 也不得放行。
func TestTextsLengthMismatchHardFails(t *testing.T) {
	endpoint, _ := remote(t, `{"action":"NONE","texts":["only-one"]}`)
	k := mustKind(t, nil)
	v := evaluate(t, k, json.RawMessage(fmt.Sprintf(`{"url":%q,"failure_mode":"fail_open"}`, endpoint)),
		input("one", "two"))
	if !isHardFailure(v) {
		t.Fatalf("长度不等必须走契约违约通道，实得 %+v", v)
	}
	if len(v.MaskedTexts) != 0 || len(v.MaskedMessages) != 0 {
		t.Errorf("硬失败不得携带任何改写内容: %+v", v)
	}

	// 引擎级验证：model.Guardrail 的 FailureMode 显式写 fail_open，硬失败仍返回
	// ErrGuardrailUnavailable；而普通运行期错误在 fail_open 下应被放行。
	eng, _, _ := engineWith(t, endpoint, "fail_open")
	_, err := eng.Before(context.Background(), newFlatSurface("one", "two"), guardrail.Meta{Event: guardrail.EventPreCall})
	if !errors.Is(err, guardrail.ErrGuardrailUnavailable) {
		t.Fatalf("fail_open 下长度不等仍应硬失败，实得 err=%v", err)
	}

	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()
	engOpen, _, _ := engineWith(t, srv500.URL+"/guard", "fail_open")
	dec, err := engOpen.Before(context.Background(), newFlatSurface("one", "two"), guardrail.Meta{Event: guardrail.EventPreCall})
	if err != nil {
		t.Fatalf("fail_open 下普通远端故障不应返回 error: %v", err)
	}
	if dec.Action != guardrail.ActionAllow {
		t.Errorf("fail_open 下普通远端故障应放行，实得 %+v", dec)
	}
}

// TestToolCallsReturnedFails 覆盖「未发送却返回 tool_calls」的硬失败。
func TestToolCallsReturnedFails(t *testing.T) {
	endpoint, _ := remote(t, `{"action":"NONE","tool_calls":[{"id":"call_1"}]}`)
	k := mustKind(t, nil)
	v := evaluate(t, k, configFor(endpoint), input("one", "two"))
	if !isHardFailure(v) {
		t.Fatalf("返回 tool_calls 必须走契约违约通道，实得 %+v", v)
	}
	eng, _, _ := engineWith(t, endpoint, "fail_open")
	_, err := eng.Before(context.Background(), newFlatSurface("one", "two"), guardrail.Meta{Event: guardrail.EventPreCall})
	if !errors.Is(err, guardrail.ErrGuardrailUnavailable) {
		t.Fatalf("fail_open 下 tool_calls 仍应硬失败，实得 err=%v", err)
	}

	// 空数组等价「没返回」，不算违约。
	emptyEndpoint, _ := remote(t, `{"action":"NONE","tool_calls":[]}`)
	v = evaluate(t, k, configFor(emptyEndpoint), input("one"))
	if v.Action != guardrail.ActionAllow {
		t.Errorf("tool_calls 空数组应忽略，实得 %+v", v)
	}
}

// TestStructuredEchoDetection 覆盖设计要求的三条：行数不等直接采用、逐行 echo 保留原行、
// 全 echo 改读 texts；以及「过严丢真改写」「过松把多键当 echo」两种误判。
func TestStructuredEchoDetection(t *testing.T) {
	k := mustKind(t, nil)
	sent := []guardrail.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "world"},
	}
	base := input("hello", "world")
	base.Messages = sent

	t.Run("行数不等直接采用返回行", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"user","content":"[REDACTED]"}]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		want := []guardrail.Message{{Role: "user", Content: "[REDACTED]"}}
		if !reflect.DeepEqual(v.MaskedMessages, want) {
			t.Errorf("MaskedMessages = %v, want %v", v.MaskedMessages, want)
		}
		if len(v.MaskedTexts) != 0 {
			t.Errorf("结构化回写时不得同时给 MaskedTexts: %v", v.MaskedTexts)
		}
	})
	t.Run("逐行 echo 保留原行，非 echo 采用返回行", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"system","content":"sys"},{"role":"user","content":"[REDACTED]"},{"role":"assistant","content":"world"}],"texts":["TX1","TX2"]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		want := []guardrail.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "[REDACTED]"},
			{Role: "assistant", Content: "world"},
		}
		if !reflect.DeepEqual(v.MaskedMessages, want) {
			t.Errorf("MaskedMessages = %v, want %v", v.MaskedMessages, want)
		}
		if len(v.MaskedTexts) != 0 {
			t.Errorf("结构化胜出时 texts 链不生效: %v", v.MaskedTexts)
		}
	})
	t.Run("全 echo 改读 texts", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello"},{"role":"assistant","content":"world"}],"texts":["[REDACTED]","world"]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		if len(v.MaskedMessages) != 0 {
			t.Errorf("全部 echo 不应写回结构化消息: %v", v.MaskedMessages)
		}
		if !reflect.DeepEqual(v.MaskedTexts, []string{"[REDACTED]", "world"}) {
			t.Errorf("MaskedTexts = %v", v.MaskedTexts)
		}
	})
	t.Run("全 echo 且无 texts 时只记录", func(t *testing.T) {
		endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello"},{"role":"assistant","content":"world"}]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionFlag {
			t.Errorf("Action = %q, want flag", v.Action)
		}
		if len(v.MaskedMessages) != 0 || len(v.MaskedTexts) != 0 {
			t.Errorf("不应有任何改写: %+v", v)
		}
	})
	t.Run("过严：真实改写不得被当成回显丢弃", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"system","content":"sys"},{"role":"user","content":"[REDACTED]"},{"role":"assistant","content":"world"}]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionMask || len(v.MaskedMessages) != 3 {
			t.Fatalf("真实改写必须走结构化回写，实得 %+v", v)
		}
		if v.MaskedMessages[1].Content != "[REDACTED]" {
			t.Errorf("改写行 = %+v", v.MaskedMessages[1])
		}
	})
	t.Run("过松：多键/丢键都不得当成 echo", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello","tool_call_id":"call_1"},{"role":"assistant","content":"world"}]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionMask || len(v.MaskedMessages) != 3 {
			t.Fatalf("纯双向包含下多键行不是 echo，实得 %+v", v)
		}
	})
	t.Run("过松：真实丢键行不得当成 echo", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"system"},{"role":"user","content":"hello"},{"role":"assistant","content":"world"}]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if v.Action != guardrail.ActionMask || len(v.MaskedMessages) != 3 {
			t.Fatalf("纯双向包含下丢键行不是 echo，实得 %+v", v)
		}
		if v.MaskedMessages[0].Content != "" {
			t.Errorf("丢 content 的行应按返回行采用，实得 %+v", v.MaskedMessages[0])
		}
	})
	t.Run("返回行无法表达成 Message 时硬失败", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`)
		v := evaluate(t, k, configFor(endpoint), base)
		if !isHardFailure(v) {
			t.Fatalf("非字符串 content 不得静默丢弃，实得 %+v", v)
		}
	})
}

// chatBodyWithToolRows 构造带 assistant.tool_calls 与 tool.tool_call_id 的 chat 请求。
func chatBodyWithToolRows() map[string]any {
	return map[string]any{
		"model": "mock-a",
		"messages": []any{
			map[string]any{"role": "user", "content": "look up the secret"},
			map[string]any{
				"role":    "assistant",
				"content": "calling lookup",
				"tool_calls": []any{map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": `{"q":"secret"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "name": "lookup", "content": "tool result"},
		},
	}
}

// surfaceInputFrom 从任意 Surface 派生 EvalInput，模拟引擎给出的 Texts/Units/Messages。
func surfaceInputFrom(s guardrail.Surface) *guardrail.EvalInput {
	units := s.Units()
	texts := make([]string, len(units))
	for i := range units {
		texts[i] = units[i].Text
	}
	in := input(texts...)
	in.Units = units
	in.Messages = s.Messages()
	in.Route = s.Route()
	return in
}

// surfaceInput 从 chat Surface 派生 EvalInput。
func surfaceInput(body map[string]any) *guardrail.EvalInput {
	return surfaceInputFrom(guardrail.NewChatRequestSurface(body))
}

// TestOutboundStructuredMessagesStrictRemote 是跨任务必办 H 的集成用例：
// 严格按 OpenAI 消息类型解析的远端对裁剪行返回 400，
// fail_closed 下会让 tool 流量整站 503；出站必须带完整行。
func TestOutboundStructuredMessagesStrictRemote(t *testing.T) {
	var mu sync.Mutex
	var rows []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parsed, _ := body["structured_messages"].([]any)
		for _, raw := range parsed {
			row, ok := raw.(map[string]any)
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch row["role"] {
			case "tool":
				if _, ok := row["tool_call_id"].(string); !ok {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			case "assistant":
				if _, ok := row["tool_calls"].([]any); !ok {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
		}
		mu.Lock()
		for _, raw := range parsed {
			if row, ok := raw.(map[string]any); ok {
				rows = append(rows, row)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"action":"NONE"}`)
	}))
	defer srv.Close()

	in := surfaceInput(chatBodyWithToolRows())
	v := evaluate(t, mustKind(t, nil), configFor(srv.URL+"/guard/evaluate"), in)
	if v.Action != guardrail.ActionAllow {
		t.Fatalf("严格远端应放行，实得 %+v", v)
	}
	mu.Lock()
	got := append([]map[string]any(nil), rows...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("structured_messages = %v, want 3 完整行", got)
	}
	if _, ok := got[1]["tool_calls"].([]any); !ok {
		t.Errorf("assistant 行缺 tool_calls: %v", got[1])
	}
	if got[2]["tool_call_id"] != "call_1" || got[2]["name"] != "lookup" {
		t.Errorf("tool 行缺 tool_call_id/name: %v", got[2])
	}
	if _, ok := got[0]["tool_calls"]; ok {
		t.Errorf("普通 user 行不应凭空带 tool_calls: %v", got[0])
	}
}

// TestStructuredFullRowEchoIsNotRewrite：发送行现在带工具字段，远端原样回显
// 完整行时必须判为 echo，不能被当成结构化改写（否则含 args 单元会硬失败）。
func TestStructuredFullRowEchoIsNotRewrite(t *testing.T) {
	const echo = `{"action":"NONE","structured_messages":[` +
		`{"role":"assistant","content":"calling lookup","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},` +
		`{"role":"tool","content":"tool result","tool_call_id":"call_1","name":"lookup"}]}`
	endpoint, _ := remote(t, echo)
	in := input("calling lookup", "tool result")
	in.Messages = []guardrail.Message{
		{Role: "assistant", Content: "calling lookup", ToolCalls: json.RawMessage(`[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`)},
		{Role: "tool", Content: "tool result", ToolCallID: "call_1", Name: "lookup"},
	}
	v := evaluate(t, mustKind(t, nil), configFor(endpoint), in)
	if v.Action != guardrail.ActionAllow || len(v.MaskedMessages) != 0 {
		t.Fatalf("完整行回显不得当成改写，实得 %+v", v)
	}
}

// TestStructuredRewritePreservesToolMetadata：结构化改写后的 MaskedMessages
// 必须留着工具字段，否则串行链里的下一个护栏又会发出裁剪行。
func TestStructuredRewritePreservesToolMetadata(t *testing.T) {
	endpoint, _ := remote(t, `{"action":"NONE","structured_messages":[`+
		`{"role":"assistant","content":"calling lookup","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},`+
		`{"role":"tool","content":"[M]tool result","tool_call_id":"call_1","name":"lookup"}]}`)
	in := input("calling lookup", "tool result")
	in.Messages = []guardrail.Message{
		{Role: "assistant", Content: "calling lookup", ToolCalls: json.RawMessage(`[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`)},
		{Role: "tool", Content: "tool result", ToolCallID: "call_1", Name: "lookup"},
	}
	v := evaluate(t, mustKind(t, nil), configFor(endpoint), in)
	if v.Action != guardrail.ActionMask || len(v.MaskedMessages) != 2 {
		t.Fatalf("结构化改写应产出 2 行，实得 %+v", v)
	}
	if string(v.MaskedMessages[0].ToolCalls) != string(in.Messages[0].ToolCalls) {
		t.Errorf("assistant 行丢了 tool_calls: %+v", v.MaskedMessages[0])
	}
	if v.MaskedMessages[1].ToolCallID != "call_1" || v.MaskedMessages[1].Name != "lookup" {
		t.Errorf("tool 行丢了元数据: %+v", v.MaskedMessages[1])
	}
}

// withArguments 构造含 tool_calls.arguments 单元的请求（与 surface_chat 的 Path 形状一致）。
func withArguments() *guardrail.EvalInput {
	in := input("call secret", "{\"token\":\"secret\"}")
	in.Units[1] = guardrail.TextUnit{
		Path: "messages.0.tool_calls.0.function.arguments",
		Text: `{"token":"secret"}`,
		Role: "assistant",
		Kind: guardrail.UnitKindToolArguments,
	}
	in.Messages = []guardrail.Message{{Role: "user", Content: "call secret"}}
	return in
}

// TestStructuredRewriteBlockedWithToolCallArguments 是 Task 17 硬前置的代码级验证（方案 a）：
// 结构化通道不覆盖 arguments，且引擎 rows 胜出即丢弃 texts 链，唯一能静默漏脱敏的路径。
func TestStructuredRewriteBlockedWithToolCallArguments(t *testing.T) {
	k := mustKind(t, nil)
	t.Run("echo texts + 非 echo structured + args 单元 → 硬失败且无改写", func(t *testing.T) {
		endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"user","content":"[REDACTED]"}],"texts":["call secret","{\"token\":\"secret\"}"]}`)
		v := evaluate(t, k, configFor(endpoint), withArguments())
		if !isHardFailure(v) {
			t.Fatalf("echo texts 不能覆盖 arguments 脱敏，实得 %+v", v)
		}
		if len(v.MaskedMessages) != 0 || len(v.MaskedTexts) != 0 {
			t.Errorf("硬失败不得携带改写: %+v", v)
		}
	})
	t.Run("非 echo 结构化回写且无 texts 时硬失败", func(t *testing.T) {
		endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"user","content":"[REDACTED]"}]}`)
		v := evaluate(t, k, configFor(endpoint), withArguments())
		if !isHardFailure(v) {
			t.Fatalf("含 arguments 单元时禁止走结构化回写，实得 %+v", v)
		}
		if len(v.MaskedMessages) != 0 || len(v.MaskedTexts) != 0 {
			t.Errorf("硬失败不得携带改写: %+v", v)
		}
	})
	t.Run("有 texts 时优先 texts（含 arguments 的脱敏）", func(t *testing.T) {
		endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"user","content":"[REDACTED]"}],"texts":["[REDACTED]","{\"token\":\"[REDACTED]\"}"]}`)
		v := evaluate(t, k, configFor(endpoint), withArguments())
		if v.Action != guardrail.ActionMask {
			t.Fatalf("Action = %q, want mask", v.Action)
		}
		if len(v.MaskedMessages) != 0 {
			t.Errorf("不得走结构化回写: %v", v.MaskedMessages)
		}
		if !reflect.DeepEqual(v.MaskedTexts, []string{"[REDACTED]", `{"token":"[REDACTED]"}`}) {
			t.Errorf("MaskedTexts = %v（arguments 必须被脱敏）", v.MaskedTexts)
		}
	})
	t.Run("正例：无 arguments 单元时仍可结构化回写", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"user","content":"[REDACTED]"}]}`)
		in := input("call secret")
		in.Messages = []guardrail.Message{{Role: "user", Content: "call secret"}}
		v := evaluate(t, k, configFor(endpoint), in)
		if v.Action != guardrail.ActionMask || len(v.MaskedMessages) != 1 {
			t.Fatalf("无 arguments 时结构化回写应照常生效，实得 %+v", v)
		}
	})
	t.Run("全 echo 时不触发硬失败", func(t *testing.T) {
		endpoint, _ := remote(t, `{"structured_messages":[{"role":"user","content":"call secret"}]}`)
		v := evaluate(t, k, configFor(endpoint), withArguments())
		if isHardFailure(v) || v.Action != guardrail.ActionAllow {
			t.Errorf("全 echo 不应触发结构化硬前置，实得 %+v", v)
		}
	})
}

// toolArgumentsBodies 是三个入口各含一个工具参数单元的请求体。
// 工具参数单元没有 role 结构化表达位置：结构化回写覆盖不到它，只有 texts 链能改写。
func toolArgumentsBodies() []struct {
	name    string
	body    map[string]any
	surface func(map[string]any) guardrail.Surface
} {
	return []struct {
		name    string
		body    map[string]any
		surface func(map[string]any) guardrail.Surface
	}{
		{"chat.completions", map[string]any{
			"model": "m",
			"messages": []any{map[string]any{
				"role": "assistant", "content": "call secret",
				"tool_calls": []any{map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": `{"token":"secret"}`},
				}},
			}},
		}, guardrail.NewChatRequestSurface},
		{"anthropic.messages", map[string]any{
			"model": "m",
			"messages": []any{map[string]any{
				"role": "assistant", "content": []any{
					map[string]any{"type": "text", "text": "call secret"},
					map[string]any{"type": "tool_use", "id": "toolu_1", "name": "lookup",
						"input": map[string]any{"token": "secret"}},
				},
			}},
		}, guardrail.NewAnthropicRequestSurface},
		{"responses", map[string]any{
			"model": "m",
			"input": []any{
				map[string]any{"type": "message", "role": "assistant", "content": []any{
					map[string]any{"type": "input_text", "text": "call secret"},
				}},
				map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup",
					"arguments": `{"token":"secret"}`},
			},
		}, guardrail.NewResponsesRequestSurface},
	}
}

// TestStructuredRewriteBlockedWithToolArgumentsAcrossSurfaces 是整分支审查 Critical #1 的
// 回归用例：三个 Surface 的工具参数形状都必须被识别。远端只回 structured_messages 时
// 若走结构化回写，引擎会丢弃 texts 链，明文 tool_use.input / function_call.arguments
// 照发上游而裁决/审计记 mask。
func TestStructuredRewriteBlockedWithToolArgumentsAcrossSurfaces(t *testing.T) {
	k := mustKind(t, nil)
	for _, tc := range toolArgumentsBodies() {
		t.Run(tc.name, func(t *testing.T) {
			in := surfaceInputFrom(tc.surface(tc.body))
			if len(in.Texts) != 2 || len(in.Messages) != 1 {
				t.Fatalf("夹具应含 1 行结构化消息 + 1 个工具参数单元，实得 texts=%v rows=%+v", in.Texts, in.Messages)
			}
			if in.Units[1].Text != `{"token":"secret"}` {
				t.Fatalf("工具参数单元 = %+v", in.Units[1])
			}

			t.Run("只回 structured_messages 时禁止结构化回写", func(t *testing.T) {
				endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"assistant","content":"[REDACTED]"}]}`)
				v := evaluate(t, k, configFor(endpoint), in)
				if !isHardFailure(v) {
					t.Fatalf("%s 的工具参数单元未被识别，明文参数会外发: %+v", tc.name, v)
				}
				if len(v.MaskedMessages) != 0 || len(v.MaskedTexts) != 0 {
					t.Errorf("硬失败不得携带改写: %+v", v)
				}
			})

			t.Run("texts 覆盖工具参数时仍走 texts", func(t *testing.T) {
				endpoint, _ := remote(t, `{"action":"GUARDRAIL_INTERVENED","structured_messages":[{"role":"assistant","content":"[REDACTED]"}],"texts":["[REDACTED]","{\"token\":\"[REDACTED]\"}"]}`)
				v := evaluate(t, k, configFor(endpoint), in)
				if v.Action != guardrail.ActionMask || len(v.MaskedMessages) != 0 {
					t.Fatalf("应走 texts 回写，实得 %+v", v)
				}
				if !reflect.DeepEqual(v.MaskedTexts, []string{"[REDACTED]", `{"token":"[REDACTED]"}`}) {
					t.Errorf("MaskedTexts = %v（参数必须被脱敏）", v.MaskedTexts)
				}
			})
		})
	}
}

// TestCredentialDisabled 覆盖凭据停用 / 未找到指定 secret / 正常注入三条路径。
func TestCredentialDisabled(t *testing.T) {
	store, credID := storeWithCredential(t, true, "api_key", "sk-guard-secret")
	endpoint, cap := remote(t, `{"action":"NONE"}`)
	cfg := json.RawMessage(fmt.Sprintf(
		`{"url":%q,"credential_id":%d,"header_secrets":{"Authorization":"api_key"}}`, endpoint, credID))
	k := mustKind(t, store)
	evaluate(t, k, cfg, input("x"))
	_, header := cap.snapshot()
	if got := header.Get("Authorization"); got != "sk-guard-secret" {
		t.Errorf("Authorization = %q, want 凭据里的密钥", got)
	}

	// 停用凭据：按失败处理，不做静默回退，也不能发出站请求。
	if _, err := store.UpdateCredential(context.Background(), credID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("停用凭据失败: %v", err)
	}
	if _, err := k.Evaluate(context.Background(), input("x"), cfg); err == nil {
		t.Fatal("凭据停用应判护栏失败")
	}

	bad := json.RawMessage(fmt.Sprintf(
		`{"url":%q,"credential_id":%d,"header_secrets":{"Authorization":"missing"}}`, endpoint, credID))
	if _, err := k.Evaluate(context.Background(), input("x"), bad); err == nil {
		t.Fatal("找不到指定 secret 应判护栏失败")
	}
}

// TestSSRF 断言收紧 -allow-private-upstreams 后内网护栏 URL 被现有出站防护拦下。
func TestSSRF(t *testing.T) {
	endpoint, cap := remote(t, `{"action":"NONE"}`)
	provider.SetAllowPrivateUpstreams(false)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(true) })
	k := mustKind(t, nil)
	if _, err := k.Evaluate(context.Background(), input("x"), configFor(endpoint)); err == nil {
		t.Fatal("严格模式下内网护栏 URL 应被 SSRF 防护拦下")
	}
	body, _ := cap.snapshot()
	if body != nil {
		t.Errorf("被 SSRF 拦下时不应发出请求，远端却收到 %v", body)
	}
}

// TestRuntimeFailures 覆盖非 2xx、超时与不可解析响应（运行期错误，受 failure_mode 影响）。
func TestRuntimeFailures(t *testing.T) {
	k := mustKind(t, nil)
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv500.Close()
	if _, err := k.Evaluate(context.Background(), input("x"), configFor(srv500.URL+"/guard")); err == nil {
		t.Error("非 2xx 应报错")
	}

	badJSON, _ := remote(t, `not json`)
	if _, err := k.Evaluate(context.Background(), input("x"), configFor(badJSON)); err == nil {
		t.Error("不可解析响应应报错")
	}

	empty, _ := remote(t, ``)
	if _, err := k.Evaluate(context.Background(), input("x"), configFor(empty)); err == nil {
		t.Error("空响应应报错")
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	cfg := json.RawMessage(fmt.Sprintf(`{"url":%q,"timeout":"50ms"}`, slow.URL+"/guard"))
	if _, err := k.Evaluate(context.Background(), input("x"), cfg); err == nil {
		t.Error("超时应报错")
	}
}

// TestEvaluateDefensive 保证配置驱动的输入不会 panic（引擎没有 recover）。
func TestEvaluateDefensive(t *testing.T) {
	k := mustKind(t, nil)
	if _, err := k.Evaluate(context.Background(), nil, nil); err == nil {
		t.Error("nil EvalInput 应报错")
	}
	if _, err := k.Evaluate(nil, input("x"), nil); err == nil { //nolint:staticcheck // 断 nil ctx 防御
		t.Error("nil 配置应报错")
	}
	// 并发共享同一实例：配置缓存与信号量必须并发安全。
	endpoint, _ := remote(t, `{"action":"NONE","texts":["[REDACTED]"]}`)
	cfg := json.RawMessage(fmt.Sprintf(`{"url":%q,"max_concurrency":2}`, endpoint))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := k.Evaluate(context.Background(), input("secret"), cfg)
			if err != nil || v.Action != guardrail.ActionMask {
				t.Errorf("并发 Evaluate = %v, %v", v, err)
			}
		}()
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// 引擎级夹具
// ---------------------------------------------------------------------------

// engineWith 建一个只挂了 http 站点级绑定的引擎；FailureMode 必须显式写。
func engineWith(t *testing.T, endpoint, failureMode string) (*guardrail.Engine, *model.Store, uint) {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "guardrails.db"))
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("建表: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	row := &model.Guardrail{
		Name:        "remote-http",
		Kind:        "http",
		Enabled:     true,
		EventHooks:  `["pre_call"]`,
		Action:      "block",
		FailureMode: failureMode,
		StreamMode:  "observe",
		TimeoutMS:   5000,
		Config:      string(configFor(endpoint)),
	}
	if err := store.CreateGuardrail(ctx, row); err != nil {
		t.Fatalf("创建护栏行: %v", err)
	}
	if err := store.ReplaceGuardrailBindings(ctx, row.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
	}); err != nil {
		t.Fatalf("创建站点绑定: %v", err)
	}
	eng := guardrail.NewEngine(store)
	if err := eng.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return eng, store, row.ID
}

// flatSurface 是引擎级测试用的最小 Surface。
type flatSurface struct {
	units []guardrail.TextUnit
	rows  []guardrail.Message
}

func newFlatSurface(texts ...string) *flatSurface {
	s := &flatSurface{units: make([]guardrail.TextUnit, len(texts))}
	for i, text := range texts {
		s.units[i] = guardrail.TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text, Role: "user"}
	}
	return s
}

func (s *flatSurface) Route() string                           { return "chat.completions" }
func (s *flatSurface) Units() []guardrail.TextUnit             { return s.units }
func (s *flatSurface) Messages() []guardrail.Message           { return s.rows }
func (s *flatSurface) Bytes() ([]byte, error)                  { return nil, nil }
func (s *flatSurface) ApplyMask(masked []string) error         { return nil }
func (s *flatSurface) ApplyMessages([]guardrail.Message) error { return nil }

// storeWithCredential 建一个带单条 header 密钥凭据的测试库。
func storeWithCredential(t *testing.T, enabled bool, key, value string) (*model.Store, uint) {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "creds.db"))
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("建表: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cred := &model.Credential{Name: "guard-secret", Enabled: enabled}
	if err := cred.SetSecrets([]model.SecretItem{
		{Key: key, Value: value, Location: model.SecretLocationHeader},
	}); err != nil {
		t.Fatalf("加密凭据: %v", err)
	}
	if err := store.CreateCredential(context.Background(), cred); err != nil {
		t.Fatalf("创建凭据: %v", err)
	}
	return store, cred.ID
}
