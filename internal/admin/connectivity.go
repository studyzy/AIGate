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

package admin

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/provider"
)

// 连通性探测的 error_kind 枚举（与 spec 一致，封闭集合）。
const (
	connectivityNetworkUnreachable = "network_unreachable"
	connectivityInvalidAPIKey      = "invalid_api_key"
	connectivityForbidden          = "forbidden"
	connectivityRateLimited        = "rate_limited"
	connectivityUpstreamServer     = "upstream_server"
	connectivityUpstreamClient     = "upstream_client"
)

// connectivityOK 是探测成功的结果：latency_ms 为一次最小对话请求的往返毫秒数。
type connectivityOK struct {
	OK            bool   `json:"ok"`
	LatencyMS     int64  `json:"latency_ms"`
	Reply         string `json:"reply"`
	UpstreamID    string `json:"upstream_id,omitempty"`
	UpstreamModel string `json:"upstream_model,omitempty"`
}

// connectivityFailure 是探测失败的结果：error_kind 为封闭枚举，message 为人类可读原因。
type connectivityFailure struct {
	OK        bool   `json:"ok"`
	ErrorKind string `json:"error_kind"`
	Message   string `json:"message"`
}

// handleModelConnectivity 实现 `POST /admin/provider-models/{id}/connectivity`：
// 以最小对话请求（要求模型只回一个 hello，max_tokens=8）探测模型配置是否可用。
//
// 口径说明：
//   - 探测结果一律以 HTTP 200 返回，成功/失败体现在 body 的 ok 字段（探测失败不是接口调用失败）；
//   - 仅「模型不存在」(404) 与「路径 id 非法」(400) 走统一错误体；
//   - 出站请求复用 provider 的 SSRF 防护链，私网/回环是否放行由 -allow-private-upstreams 决定；
//   - 上游密钥经 model.ResolveAPIKeyForModel 解析：只实时取引用凭据的首条 header 密钥，
//     凭据不可用直接报错；解析失败属服务端配置问题，按 500 返回并输出日志，不作为探测结果。
func handleModelConnectivity(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		m, err := store.GetProviderModel(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "model")
			return
		}
		apiKey, err := model.ResolveAPIKeyForModel(r.Context(), store, m)
		if err != nil {
			writeInternalError(w, err)
			return
		}

		// 决策模型没有「聊一句」的概念，改发一道二元问句并以「是」的概率作为回执。
		if provider.ProtocolFamily(m.ProtocolType) == provider.FamilyDecision {
			latency, yes, err := provider.ProbeDecision(r.Context(), m.ProtocolType, apiKey, m.URL, m.ModelID)
			if err != nil {
				writeConnectivityFailure(w, err, apiKey)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, connectivityOK{
				OK:        true,
				LatencyMS: latencyMillis(latency),
				Reply:     fmt.Sprintf("yes=%.2f", yes),
			})
			return
		}
		// 嵌入模型发最小 /embeddings 请求（chat 探测对嵌入模型必然失败）。
		if provider.ProtocolFamily(m.ProtocolType) == provider.FamilyEmbedding {
			latency, outcome, err := provider.CheckConnectivityWithEmbedding(
				r.Context(), apiKey, m.URL, m.ModelID)
			if err != nil {
				writeConnectivityFailure(w, err, apiKey)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, connectivityOK{
				OK:            true,
				LatencyMS:     latencyMillis(latency),
				Reply:         outcome.Reply,
				UpstreamModel: outcome.UpstreamModel,
			})
			return
		}
		latency, outcome, err := provider.GetProvider(m.ProtocolType).
			CheckConnectivityWithChat(r.Context(), apiKey, m.URL, m.ModelID)
		if err != nil {
			writeConnectivityFailure(w, err, apiKey)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, connectivityOK{
			OK:            true,
			LatencyMS:     latencyMillis(latency),
			Reply:         outcome.Reply,
			UpstreamID:    outcome.UpstreamID,
			UpstreamModel: outcome.UpstreamModel,
		})
	}
}

// writeConnectivityFailure 以 200 写出探测失败结果（探测失败不是接口调用失败）。
func writeConnectivityFailure(w http.ResponseWriter, err error, apiKey string) {
	httpx.WriteJSON(w, http.StatusOK, connectivityFailure{
		OK:        false,
		ErrorKind: classifyConnectivityError(err),
		Message:   failureMessage(err, apiKey),
	})
}

// failureMessage 在探测失败消息后补充本地配置诊断。
//
// 模型没有可用的上游密钥（未引用凭据或凭据无 header 密钥）时探测不会发送 Authorization 头，
// 上游通常回 401；此时用户会看到「invalid api key」，容易误以为密钥填错，而实际是本机
// 没有配置密钥。空密钥本身不算错误（本地 Ollama / vLLM 常无需鉴权），所以只补提示、
// 不改 error_kind 归属。
func failureMessage(err error, apiKey string) string {
	if apiKey == "" && errors.Is(err, provider.ErrInvalidAPIKey) {
		return err.Error() +
			"; no upstream API key is configured for this model (no credential)" +
			" — attach a credential if the upstream requires one"
	}
	return err.Error()
}

// classifyConnectivityError 把 provider 的错误哨兵映射为 error_kind 枚举。
// 未命中任何哨兵（理论上不会发生）按「请求未到达上游」归类。
func classifyConnectivityError(err error) string {
	switch {
	case errors.Is(err, provider.ErrInvalidAPIKey):
		return connectivityInvalidAPIKey
	case errors.Is(err, provider.ErrForbidden):
		return connectivityForbidden
	case errors.Is(err, provider.ErrRateLimited):
		return connectivityRateLimited
	case errors.Is(err, provider.ErrUpstreamServer):
		return connectivityUpstreamServer
	case errors.Is(err, provider.ErrUpstreamClient):
		return connectivityUpstreamClient
	default:
		// 含 ErrNetworkUnreachable（DNS/连接/TLS/超时/SSRF 拦截）与未知错误。
		return connectivityNetworkUnreachable
	}
}

// latencyMillis 把往返耗时取整为毫秒；耗时为正但不足 1ms 时记为 1，
// 保证成功响应满足「latency_ms 为正」的约定。
func latencyMillis(d time.Duration) int64 {
	ms := d.Milliseconds()
	if ms == 0 && d > 0 {
		return 1
	}
	return ms
}
