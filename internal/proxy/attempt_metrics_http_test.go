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

// 本文件用真实 HTTP 夹具验证数据面尝试埋点的端到端行为：fallback 每次尝试独立、流式 TTFT、
// background 的上游前 Begin 与完成后 Finish。

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/proxy"
	"aigate/internal/routemetrics"
)

const (
	attemptMetricsPollInterval = 5 * time.Millisecond
	attemptMetricsPollTimeout  = 5 * time.Second
)

type httpAttemptFinish struct {
	providerModelID uint
	outcome         routemetrics.Outcome
}

type httpAttemptLatency struct {
	providerModelID uint
	kind            routemetrics.LatencyKind
}

// httpAttemptMetrics 是可观测的 routemetrics.Metrics 桩：记录 Begin/Finish/ObserveLatency。
type httpAttemptMetrics struct {
	mu        sync.Mutex
	begins    []uint
	finishes  []httpAttemptFinish
	latencies []httpAttemptLatency
}

func (m *httpAttemptMetrics) Snapshot(context.Context, []uint) map[uint]routemetrics.State {
	return nil
}

func (m *httpAttemptMetrics) Begin(_ context.Context, providerModelID uint) routemetrics.Attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.begins = append(m.begins, providerModelID)
	return &httpAttemptLease{metrics: m, providerModelID: providerModelID}
}

func (m *httpAttemptMetrics) ObserveLatency(
	_ context.Context, providerModelID uint, kind routemetrics.LatencyKind, _ time.Duration,
) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latencies = append(m.latencies, httpAttemptLatency{providerModelID: providerModelID, kind: kind})
}

func (m *httpAttemptMetrics) Close() error { return nil }

func (m *httpAttemptMetrics) recorded() (begins []uint, finishes []httpAttemptFinish, latencies []httpAttemptLatency) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]uint(nil), m.begins...),
		append([]httpAttemptFinish(nil), m.finishes...),
		append([]httpAttemptLatency(nil), m.latencies...)
}

func (m *httpAttemptMetrics) finishCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.finishes)
}

type httpAttemptLease struct {
	metrics         *httpAttemptMetrics
	providerModelID uint
}

func (l *httpAttemptLease) Finish(outcome routemetrics.Outcome) {
	l.metrics.mu.Lock()
	defer l.metrics.mu.Unlock()
	l.metrics.finishes = append(l.metrics.finishes, httpAttemptFinish{
		providerModelID: l.providerModelID, outcome: outcome,
	})
}

// waitForAttemptFinishes 轮询等待后台尝试的 Finish 记录出现（后台写回与 defer Finish 存在极短窗口）。
func waitForAttemptFinishes(t *testing.T, rm *httpAttemptMetrics, want int) {
	t.Helper()
	deadline := time.Now().Add(attemptMetricsPollTimeout)
	for {
		if rm.finishCount() >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("attempt finishes = %d, want %d within %s", rm.finishCount(), want, attemptMetricsPollTimeout)
		}
		time.Sleep(attemptMetricsPollInterval)
	}
}

// TestAttemptMetrics_HTTPFallback：真实 HTTP fallback 中 primary 500 + backup 200 ⇒
// 两次独立 Begin/Finish（Failure、Success），只记一次延迟（成功那次）。
func TestAttemptMetrics_HTTPFallback(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		failAll(http.StatusInternalServerError, "primary down"),
		failThenSucceed(0, 0))
	rm := &httpAttemptMetrics{}
	e.handler.SetRouterMetrics(rm)

	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	begins, finishes, latencies := rm.recorded()
	if len(begins) != 2 || begins[0] != pm.ID || begins[1] != bm.ID {
		t.Fatalf("begins = %v, want [%d %d] (primary then fallback)", begins, pm.ID, bm.ID)
	}
	if len(finishes) != 2 ||
		finishes[0] != (httpAttemptFinish{providerModelID: pm.ID, outcome: routemetrics.OutcomeFailure}) ||
		finishes[1] != (httpAttemptFinish{providerModelID: bm.ID, outcome: routemetrics.OutcomeSuccess}) {
		t.Fatalf("finishes = %+v, want primary Failure then backup Success", finishes)
	}
	if len(latencies) != 1 || latencies[0].providerModelID != bm.ID {
		t.Fatalf("latencies = %+v, want exactly one sample for the successful backup", latencies)
	}
	if latencies[0].kind != routemetrics.LatencyTotal {
		t.Fatalf("latency kind = %q, want %q for a non-streaming request", latencies[0].kind, routemetrics.LatencyTotal)
	}
}

