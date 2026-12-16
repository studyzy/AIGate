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
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aigate/internal/callback"
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// fallbackEventSink 收集 callback 事件；Submit 必须非阻塞，用带缓冲 channel 承接。
type fallbackEventSink struct {
	ch chan callback.Event
}

func newFallbackEventSink() *fallbackEventSink {
	return &fallbackEventSink{ch: make(chan callback.Event, 4)}
}

func (s *fallbackEventSink) Submit(e callback.Event) {
	select {
	case s.ch <- e:
	default:
	}
}

// wait 等待一条事件（中间件在 handler 返回前同步 Submit，超时只防御回归）。
func (s *fallbackEventSink) wait(t *testing.T) callback.Event {
	t.Helper()
	select {
	case e := <-s.ch:
		return e
	case <-time.After(3 * time.Second):
		t.Fatal("3 秒内未收到 callback 事件")
		return callback.Event{}
	}
}

// newFallbackEnv 组装「primary 503 + backup 200」的两上游环境，并用 callback.Middleware 包住数据面。
//
// 两个模型都开启 fallback：链的建立由主模型开关决定，而每次尝试能否继续换模型
// 由当前目标模型的开关决定，两者口径一致才能覆盖「失败一次、成功一次」的完整两跳。
func newFallbackEnv(t *testing.T) (*httptest.Server, *fallbackEventSink, string) {
	t.Helper()
	allowPrivateUpstreams(t)
	store, _ := newTestStore(t)

	primaryUp, _ := startUpstream(t, respondConstantJSON(http.StatusServiceUnavailable,
		`{"error":{"message":"primary down"}}`))
	backupUp, _ := startUpstream(t, respondConstantJSON(http.StatusOK, okChatBody))

	usage := proxy.NewUsageWriter(store, 0, nil)
	usage.Start()
	t.Cleanup(func() { usage.Stop(context.Background()) })

	sink := newFallbackEventSink()
	mux := http.NewServeMux()
	handler := proxy.NewHandler(store, usage, 429)
	handler.Register(mux)
	server := httptest.NewServer(callback.Middleware(mux, sink))
	t.Cleanup(server.Close)

	pm := mustCreateProviderModel(t, store, withCompat(newProviderModel("mock-a", primaryUp.URL),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, store, withCompat(newProviderModel("mock-b", backupUp.URL),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	user := mustCreateUser(t, store, "tester")
	key, token := mustCreateKey(t, store, user.ID, 0)
	seedCandidateChain(t, store, key, "mock-a", pm, bm)
	return server, sink, token
}

// postFallbackJSON 向被测网关发出一次 JSON 请求（三条采集入口共用 Bearer 鉴权）。
func postFallbackJSON(t *testing.T, server *httptest.Server, path, token, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	return resp
}

// TestLogUsageFallbackAttempts 验证三条采集入口的真实 fallback 链路都把每次上游尝试注入
// callback 事实，且最终事实来自兜底模型：
//   - /v1/chat/completions：OpenAI 兼容上游；
//   - /v1/messages：Anthropic 入口 × OpenAI 兼容上游（转换路径）；
//   - /v1/responses：Responses 入口走 chat 转换。
//
// 每条入口的 primary 返回 503、backup 返回 okChatBody（usage 3/2/5），因此固定断言
// 两次尝试、最终模型为 mock-b、用量来自兜底响应。
func TestLogUsageFallbackAttempts(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{name: "chat", path: "/v1/chat/completions", body: reqWithModel("mock-a")},
		{name: "messages", path: "/v1/messages", body: anthropicReq("mock-a", 64)},
		{name: "responses", path: "/v1/responses", body: `{"model":"mock-a","input":"hi"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, sink, token := newFallbackEnv(t)

			resp := postFallbackJSON(t, server, tc.path, token, tc.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, readBody(t, resp))
			}
			if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
				t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b", got)
			}
			_ = readBody(t, resp)

			e := sink.wait(t)
			if e.Attempts != 2 {
				t.Errorf("Attempts = %d, want 2（primary 一次失败 + backup 一次成功）", e.Attempts)
			}
			if e.ModelResolved != "mock-b" {
				t.Errorf("ModelResolved = %q, want mock-b（事实来自最后一次成功尝试）", e.ModelResolved)
			}
			if e.StatusCode != http.StatusOK {
				t.Errorf("StatusCode = %d, want 200", e.StatusCode)
			}
			if e.Usage == nil || e.Usage.PromptTokens != 3 || e.Usage.CompletionTokens != 2 ||
				e.Usage.TotalTokens != 5 {
				t.Errorf("Usage = %+v, want okChatBody 的 3/2/5（来自兜底尝试）", e.Usage)
			}
		})
	}
}
