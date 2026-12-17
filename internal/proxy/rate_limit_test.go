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

// 本文件以黑盒方式钉住密钥限流在三条数据面入口的接入顺序与结算语义：
// 模型解析/输出预算收敛之后、护栏 pre_call 之前准入；logUsage 按真实 usage 结算租约；
// 未到记账点的提前返回由入口 defer 全额退回。配置一律经 Store 写入真实 SQLite。

package proxy_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"aigate/internal/model"
	"aigate/internal/proxy"
	"aigate/internal/ratelimit"
)

// rateLimitUsageBody 是固定上报 usage{prompt:10,completion:10} 的成功响应（结算用）。
const rateLimitUsageBody = `{"id":"chatcmpl-1","object":"chat.completion","model":"mock-a",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`

// mustSetKeyRateLimits 写入密钥整体 rpm/tpm 上限（0 = 不限）。
func mustSetKeyRateLimits(t *testing.T, store *model.Store, keyID uint, rpm, tpm int) {
	t.Helper()
	if _, err := store.UpdateAPIKey(ctx(), keyID, map[string]any{
		"rpm_limit": rpm,
		"tpm_limit": tpm,
	}); err != nil {
		t.Fatalf("set key rate limits: %v", err)
	}
}

// mustSetKeyModelRateLimits 整体替换密钥 × 下游模型的限流配置。
func mustSetKeyModelRateLimits(
	t *testing.T,
	store *model.Store,
	keyID uint,
	rows ...model.APIKeyModelRateLimit,
) {
	t.Helper()
	if err := store.ReplaceAPIKeyModelRateLimits(ctx(), keyID, rows); err != nil {
		t.Fatalf("set key model rate limits: %v", err)
	}
}

// serviceModelIDByName 读取下游模型 ID（按模型限流的配置粒度）。
func serviceModelIDByName(t *testing.T, store *model.Store, name string) uint {
	t.Helper()
	svc, err := store.GetServiceModelByNameKey(ctx(), model.NormalizeServiceModelName(name))
	if err != nil {
		t.Fatalf("get service model %q: %v", name, err)
	}
	return svc.ID
}

// assertRetryAfterSeconds 断言 Retry-After 是不小于 1 的整数秒。
func assertRetryAfterSeconds(t *testing.T, resp *http.Response) {
	t.Helper()
	got := resp.Header.Get("Retry-After")
	secs, err := strconv.Atoi(got)
	if err != nil || secs < 1 {
		t.Fatalf("Retry-After = %q, want integer seconds >= 1 (err=%v)", got, err)
	}
}

// waitUsageRows 等待用量行落库到 want 条。logUsage 在 Submit 之前结算租约，
// 因此看到用量行即代表结算完成，避免客户端先于 handler 收到回包造成的竞态。
func waitUsageRows(t *testing.T, e *env, want int64) {
	t.Helper()
	db := openReadDB(t, e.dsn)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if n := countRows(t, db, &model.LLMUsageLog{}); n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage log rows did not reach %d in 3s", want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// 1. chat 入口：密钥整体 rpm 超限写 429，且超限请求不发到上游。
func TestRateLimit_KeyRPM_OpenAI(t *testing.T) {
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), ratelimit.NewMemory())
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)

	first := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, first, http.StatusOK)
	_ = readBody(t, first)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertRetryAfterSeconds(t, resp)
	assertErrorResponse(t, resp, http.StatusTooManyRequests, "Key rate limit exceeded (rpm)")
	if got := e.rec.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (rate-limited request must not reach upstream)", got)
	}
}

// 2. Anthropic 入口：同一把桶，但错误体必须是 Anthropic rate_limit_error 信封。
func TestRateLimit_KeyRPM_Anthropic(t *testing.T) {
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okAnthropicMessage), ratelimit.NewMemory())
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)

	first := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	assertStatus(t, first, http.StatusOK)
	_ = readBody(t, first)

	resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	assertRetryAfterSeconds(t, resp)
	msg := assertAnthropicError(t, resp, http.StatusTooManyRequests, "rate_limit_error")
	if msg != "Key rate limit exceeded (rpm)" {
		t.Fatalf("error.message = %q, want %q", msg, "Key rate limit exceeded (rpm)")
	}
	if got := e.rec.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (rate-limited request must not reach upstream)", got)
	}
}

