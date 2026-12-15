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

// providerModelsCommands 返回 provider-models 资源（上游模型部署，原 models）的全部
// 子命令。路径与管理面契约逐字对应 `/admin/provider-models`；带 id 的命令经
// execIDRequest 校验 --id 后把 ctx.ID 格式化进路径，create/update/discover 以
// ctx.Data 作为请求体，其余命令不带请求体；全部经 execRequest 统一解析 flag、
// 编排退出码与输出。
//
// discover 是本轮新增的第 7 条子命令：`POST /admin/provider-models/discover` 用
// 临时明文或凭据向上游拉取可用模型 ID 清单，原先未被 aigatectl 暴露。
func providerModelsCommands() map[string]Command {
	return map[string]Command{
		"list": {
			Usage: "provider-models list",
			Run: func(ctx *Context, argv []string) int {
				return execRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodGet,
					Path:   "/admin/provider-models",
					Body:   nil,
				})
			},
		},
		"get": {
			Usage: "provider-models get",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodGet,
					Path:   providerModelPath(ctx),
					Body:   nil,
				})
			},
		},
		"create": {
			Usage: "provider-models create",
			Run: func(ctx *Context, argv []string) int {
				return execRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPost,
					Path:   "/admin/provider-models",
					Body:   ctx.Data,
				})
			},
		},
		"update": {
			Usage: "provider-models update",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPut,
					Path:   providerModelPath(ctx),
					Body:   ctx.Data,
				})
			},
		},
		"delete": {
			Usage: "provider-models delete",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodDelete,
					Path:   providerModelPath(ctx),
					Body:   nil,
				})
			},
		},
		"connectivity": {
			Usage: "provider-models connectivity",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPost,
					Path:   providerModelPath(ctx) + "/connectivity",
					Body:   nil,
				})
			},
		},
		"discover": {
			Usage: "provider-models discover",
			Run: func(ctx *Context, argv []string) int {
				return execRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPost,
					Path:   "/admin/provider-models/discover",
					Body:   ctx.Data,
				})
			},
		},
	}
}

// providerModelPath 拼出 /admin/provider-models/{id}，与其它带 id 命令同口径：
// 在 execIDRequest 内 requireID 校验之前就会求值，未给 --id 时拼出 /0；
// 但那条路径不会发出请求（requireID 失败即返回退出码 2），故无害。
func providerModelPath(ctx *Context) string {
	return "/admin/provider-models/" + strconv.FormatUint(ctx.ID, 10)
}

// init 把 provider-models 命令表注册到全局注册表，供 cli.Run 分发。
func init() {
	Register("provider-models", providerModelsCommands())
}