// TestAttemptMetrics_HTTPStreamTTFT：真实流式 chat 成功只记录 TTFT（不记 Total）。
func TestAttemptMetrics_HTTPStreamTTFT(t *testing.T) {
	e := newEnv(t, respondSSE(openAIStreamChunks))
	rm := &httpAttemptMetrics{}
	e.handler.SetRouterMetrics(rm)

	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	begins, finishes, latencies := rm.recorded()
	if len(begins) != 1 || begins[0] != m.ID {
		t.Fatalf("begins = %v, want [%d]", begins, m.ID)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
		t.Fatalf("finishes = %+v, want exactly one Success", finishes)
	}
	if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
		t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
	}
	if latencies[0].providerModelID != m.ID {
		t.Fatalf("latency providerModelID = %d, want %d", latencies[0].providerModelID, m.ID)
	}
}

// TestAttemptMetrics_BackgroundBeginsBeforeUpstream：background 请求在真正发起上游请求前 Begin，
// POST 立即返回 queued 时不 Finish；上游放行并完成后才 Finish(Success)/记一条 Total。
func TestAttemptMetrics_BackgroundBeginsBeforeUpstream(t *testing.T) {
	gate := newBackgroundGate()
	e := newEnv(t, respondChatGate(gate, responsesOKChatBody))
	t.Cleanup(gate.closeGate)
	rm := &httpAttemptMetrics{}
	e.handler.SetRouterMetrics(rm)
	token, _ := setupBackground(t, e)

	id, _ := postBackground(t, e, token, "hello background")
	gate.waitEntered(t, "background task")
	if begins, finishes, _ := rm.recorded(); len(begins) != 1 || len(finishes) != 0 {
		t.Fatalf("while background upstream request is in flight: begins=%d finishes=%d, want 1 begin and 0 finishes",
			len(begins), len(finishes))
	}

	gate.release_()
	waitResponseStatus(t, e, token, id, model.ResponseStateStatusCompleted)
	waitForAttemptFinishes(t, rm, 1)

	begins, finishes, latencies := rm.recorded()
	if len(begins) != 1 {
		t.Fatalf("begins = %v, want exactly one", begins)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
		t.Fatalf("finishes = %+v, want exactly one Success", finishes)
	}
	if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
		t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
	}
}

// TestAttemptMetrics_BackgroundFailureFinishesAfterUpstream：background 上游失败后记 Failure、不记延迟。
func TestAttemptMetrics_BackgroundFailureFinishesAfterUpstream(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusInternalServerError, `{"error":{"message":"boom"}}`))
	rm := &httpAttemptMetrics{}
	e.handler.SetRouterMetrics(rm)
	token, _ := setupBackground(t, e)

	id, _ := postBackground(t, e, token, "fails in background")
	waitResponseStatus(t, e, token, id, model.ResponseStateStatusFailed)
	waitForAttemptFinishes(t, rm, 1)

	begins, finishes, latencies := rm.recorded()
	if len(begins) != 1 {
		t.Fatalf("begins = %v, want exactly one", begins)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeFailure {
		t.Fatalf("finishes = %+v, want exactly one Failure", finishes)
	}
	if len(latencies) != 0 {
		t.Fatalf("latencies = %+v, want none for a failed background attempt", latencies)
	}
}