// 3. Responses 入口：background 之前的准入点同样生效（同步路径）。
func TestRateLimit_KeyRPM_Responses(t *testing.T) {
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, responsesOKChatBody), ratelimit.NewMemory())
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)

	first := e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`)
	assertStatus(t, first, http.StatusOK)
	_ = readBody(t, first)

	resp := e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`)
	assertRetryAfterSeconds(t, resp)
	assertErrorResponse(t, resp, http.StatusTooManyRequests, "Key rate limit exceeded (rpm)")
	if got := e.rec.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (rate-limited request must not reach upstream)", got)
	}
}

// 4. TPM 结算：请求体不带输出上限时预留约 1030，第一次按 usage=20 结算后
// 占用退回 20，第二次 20 + 1030 <= 1200 才放行；结算缺失时桶里的真实用量不会留下。
func TestRateLimit_KeyTPM_SettleReleases(t *testing.T) {
	lim := ratelimit.NewMemory()
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, rateLimitUsageBody), lim)
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 0, 1200)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	waitUsageRows(t, e, 1)

	// 结算把占用从 ~1030 退回真实的 20：对同一 TPM 桶做一次「只检查」探测，
	// 1181 + 20 > 1200 必须被拒；若没结算（兜底全额退回）则这里会放行。
	// scope key 与 keyScopes 的命名一致；被拒的 Reserve 不写桶，不影响后续请求。
	probe := []ratelimit.Scope{{
		Kind:  ratelimit.TPM,
		Key:   "key:" + strconv.FormatUint(uint64(key.ID), 10) + ":tpm",
		Limit: 1200,
	}}
	d, err := lim.Reserve(ctx(), probe, 1181, time.Now())
	if err != nil {
		t.Fatalf("probe reserve: %v", err)
	}
	if d.Allowed {
		_ = lim.Settle(ctx(), probe, -1181)
		t.Fatal("TPM bucket has no settled usage: settlement at logUsage is missing")
	}

	resp = e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	waitUsageRows(t, e, 2)
	if got := e.rec.Calls(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (both requests must be forwarded)", got)
	}
}

// 5. 密钥 × 下游模型限流只约束配置了的模型；整体与模型级同时配置时两者都检查。
func TestRateLimit_KeyModelScopedOnly(t *testing.T) {
	// 两个下游名都绑定到同一密钥，只有 svc-a 配了 model rpm=1。
	t.Run("only configured service is limited", func(t *testing.T) {
		e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), ratelimit.NewMemory())
		a := mustCreateProviderModel(t, e.store, newProviderModel("svc-a", e.upstream.URL))
		b := mustCreateProviderModel(t, e.store, newProviderModel("svc-b", e.upstream.URL))
		key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0), primary(b.ID, 0))
		mustSetKeyModelRateLimits(t, e.store, key.ID, model.APIKeyModelRateLimit{
			ServiceModelID: serviceModelIDByName(t, e.store, "svc-a"), RPMLimit: 1,
		})

		first := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertStatus(t, first, http.StatusOK)
		_ = readBody(t, first)
		resp := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertRetryAfterSeconds(t, resp)
		assertErrorResponse(t, resp, http.StatusTooManyRequests, "Key model rate limit exceeded (rpm)")
		other := e.postChat(t, token, reqWithModel("svc-b"), nil)
		assertStatus(t, other, http.StatusOK)
		_ = readBody(t, other)
	})

	// 整体与模型级同时配置：整体 scope 排在前面，先报整体文案。
	t.Run("key scope is reported first", func(t *testing.T) {
		e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), ratelimit.NewMemory())
		a := mustCreateProviderModel(t, e.store, newProviderModel("svc-a", e.upstream.URL))
		key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0))
		mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)
		mustSetKeyModelRateLimits(t, e.store, key.ID, model.APIKeyModelRateLimit{
			ServiceModelID: serviceModelIDByName(t, e.store, "svc-a"), RPMLimit: 1,
		})

		first := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertStatus(t, first, http.StatusOK)
		_ = readBody(t, first)
		resp := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertRetryAfterSeconds(t, resp)
		assertErrorResponse(t, resp, http.StatusTooManyRequests, "Key rate limit exceeded (rpm)")
	})

	// 整体仍有余量时，模型级 scope 也必须被检查。
	t.Run("model scope checked with key scope unused", func(t *testing.T) {
		e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), ratelimit.NewMemory())
		a := mustCreateProviderModel(t, e.store, newProviderModel("svc-a", e.upstream.URL))
		key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(a.ID, 0))
		mustSetKeyRateLimits(t, e.store, key.ID, 2, 0)
		mustSetKeyModelRateLimits(t, e.store, key.ID, model.APIKeyModelRateLimit{
			ServiceModelID: serviceModelIDByName(t, e.store, "svc-a"), RPMLimit: 1,
		})

		first := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertStatus(t, first, http.StatusOK)
		_ = readBody(t, first)
		resp := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertRetryAfterSeconds(t, resp)
		assertErrorResponse(t, resp, http.StatusTooManyRequests, "Key model rate limit exceeded (rpm)")
	})
}

