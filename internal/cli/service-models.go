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

package cli

import (
	"net/http"
	"strconv"

	"aigate/internal/client"
)

// serviceModelsCommands 返回 service-models 资源的 7 条子命令，即下游对外模型
// （名称 + 路由策略 + 策略私有 JSON 配置 + 对外能力声明）。本资源取代已删除的
// `routers`：作用域下沉到 service model 的 targets 边，策略与预览随之迁入。
//
// 路径与 docs/openapi.yaml 逐字对应：list/strategies 无 --id；get/update/delete/
// preview 的 --id 是**下游模型 id**（原 routers 的 --id 是规则 id，语义已变）；
// create/update 以 ctx.Data 作为请求体（--data 支持字面量、@文件与 - 标准输入）。
// 所有命令拒绝多余参数，避免"看起来生效其实没发"的误用。
func serviceModelsCommands() map[string]Command {
	return map[string]Command{
		"list": {
			Usage: "service-models list",
			Run: func(ctx *Context, argv []string) int {
				return execRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodGet,
					Path:   "/admin/service-models",
				})
			},
		},
		"strategies": {
			Usage: "service-models strategies",
			Run: func(ctx *Context, argv []string) int {
				return execRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodGet,
					Path:   "/admin/service-models/strategies",
				})
			},
		},
		"get": {
			Usage: "service-models get",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodGet,
					Path:   serviceModelPath(ctx),
				})
			},
		},
		"create": {
			Usage: "service-models create",
			Run: func(ctx *Context, argv []string) int {
				return execRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPost,
					Path:   "/admin/service-models",
					Body:   ctx.Data,
				})
			},
		},
		"update": {
			Usage: "service-models update",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPut,
					Path:   serviceModelPath(ctx),
					Body:   ctx.Data,
				})
			},
		},
		"delete": {
			Usage: "service-models delete",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodDelete,
					Path:   serviceModelPath(ctx),
				})
			},
		},
		"preview": {
			Usage: "service-models preview",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPost,
					Path:   serviceModelPath(ctx) + "/preview",
					Body:   ctx.Data,
				})
			},
		},
	}
}

// serviceModelPath 拼出 /admin/service-models/{id}；未给 --id 时拼出 /0，
// 但 requireID 在校验失败时直接返回退出码 2，该路径不会发出请求。
func serviceModelPath(ctx *Context) string {
	return "/admin/service-models/" + strconv.FormatUint(ctx.ID, 10)
}

// init 把 service-models 命令表注册到全局注册表，供 cli.Run 分发。
func init() {
	Register("service-models", serviceModelsCommands())
}
