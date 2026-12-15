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

// Package httpx_test 以黑盒方式钉住统一错误体的形状（设计 §5.6）。
package httpx_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"aigate/internal/httpx"
)

// decodeError 解析 {"error":{...}} 响应体。
func decodeError(t *testing.T, rec *httptest.ResponseRecorder) (httpx.ErrorDetail, map[string]any) {
	t.Helper()
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 400/503", rec.Code)
	}
	var body struct {
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	var detail httpx.ErrorDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &struct{ Error *httpx.ErrorDetail }{Error: &detail}); err != nil {
		t.Fatalf("decode error detail %q: %v", rec.Body.String(), err)
	}
	return detail, body.Error
}

// TestWriteGuardrailErrorKeepsType：护栏错误体保留调用方传入的 Type，
// 同时 WriteError / WriteErrorDetail 仍强制写 "error"（回归保护）。
func TestWriteGuardrailErrorKeepsType(t *testing.T) {
	rec := httptest.NewRecorder()
	httpx.WriteGuardrailError(rec, http.StatusBadRequest, httpx.ErrorDetail{
		Message:       "request blocked by guardrail: g1",
		Type:          "guardrail_violation",
		GuardrailName: "g1",
		GuardrailKind: "keyword",
		Stage:         "pre_call",
		Categories:    []string{"pii", "secret"},
	})
	detail, raw := decodeError(t, rec)
	if detail.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Type)
	}
	if detail.Code != http.StatusBadRequest || rec.Code != http.StatusBadRequest {
		t.Fatalf("error.code = %d, status = %d, want 400", detail.Code, rec.Code)
	}
	if detail.GuardrailName != "g1" || detail.GuardrailKind != "keyword" || detail.Stage != "pre_call" {
		t.Fatalf("护栏补充字段丢失: %+v", detail)
	}
	if len(detail.Categories) != 2 || detail.Categories[0] != "pii" || detail.Categories[1] != "secret" {
		t.Fatalf("error.categories = %v, want [pii secret]", detail.Categories)
	}
	if raw["message"] != "request blocked by guardrail: g1" {
		t.Fatalf("error.message = %v", raw["message"])
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}

	// 回归：既有写出口仍把 type 钉成 "error"。
	for name, write := range map[string]func(http.ResponseWriter){
		"WriteError": func(w http.ResponseWriter) {
			httpx.WriteError(w, http.StatusBadRequest, "bad")
		},
		"WriteErrorDetail": func(w http.ResponseWriter) {
			httpx.WriteErrorDetail(w, http.StatusBadRequest, httpx.ErrorDetail{Message: "bad", Type: "guardrail_violation"})
		},
	} {
		r := httptest.NewRecorder()
		write(r)
		d, _ := decodeError(t, r)
		if d.Type != "error" {
			t.Fatalf("%s: error.type = %q, want error", name, d.Type)
		}
	}
}

// TestWriteGuardrailErrorBackwardCompatible：不传 Type 时退化为 "error"，
// 且四个护栏字段 omitempty（既有错误体 JSON 逐字不变，含 unit/currency）。
func TestWriteGuardrailErrorBackwardCompatible(t *testing.T) {
	rec := httptest.NewRecorder()
	httpx.WriteGuardrailError(rec, http.StatusServiceUnavailable, httpx.ErrorDetail{
		Message: "guardrail unavailable", Unit: "token", Currency: "USD",
	})
	detail, raw := decodeError(t, rec)
	if detail.Type != "error" {
		t.Fatalf("error.type = %q, want error（空 Type 的退化值）", detail.Type)
	}
	if detail.Code != http.StatusServiceUnavailable {
		t.Fatalf("error.code = %d, want 503", detail.Code)
	}
	for _, key := range []string{"guardrail_name", "guardrail_kind", "stage", "categories"} {
		if _, exists := raw[key]; exists {
			t.Fatalf("空护栏字段 %q 不该出现在错误体里: %v", key, raw)
		}
	}
	if raw["unit"] != "token" || raw["currency"] != "USD" {
		t.Fatalf("既有补充字段丢失: %v", raw)
	}
}
