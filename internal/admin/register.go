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

// Package admin 实现网关管理面 API（`/admin/*`）：模型、密钥、用户、分组、用量与全局设置的读写。
//
// 全部管理面路由统一经 auth.RequireAdmin 鉴权（仅 role=admin 的访问 token 可通过）；
// 用户面（internal/userapi）复用 auth.RequireUser + auth.UserFromContext。
// handler 只做协议编解码、鉴权编排与参数校验，业务与持久化下沉到 model 包
// （本包不直接访问数据库/不 import gorm）。
package admin

import (
	"net/http"

	"aigate/internal/auth"
	"aigate/internal/billing"
	"aigate/internal/guardrail"
	"aigate/internal/mcp"
	"aigate/internal/model"
	"aigate/internal/requestlog"
)

// Register 在 mux 上注册全部管理面路由。
//
// src 是数据面共用的同一个 billing.StoreSource 实例：价目、日历、汇率与结算币种的写入
// 必须经它失效进程内缓存（缓存没有自动失效钩子）。传入 nil 时写操作照常落库、只是不失效
// 缓存——仅供未装配数据面的纯 HTTP 测试使用；生产装配必须传入真实实例。
// logs 是请求日志读取器；为 nil 时两个请求日志读接口不注册（未启用该能力 → 404，语义诚实）。
// gw 是 MCP 网关；为 nil 时 MCP 管理路由不注册（未启用该能力 → 404，语义诚实）。
// guardrails 是护栏引擎；为 nil 时护栏读接口仍可用、测试面板按 503 明确拒绝。
func Register(
	mux *http.ServeMux,
	store *model.Store,
	src *billing.StoreSource,
	logs requestlog.Reader,
	gw *mcp.Gateway,
	guardrails *guardrail.Engine,
) {
	m := http.NewServeMux()

	// 上游模型（provider models）：供应商 + 单密钥 + 单上游模型。
	m.HandleFunc("POST /admin/provider-models", handleCreateModel(store, src))
	m.HandleFunc("GET /admin/provider-models", handleListModels(store))
	m.HandleFunc("GET /admin/provider-models/{id}", handleGetModel(store))
	m.HandleFunc("PUT /admin/provider-models/{id}", handleUpdateModel(store, src))
	m.HandleFunc("DELETE /admin/provider-models/{id}", handleDeleteModel(store, src, guardrails))
	m.HandleFunc("POST /admin/provider-models/{id}/connectivity", handleModelConnectivity(store))
	m.HandleFunc("POST /admin/provider-models/discover", handleDiscoverModels(store))

	m.HandleFunc("GET /admin/provider-models/{id}/prices", handleListModelPrices(store))
	m.HandleFunc("POST /admin/provider-models/{id}/prices", handleCreateModelPrice(store, src))
	m.HandleFunc("DELETE /admin/model-prices/{id}", handleDeleteModelPrice(store, src))
	m.HandleFunc("POST /admin/model-prices/{id}/correct", handleCorrectModelPrice(store, src))

	// 上游模型组：同一 (provider, model_id) 下按凭据变体成组，模型级字段与价目组级同步。
	m.HandleFunc("POST /admin/provider-model-groups", handleCreateModelGroup(store, src))
	m.HandleFunc("PUT /admin/provider-model-groups/{id}", handleUpdateModelGroup(store, src))
	m.HandleFunc("DELETE /admin/provider-model-groups/{id}", handleDeleteModelGroup(store, src, guardrails))
	m.HandleFunc("POST /admin/provider-model-groups/{id}/prices", handleCreateModelGroupPrice(store, src))
	m.HandleFunc("DELETE /admin/provider-model-groups/{id}/prices/{price_id}", handleDeleteModelGroupPrice(store, src))
	m.HandleFunc("POST /admin/provider-model-groups/{id}/prices/{price_id}/correct", handleCorrectModelGroupPrice(store, src))
	m.HandleFunc("POST /admin/provider-model-groups/{id}/variants", handleCreateModelGroupVariant(store, src))

	// 下游模型（service models）：对外模型名 + 路由策略 + 关联边。
	m.HandleFunc("GET /admin/service-models", handleListServiceModels(store))
	m.HandleFunc("POST /admin/service-models", handleCreateServiceModel(store))
	m.HandleFunc("GET /admin/service-models/strategies", handleListRouterStrategies())
	m.HandleFunc("GET /admin/service-models/{id}", handleGetServiceModel(store))
	m.HandleFunc("PUT /admin/service-models/{id}", handleUpdateServiceModel(store))
	m.HandleFunc("DELETE /admin/service-models/{id}", handleDeleteServiceModel(store, guardrails))
	m.HandleFunc("POST /admin/service-models/{id}/preview", handlePreviewServiceModel(store))
	m.HandleFunc("GET /admin/service-models/{id}/targets", handleListServiceModelTargets(store))
	m.HandleFunc("POST /admin/service-models/{id}/targets", handleCreateServiceModelTarget(store))
	m.HandleFunc("PUT /admin/service-models/{id}/targets/{target_id}", handleUpdateServiceModelTarget(store))
	m.HandleFunc("DELETE /admin/service-models/{id}/targets/{target_id}", handleDeleteServiceModelTarget(store, guardrails))

	m.HandleFunc("GET /admin/billing-calendar", handleListBillingCalendar(store))
	m.HandleFunc("PUT /admin/billing-calendar", handleUpsertBillingCalendar(store, src))
	m.HandleFunc("DELETE /admin/billing-calendar/{date}", handleDeleteBillingCalendarDay(store, src))

	m.HandleFunc("GET /admin/currency-rates", handleListCurrencyRates(store))
	m.HandleFunc("POST /admin/currency-rates", handleCreateCurrencyRate(store, src))
	m.HandleFunc("DELETE /admin/currency-rates/{id}", handleDeleteCurrencyRate(store, src))

	m.HandleFunc("POST /admin/credentials", handleCreateCredential(store))
	m.HandleFunc("GET /admin/credentials", handleListCredentials(store))
	m.HandleFunc("GET /admin/credentials/{id}", handleGetCredential(store))
	m.HandleFunc("PUT /admin/credentials/{id}", handleUpdateCredential(store))
	m.HandleFunc("DELETE /admin/credentials/{id}", handleDeleteCredential(store))

	m.HandleFunc("POST /admin/keys", handleCreateKey(store))
	m.HandleFunc("GET /admin/keys", handleListKeys(store))
	m.HandleFunc("GET /admin/keys/{id}", handleGetKey(store))
	m.HandleFunc("PUT /admin/keys/{id}", handleUpdateKey(store))
	m.HandleFunc("DELETE /admin/keys/{id}", handleDeleteKey(store))
	m.HandleFunc("POST /admin/keys/{id}/rotate", handleRotateKey(store))

	m.HandleFunc("POST /admin/users", handleCreateUser(store))
	m.HandleFunc("GET /admin/users", handleListUsers(store))
	m.HandleFunc("PUT /admin/users/{id}", handleUpdateUser(store))
	m.HandleFunc("DELETE /admin/users/{id}", handleDeleteUser(store))
	m.HandleFunc("POST /admin/users/{id}/rotate", handleRotateUser(store))

	m.HandleFunc("POST /admin/user-groups", handleCreateGroup(store))
	m.HandleFunc("GET /admin/user-groups", handleListGroups(store))
	m.HandleFunc("GET /admin/user-groups/{id}", handleGetGroup(store))
	m.HandleFunc("PUT /admin/user-groups/{id}", handleUpdateGroup(store))
	m.HandleFunc("DELETE /admin/user-groups/{id}", handleDeleteGroup(store))

	m.HandleFunc("GET /admin/usage/summary", handleUsageSummary(store))
	m.HandleFunc("GET /admin/usage/export", handleUsageExport(store))
	m.HandleFunc("GET /admin/usage/logs", handleUsageLogs(store))

	// 请求日志读接口：仅在装配了 logs 插件时注册，未启用时保持 404。
	// {$} 单独承接尾斜杠路径：Go 1.22 ServeMux 的 {id} 不匹配空尾段，
	// 若不注册它，/admin/request-logs/ 会落到 404 而非约定的「空 id → 400」。
	if logs != nil {
		m.HandleFunc("GET /admin/request-logs", handleRequestLogs(store, logs))
		m.HandleFunc("GET /admin/request-logs/{id}", handleRequestLogDetail(logs))
		m.HandleFunc("GET /admin/request-logs/{$}", handleRequestLogDetail(logs))
	}

	m.HandleFunc("GET /admin/settings", handleGetSettings(store))
	m.HandleFunc("PUT /admin/settings", handleUpdateSettings(store, src))

	m.HandleFunc("POST /admin/webhooks", handleCreateWebhook(store))
	m.HandleFunc("GET /admin/webhooks", handleListWebhooks(store))
	m.HandleFunc("GET /admin/webhooks/{id}", handleGetWebhook(store))
	m.HandleFunc("PUT /admin/webhooks/{id}", handleUpdateWebhook(store))
	m.HandleFunc("DELETE /admin/webhooks/{id}", handleDeleteWebhook(store))
	m.HandleFunc("GET /admin/webhooks/{id}/deliveries", handleListWebhookDeliveries(store))

	m.HandleFunc("POST /admin/import", handleImport(store))

	// MCP 服务器管理：只在装配了 gw 时注册（子树继承 auth.RequireAdmin）。
	if gw != nil {
		m.HandleFunc("GET /admin/mcp/servers", handleListMCPServers(store))
		m.HandleFunc("POST /admin/mcp/servers", handleCreateMCPServer(store, gw))
		m.HandleFunc("POST /admin/mcp/servers/test", handleTestMCPServerForm(gw))
		m.HandleFunc("GET /admin/mcp/servers/{id}", handleGetMCPServer(store))
		m.HandleFunc("PUT /admin/mcp/servers/{id}", handleUpdateMCPServer(store, gw))
		m.HandleFunc("DELETE /admin/mcp/servers/{id}", handleDeleteMCPServer(store, gw))
		m.HandleFunc("POST /admin/mcp/servers/{id}/test", handleTestMCPServer(store, gw))
		m.HandleFunc("GET /admin/mcp/servers/{id}/tools", handleMCPServerTools(store, gw))
	}

	// 护栏管理面（设计 §6.3）：写操作成功后由 handler 同步 Reload 引擎快照。
	m.HandleFunc("GET /admin/guardrails", handleListGuardrails(store, guardrails))
	m.HandleFunc("POST /admin/guardrails", handleCreateGuardrail(store, guardrails))
	m.HandleFunc("GET /admin/guardrails/kinds", handleGuardrailKinds())
	m.HandleFunc("GET /admin/guardrails/presets", handleGuardrailPresets())
	m.HandleFunc("GET /admin/guardrails/templates", handleGuardrailTemplates())
	m.HandleFunc("POST /admin/guardrails/templates/{id}/instantiate", handleInstantiateGuardrailTemplate(store, guardrails))
	m.HandleFunc("GET /admin/guardrails/{id}", handleGetGuardrail(store, guardrails))
	m.HandleFunc("PUT /admin/guardrails/{id}", handleUpdateGuardrail(store, guardrails))
	m.HandleFunc("DELETE /admin/guardrails/{id}", handleDeleteGuardrail(store, guardrails))
	m.HandleFunc("GET /admin/guardrails/{id}/bindings", handleGetGuardrailBindings(store))
	m.HandleFunc("PUT /admin/guardrails/{id}/bindings", handlePutGuardrailBindings(store, guardrails))
	m.HandleFunc("POST /admin/guardrails/{id}/test", handleGuardrailTest(guardrails))
	m.HandleFunc("GET /admin/guardrail-runs", handleGuardrailRuns(store))
	m.HandleFunc("GET /admin/guardrail-runs/{id}", handleGuardrailRunDetail(store))

	mux.Handle("/admin/", auth.RequireAdmin(store, m))
}