// TestAttemptMetrics_BackgroundStream：background+stream 走 runResponseBackgroundStream；
// 完整流记 TTFT，上游未给终态（中断）记 Failure。
func TestAttemptMetrics_BackgroundStream(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		e := newEnv(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, backgroundStreamSSE)
		})
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		token, _ := setupBackground(t, e)

		resp := e.postResponses(t, token, `{"model":"mock-a","input":"stream bg","background":true,"stream":true}`)
		assertStatus(t, resp, http.StatusOK)
		out := decodeResponsesBody(t, readBody(t, resp))
		id, _ := out["id"].(string)
		waitResponseStatus(t, e, token, id, model.ResponseStateStatusCompleted)
		waitForAttemptFinishes(t, rm, 1)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 {
			t.Fatalf("begins = %v, want exactly one", begins)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
			t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
		}
	})

	t.Run("interrupted", func(t *testing.T) {
		e := newEnv(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w,
				"data: {\"id\":\"chatcmpl-b\",\"object\":\"chat.completion.chunk\",\"choices\":[{"+
					"\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
		})
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		token, _ := setupBackground(t, e)

		resp := e.postResponses(t, token, `{"model":"mock-a","input":"stream bg","background":true,"stream":true}`)
		assertStatus(t, resp, http.StatusOK)
		out := decodeResponsesBody(t, readBody(t, resp))
		id, _ := out["id"].(string)
		waitResponseStatus(t, e, token, id, model.ResponseStateStatusFailed)
		waitForAttemptFinishes(t, rm, 1)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 {
			t.Fatalf("begins = %v, want exactly one", begins)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeFailure {
			t.Fatalf("finishes = %+v, want exactly one Failure", finishes)
		}
		if len(latencies) != 0 {
			t.Fatalf("latencies = %+v, want none for an interrupted stream", latencies)
		}
	})
}

// TestAttemptMetrics_BackgroundPassthrough：background 直通路径（手动 DoSSRFProtectedRequest）
// 同样在前后埋点，成功记一条 Total。
func TestAttemptMetrics_BackgroundPassthrough(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	rm := &httpAttemptMetrics{}
	e.handler.SetRouterMetrics(rm)
	m := mustCreateProviderModel(t, e.store, newResponsesProviderModel("mock-responses", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi","background":true}`)
	assertStatus(t, resp, http.StatusOK)
	out := decodeResponsesBody(t, readBody(t, resp))
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatalf("background response id missing: %v", out)
	}
	waitResponseStatus(t, e, token, id, model.ResponseStateStatusCompleted)
	waitForAttemptFinishes(t, rm, 1)

	begins, finishes, latencies := rm.recorded()
	if len(begins) != 1 || begins[0] != m.ID {
		t.Fatalf("begins = %v, want [%d]", begins, m.ID)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
		t.Fatalf("finishes = %+v, want exactly one Success", finishes)
	}
	if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
		t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
	}
}

// TestAttemptMetrics_AnthropicIngress：/v1/messages 的直通与转换路径都独立埋点；
// 流式成功只记 TTFT，非流式成功记 Total。
func TestAttemptMetrics_AnthropicIngress(t *testing.T) {
	t.Run("passthrough non-stream", func(t *testing.T) {
		e := newEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
			t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
		}
	})

	t.Run("passthrough stream", func(t *testing.T) {
		e := newEnv(t, respondSSE(anthropicSSEChunks))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postMessagesAPIKey(t, token,
			`{"model":"mock-claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
			t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
		}
	})

	t.Run("conversion stream", func(t *testing.T) {
		e := newEnv(t, respondSSE(openAIStreamChunks))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newProviderModel("mock-gpt", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postMessagesAPIKey(t, token,
			`{"model":"mock-gpt","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
			t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
		}
	})
}

