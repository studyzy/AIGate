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

package model

import (
	"fmt"
	"strings"
)

// 路由作用域。与配额引擎的四个层级同构：越具体越优先。
const (
	RouterScopeGlobal = "global"
	RouterScopeGroup  = "group"
	RouterScopeUser   = "user"
	RouterScopeKey    = "key"
)

// ValidRouterScope 报告作用域是否合法。
func ValidRouterScope(s string) bool {
	switch s {
	case RouterScopeGlobal, RouterScopeGroup, RouterScopeUser, RouterScopeKey:
		return true
	}
	return false
}

// NormalizeRouterScope 规范化作用域：global 清空 ScopeID，其余要求 ScopeID > 0。
func NormalizeRouterScope(scope string, scopeID uint) (string, uint, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = RouterScopeGlobal
	}
	if !ValidRouterScope(scope) {
		return "", 0, fmt.Errorf("invalid router scope %q", scope)
	}
	if scope == RouterScopeGlobal {
		return scope, 0, nil
	}
	if scopeID == 0 {
		return "", 0, fmt.Errorf("router scope %q requires a scope id", scope)
	}
	return scope, scopeID, nil
}
