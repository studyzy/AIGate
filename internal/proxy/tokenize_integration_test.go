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
	"strings"
	"sync"
	"testing"

	"aigate/internal/crypto"
	"aigate/internal/guardrail"
	"aigate/internal/proxy"
	"aigate/internal/requestlog"
	"aigate/internal/tokenvault"
)

const tokenizeTestKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// tokenizeFixture 装配可逆令牌化夹具：主密钥 + 内存 vault + 站点级 tokenize 护栏。
func tokenizeFixture(
	t *testing.T,
	respond func(http.ResponseWriter, *http.Request),
	middleware ...func(http.Handler) http.Handler,
) (*env, *guardrail.Engine) {
	t.Helper()
	if err := crypto.Configure(tokenizeTestKey); err != nil {
		t.Fatalf("crypto.Configure: %v", err)
	}
	t.Cleanup(func() { _ = crypto.Configure("") })

	e, eng := newGuardrailEnv(t, respond, middleware...)
	vault := tokenvault.NewWithClient(nil)
	if vault == nil {
		t.Fatal("vault 为 nil")
	}
	eng.SetTokenVault(vault)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "pii-tokenize",
		Hooks:    "[\"pre_call\"]",
		Config:   "{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}]}",
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	t.Cleanup(func() { _ = vault.Close() })
	return e, eng
}

// upstreamChatContent 取上游收到的请求里第一条消息的 content。
func upstreamChatContent(t *testing.T, body map[string]any) string {
	t.Helper()
	msgs, _ := body["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("上游请求里没有 messages")
	}
	m, _ := msgs[0].(map[string]any)
	s, _ := m["content"].(string)
	return s
}

// chatReqBody 构造一条 chat 请求体。
func chatReqBody(content string, stream bool) string {
	body := map[string]any{
		"model":    "mock-a",
		"stream":   stream,
		"messages": []any{map[string]any{"role": "user", "content": content}},
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// logEntries 记录 requestlog 中间件投递的全部日志行。
type logEntries struct {
	mu      sync.Mutex
	entries []requestlog.Entry
}

func (l *logEntries) Submit(e requestlog.Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, e)
}

func (l *logEntries) last(t *testing.T) requestlog.Entry {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) == 0 {
		t.Fatal("requestlog 未投递任何日志行")
	}
	return l.entries[len(l.entries)-1]
}

// chatReply 构造把 content 原样回显的 chat completion JSON。
func chatReply(content string) string {
	b, _ := json.Marshal(map[string]any{
		"id":     "chatcmpl-t",
		"object": "chat.completion",
		"model":  "mock-a",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
	})
	return string(b)
}

// extractToken 从一段文本里取出第一个 [[AIGATE_PII:...]] 令牌。
func extractToken(t *testing.T, s string) string {
	t.Helper()
	idx := strings.Index(s, "[[AIGATE_PII:")
	if idx < 0 {
		t.Fatalf("文本里没有令牌: %q", s)
	}
	end := strings.Index(s[idx:], "]]")
	if end < 0 {
		t.Fatalf("令牌未闭合: %q", s)
	}
	return s[idx : idx+end+2]
}

func TestTokenizeNonStreamingRoundTripAndLogMask(t *testing.T) {
	var mu sync.Mutex
	token := ""
	respond := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tok := token
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply("echo "+tok))
	}

	logs := &logEntries{}
	mw := func(next http.Handler) http.Handler { return requestlog.Middleware(next, logs) }
	e, _ := tokenizeFixture(t, respond, mw)
	_, _, key := bindMockModel(t, e, "mock-a")

	// 第一次请求：上游收到令牌。
	resp := e.postChat(t, key, chatReqBody("contact a@b.com please", false),
		map[string]string{"X-AIGate-Session-Id": "sess-1"})
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	upstreamText := upstreamChatContent(t, e.rec.Body())
	if strings.Contains(upstreamText, "a@b.com") {
		t.Fatalf("上游收到了原文: %q", upstreamText)
	}
	if !strings.Contains(upstreamText, "[[AIGATE_PII:EMAIL:") {
		t.Fatalf("上游未收到令牌: %q", upstreamText)
	}
	mu.Lock()
	token = extractToken(t, upstreamText)
	mu.Unlock()

	// 第二次请求：上游把令牌原样回显，客户端应拿到还原后的原文。
	resp2 := e.postChat(t, key, chatReqBody("again a@b.com", false),
		map[string]string{"X-AIGate-Session-Id": "sess-1"})
	assertStatus(t, resp2, http.StatusOK)
	body2 := readBody(t, resp2)
	if !strings.Contains(body2, "a@b.com") {
		t.Fatalf("客户端未收到还原后的原文: %s", body2)
	}
	if strings.Contains(body2, "[[AIGATE_PII:") {
		t.Fatalf("客户端仍看到令牌串: %s", body2)
	}

	// 日志掩码：请求/响应日志只含掩码片段，既无原文也无令牌。
	entry := logs.last(t)
	if strings.Contains(entry.RequestBody, "a@b.com") || strings.Contains(entry.RequestBody, "[[AIGATE_PII:") {
		t.Fatalf("请求日志落原文/令牌: %s", entry.RequestBody)
	}
	if !strings.Contains(entry.RequestBody, "a@****om") {
		t.Fatalf("请求日志未含掩码片段: %s", entry.RequestBody)
	}
	if strings.Contains(entry.ResponseBody, "a@b.com") {
		t.Fatalf("响应日志落原文: %s", entry.ResponseBody)
	}
}

