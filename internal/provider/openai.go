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

package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// OpenAIProvider handles any OpenAI-compatible endpoint.
type OpenAIProvider struct{}

var gptVersionRx = regexp.MustCompile(`(?i)^gpt-(\d+)`)

// needsMaxCompletionTokens 判断模型是否用 max_completion_tokens 代替 max_tokens。
// GPT-5+（gpt-6/7…自动覆盖）和 o-series（o1/o3/o4…）。
func needsMaxCompletionTokens(model string) bool {
	lower := strings.ToLower(model)
	if m := gptVersionRx.FindStringSubmatch(lower); m != nil {
		v, _ := strconv.Atoi(m[1])
		return v >= 5
	}
	return len(lower) > 1 && lower[0] == 'o' && lower[1] >= '0' && lower[1] <= '9'
}

// normalizeMaxTokensParam 按模型统一 max_tokens / max_completion_tokens 参数名。
func normalizeMaxTokensParam(req map[string]interface{}, model string) {
	if needsMaxCompletionTokens(model) {
		if mt, ok := req["max_tokens"]; ok {
			if _, ok := req["max_completion_tokens"]; !ok {
				req["max_completion_tokens"] = mt
			}
			delete(req, "max_tokens")
		}
		return
	}
	if mct, ok := req["max_completion_tokens"]; ok {
		if _, ok := req["max_tokens"]; !ok {
			req["max_tokens"] = mct
		}
		delete(req, "max_completion_tokens")
	}
}

// normalizeDeveloperRole 把 chat messages 里的 developer 角色改写为 system。
// Responses 协议允许 developer，但多数 OpenAI 兼容上游（如 tokenhub 的
// chat/completions）只认 system/user/assistant/tool，收到 developer 会直接 400
// 「request parameters are malformed」。语义上 developer 等价于高优先级 system
// 指令，改写不改变提示的优先级。
func normalizeDeveloperRole(req map[string]interface{}) {
	messages, ok := req["messages"].([]interface{})
	if !ok {
		return
	}
	for _, raw := range messages {
		msg, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role == "developer" {
			msg["role"] = "system"
		}
	}
}

// sanitizeUsage finds the "usage" object in a response JSON body and replaces
// any null token counts with 0. Returns the original body unchanged if parsing
// fails or no usage field is present.
func sanitizeUsage(respBody []byte) []byte {
	var resp map[string]interface{}
	if json.Unmarshal(respBody, &resp) != nil {
		return respBody
	}
	usageRaw, ok := resp["usage"]
	if !ok || usageRaw == nil {
		return respBody
	}
	usage, ok := usageRaw.(map[string]interface{})
	if !ok {
		return respBody
	}

	changed := false
	tokenFields := []string{"prompt_tokens", "completion_tokens", "total_tokens"}
	for _, field := range tokenFields {
		if v, exists := usage[field]; exists && v == nil {
			usage[field] = 0
			changed = true
		}
	}
	if !changed {
		return respBody
	}

	out, err := json.Marshal(resp)
	if err != nil {
		return respBody
	}
	return out
}

func (p *OpenAIProvider) baseURL(apiBase string) string {
	return strings.TrimRight(apiBase, "/")
}

func (p *OpenAIProvider) ChatCompletion(
	ctx context.Context,
	apiKey, apiBase, model string,
	reqBody []byte,
	customHeaders map[string]string,
) (*CompletionResult, int, error) {
	resp, err := p.postChatCompletion(ctx, apiKey, apiBase, model, reqBody, false, customHeaders)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBody, err := ReadUpstreamBody(resp.Body)
	if err != nil {
		return nil, 0, richErrorf(err, "failed to read upstream response")
	}

	// Sanitize null usage values from non-standard endpoints.
	if resp.StatusCode == http.StatusOK {
		respBody = sanitizeUsage(respBody)
	}
	return &CompletionResult{Body: respBody, Usage: extractOpenAIUsage(string(respBody), nil)}, resp.StatusCode, nil
}

