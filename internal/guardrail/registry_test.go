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

// Package guardrail_test 以黑盒方式测试护栏契约层与注册表：
// 只依赖导出接口，不触碰快照/队列等内部结构（那些用同包 _internal_test.go）。
package guardrail_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"aigate/internal/guardrail"
)

// registryKind 是注册表测试用的最小 Kind 实现。
type registryKind struct {
	name string
	deps *guardrail.Deps
}

func (k *registryKind) Name() string                   { return k.name }
func (k *registryKind) Validate(json.RawMessage) error { return nil }
func (k *registryKind) SupportsMask() bool             { return false }
func (k *registryKind) Evaluate(context.Context, *guardrail.EvalInput, json.RawMessage) (*guardrail.Verdict, error) {
	return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
}

var _ guardrail.Kind = (*registryKind)(nil)

// registerTestKind 注册一个测试专用类型名（名字唯一，避免与其他用例重名 panic）。
// 注册表是进程级全局状态，测试之间不清理——清理会让并发用例互相干扰。
func registerTestKind(t *testing.T, name string) {
	t.Helper()
	guardrail.Register(name, func(deps *guardrail.Deps) guardrail.Kind {
		return &registryKind{name: name, deps: deps}
	})
}

func TestOpenUnknownRejected(t *testing.T) {
	_, err := guardrail.Open("nonexistent", nil)
	if err == nil {
		t.Fatal("未知类型应拒绝")
	}
	if !strings.Contains(err.Error(), `unknown guardrail kind "nonexistent"`) {
		t.Errorf("错误应含未知类型名，实得 %v", err)
	}
}

func TestRegisteredSorted(t *testing.T) {
	// 故意以非字典序注册，保证排序断言有实际内容可验。
	for _, name := range []string{"zz_registry_probe", "aa_registry_probe", "mm_registry_probe"} {
		registerTestKind(t, name)
	}

	names := guardrail.Registered()
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Errorf("Registered() 未排序: %v", names)
		}
	}
	if len(names) < 3 {
		t.Fatalf("Registered() 应含刚注册的类型，实得 %v", names)
	}
}

// TestOpenErrorListsAvailable 钉住错误文案的第二半：未知类型要让运维看到可选清单。
func TestOpenErrorListsAvailable(t *testing.T) {
	registerTestKind(t, "listed_registry_probe")

	_, err := guardrail.Open("nonexistent", nil)
	if err == nil {
		t.Fatal("未知类型应拒绝")
	}
	if !strings.Contains(err.Error(), "available: ") || !strings.Contains(err.Error(), "listed_registry_probe") {
		t.Errorf("错误应列出可用类型，实得 %v", err)
	}
}

// TestOpenInjectDeps 钉住工厂签名：deps 原样传给实现（裁判/决策护栏靠它拿 Store）。
func TestOpenInjectDeps(t *testing.T) {
	registerTestKind(t, "deps_registry_probe")
	deps := &guardrail.Deps{}

	k, err := guardrail.Open("deps_registry_probe", deps)
	if err != nil {
		t.Fatalf("Open() unexpected error: %v", err)
	}
	got, ok := k.(*registryKind)
	if !ok {
		t.Fatalf("Open() 返回类型 = %T, want *registryKind", k)
	}
	if got.deps != deps {
		t.Errorf("Open() 未把 deps 传给工厂")
	}
	if got.Name() != "deps_registry_probe" {
		t.Errorf("Name() = %q, want %q", got.Name(), "deps_registry_probe")
	}
}

// TestOpenNilDepsAllowed 钉住 nil deps 可用（brief 的 TestOpenUnknownRejected 就以 nil 调用；
// 只有真正需要 Store 的实现才在内部判空）。
func TestOpenNilDepsAllowed(t *testing.T) {
	registerTestKind(t, "nil_deps_registry_probe")

	k, err := guardrail.Open("nil_deps_registry_probe", nil)
	if err != nil {
		t.Fatalf("Open(nil deps) unexpected error: %v", err)
	}
	if k == nil {
		t.Fatal("Open() 返回 nil Kind")
	}
}

func TestRegisterDuplicatePanics(t *testing.T) {
	registerTestKind(t, "dup_registry_probe")

	defer func() {
		if recover() == nil {
			t.Fatal("重复注册应 panic")
		}
	}()
	registerTestKind(t, "dup_registry_probe")
}

func TestRegisterEmptyNamePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("空类型名应 panic")
		}
	}()
	guardrail.Register("", func(*guardrail.Deps) guardrail.Kind { return &registryKind{} })
}

func TestRegisterNilFactoryPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("nil 工厂应 panic")
		}
	}()
	guardrail.Register("nil_factory_registry_probe", nil)
}

// TestRegisteredReturnsCopy 钉住 Registered() 返回独立切片：
// 调用方（管理面 /kinds）排序或截断不能污染注册表。
func TestRegisteredReturnsCopy(t *testing.T) {
	registerTestKind(t, "copy_registry_probe")

	first := guardrail.Registered()
	if len(first) == 0 {
		t.Fatal("Registered() 为空")
	}
	first[0] = "mutated"
	second := guardrail.Registered()
	if second[0] == "mutated" {
		t.Error("Registered() 返回了共享底层数组，调用方可污染注册表")
	}
}

// TestRegisterConcurrentWithOpen 在 -race 下覆盖 map 与 RWMutex 的并发读写
// （生产里各实现 init 注册与引擎加载/管理面查询是并发的）。
func TestRegisterConcurrentWithOpen(t *testing.T) {
	registerTestKind(t, "concurrent_registry_probe")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = guardrail.Open("concurrent_registry_probe", nil)
				_ = guardrail.Registered()
			}
		}()
	}
	wg.Wait()

	if got := guardrail.Registered(); !reflect.DeepEqual(got, guardrail.Registered()) {
		t.Errorf("Registered() 两次调用结果不一致: %v", got)
	}
}
