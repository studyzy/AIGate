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

// Package event 的白盒单测：护栏事件常量与 Emit 的非阻塞语义（§可观测性与事件）。
package event

import (
	"context"
	"testing"
	"time"
)

// TestGuardrailEventConstants 逐字钉住三个事件类型（设计 §可观测性与事件）。
func TestGuardrailEventConstants(t *testing.T) {
	want := map[string]string{
		"TypeGuardrailBlocked": "guardrail.blocked",
		"TypeGuardrailFlagged": "guardrail.flagged",
		"TypeGuardrailError":   "guardrail.error",
	}
	got := map[string]string{
		"TypeGuardrailBlocked": TypeGuardrailBlocked,
		"TypeGuardrailFlagged": TypeGuardrailFlagged,
		"TypeGuardrailError":   TypeGuardrailError,
	}
	for name, value := range want {
		if got[name] != value {
			t.Fatalf("%s = %q, want %q", name, got[name], value)
		}
	}
	// 三个类型互不相等，且不与既有事件类型冲突。
	seen := map[string]bool{}
	for _, typ := range []string{
		TypeGuardrailBlocked, TypeGuardrailFlagged, TypeGuardrailError,
		TypeRequestCompleted, TypeQuotaExceeded, TypeKeyDisabled, TypeKeyExpired,
	} {
		if seen[typ] {
			t.Fatalf("事件类型重复: %q", typ)
		}
		seen[typ] = true
	}
}

// TestEmitGuardrailEventNonBlocking：未 Start 的投递器队列会被灌满，
// 但 Emit 必须立即返回、队列满即丢，绝不阻塞调用方（数据面语义）。
func TestEmitGuardrailEventNonBlocking(t *testing.T) {
	d := NewDispatcher(nil, 1)
	SetDefault(d)
	t.Cleanup(func() {
		SetDefault(nil)
		d.Stop(context.Background())
	})

	types := []string{TypeGuardrailBlocked, TypeGuardrailFlagged, TypeGuardrailError}
	start := time.Now()
	for i := 0; i < 100; i++ {
		Emit(types[i%len(types)], map[string]any{"request_id": "abc", "guardrail": "g1"})
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Emit 阻塞了数据面: %s", elapsed)
	}
	if d.Dropped() == 0 {
		t.Fatal("队列满时应丢弃并计数")
	}

	// 已入队的第一个事件：信封字段由 Emit 补齐，Data 原样透传。
	var first Event
	select {
	case first = <-d.ch:
	default:
		t.Fatal("队列里应有第一个事件")
	}
	if first.Type != TypeGuardrailBlocked || first.ID == "" || first.CreatedAt.IsZero() {
		t.Fatalf("信封不完整: %+v", first)
	}
	if first.Data["request_id"] != "abc" || first.Data["guardrail"] != "g1" {
		t.Fatalf("事件 data 丢失: %+v", first.Data)
	}
}

// TestEmitGuardrailEventWithoutDispatcher：未装配投递器时护栏事件静默丢弃。
func TestEmitGuardrailEventWithoutDispatcher(t *testing.T) {
	SetDefault(nil)
	t.Cleanup(func() { SetDefault(nil) })
	Emit(TypeGuardrailError, map[string]any{"error_type": "guardrail_unavailable"})
}
