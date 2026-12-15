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

package keyword

// 本文件是 keyword 的白盒测试：只用来断言请求路径上的编译缓存复用，
// 避免 3970 条分类正则与 812 条 exceptions 每次 Evaluate 重编译。

import (
	"context"
	"encoding/json"
	"testing"

	"aigate/internal/guardrail"
)

// TestCategoryRulesetCached 断言分类与词表共用同一份已编译规则集缓存。
func TestCategoryRulesetCached(t *testing.T) {
	k := &kind{}
	cfg := json.RawMessage(`{"categories":[` +
		`{"category":"denied_insults","enabled":true,"action":"block"},` +
		`{"category":"harmful_child_safety","enabled":true,"action":"block"}]}`)
	in := &guardrail.EvalInput{Texts: []string{"the minor said bullshit you idiot"}, Event: guardrail.EventPreCall}
	for i := 0; i < 3; i++ {
		v, err := k.Evaluate(context.Background(), in, cfg)
		if err != nil {
			t.Fatalf("第 %d 次 Evaluate 失败: %v", i+1, err)
		}
		if v.Action != guardrail.ActionBlock {
			t.Fatalf("第 %d 次 Action = %q, want block", i+1, v.Action)
		}
	}
	cached := k.cache.Load()
	if cached == nil {
		t.Fatal("Evaluate 后缓存为空")
	}
	rs, err := k.rulesetFor(cfg)
	if err != nil {
		t.Fatalf("rulesetFor: %v", err)
	}
	if rs != cached.rs {
		t.Fatal("同一份配置重新编译了规则集（缓存未命中）")
	}
	if len(rs.categories) != 2 || len(rs.categoryActions) != 2 {
		t.Fatalf("已编译分类 = %d/%d, want 2/2", len(rs.categories), len(rs.categoryActions))
	}
	// 不同配置必须重新编译，不能串用上一份缓存。
	other := json.RawMessage(`{"categories":[{"category":"harmful_violence","enabled":true,"action":"log"}]}`)
	otherRS, err := k.rulesetFor(other)
	if err != nil {
		t.Fatalf("rulesetFor(另一份配置): %v", err)
	}
	if otherRS == rs || len(otherRS.categories) != 1 {
		t.Fatal("换配置后未重新编译分类")
	}
}