// TestAttemptMetrics_ResponsesIngress：/v1/responses 的转换（流式/非流式）与直通路径都独立埋点。
func TestAttemptMetrics_ResponsesIngress(t *testing.T) {
	t.Run("conversion non-stream", func(t *testing.T) {
		e := newEnv(t, respondConstantJSON(http.StatusOK, responsesOKChatBody))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
			t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
		}
	})

	t.Run("conversion stream", func(t *testing.T) {
		e := newEnv(t, respondSSE(openAIStreamChunks))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postResponses(t, token, `{"model":"mock-a","input":"hi","stream":true}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
			t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
		}
	})

	t.Run("passthrough non-stream", func(t *testing.T) {
		e := newEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newResponsesProviderModel("mock-responses", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi"}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
			t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
		}
	})
}

// TestAttemptMetrics_ResponsesMessagesRoute：Responses × anthropic-messages 的 messages 路线
// 同样按每次上游尝试埋点（非流式记 Total、流式记 TTFT）。
func TestAttemptMetrics_ResponsesMessagesRoute(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		e := newEnv(t, respondSSE(claudeTextStream))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newMessagesRouteModel("claude-x", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postResponses(t, token, `{"model":"claude-x","input":"hello"}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
			t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
		}
	})

	t.Run("stream", func(t *testing.T) {
		e := newEnv(t, respondSSE(claudeTextStream))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newMessagesRouteModel("claude-x", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

		resp := e.postResponses(t, token, `{"model":"claude-x","stream":true,"input":"hello"}`)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != m.ID {
			t.Fatalf("begins = %v, want [%d]", begins, m.ID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
			t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
		}
	})
}

// TestAttemptMetrics_ResponsesStreamTerminalThenError：上游已给出终态之后才读出错/客户端断开，
// 业务上按完整成功收尾（200 落库记账），健康口径也必须记 Success 并记录 TTFT，不能把健康模型打进冷却。
func TestAttemptMetrics_ResponsesStreamTerminalThenError(t *testing.T) {
	setup := func(t *testing.T, respond func(http.ResponseWriter, *http.Request)) (*env, *httpAttemptMetrics, uint, string) {
		t.Helper()
		e := newEnv(t, respond)
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)
		m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
		return e, rm, m.ID, token
	}

	assertTerminalSuccess := func(t *testing.T, rm *httpAttemptMetrics, modelID uint) {
		t.Helper()
		waitForAttemptFinishes(t, rm, 1)
		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 || begins[0] != modelID {
			t.Fatalf("begins = %v, want [%d]", begins, modelID)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success after the terminal event", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTTFT {
			t.Fatalf("latencies = %+v, want exactly one TTFT sample", latencies)
		}
	}

	t.Run("upstream error after terminal", func(t *testing.T) {
		e, rm, modelID, token := setup(t, func(w http.ResponseWriter, _ *http.Request) {
			total := 0
			for _, chunk := range anthropicSSEChunks {
				total += len(chunk)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			// 声明大于实际写出的长度：全部事件（含 message_stop）读完后触发 unexpected EOF。
			w.Header().Set("Content-Length", strconv.Itoa(total+1024))
			w.WriteHeader(http.StatusOK)
			for _, chunk := range anthropicSSEChunks {
				_, _ = io.WriteString(w, chunk)
			}
		})
		resp := e.postResponses(t, token, `{"model":"mock-claude","stream":true,"input":"hello"}`)
		assertStatus(t, resp, http.StatusOK)
		if body := readBody(t, resp); !strings.Contains(body, "response.completed") {
			t.Fatalf("client stream missing response.completed: %s", body)
		}
		assertTerminalSuccess(t, rm, modelID)
	})

	t.Run("client cancel after terminal", func(t *testing.T) {
		stopUpstream := make(chan struct{})
		t.Cleanup(func() { close(stopUpstream) })
		e, rm, modelID, token := setup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for _, chunk := range anthropicSSEChunks {
				_, _ = io.WriteString(w, chunk)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			// 保持连接直到客户端取消，让 provider 在终态之后读流失败。
			select {
			case <-r.Context().Done():
			case <-stopUpstream:
			}
		})
		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, e.server.URL+responsesPath,
			strings.NewReader(`{"model":"mock-claude","stream":true,"input":"hello"}`))
		if err != nil {
			t.Fatalf("build responses request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("do responses request: %v", err)
		}
		reader := bufio.NewReader(resp.Body)
		found := false
		for {
			line, readErr := reader.ReadString('\n')
			if strings.Contains(line, "response.completed") {
				found = true
				cancel()
				break
			}
			if readErr != nil {
				break
			}
		}
		_ = resp.Body.Close()
		if !found {
			t.Fatal("client stream never emitted response.completed before cancellation")
		}
		assertTerminalSuccess(t, rm, modelID)
	})
}