func TestTokenizeStreamingRoundTrip(t *testing.T) {
	var mu sync.Mutex
	token := ""
	respond := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tok := token
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if tok == "" {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		half := len(tok) / 2
		part1, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "hi " + tok[:half]}}}})
		part2, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": tok[half:] + " bye"}}}})
		_, _ = io.WriteString(w, "data: "+string(part1)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: "+string(part2)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	e, _ := tokenizeFixture(t, respond)
	_, _, key := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, key, chatReqBody("mail a@b.com", false),
		map[string]string{"X-AIGate-Session-Id": "sess-stream"})
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	mu.Lock()
	token = extractToken(t, upstreamChatContent(t, e.rec.Body()))
	mu.Unlock()

	resp2 := e.postChat(t, key, chatReqBody("stream a@b.com", true),
		map[string]string{"X-AIGate-Session-Id": "sess-stream"})
	assertStatus(t, resp2, http.StatusOK)
	body := readBody(t, resp2)
	if !strings.Contains(body, "a@b.com") {
		t.Fatalf("流式响应未还原原文: %s", body)
	}
	if strings.Contains(body, "[[AIGATE_PII:") {
		t.Fatalf("流式响应残留令牌串: %s", body)
	}
}

func TestTokenizeSessionIsolation(t *testing.T) {
	var mu sync.Mutex
	token := ""
	respond := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tok := token
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply("echo "+tok))
	}
	e, _ := tokenizeFixture(t, respond)
	_, _, keyA := bindMockModel(t, e, "mock-a")
	_, tokenB := mustCreateKey(t, e.store, e.user.ID, 0, primary(1, 0))

	resp := e.postChat(t, keyA, chatReqBody("mail a@b.com", false),
		map[string]string{"X-AIGate-Session-Id": "shared"})
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	mu.Lock()
	token = extractToken(t, upstreamChatContent(t, e.rec.Body()))
	mu.Unlock()

	// keyB 传同一 session id：它的 scope 与 keyA 不同，不应还原出 keyA 的原文。
	resp2 := e.postChat(t, tokenB, chatReqBody("other", false),
		map[string]string{"X-AIGate-Session-Id": "shared"})
	assertStatus(t, resp2, http.StatusOK)
	body2 := readBody(t, resp2)
	if strings.Contains(body2, "a@b.com") {
		t.Fatalf("跨密钥还原了原文（应隔离）: %s", body2)
	}
}

// TestTokenizeSessionRestoreOnPIIFreeTurnAndLogMask 第二轮自身无 PII（producedTokens==0）
// 仍应还原第一轮令牌，且还原出的原文在响应日志里必须被掩码。
func TestTokenizeSessionRestoreOnPIIFreeTurnAndLogMask(t *testing.T) {
	var mu sync.Mutex
	token := ""
	respond := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tok := token
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply("echo "+tok))
	}
	logs := &logEntries{}
	mw := func(next http.Handler) http.Handler { return requestlog.Middleware(next, logs) }
	e, _ := tokenizeFixture(t, respond, mw)
	_, _, key := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, key, chatReqBody("mail a@b.com", false),
		map[string]string{"X-AIGate-Session-Id": "s-multi"})
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	mu.Lock()
	token = extractToken(t, upstreamChatContent(t, e.rec.Body()))
	mu.Unlock()

	// 第二轮：请求里没有任何 PII（本请求 producedTokens == 0）。
	resp2 := e.postChat(t, key, chatReqBody("no pii here", false),
		map[string]string{"X-AIGate-Session-Id": "s-multi"})
	assertStatus(t, resp2, http.StatusOK)
	body2 := readBody(t, resp2)
	if !strings.Contains(body2, "a@b.com") {
		t.Fatalf("第二轮未还原第一轮令牌: %s", body2)
	}
	entry := logs.last(t)
	if strings.Contains(entry.ResponseBody, "a@b.com") {
		t.Fatalf("响应日志落了还原出的原文: %s", entry.ResponseBody)
	}
	if !strings.Contains(entry.ResponseBody, "a@****om") {
		t.Fatalf("响应日志未含掩码片段: %s", entry.ResponseBody)
	}
}

// TestTokenizeMetadataSessionID 生效并从转发 body 剥离。
func TestTokenizeMetadataSessionID(t *testing.T) {
	var mu sync.Mutex
	token := ""
	respond := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tok := token
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply("echo "+tok))
	}
	e, _ := tokenizeFixture(t, respond)
	_, _, key := bindMockModel(t, e, "mock-a")

	reqBody := func(content string) string {
		b, _ := json.Marshal(map[string]any{
			"model":    "mock-a",
			"messages": []any{map[string]any{"role": "user", "content": content}},
			"metadata": map[string]any{"session_id": "meta-sess"},
		})
		return string(b)
	}
	resp := e.postChat(t, key, reqBody("mail a@b.com"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	// 上游不应看到 metadata.session_id。
	if strings.Contains(strings.ToLower(upstreamChatContent(t, e.rec.Body())), "meta-sess") {
		t.Fatal("上游不应收到 session_id")
	}
	if raw, _ := json.Marshal(e.rec.Body()); strings.Contains(string(raw), "meta-sess") {
		t.Fatalf("上游请求体仍含 metadata.session_id: %s", raw)
	}
	mu.Lock()
	token = extractToken(t, upstreamChatContent(t, e.rec.Body()))
	mu.Unlock()

	resp2 := e.postChat(t, key, reqBody("next"), nil)
	assertStatus(t, resp2, http.StatusOK)
	if body2 := readBody(t, resp2); !strings.Contains(body2, "a@b.com") {
		t.Fatalf("metadata.session_id 作用域未生效: %s", body2)
	}
}