// postChatCompletion 构造并发送上游 /chat/completions 请求（调用方负责关闭响应体）。
func (p *OpenAIProvider) postChatCompletion(
	ctx context.Context,
	apiKey, apiBase, model string,
	reqBody []byte,
	stream bool,
	customHeaders map[string]string,
) (*http.Response, error) {
	body, err := buildOpenAIRequest(model, reqBody, stream)
	if err != nil {
		return nil, err
	}
	httpReq, err := newUpstreamRequest(ctx, p.baseURL(apiBase)+"/chat/completions", body, func(h http.Header) {
		h.Set("Authorization", "Bearer "+apiKey)
	}, customHeaders)
	if err != nil {
		return nil, err
	}
	return doUpstream(httpReq, 5*time.Minute)
}

// buildOpenAIRequest 深拷贝入站请求体并注入模型名；stream=true 时追加流式与用量字段。
func buildOpenAIRequest(model string, reqBody []byte, stream bool) ([]byte, error) {
	var req map[string]interface{}
	if err := json.Unmarshal(reqBody, &req); err != nil {
		return nil, richErrorf(err, "failed to decode request body")
	}
	req["model"] = model
	if stream {
		req["stream"] = true
		req["stream_options"] = map[string]interface{}{"include_usage": true}
	}
	normalizeMaxTokensParam(req, model)
	normalizeDeveloperRole(req)
	body, err := json.Marshal(req)
	if err != nil {
		return nil, richErrorf(err, "failed to encode request body")
	}
	return body, nil
}

func (p *OpenAIProvider) ChatCompletionStream(
	ctx context.Context,
	apiKey, apiBase, model string,
	reqBody []byte,
	w http.ResponseWriter,
	flusher http.Flusher,
	customHeaders map[string]string,
) (*StreamResult, int, error) {
	resp, err := p.postChatCompletion(ctx, apiKey, apiBase, model, reqBody, true, customHeaders)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if err := upstreamStreamStatusError(ctx, w, resp); err != nil {
			return nil, 0, err
		}
		return nil, resp.StatusCode, nil
	}

	setSSEHeaders(w)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var usage *Usage
	for scanner.Scan() {
		line := scanner.Text()
		fmt.Fprintf(w, "%s\n", line)
		flusher.Flush()

		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				// [DONE] 即流结束：补上事件分隔空行后立刻返回，不再等上游关连接。
				// 客户端（如 Codex）收到终态后会马上断开，若继续阻塞读上游，
				// 随后的 context canceled 会把一次正常完成的请求记成 502、usage 丢失。
				fmt.Fprint(w, "\n")
				flusher.Flush()
				return &StreamResult{Usage: usage}, http.StatusOK, nil
			}
			usage = extractOpenAIUsage(data, usage)
		}
	}
	// 读取中断（连接重置、单行超限等）必须显式报错：否则调用方会把截断当作正常结束。
	// 已解析到的 usage 一并返回，供调用方按实际消耗记账。
	if err := scanner.Err(); err != nil {
		return &StreamResult{Usage: usage}, 0, richErrorf(err, "failed to read upstream stream")
	}
	return &StreamResult{Usage: usage}, http.StatusOK, nil
}

