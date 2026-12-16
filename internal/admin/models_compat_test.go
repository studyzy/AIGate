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

package admin_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestModelCompatOptions_RoundTrip 覆盖 compat_options 的创建、读取、更新与清空。
func TestModelCompatOptions_RoundTrip(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
		"model_id":   "claude-compat",
		"url":        "https://upstream.example",
		"model_type": "anthropic-messages",
		"compat_options": map[string]any{
			"responses_route":           "messages",
			"default_max_output_tokens": 64000,
			"anthropic_thinking":        map[string]any{"type": "adaptive"},
			"upstream_headers":          map[string]string{"anthropic-beta": "x-2026"},
			"max_retries":               2,
		},
	})
	assertStatus(t, status, http.StatusCreated, body)
	got := mustDecode[modelResp](t, body)
	if got.CompatOptions["responses_route"] != "messages" || got.CompatOptions["max_retries"] != float64(2) {
		t.Fatalf("compat_options not echoed: %v", got.CompatOptions)
	}
	stored, err := store.GetProviderModel(context.Background(), got.ID)
	if err != nil {
		t.Fatalf("get model: %v", err)
	}
	opts := stored.GetCompatOptions()
	if !opts.MessagesRoute() || !opts.AdaptiveThinking() || opts.UpstreamHeaders["anthropic-beta"] != "x-2026" {
		t.Fatalf("persisted compat options mismatch: %+v", opts)
	}

	// 只改其他字段时 compat_options 保持不变。
	status, body = doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(got.ID), adminToken, map[string]any{
		"model_name": "renamed",
	})
	assertStatus(t, status, http.StatusOK, body)
	if again := mustDecode[modelResp](t, body); again.CompatOptions["responses_route"] != "messages" {
		t.Fatalf("compat_options lost on unrelated update: %v", again.CompatOptions)
	}

	// {} 清空。
	status, body = doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(got.ID), adminToken, map[string]any{
		"compat_options": map[string]any{},
	})
	assertStatus(t, status, http.StatusOK, body)
	if cleared := mustDecode[modelResp](t, body); len(cleared.CompatOptions) != 0 {
		t.Fatalf("compat_options not cleared: %v", cleared.CompatOptions)
	}
}

// TestModelCompatOptions_Rejected 覆盖非法 compat_options 一律 400，且错误文案指向具体字段。
func TestModelCompatOptions_Rejected(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	cases := []struct {
		name    string
		compat  any
		wantSub string
	}{
		{"unknown field", map[string]any{"nope": true}, "unknown field"},
		{"bad route", map[string]any{"responses_route": "grpc"}, "responses_route"},
		{"reserved header", map[string]any{"upstream_headers": map[string]string{"Authorization": "x"}}, "must not set"},
		{"retries out of range", map[string]any{"max_retries": 9}, "max_retries"},
		{"default above limit", map[string]any{"default_max_output_tokens": 10, "max_output_tokens_limit": 5}, "must not exceed"},
		{"thinking without type", map[string]any{"anthropic_thinking": map[string]any{}}, "anthropic_thinking.type"},
		{"not an object", "messages", "JSON object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
				"model_id":       "bad-" + strings.ReplaceAll(tc.name, " ", "-"),
				"url":            "https://upstream.example",
				"model_type":     "anthropic-messages",
				"compat_options": tc.compat,
			})
			assertStatus(t, status, http.StatusBadRequest, body)
			if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", msg, tc.wantSub)
			}
		})
	}
}
