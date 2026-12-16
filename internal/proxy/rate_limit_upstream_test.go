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

// 本文件以黑盒方式钉住上游模型限流在候选链与 background:true 路径的语义：
// 满的上游候选不发请求、链全部被限流跳过时回 429、仅熔断跳过保持既有失败语义、
// 换候选前退回旧上游的 TPM 预留、background 满时不建行且正常路径结算两份租约。

package proxy_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/ratelimit"
)

// upstreamLimitMsg 是上游桶超限的统一对外英文文案。
const upstreamLimitMsg = "Upstream model rate limit exceeded"

// newUpstreamLimitEnv 组装「限流器 + primary/backup 两个独立 mock 上游」的环境，
// 与 newResilienceEnv 同口径：靠 URL 区分请求打到了谁。
func newUpstreamLimitEnv(
	t *testing.T,
	lim ratelimit.Limiter,
	primaryResp, backupResp func(http.ResponseWriter, *http.Request, int),
) (*env, *upstreamCounter, *upstreamCounter) {
	t.Helper()
	primary := newCountingUpstream(t, primaryResp)
	backup := newCountingUpstream(t, backupResp)
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, okChatBody), lim)
	return e, primary, backup
}

// mustCreateUpstreamModel 创建带 RPM/TPM 上限与兼容选项的上游模型。
func mustCreateUpstreamModel(
	t *testing.T,
	store *model.Store,
	modelID, url string,
	rpm, tpm int,
	compat string,
) *model.ProviderModel {
	t.Helper()
	m := newProviderModel(modelID, url)
	m.RPMLimit, m.TPMLimit = rpm, tpm
	m.CompatOptions = compat
	return mustCreateProviderModel(t, store, m)
}

// upstreamRateScope 复刻单个上游桶的命名，供用例经导出 Limiter API 直接观察/预置桶。
func upstreamRateScope(id uint, kind ratelimit.Kind, limit int) ratelimit.Scope {
	return ratelimit.Scope{
		Kind:  kind,
		Key:   "up:" + strconv.FormatUint(uint64(id), 10) + ":" + string(kind),
		Limit: limit,
		Class: "upstream",
	}
}

// reserveUpstreamBucket 用导出 API 占用一次上游桶（预置「已满」状态）。
func reserveUpstreamBucket(t *testing.T, lim ratelimit.Limiter, scope ratelimit.Scope) {
	t.Helper()
	d, err := lim.Reserve(ctx(), []ratelimit.Scope{scope}, 0, time.Now())
	if err != nil || !d.Allowed {
		t.Fatalf("seed upstream bucket %s = (%+v, %v), want allowed", scope.Key, d, err)
	}
}

// assertUpstreamLimit429 断言是带 Retry-After 的上游限流 429。
func assertUpstreamLimit429(t *testing.T, resp *http.Response) {
	t.Helper()
	assertRetryAfterSeconds(t, resp)
	assertErrorResponse(t, resp, http.StatusTooManyRequests, upstreamLimitMsg)
}

// 1. primary 的 rpm=1 耗尽后，fallback=on 的新请求跳过它落到 backup。
func TestRateLimit_UpstreamSkipsToNextCandidate(t *testing.T) {
	e, upA, upB := newUpstreamLimitEnv(t, ratelimit.NewMemory(),
		failThenSucceed(0, 0), failThenSucceed(0, 0))
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", upA.URL(), 1, 0,
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn}))
	bm := mustCreateUpstreamModel(t, e.store, "mock-b", upB.URL(), 0, 0, "")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	first := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, first, http.StatusOK)
	_ = readBody(t, first)
	if got := upA.Calls(); got != 1 {
		t.Fatalf("primary calls = %d, want 1 (first request exhausts its rpm bucket)", got)
	}

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b (rate-limited primary must be skipped)", got)
	}
	_ = readBody(t, resp)
	if got := upA.Calls(); got != 1 {
		t.Fatalf("primary calls = %d, want 1 (rate-limited primary must not receive a new call)", got)
	}
	if got := upB.Calls(); got != 1 {
		t.Fatalf("backup calls = %d, want 1", got)
	}
}

