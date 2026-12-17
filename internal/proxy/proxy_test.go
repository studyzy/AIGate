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

package proxy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"aigate/internal/httpx"
	"aigate/internal/model"
)

// okChatBody 是一个结构完整的 OpenAI 兼容成功响应（usage 无 null，便于逐字节比对）。
const okChatBody = `{"id":"chatcmpl-1","object":"chat.completion","model":"mock-a",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

// userOnlyBody 是不含 model 字段的最小 chat 请求体（新链要求显式指定 model）。
const userOnlyBody = `{"messages":[{"role":"user","content":"hi"}]}`

// assertErrorResponse 断言统一错误响应（状态码 + error.message + error.code）。
func assertErrorResponse(t *testing.T, resp *http.Response, wantStatus int, wantMessage string) {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", resp.StatusCode, wantStatus, readBody(t, resp))
	}
	body := readBody(t, resp)
	var eb httpx.ErrorBody
	if err := json.Unmarshal([]byte(body), &eb); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	if eb.Error.Message != wantMessage {
		t.Fatalf("error.message = %q, want %q", eb.Error.Message, wantMessage)
	}
	if eb.Error.Code != wantStatus {
		t.Fatalf("error.code = %d, want %d", eb.Error.Code, wantStatus)
	}
}

// ---------------------------------------------------------------------------
// 1. 鉴权
// ---------------------------------------------------------------------------

func TestChatCompletions_Authentication(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	_, validToken := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	disabledKey, disabledToken := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	if _, err := e.store.UpdateAPIKey(ctx(), disabledKey.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable api key: %v", err)
	}

	t.Run("missing authorization", func(t *testing.T) {
		resp := e.postChat(t, "", reqWithModel("mock-a"), nil)
		assertErrorResponse(t, resp, http.StatusUnauthorized, "missing API key")
	})

	t.Run("unknown token", func(t *testing.T) {
		resp := e.postChat(t, "sk-this-token-does-not-exist", reqWithModel("mock-a"), nil)
		assertErrorResponse(t, resp, http.StatusUnauthorized, "invalid API key")
	})

	t.Run("disabled key", func(t *testing.T) {
		resp := e.postChat(t, disabledToken, reqWithModel("mock-a"), nil)
		assertErrorResponse(t, resp, http.StatusUnauthorized, "invalid API key")
	})

	t.Run("valid key passes", func(t *testing.T) {
		resp := e.postChat(t, validToken, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusOK)
		if body := readBody(t, resp); body != okChatBody {
			t.Fatalf("body = %q, want upstream body echoed", body)
		}
	})
}

// ---------------------------------------------------------------------------
// 2. 解析 / 解析模型错误分支
// ---------------------------------------------------------------------------

func TestChatCompletions_RequestErrors(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	bound := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	_, boundToken := mustCreateKey(t, e.store, e.user.ID, 0, primary(bound.ID, 0))
	_, noBindingToken := mustCreateKey(t, e.store, e.user.ID, 0)

	t.Run("invalid json body", func(t *testing.T) {
		resp := e.postChat(t, boundToken, `{"model":"mock-a","messages":[`, nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "invalid json body")
	})

	t.Run("model is required when absent", func(t *testing.T) {
		resp := e.postChat(t, noBindingToken, userOnlyBody, nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "model is required")
	})

	t.Run("explicit model not found", func(t *testing.T) {
		resp := e.postChat(t, boundToken, reqWithModel("not-bound-model"), nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "unknown model")
	})

	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream must not be called on request error paths, got %d calls", got)
	}
}

// ---------------------------------------------------------------------------
// 2a. 密钥的下游名绑定放行
// ---------------------------------------------------------------------------

// 通配绑定密钥可调用所有已启用的下游名，即使没有逐条绑定。
func TestAllModelsKey_AllowsUnboundEnabledModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	a := mustCreateProviderModel(t, e.store, newProviderModel("svcA", e.upstream.URL))
	b := mustCreateProviderModel(t, e.store, newProviderModel("svcB", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0), primary(b.ID, 0))
	if err := e.store.ReplaceKeyServiceModels(ctx(), key.ID, []uint{0}); err != nil {
		t.Fatalf("bind all models: %v", err)
	}

	for _, name := range []string{"svcB", "svcA"} {
		resp := e.postChat(t, token, reqWithModel(name), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)
	}
	if got := e.rec.Calls(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}
}

// 通配绑定不放行停用的下游名，仍按 unknown model 拒绝。
func TestAllModelsKey_StillRejectsDisabledModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	a := mustCreateProviderModel(t, e.store, newProviderModel("svcA", e.upstream.URL))
	b := mustCreateProviderModel(t, e.store, newProviderModel("svcB", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0), primary(b.ID, 0))
	if err := e.store.ReplaceKeyServiceModels(ctx(), key.ID, []uint{0}); err != nil {
		t.Fatalf("bind all models: %v", err)
	}
	svcB, err := e.store.GetServiceModelByNameKey(ctx(), "svcB")
	if err != nil {
		t.Fatalf("get service model svcB: %v", err)
	}
	if _, err := e.store.UpdateServiceModel(ctx(), svcB.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable service model svcB: %v", err)
	}

	resp := e.postChat(t, token, reqWithModel("svcB"), nil)
	assertErrorResponse(t, resp, http.StatusBadRequest, "unknown model")
	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 for disabled model", got)
	}
}

// 空绑定集合仍表示「不可调用任何模型」，不得静默提权。
func TestEmptyBindingsKey_StillRejectsAllModels(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	a := mustCreateProviderModel(t, e.store, newProviderModel("svcA", e.upstream.URL))
	b := mustCreateProviderModel(t, e.store, newProviderModel("svcB", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0), primary(b.ID, 0))
	if err := e.store.ReplaceKeyServiceModels(ctx(), key.ID, []uint{}); err != nil {
		t.Fatalf("clear bindings: %v", err)
	}

	for _, name := range []string{"svcA", "svcB"} {
		resp := e.postChat(t, token, reqWithModel(name), nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "model not allowed for this key")
	}
	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 for empty bindings", got)
	}
}

// 只显式绑定单个下游名的密钥，权限范围不变。
func TestExplicitBindingsKey_Unchanged(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	a := mustCreateProviderModel(t, e.store, newProviderModel("svcA", e.upstream.URL))
	b := mustCreateProviderModel(t, e.store, newProviderModel("svcB", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0), primary(b.ID, 0))
	svcA, err := e.store.GetServiceModelByNameKey(ctx(), "svcA")
	if err != nil {
		t.Fatalf("get service model svcA: %v", err)
	}
	if err := e.store.ReplaceKeyServiceModels(ctx(), key.ID, []uint{svcA.ID}); err != nil {
		t.Fatalf("bind svcA only: %v", err)
	}

	resp := e.postChat(t, token, reqWithModel("svcA"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	resp = e.postChat(t, token, reqWithModel("svcB"), nil)
	assertErrorResponse(t, resp, http.StatusBadRequest, "model not allowed for this key")
}

// ---------------------------------------------------------------------------
// 3. max_tokens 强制
// ---------------------------------------------------------------------------

func TestChatCompletions_EnforceMaxTokens(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	_, cappedToken := mustCreateKey(t, e.store, e.user.ID, 100, primary(m.ID, 0))
	_, uncappedToken := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	t.Run("caps max_tokens", func(t *testing.T) {
		resp := e.postChat(
			t,
			cappedToken,
			`{"model":"mock-a","max_tokens":5000,"messages":[{"role":"user","content":"hi"}]}`,
			nil,
		)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		body := e.rec.Body()
		if got, ok := bodyNumber(t, body, "max_tokens"); !ok || got != 100 {
			t.Fatalf("upstream max_tokens = %v (present=%v), want 100", got, ok)
		}
	})

	t.Run("caps max_completion_tokens", func(t *testing.T) {
		resp := e.postChat(
			t,
			cappedToken,
			`{"model":"mock-a","max_completion_tokens":5000,"messages":[{"role":"user","content":"hi"}]}`,
			nil,
		)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		body := e.rec.Body()
		if got, ok := bodyNumber(t, body, "max_tokens"); !ok || got != 100 {
			t.Fatalf("upstream max_tokens = %v (present=%v), want 100", got, ok)
		}
		if _, ok := body["max_completion_tokens"]; ok {
			t.Fatalf("upstream body must not keep max_completion_tokens for a legacy model: %v", body)
		}
	})

	t.Run("injects max_tokens when both absent", func(t *testing.T) {
		resp := e.postChat(t, cappedToken, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		body := e.rec.Body()
		if got, ok := bodyNumber(t, body, "max_tokens"); !ok || got != 100 {
			t.Fatalf("upstream max_tokens = %v (present=%v), want 100 injected", got, ok)
		}
	})

	t.Run("key without limit does not inject", func(t *testing.T) {
		resp := e.postChat(t, uncappedToken, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		body := e.rec.Body()
		if _, ok := body["max_tokens"]; ok {
			t.Fatalf("upstream body must not contain max_tokens when key has no limit: %v", body)
		}
		if _, ok := body["max_completion_tokens"]; ok {
			t.Fatalf("upstream body must not contain max_completion_tokens when key has no limit: %v", body)
		}
	})
}

// TestEnforceMaxTokens_MaxOutputTokens 覆盖 Responses 形态请求的 max_output_tokens：
// 与 chat 字段同样受密钥上限压制；出现该字段时不得注入 chat 专有的 max_tokens。
//
// 测试手段说明：入站走 /v1/chat/completions（上游 mock 最稳），但请求体本身是
// Responses 形态（带 max_output_tokens、不带 messages），由 enforceMaxTokens 按
// 「请求体形态」对待——这正是 fix round 2 引入的判定依据。
//
// 当前事实：生产入口已在转换前施加压制（POST /v1/responses 的 §5.4.1 第 4 步，
// 见 internal/proxy/responses_ingress.go 的 prepareResponsesTokens）。本测试仍直接构造
// Responses 形态请求体、走 /v1/chat/completions，是为了**单独**钉住 enforceMaxTokens
// 受形态驱动的判定，不与 Responses 入口的其他步骤耦合；入口自身的端到端覆盖见
// responses_ingress_test.go 的 TestResponsesIngress_PassthroughCapsMaxOutputTokens 与
// TestResponsesIngress_KeyMaxTokensCap。
// chat 形态由 TestEnforceMaxTokens_ChatShapedMaxOutputTokens 覆盖。
func TestEnforceMaxTokens_MaxOutputTokens(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	_, cappedToken := mustCreateKey(t, e.store, e.user.ID, 100, primary(m.ID, 0))

	tests := []struct {
		name string
		body string
		// want 断言受压制字段的取值；未列出的受压制字段断言为「不存在」。
		want    map[string]float64
		absent  []string
		context string
	}{
		{
			name:    "over limit is capped and no max_tokens injected",
			body:    `{"model":"mock-a","max_output_tokens":9999}`,
			want:    map[string]float64{"max_output_tokens": 100},
			absent:  []string{"max_tokens", "max_completion_tokens"},
			context: "超限收敛为上限；出现 max_output_tokens 时不得注入 chat 专有的 max_tokens",
		},
		{
			name:    "negative is capped",
			body:    `{"model":"mock-a","max_output_tokens":-1}`,
			want:    map[string]float64{"max_output_tokens": 100},
			absent:  []string{"max_tokens", "max_completion_tokens"},
			context: "非正数视作「不限」，收敛为上限",
		},
		{
			name:    "under limit is untouched",
			body:    `{"model":"mock-a","max_output_tokens":50}`,
			want:    map[string]float64{"max_output_tokens": 50},
			absent:  []string{"max_tokens", "max_completion_tokens"},
			context: "未超限不动",
		},
		{
			name:    "output and chat fields are independent",
			body:    `{"model":"mock-a","max_output_tokens":50,"max_tokens":9999}`,
			want:    map[string]float64{"max_output_tokens": 50, "max_tokens": 100},
			absent:  []string{"max_completion_tokens"},
			context: "两个字段各自按上限收敛、互不干扰",
		},
		{
			// Responses 形态（无 messages）：null 经 json.Unmarshal 得到 nil 但 key 保留，
			// 实质等于「没有有效上限」，不能当作「客户端已给上限」而短路。
			// 注回 max_output_tokens，而不是塞 chat 专有的 max_tokens。
			name:    "responses-shaped null counts as absent and injects a cap",
			body:    `{"model":"mock-a","max_output_tokens":null}`,
			want:    map[string]float64{"max_output_tokens": 100},
			absent:  []string{"max_tokens", "max_completion_tokens"},
			context: "null 等同于未提供，且不得注入 chat 专有的 max_tokens",
		},
		{
			// Responses 形态：非数值（字符串）没有有效上限：不压制（逐字约束：非数值忽略），但必须补上限。
			name:    "responses-shaped non-numeric counts as absent and injects a cap",
			body:    `{"model":"mock-a","max_output_tokens":"9999"}`,
			want:    map[string]float64{"max_output_tokens": 100},
			absent:  []string{"max_tokens", "max_completion_tokens"},
			context: "非数值不压制，但也不得让上游无上限",
		},
		{
			name:    "responses-shaped boolean counts as absent and injects a cap",
			body:    `{"model":"mock-a","max_output_tokens":true}`,
			want:    map[string]float64{"max_output_tokens": 100},
			absent:  []string{"max_tokens", "max_completion_tokens"},
			context: "布尔同样不是有效上限",
		},
		{
			// chat 侧既有语义不变：max_completion_tokens 非数值 → 注入 max_tokens。
			name:    "non-numeric chat field still injects max_tokens",
			body:    `{"model":"mock-a","max_completion_tokens":"9999","messages":[{"role":"user","content":"hi"}]}`,
			want:    map[string]float64{"max_tokens": 100},
			absent:  []string{"max_output_tokens"},
			context: "chat 字段的非数值同样不算有效上限",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := e.postChat(t, cappedToken, tc.body, nil)
			assertStatus(t, resp, http.StatusOK)
			_ = readBody(t, resp)

			body := e.rec.Body()
			for key, want := range tc.want {
				if got, ok := bodyNumber(t, body, key); !ok || got != want {
					t.Fatalf("upstream %s = %v (present=%v), want %v: %s", key, got, ok, want, tc.context)
				}
			}
			for _, key := range tc.absent {
				if v, ok := body[key]; ok {
					t.Fatalf("upstream body must not contain %s, got %#v: %s", key, v, tc.context)
				}
			}
		})
	}
}

// TestEnforceMaxTokens_ChatShapedMaxOutputTokens 固定「chat 形态请求的 max_output_tokens 行为」：
// 带 messages 的请求是 chat 请求，max_output_tokens 是非标准字段，网关既不压制也不改写也不删除，
// 只在客户端确实给了 max_output_tokens 时原样透传；上限一律按 chat 既有语义经 max_tokens 施加。
// 否则严格校验的 openai-completions 上游可能因被塞入的 max_output_tokens 而 400。
func TestEnforceMaxTokens_ChatShapedMaxOutputTokens(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	_, cappedToken := mustCreateKey(t, e.store, e.user.ID, 100, primary(m.ID, 0))

	tests := []struct {
		name string
		body string
		// wantOutput 断言 max_output_tokens 原样保留（nil 表示仍为 JSON null）。
		wantOutput any
		// wantMaxTokens 断言按 chat 语义注入的 max_tokens。
		wantMaxTokens float64
		context       string
	}{
		{
			// null 原样透传，同时按 chat 语义注入 max_tokens=limit。
			name:          "null max_output_tokens is passed through untouched",
			body:          `{"model":"mock-a","max_output_tokens":null,"messages":[{"role":"user","content":"hi"}]}`,
			wantOutput:    nil,
			wantMaxTokens: 100,
			context:       "不得把 null 改写为 100 下发给 chat 上游",
		},
		{
			// 未超限的数值不动，也不压制。
			name:          "in-range max_output_tokens is not rewritten",
			body:          `{"model":"mock-a","max_output_tokens":50,"messages":[{"role":"user","content":"hi"}]}`,
			wantOutput:    float64(50),
			wantMaxTokens: 100,
			context:       "chat 形态不压制 max_output_tokens",
		},
		{
			// 超出 limit 的数值在 chat 形态下也不改写，上限由 max_tokens 承担。
			name:          "over-limit max_output_tokens is not rewritten",
			body:          `{"model":"mock-a","max_output_tokens":9999,"messages":[{"role":"user","content":"hi"}]}`,
			wantOutput:    float64(9999),
			wantMaxTokens: 100,
			context:       "chat 形态不改写 max_output_tokens，上限经 max_tokens 施加",
		},
		{
			name:          "string max_output_tokens is passed through untouched",
			body:          `{"model":"mock-a","max_output_tokens":"9999","messages":[{"role":"user","content":"hi"}]}`,
			wantOutput:    "9999",
			wantMaxTokens: 100,
			context:       "非数值同样原样透传，交给上游拒绝",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := e.postChat(t, cappedToken, tc.body, nil)
			assertStatus(t, resp, http.StatusOK)
			_ = readBody(t, resp)

			body := e.rec.Body()
			if got, ok := body["max_output_tokens"]; !ok || got != tc.wantOutput {
				t.Fatalf("upstream max_output_tokens = %#v (present=%v), want %#v: %s",
					got, ok, tc.wantOutput, tc.context)
			}
			if got, ok := bodyNumber(t, body, "max_tokens"); !ok || got != tc.wantMaxTokens {
				t.Fatalf("upstream max_tokens = %v (present=%v), want %v: chat 形态必须经 max_tokens 施加上限",
					got, ok, tc.wantMaxTokens)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. 模型名替换 / 解析
// ---------------------------------------------------------------------------

func TestChatCompletions_ModelNameReplacement(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	primaryModel := mustCreateProviderModel(t, e.store, newProviderModel("mock-gpt", e.upstream.URL))
	aliasModel := mustCreateProviderModel(t, e.store, newProviderModel("vendor/model:free", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	// 两个下游名都绑定到同一密钥：解析链按请求里的名字选下游名。
	plain := mustAddCandidateService(t, e.store, "mock-gpt", primaryModel)
	alias := mustAddCandidateService(t, e.store, "vendor/model:free", aliasModel)
	mustBindServiceModels(t, e.store, key.ID, plain.ID, alias.ID)

	t.Run("case-insensitive match replaced by stored id", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("MOCK-GPT"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		if got := e.rec.Body()["model"]; got != "mock-gpt" {
			t.Fatalf("upstream body.model = %v, want stored model_id %q", got, "mock-gpt")
		}
	})

	t.Run("slug alias match replaced by stored id", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("VENDOR-MODEL-FREE"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		if got := e.rec.Body()["model"]; got != "vendor/model:free" {
			t.Fatalf("upstream body.model = %v, want stored model_id %q", got, "vendor/model:free")
		}
	})

	t.Run("unspecified model is rejected", func(t *testing.T) {
		resp := e.postChat(t, token, userOnlyBody, nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "model is required")
	})
}

// ---------------------------------------------------------------------------
// 5. 自定义头透传
// ---------------------------------------------------------------------------

func TestChatCompletions_CustomHeaderPassthrough(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := newProviderModel("mock-a", e.upstream.URL)
	m.CustomHTTPHeaders = `{"X-Feature":"beta"}`
	mustCreateProviderModel(t, e.store, m)
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	t.Run("matching value is forwarded", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("mock-a"), map[string]string{"X-Feature": "beta"})
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		if got := e.rec.Header("X-Feature"); got != "beta" {
			t.Fatalf("upstream X-Feature = %q, want %q", got, "beta")
		}
	})

	t.Run("mismatching value drops the header", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("mock-a"), map[string]string{"X-Feature": "gamma"})
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		if got := e.rec.Header("X-Feature"); got != "" {
			t.Fatalf("upstream X-Feature = %q, want empty (passthrough disabled)", got)
		}
	})
}

// ---------------------------------------------------------------------------
// 6. 非流式透传
// ---------------------------------------------------------------------------

func TestChatCompletions_NonStreamingPassthrough(t *testing.T) {
	// 逐字透传的唯一例外是 model 字段：它必须回显客户端请求的下游名（设计 §7 回显口径），
	// 其余每个字节（含字段顺序与空白）都必须与上游完全一致。
	t.Run("200 body is echoed verbatim except the model field", func(t *testing.T) {
		e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
		m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
		svc := mustCreateServiceModel(t, e.store, "Downstream-A")
		mustAddTarget(t, e.store, svc.ID, m.ID, 0)
		key, token := mustCreateKey(t, e.store, e.user.ID, 0)
		mustBindServiceModels(t, e.store, key.ID, svc.ID)

		resp := e.postChat(t, token, reqWithModel("Downstream-A"), nil)
		assertStatus(t, resp, http.StatusOK)
		body := readBody(t, resp)
		want := withJSONModel(t, okChatBody, "Downstream-A")
		if body != want {
			t.Fatalf("client body = %q, want verbatim upstream body with model rewritten %q", body, want)
		}
		// 显式钉住 model 字段值，避免 helper 掩盖「没改写」。
		var decoded struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if decoded.Model != "Downstream-A" {
			t.Fatalf("body.model = %q, want the downstream name Downstream-A", decoded.Model)
		}
	})

	t.Run("429 status and body are forwarded", func(t *testing.T) {
		const rateLimitedBody = `{"error":{"message":"rate limited","type":"rate_limit_error"}}`
		e := newEnv(t, respondConstantJSON(http.StatusTooManyRequests, rateLimitedBody))
		m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusTooManyRequests)
		if body := readBody(t, resp); body != rateLimitedBody {
			t.Fatalf("client body = %q, want %q", body, rateLimitedBody)
		}
	})
}

// ---------------------------------------------------------------------------
// 7. 流式
// ---------------------------------------------------------------------------

func TestChatCompletions_Streaming(t *testing.T) {
	const streamUsage = `{"prompt_tokens":4,"completion_tokens":6,"total_tokens":10}`

	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("mock upstream response writer does not support flushing")
			return
		}
		for _, chunk := range []string{
			`data: {"choices":[{"delta":{"content":"he"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"llo"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{}}],"usage":` + streamUsage + `}` + "\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, chunk)
			flusher.Flush()
		}
	})
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token, `{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	assertStatus(t, resp, http.StatusOK)
	body := readBody(t, resp)

	if !strings.Contains(body, "data: ") {
		t.Fatalf("streaming response should contain SSE data chunks, got %q", body)
	}
	if !strings.Contains(body, `"content":"he"`) || !strings.Contains(body, `"content":"llo"`) {
		t.Fatalf("streaming chunks were not forwarded verbatim, got %q", body)
	}
	if trimmed := strings.TrimSpace(body); !strings.HasSuffix(trimmed, "data: [DONE]") {
		t.Fatalf("streaming response should end with %q, got %q", "data: [DONE]", trimmed)
	}

	if got := e.rec.Body()["stream"]; got != true {
		t.Fatalf("upstream body.stream = %v, want true", got)
	}
	if got := e.rec.Header("Content-Type"); got != "application/json" {
		t.Fatalf("upstream Content-Type = %q, want application/json", got)
	}

	// 流结束后用量应被记账。
	e.stopUsage()
	read := openReadDB(t, e.dsn)
	var row model.LLMUsageLog
	if err := read.Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("load streaming usage log: %v", err)
	}
	if row.APIKeyID != key.ID || row.Model != "mock-a" {
		t.Fatalf("streaming usage log = %+v, want key_id=%d model=mock-a", row, key.ID)
	}
	if row.StatusCode != http.StatusOK {
		t.Fatalf("streaming usage status_code = %d, want 200", row.StatusCode)
	}
	if row.TotalTokens != 10 || row.PromptTokens != 4 || row.CompletionTokens != 6 {
		t.Fatalf("streaming usage tokens = %+v, want prompt=4 completion=6 total=10", row)
	}
}

// ---------------------------------------------------------------------------
// 8. 上游不可达
// ---------------------------------------------------------------------------

func TestChatCompletions_UpstreamUnreachable(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))

	// 先起再关，得到一个保证无人监听的端口。
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", deadURL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	var eb httpx.ErrorBody
	body := readBody(t, resp)
	if err := json.Unmarshal([]byte(body), &eb); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	if !strings.HasPrefix(eb.Error.Message, "failed to connect to LLM backend") {
		t.Fatalf("error.message = %q, want prefix %q", eb.Error.Message, "failed to connect to LLM backend")
	}
}

