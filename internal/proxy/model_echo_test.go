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

// 回显口径（设计 §7）：响应体里的 model 字段必须回显客户端请求的下游名
// service_models.name，而实际选中的上游 model_id 只经响应头告知（裁决 38）。
//
// 两条口径刻意不同，所以这里同时断言：
//   - 响应体 model == 下游名；
//   - X-AIGate-Routed-Model == 上游 model_id。

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"aigate/internal/callback"
	"aigate/internal/event"
)

// TestChatResponseEchoesDownstreamName 覆盖 chat 非流式响应体的 model 回显。
func TestChatResponseEchoesDownstreamName(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	m := mustCreateProviderModel(t, e.store, newProviderModel("up-chat", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "Public-Chat")
	mustAddTarget(t, e.store, svc.ID, m.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	resp := e.postChat(t, token, reqWithModel("Public-Chat"), nil)
	assertStatus(t, resp, http.StatusOK)
	body := readBody(t, resp)

	var decoded struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if decoded.Model != "Public-Chat" {
		t.Fatalf("body.model = %q, want the downstream name Public-Chat", decoded.Model)
	}
	// 上游 model_id 只经响应头告知，两条口径不得混同。
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "up-chat" {
		t.Fatalf("X-AIGate-Routed-Model = %q, want the upstream model_id up-chat", got)
	}
	// 除 model 外逐字一致。
	if want := withJSONModel(t, okChatBody, "Public-Chat"); body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

// TestRequestCompletedEventEchoesDownstreamName 钉住 webhook 事件的回显口径（设计 §7）：
// request.completed 的 data.model 是下游名 service_models.name，而记账口径的
// callback.Facts.ModelResolved 仍报上游 model_id，两条口径刻意不同（裁决 38）。
func TestRequestCompletedEventEchoesDownstreamName(t *testing.T) {
	sink := newFallbackEventSink()
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody), func(next http.Handler) http.Handler {
		return callback.Middleware(next, sink)
	})
	capture, _ := installEventCapture(t, e, `["request.completed"]`)

	m := mustCreateProviderModel(t, e.store, newProviderModel("up-chat", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "Public-Chat")
	mustAddTarget(t, e.store, svc.ID, m.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	resp := e.postChat(t, token, reqWithModel("Public-Chat"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	data := capture.waitEvent(t, event.TypeRequestCompleted)
	if data["model"] != "Public-Chat" {
		t.Fatalf("request.completed data.model = %v, want downstream name Public-Chat", data["model"])
	}
	if got := sink.wait(t).ModelResolved; got != "up-chat" {
		t.Fatalf("callback.Facts.ModelResolved = %q, want upstream model_id up-chat", got)
	}
}

// TestChatStreamEchoesDownstreamName 覆盖 SSE 每个 chunk 的 model 回显。
func TestChatStreamEchoesDownstreamName(t *testing.T) {
	chunks := []string{
		`data: {"id":"c1","object":"chat.completion.chunk","model":"up-stream",` +
			`"choices":[{"index":0,"delta":{"content":"he"}}]}` + "\n\n",
		`data: {"id":"c1","object":"chat.completion.chunk","model":"up-stream",` +
			`"choices":[{"index":0,"delta":{"content":"llo"}}]}` + "\n\n",
		"data: [DONE]\n\n",
	}
	e := newEnv(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, chunk := range chunks {
			_, _ = io.WriteString(w, chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	m := mustCreateProviderModel(t, e.store, newProviderModel("up-stream", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "Public-Stream")
	mustAddTarget(t, e.store, svc.ID, m.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	resp := e.postChat(t, token,
		`{"model":"Public-Stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	assertStatus(t, resp, http.StatusOK)
	body := readBody(t, resp)

	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || strings.Contains(line, "[DONE]") {
			continue
		}
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err != nil {
			t.Fatalf("decode chunk %q: %v", line, err)
		}
		if payload.Model != "Public-Stream" {
			t.Fatalf("chunk model = %q, want Public-Stream (chunk=%q body=%q)", payload.Model, line, body)
		}
	}
	if strings.Contains(body, `"model":"up-stream"`) {
		t.Fatalf("stream must not leak the upstream model_id in the body: %q", body)
	}
	if !strings.Contains(body, `"content":"he"`) || !strings.Contains(body, `"content":"llo"`) {
		t.Fatalf("stream content must still be forwarded, got %q", body)
	}
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "up-stream" {
		t.Fatalf("X-AIGate-Routed-Model = %q, want up-stream", got)
	}
}

// TestAnthropicStreamEchoesDownstreamName 覆盖 Anthropic 直通 SSE 事件的 model 回显。
func TestAnthropicStreamEchoesDownstreamName(t *testing.T) {
	chunks := []string{
		"event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant",` +
			`"model":"claude-up","content":[],"usage":{"input_tokens":3}}}` + "\n\n",
		"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n",
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n",
	}
	e := newEnv(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, chunk := range chunks {
			_, _ = io.WriteString(w, chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("claude-up", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "Public-Anthropic")
	mustAddTarget(t, e.store, svc.ID, m.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	const body = `{"model":"Public-Anthropic","max_tokens":64,"stream":true,` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	resp := e.postMessagesAPIKey(t, token, body)
	assertStatus(t, resp, http.StatusOK)
	got := readBody(t, resp)

	if !strings.Contains(got, `"model":"Public-Anthropic"`) {
		t.Fatalf("message_start should echo the downstream name, got %q", got)
	}
	if strings.Contains(got, `"model":"claude-up"`) {
		t.Fatalf("stream must not leak the upstream model_id in the body: %q", got)
	}
	if !strings.Contains(got, `"text":"hi"`) {
		t.Fatalf("stream content must still be forwarded, got %q", got)
	}
	if h := resp.Header.Get("X-AIGate-Routed-Model"); h != "claude-up" {
		t.Fatalf("X-AIGate-Routed-Model = %q, want claude-up", h)
	}
}

// TestAnthropicStreamEchoSurvivesSplitReads 覆盖重要场景：上游把一个事件行拆成多次读取下发，
// 且途中 flush。
//
// Anthropic 直通按 32 KiB 读块转发，事件行跨读边界是常态。若在行未凑齐时把残留字节
// 原样写出，前半段会泄漏上游 model_id、后半段也不再以 "data: " 开头（无法改写）。
func TestAnthropicStreamEchoSurvivesSplitReads(t *testing.T) {
	chunks := []string{
		"event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant",` +
			`"model":"claude-up","content":[],"usage":{"input_tokens":3}}}` + "\n\n",
		"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n",
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n",
	}
	full := strings.Join(chunks, "")

	// 在事件行中间切分：每段都以 flush 结束，模拟上游按任意块大小下发。
	for _, cut := range []int{35, 60, 75, 90, 120, 140} {
		e := newEnv(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for start := 0; start < len(full); start += cut {
				end := start + cut
				if end > len(full) {
					end = len(full)
				}
				_, _ = io.WriteString(w, full[start:end])
				if flusher != nil {
					flusher.Flush()
				}
			}
		})
		m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("claude-up", e.upstream.URL))
		svc := mustCreateServiceModel(t, e.store, "Split-Anthropic")
		mustAddTarget(t, e.store, svc.ID, m.ID, 0)
		key, token := mustCreateKey(t, e.store, e.user.ID, 0)
		mustBindServiceModels(t, e.store, key.ID, svc.ID)

		const body = `{"model":"Split-Anthropic","max_tokens":64,"stream":true,` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
		resp := e.postMessagesAPIKey(t, token, body)
		assertStatus(t, resp, http.StatusOK)
		got := readBody(t, resp)

		if strings.Contains(got, `"model":"claude-up"`) {
			t.Fatalf("cut=%d: stream leaked the upstream model_id: %q", cut, got)
		}
		if !strings.Contains(got, `"model":"Split-Anthropic"`) {
			t.Fatalf("cut=%d: message_start should echo the downstream name, got %q", cut, got)
		}
		if !strings.Contains(got, `"text":"hi"`) {
			t.Fatalf("cut=%d: stream content must still be forwarded, got %q", cut, got)
		}
	}
}
