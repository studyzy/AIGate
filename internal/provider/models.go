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

// 本文件实现上游模型列表查询：管理面「添加供应商」时用凭据里的密钥向厂商
// 拉取可用模型供勾选，避免手工抄写 model_id。出站同样走 SSRF 校验与统一错误分类。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"aigate/internal/model"
	"aigate/internal/protocol"
)

// listModelsTimeout 是查询上游模型列表的超时（列表接口通常很快）。
const listModelsTimeout = 15 * time.Second

// DiscoveredModel 是上游模型列表归一后的能力真值形状：字段名与 POST /admin/models
// 的能力字段一致，便于管理面直接展开进创建载荷。别名只在解析输入处出现，不进入这里。
type DiscoveredModel struct {
	ID              string   `json:"id"`
	Name            string   `json:"name,omitempty"`
	ContextWindow   int      `json:"context_window,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	SupportsImage   bool     `json:"supports_image,omitempty"`
	EffortLevels    []string `json:"effort_levels,omitempty"`
	// Mode 是上游声明的模型类型：chat / embedding / decisions。
	// 只输出这三种；evaluation 归一到 decisions，缺失或未知值省略。
	Mode string `json:"mode,omitempty"`
}

// listingEnvelope 承接三种上游形状：data[]（通用 /v1/models 系列）、
// models[]（Gemini）与 models{} 对象映射（键为模型 id）。
type listingEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Models json.RawMessage `json:"models"`
}

// 别名优先级：first usable wins，全部支持点分路径取嵌套字段。
var (
	contextWindowAliases = []string{
		"context_window", "contextWindow", "context_length", "max_input_tokens",
		"max_model_len", "limit.context", "inputTokenLimit",
	}
	maxOutputAliases = []string{
		"max_output_tokens", "maxOutputTokens", "max_tokens", "maxTokens",
		"limit.output", "top_provider.max_completion_tokens", "outputTokenLimit",
	}
	inputModalityAliases = []string{
		"input_modalities", "input", "architecture.input_modalities", "metadata.input_modalities",
	}
	effortAliases = []string{
		"effort.supported_levels", "supported_reasoning_levels",
		"reasoning.supported_efforts", "effort_levels",
	}
	modeAliases = []string{"mode", "model_info.mode", "architecture.mode"}
)

// ListModels 用给定密钥向上游查询可用模型及其能力声明。
//
// url 语义与转发一致：openai-completions 是带 /v1 的 base，anthropic-messages 是 host。
// 返回的错误为 *ConnectivityError，便于调用方复用既有 error_kind 分类。
func ListModels(ctx context.Context, modelType, apiKey, apiBase string) ([]DiscoveredModel, error) {
	if strings.TrimSpace(apiBase) == "" {
		return nil, &ConnectivityError{Kind: ErrUpstreamClient, Cause: errors.New("empty upstream url")}
	}
	base := strings.TrimRight(apiBase, "/")
	target := base + "/models"
	auth := func(h http.Header) {
		if apiKey != "" {
			h.Set("Authorization", "Bearer "+apiKey)
		}
	}
	if modelType == protocol.TypeAnthropicMessages {
		target = base + "/v1/models"
		auth = func(h http.Header) {
			if apiKey != "" {
				h.Set("x-api-key", apiKey)
			}
			h.Set("anthropic-version", anthropicVersion)
		}
	}
	if modelType == protocol.TypeGeminiGenerateContent {
		// url 已含 /v1beta，列表接口就在它的 /models 下。
		auth = func(h http.Header) {
			if apiKey != "" {
				h.Set("x-goog-api-key", apiKey)
			}
			h.Del("Authorization")
		}
	}

	if err := validateOutboundURL(ctx, target); err != nil {
		return nil, &ConnectivityError{Kind: ErrNetworkUnreachable, Cause: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, &ConnectivityError{Kind: ErrNetworkUnreachable, Cause: err}
	}
	auth(req.Header)
	req.Header.Set("Accept", "application/json")

	resp, err := doUpstream(req, listModelsTimeout)
	if err != nil {
		return nil, &ConnectivityError{Kind: ErrNetworkUnreachable, Cause: err}
	}
	defer resp.Body.Close()

	body, err := ReadUpstreamBody(resp.Body)
	if err != nil {
		return nil, &ConnectivityError{Kind: ErrNetworkUnreachable, Cause: err}
	}
	if kind := classifyHTTPStatus(resp.StatusCode); kind != nil {
		return nil, &ConnectivityError{Kind: kind, StatusCode: resp.StatusCode, Snippet: snippetOf(string(body))}
	}

	return parseModelListing(body, resp.StatusCode, modelType)
}

// parseModelListing 把三种上游形状归一成能力真值形状。单行脏值只跳过该字段，
// 不让整次拉取失败；非法 JSON 仍按 upstream_client 分类。
func parseModelListing(body []byte, status int, modelType string) ([]DiscoveredModel, error) {
	var env listingEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, &ConnectivityError{Kind: ErrUpstreamClient, StatusCode: status, Snippet: snippetOf(string(body))}
	}

	rows, idKeys, gemini := listingRows(env, modelType)
	out := make([]DiscoveredModel, 0, len(rows))
	for i, row := range rows {
		id := strings.TrimSpace(idKeys[i])
		if id == "" {
			id = firstString(row, "id")
		}
		if gemini {
			id = geminiModelName(id)
		}
		if id == "" {
			continue
		}
		item := DiscoveredModel{ID: id}
		if gemini {
			// Gemini 的 name 是 id（可能带 models/ 前缀），不能同时当展示名。
			item.Name = firstString(row, "displayName", "display_name")
		} else {
			item.Name = firstString(row, "name", "display_name", "displayName")
		}
		item.ContextWindow = listingPositiveInt(row, contextWindowAliases)
		item.MaxOutputTokens = listingPositiveInt(row, maxOutputAliases)
		// 未知模态（file/audio/…）只忽略该值，不作废整组——否则含这些 token 的上游
		// 会让真正支持图片的模型被存成纯文本。
		for _, modalities := range listingArrays(row, inputModalityAliases) {
			for _, modality := range modalities {
				if strings.EqualFold(strings.TrimSpace(modality), "image") {
					item.SupportsImage = true
				}
			}
			break
		}
		if levels := normalizedEffortLevels(row); len(levels) > 0 {
			item.EffortLevels = levels
		}
		item.Mode = normalizedMode(row)
		out = append(out, item)
	}
	return out, nil
}

// listingRows 按 data[] > models{} > models[] 的优先级取出原始行，
// 同时返回每行预设的 id 与是否为 Gemini 形状。data[] 里的非对象行逐个跳过，
// 不让单行脏数据毁掉整次拉取。
//
// 只有 gemini-generate-content 才按 Gemini 口径解释 models[]（name 即 id、可能带 models/
// 前缀）；其它协议误用 models[] 时按普通行处理，避免把展示名当成模型 id。
func listingRows(env listingEnvelope, modelType string) ([]map[string]json.RawMessage, []string, bool) {
	gemini := modelType == protocol.TypeGeminiGenerateContent
	data := bytes.TrimSpace(env.Data)
	if len(data) > 0 && data[0] == '[' {
		var elements []json.RawMessage
		if json.Unmarshal(data, &elements) == nil {
			rows := make([]map[string]json.RawMessage, 0, len(elements))
			for _, element := range elements {
				var row map[string]json.RawMessage
				if json.Unmarshal(element, &row) != nil || row == nil {
					continue
				}
				rows = append(rows, row)
			}
			return rows, make([]string, len(rows)), gemini
		}
	}
	raw := bytes.TrimSpace(env.Models)
	if len(raw) == 0 || raw[0] == 'n' {
		return nil, nil, false
	}
	if raw[0] == '[' {
		var elements []json.RawMessage
		if json.Unmarshal(raw, &elements) == nil {
			rows := make([]map[string]json.RawMessage, 0, len(elements))
			keys := make([]string, 0, len(elements))
			for _, element := range elements {
				var row map[string]json.RawMessage
				if json.Unmarshal(element, &row) != nil || row == nil {
					continue
				}
				rows = append(rows, row)
				if gemini {
					keys = append(keys, firstString(row, "name", "id"))
				} else {
					keys = append(keys, "")
				}
			}
			return rows, keys, gemini
		}
		return nil, nil, false
	}
	var objects map[string]json.RawMessage
	if json.Unmarshal(raw, &objects) != nil {
		return nil, nil, false
	}
	rows := make([]map[string]json.RawMessage, 0, len(objects))
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		var row map[string]json.RawMessage
		if json.Unmarshal(objects[key], &row) != nil {
			row = nil
		}
		rows = append(rows, row)
	}
	return rows, keys, false
}

// rawAt 按点分路径取嵌套字段；路径不存在或中途不是对象时返回 nil。
func rawAt(row map[string]json.RawMessage, path string) json.RawMessage {
	var current json.RawMessage
	for _, key := range strings.Split(path, ".") {
		var object map[string]json.RawMessage
		if current == nil {
			if row == nil {
				return nil
			}
			object = row
		} else if json.Unmarshal(current, &object) != nil {
			return nil
		}
		current = object[key]
		if current == nil {
			return nil
		}
	}
	return current
}

// firstString 返回第一个非空字符串别名。
func firstString(row map[string]json.RawMessage, paths ...string) string {
	for _, path := range paths {
		var s string
		if raw := rawAt(row, path); raw != nil && json.Unmarshal(raw, &s) == nil {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

// listingPositiveInt 返回第一个正整数别名；字符串、null、非数与 <=0 均视为缺失。
// 浮点与科学计数法形式（200000.0、1.048576e6）按整数值接受：部分上游用 JS/Python
// 序列化，数字可能不是整数字面量。
func listingPositiveInt(row map[string]json.RawMessage, paths []string) int {
	for _, path := range paths {
		raw := rawAt(row, path)
		if raw == nil {
			continue
		}
		var n int
		if json.Unmarshal(raw, &n) == nil {
			if n > 0 {
				return n
			}
			continue
		}
		var f float64
		if json.Unmarshal(raw, &f) == nil && f > 0 && f == math.Trunc(f) && f <= math.MaxInt32 {
			return int(f)
		}
	}
	return 0
}

// listingArrays 按别名优先级返回所有可用的非空字符串数组；
// null、空数组、类型不符的别名视为缺失，继续看下一个别名。
func listingArrays(row map[string]json.RawMessage, paths []string) [][]string {
	out := make([][]string, 0, len(paths))
	for _, path := range paths {
		var values []string
		if raw := rawAt(row, path); raw != nil && json.Unmarshal(raw, &values) == nil && len(values) > 0 {
			out = append(out, values)
		}
	}
	return out
}

// normalizedMode 取第一个可识别的 mode 别名并归一到 chat / embedding / decisions；
// evaluation 等价于 decisions（与 LiteLLM 的 is_decisions_model_mode 同口径），其余值忽略。
func normalizedMode(row map[string]json.RawMessage) string {
	mode := strings.ToLower(strings.TrimSpace(firstString(row, modeAliases...)))
	switch mode {
	case "chat", "embedding":
		return mode
	case "decisions", "evaluation":
		return "decisions"
	default:
		return ""
	}
}

// normalizedEffortLevels 逐个别名过滤掉阶梯外的等级，取第一组有效值并按既有升序归一。
func normalizedEffortLevels(row map[string]json.RawMessage) []string {
	for _, values := range listingArrays(row, effortAliases) {
		valid := []string{}
		for _, level := range values {
			level = strings.ToLower(strings.TrimSpace(level))
			if level != "" && model.ValidateEffortLevels([]string{level}) == "" {
				valid = append(valid, level)
			}
		}
		if len(valid) > 0 {
			return model.SplitEffortLevels(model.JoinEffortLevels(valid))
		}
	}
	return nil
}

// probeReplyLimit 是回传给管理面的探测回复长度上限（推理模型可能返回长文本）。
const probeReplyLimit = 80

// truncateReply 截断探测回复，保证响应体紧凑。
func truncateReply(s string) string {
	r := []rune(s)
	if len(r) <= probeReplyLimit {
		return string(r)
	}
	return string(r[:probeReplyLimit]) + "…"
}

// snippetOf 截断上游响应片段，避免把整段 body 塞进错误信息。
func snippetOf(body string) string {
	r := []rune(strings.TrimSpace(body))
	if len(r) <= 200 {
		return string(r)
	}
	return string(r[:200]) + "…"
}