// 6. 护栏 pre_call 拒绝属于「占用后、记账前」的提前返回：兜底 defer 必须全额退回 TPM 预留。
func TestRateLimit_EarlyReturnRefunds(t *testing.T) {
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), ratelimit.NewMemory())
	eng := proxy.StartGuardrailEngineForTest(t, e.store)
	e.handler.SetGuardrailEngine(eng)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "rl-pre-block", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"forbidden","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 0, 1200)

	blocked := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"this is forbidden content"}]}`, nil)
	assertStatus(t, blocked, http.StatusBadRequest)
	_ = readBody(t, blocked)

	// 两次请求各预留约 1030，若第一次未退回则 2060 > 1200，这里必然 429。
	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := e.rec.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (pre_call block must not reach upstream)", got)
	}
}

// 7. 决策入口共用 resolveAndCheckQuota，但不经准入：密钥 rpm=1 时连发仍全部 200。
func TestRateLimit_DecisionsUnaffected(t *testing.T) {
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, decisionSystemOneReply), ratelimit.NewMemory())
	m := newProviderModel("up-decision", e.upstream.URL+"/v1")
	m.ProtocolType = model.ModelTypeSystemOne
	m.BillingMode = model.BillingModeInputOnly
	mustCreateProviderModel(t, e.store, m)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)

	requests := []struct{ path, body string }{
		{"/v1/decisions", `{"model":"up-decision","input":"hello",` +
			`"questions":[{"type":"predicate","name":"reachable","instructions":"?"}]}`},
		{"/v1/systemone", decisionSystemOneRequestBody},
	}
	for i := 0; i < 2; i++ {
		for _, req := range requests {
			resp := e.postDecision(t, req.path, token, req.body)
			assertStatus(t, resp, http.StatusOK)
			_ = readBody(t, resp)
		}
	}
}

// 8. 未装配 limiter 时准入步骤整体跳过：配置了 rpm=1 也连发全 200（newEnv 行为零变化）。
func TestRateLimit_NoLimiterZeroRegression(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)

	for i := 0; i < 3; i++ {
		resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)
	}
	if got := e.rec.Calls(); got != 3 {
		t.Fatalf("upstream calls = %d, want 3", got)
	}
}

// 9. Redis 命令错误一律 fail-open：两次请求都 200，不 panic、不换进程内计数。
func TestRateLimit_RedisErrorFailsOpen(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	addr := mr.Addr()
	mr.Close()
	lim := ratelimit.NewRedis(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = lim.Close() })

	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), lim)
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 1, 0)

	for i := 0; i < 2; i++ {
		resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)
	}
	if got := e.rec.Calls(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}
}
