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

// 白盒单测：模型级绑定的维度是「下游 service_models.id」，与本次选中的上游候选无关
// （设计裁决 37）。必须白盒断言的理由：绑定解析走的是快照内部结构，黑盒只能看到
// 「护栏有没有跑」，无法区分「按下游名匹配」与「碰巧按上游 ID 匹配」。
//
// 夹具复用 engine_internal_test.go 的 seedGuardrail / bindGuardrail / newLoadedEngine /
// testMeta（同包，不重建）。

import (
	"context"
	"path/filepath"
	"testing"

	"aigate/internal/model"
)

// newBindingTestStore 建一个临时 SQLite 库并完成建表。
func newBindingTestStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "binding.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		_ = store.Close()
		t.Fatalf("automigrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// mustCreateBindingServiceModel 入库一个启用的下游模型。
func mustCreateBindingServiceModel(t *testing.T, store *model.Store, name string) *model.ServiceModel {
	t.Helper()
	svc := &model.ServiceModel{Name: name, Enabled: true}
	if err := store.CreateServiceModel(context.Background(), svc); err != nil {
		t.Fatalf("create service model %q: %v", name, err)
	}
	return svc
}

// mustCreateBindingUpstream 入库一个启用的上游模型。
func mustCreateBindingUpstream(t *testing.T, store *model.Store, modelID string) *model.ProviderModel {
	t.Helper()
	m := &model.ProviderModel{
		Provider: "test", ModelID: modelID, ModelName: modelID,
		URL: "https://upstream.test/v1", ModelType: model.ModelTypeOpenAI,
		QuotaDay: -1, Enabled: true, CustomHTTPHeaders: "{}", CompatOptions: "{}",
	}
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create upstream %q: %v", modelID, err)
	}
	return m
}

// resolveIDs 返回一次 resolve 的护栏 ID 列表（用于比较「规则集合是否相同」）。
func resolveIDs(refs []bindingRef) []uint {
	out := make([]uint, 0, len(refs))
	for _, ref := range refs {
		out = append(out, ref.entry.id)
	}
	return out
}