// ---------------------------------------------------------------------------
// 9. /v1/models
// ---------------------------------------------------------------------------

func TestListModels(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))

	mixedCase := mustCreateProviderModel(t, e.store, newProviderModel("Mock-GPT", e.upstream.URL))
	dupLower := mustCreateProviderModel(t, e.store, newProviderModel("mock-gpt", e.upstream.URL))
	// 注意：ProviderModel.Enabled 带 `default:true`，GORM 在 Create 时会忽略 false 零值，
	// 因此禁用必须走 UpdateProviderModel 的 map 更新（否则会静默落成启用）。
	disabled := mustCreateProviderModel(t, e.store, newProviderModel("mock-disabled", e.upstream.URL))
	if _, err := e.store.UpdateProviderModel(ctx(), disabled.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable provider model: %v", err)
	}

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	// 前两个上游同名（name_key 归一后一致），归入同一个下游名；
	// 停用的上游单独一个下游名，用来钉住「上游停用 → 档内无可用候选 → 400」。
	live := mustAddCandidateService(t, e.store, "Mock-GPT", mixedCase, dupLower)
	dead := mustAddCandidateService(t, e.store, "mock-disabled", disabled)
	mustBindServiceModels(t, e.store, key.ID, live.ID, dead.ID)

	resp := e.getModels(t, token)
	assertStatus(t, resp, http.StatusOK)

	var payload struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Created int64  `json:"created"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	raw := readBody(t, resp)
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode models payload: %v", err)
	}
	if payload.Object != "list" {
		t.Fatalf("object = %q, want %q", payload.Object, "list")
	}
	// 下游名按 name_key 去重（"Mock-GPT" 与 "mock-gpt" 归一后同名）；
	// /v1/models 只列绑定的 service_models：不再小写化名字、不再按上游启停过滤、不再注入 auto。
	if len(payload.Data) != 2 {
		t.Fatalf(
			"data len = %d, want 2 bound service models (name_key deduped, no auto): %+v",
			len(payload.Data),
			payload.Data,
		)
	}
	ids := map[string]bool{}
	for _, got := range payload.Data {
		ids[got.ID] = true
		if got.Object != "model" {
			t.Fatalf("object = %q, want %q", got.Object, "model")
		}
		if got.OwnedBy != "aigate" {
			t.Fatalf("owned_by = %q, want %q", got.OwnedBy, "aigate")
		}
	}
	if !ids["Mock-GPT"] || !ids["mock-disabled"] || ids["auto"] {
		t.Fatalf("ids = %v, want exactly the two bound service model names: %s", ids, raw)
	}
	// 上游停用不影响下游名的可见性，但档内无可用上游 → 400，不降档。
	resp = e.postChat(t, token, reqWithModel("mock-disabled"), nil)
	assertErrorResponse(t, resp, http.StatusBadRequest, "no available upstream model for this model")

	t.Run("no auth", func(t *testing.T) {
		resp := e.getModels(t, "")
		assertErrorResponse(t, resp, http.StatusUnauthorized, "missing API key")
	})
}

// listModelEntries 解析 /v1/models 的 data 数组，供别名断言复用。
func listModelEntries(t *testing.T, e *env, token string) []map[string]any {
	t.Helper()
	resp := e.getModels(t, token)
	assertStatus(t, resp, http.StatusOK)
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &payload); err != nil {
		t.Fatalf("decode models payload: %v", err)
	}
	return payload.Data
}

// aliasStrings 把 JSON 数组转成字符串切片，便于逐项比对。
func aliasStrings(t *testing.T, v any) []string {
	t.Helper()
	items, ok := v.([]any)
	if !ok {
		t.Fatalf("value = %v, want an array", v)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("array item = %v, want string", item)
		}
		out = append(out, s)
	}
	return out
}

// aliasModel 建一个带能力声明的下游名并绑定密钥，返回 /v1/models 的单个条目。
func aliasModel(t *testing.T, id, modelName string, window, maxOutput int, image bool, efforts string) map[string]any {
	t.Helper()
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	upstream := mustCreateProviderModel(t, e.store, newProviderModel(id, e.upstream.URL))
	svc := &model.ServiceModel{
		Name:                modelName,
		DisplayName:         modelName,
		Enabled:             true,
		RoutingStrategy:     "decision",
		RoutingStrategyArgs: "{}",
		ContextWindow:       window,
		MaxOutputTokens:     maxOutput,
		SupportsImage:       image,
		EffortLevels:        efforts,
	}
	if svc.Name == "" {
		svc.Name = id
	}
	if err := e.store.CreateServiceModel(ctx(), svc); err != nil {
		t.Fatalf("create service model %q: %v", svc.Name, err)
	}
	mustAddTarget(t, e.store, svc.ID, upstream.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)
	entries := listModelEntries(t, e, token)
	if len(entries) != 1 {
		t.Fatalf("data len = %d, want 1: %+v", len(entries), entries)
	}
	return entries[0]
}

// TestListModels_Aliases_Configured 覆盖真值齐备时全部别名与 A1 派生口径。
func TestListModels_Aliases_Configured(t *testing.T) {
	got := aliasModel(t, "alias-rich", "Rich Model", 200000, 64000, true, "none,low,high")
	if got["name"] != "Rich Model" || got["display_name"] != "Rich Model" {
		t.Fatalf("name/display_name = %v / %v", got["name"], got["display_name"])
	}
	if got["context_window"] != float64(200000) || got["context_length"] != float64(200000) {
		t.Fatalf("context_window/context_length = %v / %v", got["context_window"], got["context_length"])
	}
	if got["max_input_tokens"] != float64(136000) || got["max_output_tokens"] != float64(64000) {
		t.Fatalf("max_input_tokens/max_output_tokens = %v / %v", got["max_input_tokens"], got["max_output_tokens"])
	}
	if got["supports_image"] != true || got["mode"] != "chat" {
		t.Fatalf("supports_image/mode = %v / %v", got["supports_image"], got["mode"])
	}
	wantImage := []string{"text", "image"}
	if gotInput := aliasStrings(t, got["input"]); !slices.Equal(gotInput, wantImage) {
		t.Fatalf("input = %v, want %v", gotInput, wantImage)
	}
	if gotInput := aliasStrings(t, got["input_modalities"]); !slices.Equal(gotInput, wantImage) {
		t.Fatalf("input_modalities = %v, want %v", gotInput, wantImage)
	}
	if gotOutput := aliasStrings(t, got["output_modalities"]); !slices.Equal(gotOutput, []string{"text"}) {
		t.Fatalf("output_modalities = %v, want [text]", gotOutput)
	}
	effort, ok := got["effort"].(map[string]any)
	if !ok {
		t.Fatalf("effort = %v, want object", got["effort"])
	}
	if levels := aliasStrings(t, effort["supported_levels"]); !slices.Equal(levels, []string{"low", "high"}) {
		t.Fatalf("effort.supported_levels = %v, want [low high]", levels)
	}
	reasoning, ok := got["reasoning"].(map[string]any)
	if !ok {
		t.Fatalf("reasoning = %v, want object", got["reasoning"])
	}
	for _, key := range []string{"supported_reasoning_levels", "reasoning.supported_efforts"} {
		var values any
		if key == "supported_reasoning_levels" {
			values = got[key]
		} else {
			values = reasoning["supported_efforts"]
		}
		if levels := aliasStrings(t, values); !slices.Equal(levels, []string{"none", "low", "high"}) {
			t.Fatalf("%s = %v, want [none low high]", key, levels)
		}
	}
	if levels := aliasStrings(t, got["effort_levels"]); !slices.Equal(levels, []string{"none", "low", "high"}) {
		t.Fatalf("effort_levels = %v, want [none low high]", levels)
	}
}

// TestListModels_Aliases_Unconfigured 覆盖能力派生别名省略、常量别名仍在。
func TestListModels_Aliases_Unconfigured(t *testing.T) {
	got := aliasModel(t, "alias-bare", "", 0, 0, false, "")
	for _, key := range []string{"name", "display_name"} {
		if got[key] != "alias-bare" {
			t.Fatalf("%s = %v, want alias-bare", key, got[key])
		}
	}
	if got["mode"] != "chat" {
		t.Fatalf("mode = %v, want chat", got["mode"])
	}
	for _, key := range []string{"input", "input_modalities", "output_modalities"} {
		if values := aliasStrings(t, got[key]); !slices.Equal(values, []string{"text"}) {
			t.Fatalf("%s = %v, want [text]", key, values)
		}
	}
	for _, key := range []string{"context_length", "max_input_tokens", "effort", "supported_reasoning_levels", "reasoning"} {
		if _, present := got[key]; present {
			t.Fatalf("%s should be omitted, got %v", key, got[key])
		}
	}
	for _, key := range []string{"context_window", "max_output_tokens", "effort_levels"} {
		if v, present := got[key]; !present || v != nil {
			t.Fatalf("%s = %v (present=%v), want explicit null", key, v, present)
		}
	}
	if got["supports_image"] != false {
		t.Fatalf("supports_image = %v, want false", got["supports_image"])
	}
}

// TestListModels_Aliases_NonPositiveInputBudget 覆盖减法非正时省略 max_input_tokens。
func TestListModels_Aliases_NonPositiveInputBudget(t *testing.T) {
	got := aliasModel(t, "alias-inverted", "", 1000, 2000, false, "")
	if _, present := got["max_input_tokens"]; present {
		t.Fatalf("max_input_tokens should be omitted, got %v", got["max_input_tokens"])
	}
}

// 通配密钥的 /v1/models 列出所有已启用的下游名，停用的名字不出现，且每项仍带能力别名字段。
func TestModels_AllModelsKeyListsEveryEnabledName(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	mustCreateServiceModel(t, e.store, "svcA")
	mustCreateServiceModel(t, e.store, "svcB")
	svcC := mustCreateServiceModel(t, e.store, "svcC")
	// ServiceModel.Enabled 带 default:true，禁用必须走 map 更新（同 TestListModels）。
	if _, err := e.store.UpdateServiceModel(ctx(), svcC.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable service model svcC: %v", err)
	}
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, 0)

	entries := listModelEntries(t, e, token)
	if len(entries) != 2 {
		t.Fatalf("data len = %d, want 2 enabled names: %+v", len(entries), entries)
	}
	ids := map[string]bool{}
	for _, got := range entries {
		id, ok := got["id"].(string)
		if !ok {
			t.Fatalf("id = %v, want string", got["id"])
		}
		ids[id] = true
		for _, field := range []string{"name", "display_name", "input", "input_modalities", "output_modalities", "mode"} {
			if _, present := got[field]; !present {
				t.Fatalf("entry %s missing alias field %q: %+v", id, field, got)
			}
		}
	}
	if !ids["svcA"] || !ids["svcB"] || ids["svcC"] {
		t.Fatalf("ids = %v, want exactly svcA/svcB (disabled svcC excluded)", ids)
	}
}

// 通配绑定生效后新增的下游名也应出现在 /v1/models（含未来新增的）。
func TestModels_AllModelsKeyIncludesLaterCreatedName(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	mustCreateServiceModel(t, e.store, "svcA")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, 0)

	before := listModelEntries(t, e, token)
	if len(before) != 1 || before[0]["id"] != "svcA" {
		t.Fatalf("data = %+v, want only svcA", before)
	}
	mustCreateServiceModel(t, e.store, "svcB")

	entries := listModelEntries(t, e, token)
	if len(entries) != 2 {
		t.Fatalf("data len = %d, want svcA and later-created svcB: %+v", len(entries), entries)
	}
	ids := map[string]bool{}
	for _, got := range entries {
		id, ok := got["id"].(string)
		if !ok {
			t.Fatalf("id = %v, want string", got["id"])
		}
		ids[id] = true
	}
	if !ids["svcA"] || !ids["svcB"] {
		t.Fatalf("ids = %v, want svcA/svcB", ids)
	}
}

// 只显式绑定 svcA 的密钥不因通配分支扩大可见范围。
func TestModels_ExplicitBindingsKeyUnchanged(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	svcA := mustCreateServiceModel(t, e.store, "svcA")
	mustCreateServiceModel(t, e.store, "svcB")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svcA.ID)

	entries := listModelEntries(t, e, token)
	if len(entries) != 1 || entries[0]["id"] != "svcA" {
		t.Fatalf("data = %+v, want only svcA", entries)
	}
}

// 空绑定集合仍表示「不可调用任何模型」，不得静默提权；data 必须是空数组而非 null。
func TestModels_EmptyBindingsKeyReturnsEmpty(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	mustCreateServiceModel(t, e.store, "svcA")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	if err := e.store.ReplaceKeyServiceModels(ctx(), key.ID, []uint{}); err != nil {
		t.Fatalf("clear bindings: %v", err)
	}

	resp := e.getModels(t, token)
	assertStatus(t, resp, http.StatusOK)
	raw := readBody(t, resp)
	var payload struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode models payload: %v", err)
	}
	if payload.Object != "list" {
		t.Fatalf("object = %q, want %q", payload.Object, "list")
	}
	if payload.Data == nil || len(payload.Data) != 0 {
		t.Fatalf("data = %s, want []", raw)
	}
}

// ---------------------------------------------------------------------------
// 11. 用量字段落库
// ---------------------------------------------------------------------------

func TestChatCompletions_UsageLogged(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	// 排空异步队列后再做表侧断言。
	e.stopUsage()
	read := openReadDB(t, e.dsn)

	var row model.LLMUsageLog
	if err := read.Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("load usage log: %v", err)
	}
	if row.APIKeyID != key.ID {
		t.Fatalf("usage.api_key_id = %d, want %d", row.APIKeyID, key.ID)
	}
	if row.UserID != e.user.ID {
		t.Fatalf("usage.user_id = %d, want %d", row.UserID, e.user.ID)
	}
	if row.Model != "mock-a" {
		t.Fatalf("usage.model = %q, want %q", row.Model, "mock-a")
	}
	if row.Provider != "mock-provider" {
		t.Fatalf("usage.provider = %q, want %q", row.Provider, "mock-provider")
	}
	if row.StatusCode != http.StatusOK {
		t.Fatalf("usage.status_code = %d, want 200", row.StatusCode)
	}
	if row.PromptTokens != 3 || row.CompletionTokens != 2 || row.TotalTokens != 5 {
		t.Fatalf("usage tokens = %+v, want prompt=3 completion=2 total=5", row)
	}

	if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
		t.Fatalf("llm_usage_logs rows = %d, want 1", n)
	}
	if n := countRows(t, read, &model.DailyUsageSummary{}); n != 1 {
		t.Fatalf("daily_usage_summaries rows = %d, want 1", n)
	}
}
