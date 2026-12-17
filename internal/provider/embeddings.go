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

// 本文件实现 OpenAI 兼容嵌入协议（openai-embeddings）的上游调用与连通性探测：
// 请求 POST {base}/embeddings（出站走 SSRF 校验与统一错误分类），响应用量解析复用
// extractOpenAIUsage；上游不回 usage 时按输入估算兜底，保证记账不为空。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"aigate/internal/jsonx"
)

// ErrEmbeddingNotSupported 表示该 provider 协议不支持嵌入请求。
var ErrEmbeddingNotSupported = errors.New("embedding not supported by this provider")

// embeddingTimeout 是嵌入请求的上游超时（与 chat 非流式同口径）。
const embeddingTimeout = 5 * time.Minute

// Embedding 向 OpenAI 兼容上游发送 POST {base}/embeddings。
func (p *OpenAIProvider) Embedding(
	ctx context.Context,
	apiKey, apiBase, model string,
	reqBody []byte,
	customHeaders map[string]string,
) (*CompletionResult, int, error) {
	body, err := buildEmbeddingRequest(model, reqBody)
	if err != nil {
		return nil, 0, err
	}
	httpReq, err := newUpstreamRequest(ctx, p.baseURL(apiBase)+"/embeddings", body, func(h http.Header) {
		h.Set("Authorization", "Bearer "+apiKey)
	}, customHeaders)
	if err != nil {
		return nil, 0, err
	}
	resp, err := doUpstream(httpReq, embeddingTimeout)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBody, err := ReadUpstreamBody(resp.Body)
	if err != nil {
		return nil, 0, richErrorf(err, "failed to read upstream response")
	}
	if resp.StatusCode == http.StatusOK {
		respBody = sanitizeUsage(respBody)
	}
	usage := extractOpenAIUsage(string(respBody), nil)
	if resp.StatusCode == http.StatusOK && usage == nil {
		// 上游不回 usage：按输入估算兜底（至少 1），避免 total_tokens=0 被当日聚合跳过。
		n := estimateEmbeddingTokens(body)
		if n < 1 {
			n = 1
		}
		usage = &Usage{PromptTokens: n, TotalTokens: n}
	}
	return &CompletionResult{Body: respBody, Usage: usage}, resp.StatusCode, nil
}

// buildEmbeddingRequest 在入站请求体里把顶层 model 字段替换为 model（只改这一个字符串区间，
// 其余字节逐字保留，避免 map 重编码丢失大整数精度）。
func buildEmbeddingRequest(model string, reqBody []byte) ([]byte, error) {
	// 顶层必须是 JSON 对象（嵌入请求有 input 等字段）；否则明确报坏请求。
	dec := json.NewDecoder(bytes.NewReader(reqBody))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, richErrorf(ErrInvalidEmbeddingBody, "embedding request body must be a JSON object")
	}
	out, ok := jsonx.ReplaceTopLevelModel(reqBody, model)
	if !ok {
		// 顶层没有 model 字段（如测试或自定义体）：按约定补写一个，不重排其余字段。
		body := append([]byte{}, reqBody[:len(reqBody)-1]...)
		body = append(body, []byte(`,"model":`+jsonString(model)+`}`)...)
		return body, nil
	}
	return out, nil
}

// ErrInvalidEmbeddingBody 表示嵌入请求体不是 JSON 对象（调用方映射 400）。
var ErrInvalidEmbeddingBody = errors.New("invalid embedding request body")

// jsonString 把字符串按 JSON 字符串编码（语义同 encoding/json 的字符串转义）。
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// estimateEmbeddingTokens 按 input（字符串或 []string 的元素）字符数估算 token：
// 与 proxy 侧同口径（UTF-8 字符数 / 4，向上取整，至少 1）。input 缺失/非法时返回 0。
func estimateEmbeddingTokens(body []byte) int {
	var req struct {
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Input) == 0 {
		return 0
	}
	var chars int
	if json.Unmarshal(req.Input, &chars) == nil {
		// 顶层是数字（token 数组）时无法按字符估算。
		return (chars + 3) / 4
	}
	var s string
	if json.Unmarshal(req.Input, &s) == nil {
		chars = len([]rune(s))
	} else {
		var arr []string
		if json.Unmarshal(req.Input, &arr) != nil {
			return 0
		}
		for _, item := range arr {
			chars += len([]rune(item))
		}
	}
	if chars <= 0 {
		return 0
	}
	n := (chars + 3) / 4
	if n < 1 {
		n = 1
	}
	return n
}

// CheckConnectivityWithEmbedding 用一条最小 /embeddings 请求探测嵌入模型可用性。
// 作为包级函数暴露（admin 经 ProtocolFamily 分派后调用），内部走 OpenAIProvider。
func CheckConnectivityWithEmbedding(
	ctx context.Context,
	apiKey, apiBase, model string,
) (time.Duration, ProbeOutcome, error) {
	return (&OpenAIProvider{}).checkConnectivityWithEmbedding(ctx, apiKey, apiBase, model)
}

func (p *OpenAIProvider) checkConnectivityWithEmbedding(
	ctx context.Context,
	apiKey, apiBase, model string,
) (time.Duration, ProbeOutcome, error) {
	body, err := json.Marshal(map[string]interface{}{"model": model, "input": "hello"})
	if err != nil {
		return 0, ProbeOutcome{}, &ConnectivityError{Kind: ErrNetworkUnreachable, Cause: err}
	}
	httpReq, err := newProbeRequest(ctx, p.baseURL(apiBase)+"/embeddings", body, func(h http.Header) {
		if apiKey != "" {
			h.Set("Authorization", "Bearer "+apiKey)
		}
	})
	if err != nil {
		return 0, ProbeOutcome{}, err
	}
	return runConnectivityProbe(httpReq, embeddingProbeReply)
}

// embeddingProbeReply 从嵌入响应里取出回执：data 为空视为没有真正产出。
func embeddingProbeReply(body []byte) (ProbeOutcome, error) {
	var parsed struct {
		Model string `json:"model"`
		Data  []struct {
			Embedding []float64 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ProbeOutcome{}, errors.New("response is not an embedding payload")
	}
	if len(parsed.Data) == 0 {
		return ProbeOutcome{}, errors.New("response has no embedding")
	}
	return ProbeOutcome{
		Reply:         "embedding dimension " + strconv.Itoa(len(parsed.Data[0].Embedding)),
		UpstreamModel: parsed.Model,
	}, nil
}
