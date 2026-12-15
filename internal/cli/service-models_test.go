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

// serviceModelsCreateBody 是 create 用例经 --data 传入并期望逐字节送达的请求体。
var serviceModelsCreateBody = []byte(`{"name":"chat-a","routing_strategy":"decision","routing_strategy_args":"{}"}`)

// serviceModelsPreviewBody 是 preview 用例的请求体（一条真实密钥 + 一段消息）。
var serviceModelsPreviewBody = []byte(`{"api_key_id":3,"request":{"messages":[{"role":"user","content":"hi"}]}}`)

// TestServiceModelsCommands 覆盖 service-models 资源 7 条命令的方法与路径（原 routers
// 资源退役后的承接者）：list/strategies 无 --id；get/update/delete/preview 的 --id 是
// **下游模型（service model）** id，与服务端 /admin/service-models/{id} 语义一致，
// 不再是旧 routers 的「规则 id」。
func TestServiceModelsCommands(t *testing.T) {
	runCommandCases(t, []commandCase{
		{
			name:       "service-models list",
			args:       []string{"service-models", "list"},
			wantMethod: http.MethodGet,
			wantPath:   "/admin/service-models",
		},
		{
			name:       "service-models strategies",
			args:       []string{"service-models", "strategies"},
			wantMethod: http.MethodGet,
			wantPath:   "/admin/service-models/strategies",
		},
		{
			name:       "service-models get --id 4",
			args:       []string{"service-models", "get", "--id", "4"},
			wantMethod: http.MethodGet,
			wantPath:   "/admin/service-models/4",
		},
		{
			name:       "service-models create --data",
			args:       []string{"service-models", "create", "--data", string(serviceModelsCreateBody)},
			wantMethod: http.MethodPost,
			wantPath:   "/admin/service-models",
			wantBody:   serviceModelsCreateBody,
		},
		{
			name:       "service-models update --id 4 --data",
			args:       []string{"service-models", "update", "--id", "4", "--data", `{"enabled":false}`},
			wantMethod: http.MethodPut,
			wantPath:   "/admin/service-models/4",
			wantBody:   []byte(`{"enabled":false}`),
		},
		{
			name:       "service-models delete --id 4",
			args:       []string{"service-models", "delete", "--id", "4"},
			wantMethod: http.MethodDelete,
			wantPath:   "/admin/service-models/4",
		},
		{
			name:       "service-models preview --id 4 --data",
			args:       []string{"service-models", "preview", "--id", "4", "--data", string(serviceModelsPreviewBody)},
			wantMethod: http.MethodPost,
			wantPath:   "/admin/service-models/4/preview",
			wantBody:   serviceModelsPreviewBody,
		},
	})
}

// TestServiceModelsRequireID 带 --id 的子命令缺 --id 时本地退出 2、不发请求，
// 避免拼出 /admin/service-models/0 的伪请求。
func TestServiceModelsRequireID(t *testing.T) {
	for _, sub := range []string{"get", "update", "delete", "preview"} {
		t.Run(sub, func(t *testing.T) {
			srv, hits := newMockServer(t)
			got := runCLI(t, "--url", srv.URL, "service-models", sub)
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

// TestServiceModelsRejectsUnknownFlag 多余的未知 flag 退出 2 且不发请求
// （与其它资源命令一致）。
func TestServiceModelsRejectsUnknownFlag(t *testing.T) {
	srv, hits := newMockServer(t)
	got := runCLI(t, "--url", srv.URL, "service-models", "list", "--nope", "x")
	if got.code != 2 {
		t.Fatalf("未知 flag 的退出码 = %d, 期望 2 (stderr=%q)", got.code, got.stderr)
	}
	if *hits != 0 {
		t.Fatalf("非法参数不应发出请求，实际 %d 次", *hits)
	}
}
