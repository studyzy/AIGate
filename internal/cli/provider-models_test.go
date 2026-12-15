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

package cli_test

import (
	"net/http"
	"testing"
)

// providerModelsDataBody 是 create/update 用例经 --data 传入并期望逐字节送达的请求体。
var providerModelsDataBody = []byte(`{"provider":"openai","model_id":"gpt-4o","credential_id":3}`)

// discoverDataBody 是 discover 用例的请求体：凭据或临时明文只经 --data 传给上游探测。
var discoverDataBody = []byte(`{"model_type":"openai-completions","url":"https://api.example.com/v1","credential_id":3}`)

// TestProviderModelsCommands 逐字覆盖 7 条 provider-models 命令的方法与路径：
// 原 models 的 6 条路径改 /admin/provider-models，并新增 discover（上游模型清单探测）。
func TestProviderModelsCommands(t *testing.T) {
	runCommandCases(t, []commandCase{
		{
			name:       "provider-models list",
			args:       []string{"provider-models", "list"},
			wantMethod: http.MethodGet,
			wantPath:   "/admin/provider-models",
		},
		{
			name:       "provider-models get --id 7",
			args:       []string{"provider-models", "get", "--id", "7"},
			wantMethod: http.MethodGet,
			wantPath:   "/admin/provider-models/7",
		},
		{
			name:       "provider-models create --data",
			args:       []string{"provider-models", "create", "--data", string(providerModelsDataBody)},
			wantMethod: http.MethodPost,
			wantPath:   "/admin/provider-models",
			wantBody:   providerModelsDataBody,
		},
		{
			name:       "provider-models update --id 7 --data",
			args:       []string{"provider-models", "update", "--id", "7", "--data", string(providerModelsDataBody)},
			wantMethod: http.MethodPut,
			wantPath:   "/admin/provider-models/7",
			wantBody:   providerModelsDataBody,
		},
		{
			name:       "provider-models delete --id 7",
			args:       []string{"provider-models", "delete", "--id", "7"},
			wantMethod: http.MethodDelete,
			wantPath:   "/admin/provider-models/7",
		},
		{
			name:       "provider-models connectivity --id 7",
			args:       []string{"provider-models", "connectivity", "--id", "7"},
			wantMethod: http.MethodPost,
			wantPath:   "/admin/provider-models/7/connectivity",
		},
		{
			name:       "provider-models discover --data",
			args:       []string{"provider-models", "discover", "--data", string(discoverDataBody)},
			wantMethod: http.MethodPost,
			wantPath:   "/admin/provider-models/discover",
			wantBody:   discoverDataBody,
		},
	})
}

// TestConnectivityOKFalse 覆盖连通性探测返回 200 + {"ok":false} 时，
// CLI 仍以退出码 0 原样输出响应体（不以响应体内容判定成败）。
func TestConnectivityOKFalse(t *testing.T) {
	respBody := []byte(`{"ok":false,"error_kind":"network_unreachable","message":"upstream unreachable"}`)
	srv, _ := newRecordingServer(t, http.StatusOK, respBody)
	got := runCLI(t, "--url", srv.URL, "--id", "7", "provider-models", "connectivity")
	if got.code != 0 {
		t.Fatalf("code = %d, 期望 0 (stdout=%q stderr=%q)", got.code, got.stdout, got.stderr)
	}
	if got.stdout != string(respBody) {
		t.Fatalf("stdout = %q, 期望原样 %q", got.stdout, respBody)
	}
	if got.stderr != "" {
		t.Fatalf("2xx stderr 应为空，实际 %q", got.stderr)
	}
}

// TestProviderModelsRequireID 覆盖带 --id 的子命令缺 --id 时本地退出 2、不发请求，
// 避免把零值 id 拼成 /admin/provider-models/0 的伪请求。
func TestProviderModelsRequireID(t *testing.T) {
	for _, sub := range []string{"get", "update", "delete", "connectivity"} {
		t.Run(sub, func(t *testing.T) {
			srv, hits := newMockServer(t)
			got := runCLI(t, "--url", srv.URL, "provider-models", sub)
			if got.code != 2 {
				t.Fatalf("缺 --id 的退出码 = %d, 期望 2 (stderr=%q)", got.code, got.stderr)
			}
			if got.stderr == "" {
				t.Fatal("缺 --id 应写英文诊断到 stderr")
			}
			if *hits != 0 {
				t.Fatalf("缺 --id 不应发出请求，实际 %d 次", *hits)
			}
		})
	}
}
