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

package proxy

// 本文件用同包白盒测试钉住内置策略目录：注册表恰好是 6 个内置策略，
// 5 个运行态策略声明 RuntimeAware、decision 不声明，
// 以及 simple-shuffle 权重字段的对外类型契约（weights=json、default_weight=int）。

import "testing"

func TestAllBuiltInStrategiesRegistered(t *testing.T) {
	want := map[string]bool{
		"decision": true, "simple-shuffle": true, "least-busy": true,
		"latency-based": true, "usage-based": true, "cost-based": true,
	}
	got := ListStrategies()
	if len(got) != len(want) {
		t.Fatalf("strategies = %+v", got)
	}
	for _, d := range got {
		if !want[d.Name] {
			t.Fatalf("unexpected strategy %q", d.Name)
		}
		delete(want, d.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing strategies: %v", want)
	}
}

func TestBuiltInStrategyRuntimeAwareness(t *testing.T) {
	for _, tc := range []struct {
		name         string
		runtimeAware bool
	}{
		{"decision", false},
		{"simple-shuffle", true},
		{"least-busy", true},
		{"latency-based", true},
		{"usage-based", true},
		{"cost-based", true},
	} {
		s, err := StrategyByName(tc.name)
		if err != nil {
			t.Fatalf("%s is not registered: %v", tc.name, err)
		}
		if got := strategyUsesRuntime(s); got != tc.runtimeAware {
			t.Errorf("strategyUsesRuntime(%q) = %v, want %v", tc.name, got, tc.runtimeAware)
		}
	}
}

func TestSimpleShuffleDescriptorFieldTypes(t *testing.T) {
	s, err := StrategyByName("simple-shuffle")
	if err != nil {
		t.Fatalf("simple-shuffle is not registered: %v", err)
	}
	d := s.Describe()
	fields := make(map[string]StrategyConfigField, len(d.Fields))
	for _, f := range d.Fields {
		fields[f.Key] = f
	}
	if f, ok := fields["weights"]; !ok || f.Type != "json" {
		t.Errorf("weights field = %+v, want type json", f)
	}
	if f, ok := fields["default_weight"]; !ok || f.Type != "int" {
		t.Errorf("default_weight field = %+v, want type int", f)
	}
}
