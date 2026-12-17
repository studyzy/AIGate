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
//

package admin_test

// 跨包断言：管理面（admin）+ 数据面（真实 proxy.Handler）装配下，未知 routing_strategy
// 必须返回 400 与固定文案。
//
// 此前 admin 与 proxy 各自定义了一条 "unknown routing strategy" 哨兵，管理面的
// errors.Is(err, ErrUnknownStrategy) 在真实装配下永远为 false，分类只是碰巧仍映射到 400。
// 本用例经真实 proxy.Handler 的 ValidateConfig 返回 dto.ErrUnknownStrategy，
// 钉住单一哨兵并锁定对外文案不变。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"aigate/internal/admin"
	"aigate/internal/billing"
	"aigate/internal/proxy"
)

// TestUnknownRoutingStrategyWithRealProxyWiring 以真实 admin.Register + proxy.NewHandler
// 装配（与 cmd/aigate 同路径）验证未知策略返回 400 与固定文案，且分类命中共享哨兵。
func TestUnknownRoutingStrategyWithRealProxyWiring(t *testing.T) {
	store := newTestStore(t)
	usage := proxy.NewUsageWriter(store, 0, nil)
	handler := proxy.NewHandler(store, usage, http.StatusTooManyRequests)
	handler.SetAutoPriceSource(billing.NewStoreSource(store))

	// 与 cmd/aigate 一致：策略目录/校验由数据面实现，经 SetServiceModelStrategies 注入。
	admin.SetServiceModelStrategies(handler)
	t.Cleanup(func() { admin.SetServiceModelStrategies(nil) })

	// 哨兵身份：数据面返回的错误必须可被管理面导出哨兵识别。
	_, err := handler.ValidateConfig(context.Background(), "nope", "{}")
	if err == nil {
		t.Fatal("ValidateConfig(unknown strategy) returned nil error")
	}
	if !errors.Is(err, admin.ErrUnknownStrategy) {
		t.Fatalf("ValidateConfig error = %v, want it to wrap admin.ErrUnknownStrategy", err)
	}

	// 真实 HTTP：POST /admin/service-models 用未知策略必须 400 且文案固定。
	mux := http.NewServeMux()
	admin.Register(mux, store, billing.NewStoreSource(store), nil, nil, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, token := seedAdmin(t, store)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models", token, map[string]any{
		"name":             "unknown-strategy-svc",
		"routing_strategy": "nope",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", status, body)
	}
	if msg := decodeError(t, body).Error.Message; msg != "unknown routing strategy: nope" {
		t.Errorf("message = %q, want %q", msg, "unknown routing strategy: nope")
	}

	// 导入路径共用同一校验口径，文案必须一致。
	payload := map[string]any{
		"dry_run": false,
		"service_models": []map[string]any{ // renamed:asserts-absence
			{"name": "unknown-import", "routing_strategy": "nope"},
		},
	}
	resp, _ := runImport(t, srv, token, payload)
	d := findDetail(t, resp, "service_model", "unknown-import")
	if d.Action != "error" || d.Message != "unknown routing strategy: nope" {
		t.Errorf("import detail = %+v, want error %q", d, "unknown routing strategy: nope")
	}
}