// TestAttemptMetrics_DecisionIngress：/v1/systemone 的上游调用独立埋点；4xx 记 Neutral 不记延迟。
func TestAttemptMetrics_DecisionIngress(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		e, token := newDecisionEnv(t, model.ModelTypeSystemOne, respondConstantJSON(http.StatusOK, decisionSystemOneReply))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)

		resp := e.postDecision(t, "/v1/systemone", token, decisionSystemOneRequestBody)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 {
			t.Fatalf("begins = %v, want exactly one", begins)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
			t.Fatalf("finishes = %+v, want exactly one Success", finishes)
		}
		if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
			t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
		}
	})

	t.Run("upstream 4xx neutral", func(t *testing.T) {
		e, token := newDecisionEnv(t, model.ModelTypeSystemOne,
			respondConstantJSON(http.StatusUnprocessableEntity, `{"code":"decision_refused","message":"refused"}`))
		rm := &httpAttemptMetrics{}
		e.handler.SetRouterMetrics(rm)

		resp := e.postDecision(t, "/v1/systemone", token, decisionSystemOneRequestBody)
		assertStatus(t, resp, http.StatusUnprocessableEntity)
		_ = readBody(t, resp)

		begins, finishes, latencies := rm.recorded()
		if len(begins) != 1 {
			t.Fatalf("begins = %v, want exactly one", begins)
		}
		if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeNeutral {
			t.Fatalf("finishes = %+v, want exactly one Neutral", finishes)
		}
		if len(latencies) != 0 {
			t.Fatalf("latencies = %+v, want none", latencies)
		}
	})
}

// TestAttemptMetrics_RouterDecisionCall：路由内部的决策模型调用（Handler.Decide）同样埋点。
func TestAttemptMetrics_RouterDecisionCall(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK,
		`{"model":"decider","answers":[{"type":"choice","name":"auto","choice":"x"}]}`))
	rm := &httpAttemptMetrics{}
	e.handler.SetRouterMetrics(rm)
	m := newProviderModel("up-decider", e.upstream.URL+"/v1")
	m.ProtocolType = model.ModelTypeDecisions
	m.BillingMode = model.BillingModeInputOnly
	pm := mustCreateProviderModel(t, e.store, m)

	choice, err := e.handler.Decide(context.Background(), 0, pm.ID, "state",
		[]proxy.DecisionOption{{Value: "x", Description: "choice x"}}, time.Second)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if choice != "x" {
		t.Fatalf("choice = %q, want x", choice)
	}

	begins, finishes, latencies := rm.recorded()
	if len(begins) != 1 || begins[0] != pm.ID {
		t.Fatalf("begins = %v, want [%d]", begins, pm.ID)
	}
	if len(finishes) != 1 || finishes[0].outcome != routemetrics.OutcomeSuccess {
		t.Fatalf("finishes = %+v, want exactly one Success", finishes)
	}
	if len(latencies) != 1 || latencies[0].kind != routemetrics.LatencyTotal {
		t.Fatalf("latencies = %+v, want exactly one Total sample", latencies)
	}
}