// 2. 两条上游都满了且没发起任何尝试：429 + Retry-After，两条上游都不再被调用。
func TestRateLimit_UpstreamAllFullReturns429(t *testing.T) {
	e, upA, upB := newUpstreamLimitEnv(t, ratelimit.NewMemory(),
		failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", upA.URL(), 1, 0,
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn}))
	bm := mustCreateUpstreamModel(t, e.store, "mock-b", upB.URL(), 1, 0, "")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	// 第一次请求：primary 失败后切 backup 成功，两条上游的 rpm 桶各自被占满。
	first := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, first, http.StatusOK)
	if got := first.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b", got)
	}
	_ = readBody(t, first)
	aCalls, bCalls := upA.Calls(), upB.Calls()

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertUpstreamLimit429(t, resp)
	if upA.Calls() != aCalls || upB.Calls() != bCalls {
		t.Fatalf("calls = primary %d / backup %d, want %d / %d (all candidates skipped)",
			upA.Calls(), upB.Calls(), aCalls, bCalls)
	}
}

// 3. 未开 fallback 时主上游满：直接 429，不换模型也不发请求。
func TestRateLimit_UpstreamFullWithoutFallbackReturns429(t *testing.T) {
	e, upA, _ := newUpstreamLimitEnv(t, ratelimit.NewMemory(),
		failThenSucceed(0, 0), failThenSucceed(0, 0))
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", upA.URL(), 1, 0, "")
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(pm.ID, 0))

	first := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, first, http.StatusOK)
	_ = readBody(t, first)
	calls := upA.Calls()

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertUpstreamLimit429(t, resp)
	if got := upA.Calls(); got != calls {
		t.Fatalf("primary calls = %d, want %d (no new attempt when primary is full)", got, calls)
	}
}

// 4. 只有熔断跳过（没配上游限流）时保持既有 502 语义，不变成 429。
func TestRateLimit_BreakerOnlyStill502(t *testing.T) {
	e, upA, _ := newUpstreamLimitEnv(t, ratelimit.NewMemory(),
		failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", upA.URL(), 0, 0,
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn, BreakerThreshold: 1}))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(pm.ID, 0))

	// 第一次失败即打开熔断；链上只有主模型，失败响应保持原样（上游 503 原样回写）。
	first := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, first, http.StatusServiceUnavailable)
	_ = readBody(t, first)
	calls := upA.Calls()

	// 第二次在主模型被熔断跳过时就撞上链尽：必须维持既有 502，而不是限流 429。
	second := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, second, http.StatusBadGateway)
	_ = readBody(t, second)
	if got := second.Header.Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want empty (breaker-only skip is not a rate limit)", got)
	}
	if got := upA.Calls(); got != calls {
		t.Fatalf("primary calls = %d, want %d (breaker-open primary must not be called)", got, calls)
	}
}

// 5. 已发起过尝试并失败、剩余候选被限流跳过：保持既有失败响应（非 429）。
func TestRateLimit_AfterAttemptKeepsFailureSemantics(t *testing.T) {
	lim := ratelimit.NewMemory()
	e, upA, upB := newUpstreamLimitEnv(t, lim,
		failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", upA.URL(), 0, 0,
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn}))
	bm := mustCreateUpstreamModel(t, e.store, "mock-b", upB.URL(), 1, 0, "")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)
	reserveUpstreamBucket(t, lim, upstreamRateScope(bm.ID, ratelimit.RPM, 1))

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusBadGateway)
	_ = readBody(t, resp)
	if got := resp.Header.Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want empty (failure semantics after an attempt)", got)
	}
	if got := upA.Calls(); got != 1 {
		t.Fatalf("primary calls = %d, want 1", got)
	}
	if got := upB.Calls(); got != 0 {
		t.Fatalf("backup calls = %d, want 0 (rate-limited candidate must be skipped)", got)
	}
}

