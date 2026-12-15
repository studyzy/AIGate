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

// Package httpx 提供 HTTP 层的公共读写辅助：统一 JSON 响应与错误体。
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// MaxBodyBytes 限制请求体解码的最大字节数（管理面、用户面与未单独配置的路径共用）。
const MaxBodyBytes = 1 << 20

// ErrBodyTooLarge 表示请求体超过 MaxBodyBytes（与「JSON 非法」可区分）。
var ErrBodyTooLarge = errors.New("request body too large")

// ErrorBody 是统一错误响应体：{"error":{"message","type","code"}}。
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail 错误详情。
type ErrorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    int    `json:"code"`
	// 以下为可选的补充信息（omitempty）：目前仅配额拒绝写出。
	// Unit 是 used / limit 的计量单位（"token" | "cost"），Currency 是金额口径的结算币种。
	Unit     string `json:"unit,omitempty"`
	Currency string `json:"currency,omitempty"`
	// 以下为护栏错误体的可选补充字段（设计 §5.6）；omitempty 保证既有错误体 JSON 不变。
	// Stage 是护栏生命周期阶段（pre_call / post_call），Categories 是命中的分类，
	// 两者都不含原文。
	GuardrailName string   `json:"guardrail_name,omitempty"`
	GuardrailKind string   `json:"guardrail_kind,omitempty"`
	Stage         string   `json:"stage,omitempty"`
	Categories    []string `json:"categories,omitempty"`
}

// WriteJSON 写出 JSON 响应。
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError 写出统一错误响应。
func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, ErrorBody{Error: ErrorDetail{Message: message, Type: "error", Code: status}})
}

// WriteErrorDetail 写出带补充信息的错误响应（如配额拒绝的计量单位与结算币种）；
// 入参的 Message / Type / Code 会被写入值覆盖，保证统一错误体的三个必填键始终齐全。
func WriteErrorDetail(w http.ResponseWriter, status int, d ErrorDetail) {
	d.Type = "error"
	d.Code = status
	WriteJSON(w, status, ErrorBody{Error: d})
}

// WriteGuardrailError 写出护栏错误响应：与 WriteErrorDetail 相同，但保留调用方传入的
// Type（guardrail_violation / guardrail_unavailable / unknown_guardrail）；
// Type 为空时退化为 "error"，Code 仍由 status 覆盖。
func WriteGuardrailError(w http.ResponseWriter, status int, d ErrorDetail) {
	if d.Type == "" {
		d.Type = "error"
	}
	d.Code = status
	WriteJSON(w, status, ErrorBody{Error: d})
}

// ReadBody 读取请求体（上限 MaxBodyBytes），并关闭 body；
// 超限时返回 ErrBodyTooLarge，读取失败时返回底层错误。
func ReadBody(r *http.Request) ([]byte, error) {
	return ReadBodyLimit(r, MaxBodyBytes)
}

// ReadBodyLimit 读取请求体（上限 limit 字节），并关闭 body；limit <= 0 时按 MaxBodyBytes 处理。
// 数据面用它施加 -max-request-body-mb 配置的上限：Codex 等客户端每轮都携带完整历史与截图，
// 单个请求体常超过 1 MiB。超限时返回 ErrBodyTooLarge，读取失败时返回底层错误。
func ReadBodyLimit(r *http.Request, limit int64) ([]byte, error) {
	defer r.Body.Close()
	if limit <= 0 {
		limit = MaxBodyBytes
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrBodyTooLarge
	}
	return data, nil
}

// DecodeJSON 解码请求体（大小受限；超限与 JSON 非法使用不同的错误文案）。
func DecodeJSON(r *http.Request, v any) error {
	body, err := ReadBody(r)
	if err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			return ErrBodyTooLarge
		}
		return fmt.Errorf("read request body: %w", err)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("invalid json body: %w", err)
	}
	return nil
}

// ParseUintID 解析路径参数中的正整数 ID；非法或 0 返回 false（由调用方以 400 响应）。
func ParseUintID(r *http.Request, param string) (uint, bool) {
	n, err := strconv.ParseUint(r.PathValue(param), 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint(n), true
}
