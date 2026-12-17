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

package guardrail

// 本文件是护栏类型的注册表：实现（keyword / llm_judge / decision_model / http）
// 在各自的 init() 中调用 Register，引擎快照加载时按 guardrails.kind 取实例。
// 模式与 internal/requestlog 的插件注册表一致：全局 map + RWMutex，未知类型显式报错。

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"aigate/internal/model"
	"aigate/internal/tokenvault"
)

// Deps 是构造护栏实现时注入的进程级依赖。
type Deps struct {
	Store *model.Store
	// TokenVault 是可逆令牌化的映射存储；nil 表示禁用（tokenize 规则降级为不可逆
	// mask）。未配主密钥时 main 不注入它。
	TokenVault tokenvault.Store
}

// Factory 创建某个护栏实现的一个实例。
type Factory func(deps *Deps) Kind

var (
	factoriesMu sync.RWMutex
	factories   = map[string]Factory{}
)

// Register 注册一个护栏实现，由各实现的 init 调用。
// 空名或重名直接 panic：这是编程错误，启动期暴露优于运行时静默覆盖。
func Register(kind string, f Factory) {
	factoriesMu.Lock()
	defer factoriesMu.Unlock()
	if kind == "" {
		panic("guardrail: kind registered without a name")
	}
	if f == nil {
		panic("guardrail: nil factory for kind " + kind)
	}
	if _, dup := factories[kind]; dup {
		panic("guardrail: duplicate kind registration: " + kind)
	}
	factories[kind] = f
}

// Registered 返回全部已注册的类型名，按字典序排序，供错误信息与 /admin/guardrails/kinds 使用。
func Registered() []string {
	factoriesMu.RLock()
	defer factoriesMu.RUnlock()
	names := make([]string, 0, len(factories))
	for name := range factories {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Open 按名字创建一个护栏实现实例；未知类型返回含可用列表的错误，拒绝静默兜底。
func Open(kind string, deps *Deps) (Kind, error) {
	factoriesMu.RLock()
	f, ok := factories[kind]
	factoriesMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown guardrail kind %q (available: %s)", kind, strings.Join(Registered(), ", "))
	}
	return f(deps), nil
}