// TestGuardrailModelBindingUsesServiceModelID 钉住模型级绑定的匹配键是
// Meta.ServiceModelID（下游 service_models.id），而不是上游模型 ID。
func TestGuardrailModelBindingUsesServiceModelID(t *testing.T) {
	store := newBindingTestStore(t)

	svc := mustCreateBindingServiceModel(t, store, "downstream-dim")
	// 先占掉上游 ID 1，保证下面的上游 ID 与下游 ID 不同（反证需要两个空间错开）。
	mustCreateBindingUpstream(t, store, "padding-upstream")
	up := mustCreateBindingUpstream(t, store, "upstream-dim")
	kind := registerEngineKind(t, &engineTestKind{name: "binding_dimension_probe"}, "")
	gID := seedGuardrail(t, store, model.Guardrail{Name: "binding-dimension", Kind: kind.name, Enabled: true})

	// 绑定目标写下游 ID（绑定校验也会拒绝不存在的下游）。
	bindGuardrail(t, store, gID, model.GuardrailScopeModel, svc.ID)
	e := newLoadedEngine(t, store)

	m := testMeta()
	m.ServiceModelID = svc.ID
	m.Model = up.ModelID
	refs, err := e.current().resolve(m)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(refs) != 1 || refs[0].entry.id != gID {
		t.Fatalf("Meta.ServiceModelID 命中的护栏 = %+v, want 仅 %d", refs, gID)
	}
	if refs[0].layer != layerModel {
		t.Errorf("绑定层级 = %s, want %s", refs[0].layer, layerModel)
	}

	// 反证：把上游模型 ID 当成 ServiceModelID 传进来，不得命中该绑定。
	if up.ID == svc.ID {
		t.Fatalf("测试前提被破坏：上下游 ID 相同（%d），无法反证", up.ID)
	}
	wrong := m
	wrong.ServiceModelID = up.ID
	refs, err = e.current().resolve(wrong)
	if err != nil {
		t.Fatalf("resolve with upstream id: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("上游模型 ID 不应命中模型级绑定，实得 %+v", refs)
	}
}

// TestGuardrailBindingSurvivesCandidateDrift 钉住裁决 37 的理由：绑到下游名后，
// 候选上游漂移（首选上游被停用、路由换到备选）不改变生效护栏集合。
func TestGuardrailBindingSurvivesCandidateDrift(t *testing.T) {
	store := newBindingTestStore(t)
	ctx := context.Background()

	svc := mustCreateBindingServiceModel(t, store, "drift-downstream")
	upA := mustCreateBindingUpstream(t, store, "upstream-a")
	upB := mustCreateBindingUpstream(t, store, "upstream-b")
	kind := registerEngineKind(t, &engineTestKind{name: "binding_drift_probe"}, "")
	gID := seedGuardrail(t, store, model.Guardrail{Name: "drift-guard", Kind: kind.name, Enabled: true})
	bindGuardrail(t, store, gID, model.GuardrailScopeModel, svc.ID)

	key := &model.APIKey{
		Name: "drift-key", ProxyTokenHash: "hash-drift", ProxyTokenPrefix: "sk-drift", Enabled: true,
	}
	if err := store.CreateAPIKeyWithServiceModels(ctx, key, nil); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	for _, up := range []*model.ProviderModel{upA, upB} {
		if err := store.CreateServiceModelTarget(ctx, &model.ServiceModelTarget{
			ServiceModelID: svc.ID, ProviderModelID: up.ID,
			Scope: model.RouterScopeGlobal, ScopeID: 0, Priority: 0, Enabled: true,
		}); err != nil {
			t.Fatalf("create target for %q: %v", up.ModelID, err)
		}
	}

	e := newLoadedEngine(t, store)

	// 漂移前：候选集含 A 与 B，路由选中 A。
	before, err := store.MatchTargets(ctx, svc.ID, key)
	if err != nil {
		t.Fatalf("match targets before drift: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("漂移前候选数 = %d, want 2: %+v", len(before), before)
	}

	// 漂移：停用 A（上游被停用是候选集变化的真实来源），路由只剩 B。
	if _, err := store.UpdateProviderModel(ctx, upA.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable upstream a: %v", err)
	}
	after, err := store.MatchTargets(ctx, svc.ID, key)
	if err != nil {
		t.Fatalf("match targets after drift: %v", err)
	}
	if len(after) != 1 || after[0].ProviderModelID != upB.ID {
		t.Fatalf("漂移后候选 = %+v, want 仅上游 B", after)
	}

	// 数据面按 Resolved.ServiceModelID 填 Meta（上游维度字段随候选变化）。
	resolvedFor := func(c model.Candidate) Meta {
		m := testMeta()
		m.ServiceModelID = svc.ID
		m.Model = c.ModelID
		return m
	}
	beforeRefs, err := e.current().resolve(resolvedFor(before[0]))
	if err != nil {
		t.Fatalf("resolve before drift: %v", err)
	}
	afterRefs, err := e.current().resolve(resolvedFor(after[0]))
	if err != nil {
		t.Fatalf("resolve after drift: %v", err)
	}
	beforeIDs, afterIDs := resolveIDs(beforeRefs), resolveIDs(afterRefs)
	if len(beforeIDs) != 1 || len(afterIDs) != 1 {
		t.Fatalf("生效护栏 = %v / %v, want 各 1 条", beforeIDs, afterIDs)
	}
	if beforeIDs[0] != afterIDs[0] {
		t.Fatalf("候选上游漂移后生效护栏从 %d 变成 %d，绑到下游维度后应保持不变",
			beforeIDs[0], afterIDs[0])
	}
	if beforeRefs[0].layer != layerModel || afterRefs[0].layer != layerModel {
		t.Errorf("绑定层级 = %s/%s, want 均为 %s", beforeRefs[0].layer, afterRefs[0].layer, layerModel)
	}
}
