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

// Package mcp 实现 MCP 网关：进程内服务器注册表、上游连接、工具目录与下游服务端。
//
// 边界：只依赖 internal/model 等基础包，不 import internal/proxy 或 internal/admin，避免循环依赖。
package mcp

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"aigate/internal/httpx"
	"aigate/internal/model"
)

// streamableSessionTimeout 是下游 Streamable HTTP 会话的空闲关闭时长：
// SDK 的 SessionTimeout 零值表示永不关闭，会话与绑定表条目会一直留在内存里。
const streamableSessionTimeout = 30 * time.Minute

// Scope 是单次 MCP 请求可访问的服务器集合与会话绑定所需身份。
type Scope struct {
	Servers   []*Server
	KeyID     uint
	UserID    uint
	GroupID   uint
	RequestID string
}

// Gateway 持有数据层、服务器注册表、审计写入器与下游会话绑定表。
type Gateway struct {
	store    *model.Store
	registry *Registry
	server   *mcp.Server // 一份进程级 SDK server，两种传输的 getServer 共用
	writer   *CallWriter // 非阻塞工具调用审计
	sessions sync.Map    // sessionID -> sessionBinding；建连时绑定，逐请求复核身份
}

// NewGateway 创建网关骨架；注册表为空，需显式调用 ReloadRegistry 加载。
func NewGateway(store *model.Store) *Gateway {
	g := &Gateway{store: store, registry: NewRegistry(), writer: NewCallWriter(store, defaultCallBuffer)}
	g.server = g.newMCPServer()
	return g
}

// Start 启动审计写入器与保留期清理循环（retentionDays <= 0 表示永久保留）。
// 写入器的 Start/清理循环各用 sync.Once，重复调用为空操作。
func (g *Gateway) Start(retentionDays int) {
	g.writer.Start()
	g.writer.StartPruneLoop(context.Background(), retentionDays)
}

// Dropped 返回累计丢弃的审计行数，供装配点的停机 slog.Info 打印。
func (g *Gateway) Dropped() int {
	return g.writer.Dropped()
}

// ReloadRegistry 同步重载注册表；管理面写操作后调用，失败回传给调用方。
func (g *Gateway) ReloadRegistry(ctx context.Context) error {
	if err := g.registry.Reload(ctx, g.store); err != nil {
		return fmt.Errorf("reload mcp registry: %w", err)
	}
	return nil
}

// Register 在 mux 上注册 §8.8 的下游路由；调用方始终调用本方法。
// /mcp/enabled 与 /mcp/sse 是字面量模式，比 /mcp/{name} 优先。
func (g *Gateway) Register(mux *http.ServeMux) {
	getServer := func(*http.Request) *mcp.Server { return g.server }
	streamable := g.wrapStreamable(mcp.NewStreamableHTTPHandler(getServer, streamableHTTPOptions()))
	sse := g.wrapSSE(mcp.NewSSEHandler(getServer,
		&mcp.SSEOptions{MaxRequestBodyBytes: maxMCPBodyBytes}))

	mux.Handle("POST /mcp", streamable)
	mux.Handle("GET /mcp", streamable)
	mux.Handle("DELETE /mcp", streamable)
	mux.Handle("POST /mcp/{name}", streamable)
	mux.Handle("GET /mcp/{name}", streamable)
	mux.Handle("DELETE /mcp/{name}", streamable)
	mux.Handle("GET /mcp/sse", sse)
	mux.Handle("POST /mcp/sse", sse)
	mux.HandleFunc("GET /mcp/enabled", func(w http.ResponseWriter, _ *http.Request) {
		// 只回布尔开关，绝不返回目录或授权信息。
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"enabled": true})
	})
}

// streamableHTTPOptions 装配下游 SDK 选项：请求体上限与空闲会话关闭时长。
func streamableHTTPOptions() *mcp.StreamableHTTPOptions {
	return &mcp.StreamableHTTPOptions{
		MaxRequestBodyBytes: maxMCPBodyBytes,
		SessionTimeout:      streamableSessionTimeout,
	}
}