// extractOpenAIUsage parses OpenAI-compatible usage from streaming chunks or
// non-streaming response bodies.
func extractOpenAIUsage(data string, prev *Usage) *Usage {
	var chunk struct {
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
			CachedTokens     int `json:"cached_tokens"` // Moonshot/Kimi.
			PromptDetails    struct {
				CachedTokens        int `json:"cached_tokens"`      // OpenAI Chat Completions.
				CacheWriteTokens    int `json:"cache_write_tokens"` // OpenRouter.
				CacheCreationTokens int `json:"cache_creation_tokens"`
			} `json:"prompt_tokens_details"`
			InputDetails struct {
				CachedTokens int `json:"cached_tokens"` // OpenAI Responses.
			} `json:"input_tokens_details"`
			PromptCacheHitTokens int      `json:"prompt_cache_hit_tokens"` // DeepSeek.
			Cost                 *float64 `json:"cost"`                    // 上游自报成本（OpenRouter 等兼容实现）。
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(data), &chunk) == nil && chunk.Usage != nil {
		cacheRead := firstPositiveInt(
			chunk.Usage.InputDetails.CachedTokens,
			chunk.Usage.PromptDetails.CachedTokens,
			chunk.Usage.CachedTokens,
			chunk.Usage.PromptCacheHitTokens,
		)
		cacheWrite := firstPositiveInt(
			chunk.Usage.PromptDetails.CacheWriteTokens,
			chunk.Usage.PromptDetails.CacheCreationTokens,
		)
		usage := &Usage{
			PromptTokens:           chunk.Usage.PromptTokens,
			CompletionTokens:       chunk.Usage.CompletionTokens,
			TotalTokens:            chunk.Usage.TotalTokens,
			PromptCacheReadTokens:  cacheRead,
			PromptCacheWriteTokens: cacheWrite,
		}
		// 流式分片无 cost 时保留此前已解析到的自报成本（与 token 字段同口径）：
		// 只在块内出现 cost > 0 时覆盖。本分片无 usage 时整体返回 prev，成本自然保留。
		if cost := chunk.Usage.Cost; cost != nil && *cost > 0 {
			usage.ReportedCost = cost
		} else if prev != nil {
			usage.ReportedCost = prev.ReportedCost
		}
		return usage
	}
	return prev
}

func firstPositiveInt(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// CheckConnectivityWithChat probes an OpenAI-compatible endpoint by issuing a
// minimal POST /chat/completions request (one user message asking for "hello").
//
// This probe validates both network reachability, the apiKey, and that the
// supplied model name is actually invocable.
//
// On success it returns the round-trip latency and a nil error. On failure
// it returns a *ConnectivityError wrapping one of the Err* sentinels defined
// in provider.go; callers can use errors.Is to classify the failure.
func (p *OpenAIProvider) CheckConnectivityWithChat(
	ctx context.Context,
	apiKey, apiBase, model string,
) (time.Duration, ProbeOutcome, error) {
	req := map[string]interface{}{
		"model": model,
		"messages": []map[string]interface{}{
			{"role": "user", "content": probePrompt},
		},
		"max_tokens": probeMaxTokens,
		"stream":     false,
	}
	normalizeMaxTokensParam(req, model)
	body, err := json.Marshal(req)
	if err != nil {
		return 0, ProbeOutcome{}, &ConnectivityError{Kind: ErrNetworkUnreachable, Cause: err}
	}

	httpReq, err := newProbeRequest(ctx, p.baseURL(apiBase)+"/chat/completions", body, func(h http.Header) {
		if apiKey != "" {
			h.Set("Authorization", "Bearer "+apiKey)
		}
	})
	if err != nil {
		return 0, ProbeOutcome{}, err
	}
	return runConnectivityProbe(httpReq, openAIProbeReply)
}

// openAIProbeReply 从 OpenAI 兼容响应里取出助手回复；空回复视为未真正调用模型。
func openAIProbeReply(body []byte) (ProbeOutcome, error) {
	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          *string `json:"content"`
				ReasoningContent *string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ProbeOutcome{}, errors.New("response is not a chat completion")
	}
	if len(parsed.Choices) == 0 {
		return ProbeOutcome{}, errors.New("response has no choices")
	}
	msg := parsed.Choices[0].Message
	reply := ""
	if msg.Content != nil {
		reply = strings.TrimSpace(*msg.Content)
	}
	// 推理模型可能把 8 个 token 全花在 reasoning 上、content 为空：仍说明模型真的跑了。
	if reply == "" && msg.ReasoningContent != nil {
		reply = strings.TrimSpace(*msg.ReasoningContent)
	}
	if reply == "" {
		return ProbeOutcome{}, errors.New("response has empty assistant message")
	}
	return ProbeOutcome{
		Reply:         truncateReply(reply),
		UpstreamID:    parsed.ID,
		UpstreamModel: parsed.Model,
	}, nil
}