// 6. 换候选前退回旧上游的 TPM 预留：随后的单独请求仍能使用 primary。
func TestRateLimit_FallbackRefundsOldUpstream(t *testing.T) {
	lim := ratelimit.NewMemory()
	e, upA, upB := newUpstreamLimitEnv(t, lim,
		failThenSucceed(1, http.StatusServiceUnavailable), failThenSucceed(0, 0))
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", upA.URL(), 0, 1200,
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn}))
	bm := mustCreateUpstreamModel(t, e.store, "mock-b", upB.URL(), 0, 0, "")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b", got)
	}
	_ = readBody(t, resp)

	// 预留约 1025：换候选时若没退回，整窗 1200 的探测必然被拒。
	scope := upstreamRateScope(pm.ID, ratelimit.TPM, 1200)
	d, err := lim.Reserve(ctx(), []ratelimit.Scope{scope}, 1200, time.Now())
	if err != nil || !d.Allowed {
		t.Fatalf("primary upstream TPM bucket = (%+v, %v), want full window available after refund", d, err)
	}
	if err := lim.Settle(ctx(), []ratelimit.Scope{scope}, -1200); err != nil {
		t.Fatalf("restore probed tokens: %v", err)
	}

	again := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, again, http.StatusOK)
	if got := again.Header.Get("X-AIGate-Fallback-Model"); got != "" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want empty (primary must be usable again)", got)
	}
	_ = readBody(t, again)
	if got := upA.Calls(); got != 2 {
		t.Fatalf("primary calls = %d, want 2 (primary usable after its old lease was refunded)", got)
	}
}

// 7. background:true 且主上游满：429、不建 queued 行、不发上游请求。
func TestRateLimit_BackgroundUpstreamFullNoRow(t *testing.T) {
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, responsesOKChatBody), ratelimit.NewMemory())
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", e.upstream.URL, 1, 0, "")
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(pm.ID, 0))

	first := e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`)
	assertStatus(t, first, http.StatusOK)
	_ = readBody(t, first)
	calls := e.rec.Calls()
	// 同步的 store 请求本身会落一条 completed 行；这里只断言 background 没有新增行。
	db := openReadDB(t, e.dsn)
	rowsBefore := countRows(t, db, &model.ResponseState{})

	resp := e.postResponses(t, token, `{"model":"mock-a","input":"hi","background":true}`)
	assertUpstreamLimit429(t, resp)
	if got := e.rec.Calls(); got != calls {
		t.Fatalf("upstream calls = %d, want %d (no background attempt)", got, calls)
	}
	if got := countRows(t, db, &model.ResponseState{}); got != rowsBefore {
		t.Fatalf("response_states rows = %d, want %d (no row before admission)", got, rowsBefore)
	}
	var queued int64
	if err := db.Model(&model.ResponseState{}).
		Where("status = ?", model.ResponseStateStatusQueued).Count(&queued).Error; err != nil {
		t.Fatalf("count queued rows: %v", err)
	}
	if queued != 0 {
		t.Fatalf("queued response_states rows = %d, want 0", queued)
	}
}

//  8. background:true 正常路径：准入占两份 TPM 租约，后台记账点按真实用量结算，
//     同密钥随后再发同步请求仍放行。
func TestRateLimit_BackgroundSettles(t *testing.T) {
	lim := ratelimit.NewMemory()
	e := newEnvWithLimiter(t, respondConstantJSON(http.StatusOK, responsesOKChatBody), lim)
	pm := mustCreateUpstreamModel(t, e.store, "mock-a", e.upstream.URL, 0, 2000, "")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(pm.ID, 0))
	mustSetKeyRateLimits(t, e.store, key.ID, 0, 2000)

	id, _ := postBackground(t, e, token, "hi")
	waitResponseStatus(t, e, token, id, model.ResponseStateStatusCompleted)

	// 结算后两桶各留真实用量 5；若被全额退回（兜底误触发）或没结算（预留 1025），
	// 这枚 1996 的探测结论都会反过来。被拒的 Reserve 不写桶，不影响后续请求。
	keyScope := ratelimit.Scope{
		Kind: ratelimit.TPM, Key: "key:" + strconv.FormatUint(uint64(key.ID), 10) + ":tpm", Limit: 2000,
	}
	for _, scope := range []ratelimit.Scope{keyScope, upstreamRateScope(pm.ID, ratelimit.TPM, 2000)} {
		d, err := lim.Reserve(ctx(), []ratelimit.Scope{scope}, 1996, time.Now())
		if err != nil {
			t.Fatalf("probe %s: %v", scope.Key, err)
		}
		if d.Allowed {
			_ = lim.Settle(ctx(), []ratelimit.Scope{scope}, -1996)
			t.Fatalf("bucket %s has no settled usage: background settlement is missing", scope.Key)
		}
	}

	resp := e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
}
