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

package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"

	"aigate/internal/guardrail"
	"aigate/internal/model"
)

// TestGuardrailKindsWired 钉死生产装配：四类内置护栏必须经 main 的空导入注册，
// 否则 /admin/guardrails/kinds 缺项、快照加载时 Open 返回 unknown kind。
func TestGuardrailKindsWired(t *testing.T) {
	for _, name := range []string{"keyword", "llm_judge", "decision_model", "http"} {
		k, err := guardrail.Open(name, &guardrail.Deps{})
		if err != nil {
			t.Errorf("Open(%q) = %v, want registered kind", name, err)
			continue
		}
		if k.Name() != name {
			t.Errorf("Open(%q).Name() = %q", name, k.Name())
		}
	}
}

// mainLoggingProbe 记录 logging_only 异步扫描实际跑过的次数。
type mainLoggingProbe struct{ calls atomic.Int64 }

func (*mainLoggingProbe) Name() string                   { return "main-test-logging-probe" }
func (*mainLoggingProbe) Validate(json.RawMessage) error { return nil }
func (*mainLoggingProbe) SupportsMask() bool             { return false }
func (p *mainLoggingProbe) Evaluate(context.Context, *guardrail.EvalInput, json.RawMessage) (*guardrail.Verdict, error) {
	p.calls.Add(1)
	return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
}

// TestStopGuardrailDrainsLoggingDispatcher 证明停机序列会先排空 logging_only 队列，
// 尾部审计不会因为只调用 eng.Stop 而静默丢失。
func TestStopGuardrailDrainsLoggingDispatcher(t *testing.T) {
	ctx := context.Background()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "shutdown.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	probe := &mainLoggingProbe{}
	guardrail.Register(probe.Name(), func(*guardrail.Deps) guardrail.Kind { return probe })
	g := &model.Guardrail{
		Name: "shutdown-probe", Kind: probe.Name(), Enabled: true,
		EventHooks: `["logging_only"]`, Action: "block", FailureMode: "fail_closed",
		StreamMode: "observe", TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, g); err != nil {
		t.Fatalf("create guardrail: %v", err)
	}
	if err := store.ReplaceGuardrailBindings(ctx, g.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
	}); err != nil {
		t.Fatalf("bind guardrail: %v", err)
	}
	eng := guardrail.NewEngine(store)
	if err := eng.Reload(ctx); err != nil {
		t.Fatalf("reload engine: %v", err)
	}

	d := eng.LoggingDispatcher()
	const jobs = 3
	for i := 0; i < jobs; i++ {
		d.SubmitRequest(guardrail.RequestSnapshot{Texts: []string{"tail-audit"}},
			guardrail.Meta{RequestID: "req-shutdown", Route: "chat.completions"})
	}
	stopGuardrail(ctx, eng)

	if got := probe.calls.Load(); got != jobs {
		t.Errorf("logging_only scans = %d, want %d (dispatcher must be drained)", got, jobs)
	}
	if got := d.Dropped(); got != 0 {
		t.Errorf("dropped = %d, want 0 (no tail audit may be lost)", got)
	}
	// Stop 关过队列：之后的投递只增丢弃计数，不 panic、不阻塞。
	d.SubmitResponse(guardrail.ResponseSnapshot{Texts: []string{"late"}}, guardrail.Meta{})
	if got := d.Dropped(); got != 1 {
		t.Errorf("dropped after Stop = %d, want 1 (queue must be closed)", got)
	}
}
