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

// pricesCommands 返回 prices 资源的 3 条子命令，即模型价目快照（基础价 + 费率行 +
// 峰谷时段）。list/create 的 --id 是**上游模型（provider model）** id，拼进
// /admin/provider-models/{id}/prices；delete 的 --id 是**价目** id，拼进
// /admin/model-prices/{id}（该路径不变）。create 以 ctx.Data 作为请求体、其余
// 命令不带请求体，全部经 execRequest 统一解析 flag、编排退出码与输出（多余参数
// 退出 2 不发请求）。
func pricesCommands() map[string]Command {
	return map[string]Command{
		"list": {
			Usage: "prices list",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodGet,
					Path:   providerModelPricesPath(ctx),
					Body:   nil,
				})
			},
		},
		"create": {
			Usage: "prices create",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodPost,
					Path:   providerModelPricesPath(ctx),
					Body:   ctx.Data,
				})
			},
		},
		"delete": {
			Usage: "prices delete",
			Run: func(ctx *Context, argv []string) int {
				return execIDRequest(ctx, argv, client.Request{
					Plane:  client.PlaneAdmin,
					Method: http.MethodDelete,
					Path:   "/admin/model-prices/" + strconv.FormatUint(ctx.ID, 10),
					Body:   nil,
				})
			},
		},
	}
}

// providerModelPricesPath 拼出 /admin/provider-models/{id}/prices（价目随上游模型
// 端点改名）；未给 --id 时拼出 /0，但 requireID 会先返回退出码 2，不发请求。
func providerModelPricesPath(ctx *Context) string {
	return "/admin/provider-models/" + strconv.FormatUint(ctx.ID, 10) + "/prices"
}

// init 把 prices 命令表注册到全局注册表，供 cli.Run 分发。
func init() {
	Register("prices", pricesCommands())
}
