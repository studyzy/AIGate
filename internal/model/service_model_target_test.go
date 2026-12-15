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

package model_test

import (
	"errors"
	"testing"

	"aigate/internal/model"
)

// matchTargetsFixture 是分档取候选测试的共享夹具：一个下游模型与一个带用户/分组的密钥。
type matchTargetsFixture struct {
	store *model.Store
	svc   *model.ServiceModel
	key   *model.APIKey
}

func newMatchTargetsFixture(t *testing.T) matchTargetsFixture {
	t.Helper()
	store := newTestStore(t)
	svc := &model.ServiceModel{Name: "routed", Enabled: true}
	if err := store.CreateServiceModel(testCtx(), svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	key, _ := newAPIKey(t, 11)
	key.GroupID = 22
	if err := store.CreateAPIKey(testCtx(), key, nil); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	return matchTargetsFixture{store: store, svc: svc, key: key}
}

// mustCreateRouteServiceModel 在同一 store 内再造一个下游模型，用于隔离第二个场景。
func mustCreateRouteServiceModel(t *testing.T, store *model.Store, name string) *model.ServiceModel {
	t.Helper()
	svc := &model.ServiceModel{Name: name, Enabled: true}
	if err := store.CreateServiceModel(testCtx(), svc); err != nil {
		t.Fatalf("create service model %q: %v", name, err)
	}
	return svc
}

// mustCreateRouteUpstream 入库一个上游模型；mutate 用于覆盖计价、能力声明等字段。
func mustCreateRouteUpstream(
	t *testing.T,
	store *model.Store,
	modelID string,
	mutate func(*model.AIModel),
) *model.AIModel {
	t.Helper()
	m := newTestAIModel(modelID)
	if mutate != nil {
		mutate(m)
	}
	if err := store.CreateAIModel(testCtx(), m); err != nil {
		t.Fatalf("create upstream %q: %v", modelID, err)
	}
	return m
}

// mustDisableRouteUpstream 停用上游模型（AIModel.Enabled 带 default 标签，创建时写不进 false）。
func mustDisableRouteUpstream(t *testing.T, store *model.Store, id uint) {
	t.Helper()
	if _, err := store.UpdateAIModel(testCtx(), id, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable upstream %d: %v", id, err)
	}
}

// mustCreateRouteTarget 入库一条关联边。
func mustCreateRouteTarget(
	t *testing.T,
	store *model.Store,
	svcID, upstreamID uint,
	scope string,
	scopeID uint,
	priority int,
	enabled bool,
) *model.ServiceModelTarget {
	t.Helper()
	target := &model.ServiceModelTarget{
		ServiceModelID: svcID, ProviderModelID: upstreamID,
		Scope: scope, ScopeID: scopeID, Priority: priority, Enabled: enabled,
	}
	if err := store.CreateServiceModelTarget(testCtx(), target); err != nil {
		t.Fatalf("create target: %v", err)
	}
	return target
}

// candidateIDs 提取候选的上游 ID 顺序，便于断言定序。
func candidateIDs(got []model.Candidate) []uint {
	out := make([]uint, 0, len(got))
	for _, c := range got {
		out = append(out, c.ProviderModelID)
	}
	return out
}

// TestMatchTargetsMostSpecificScopeWins key 档命中后只返回该档的边，不掺入 global 档。
func TestMatchTargetsMostSpecificScopeWins(t *testing.T) {
	f := newMatchTargetsFixture(t)
	keyUp := mustCreateRouteUpstream(t, f.store, "key-up", nil)
	globalUp := mustCreateRouteUpstream(t, f.store, "global-up", nil)
	mustCreateRouteTarget(t, f.store, f.svc.ID, globalUp.ID, model.RouterScopeGlobal, 0, 1, true)
	mustCreateRouteTarget(t, f.store, f.svc.ID, keyUp.ID, model.RouterScopeKey, f.key.ID, 9, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if err != nil {
		t.Fatalf("MatchTargets: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d candidates %v, want only the key-scope one", len(got), candidateIDs(got))
	}
	if got[0].ProviderModelID != keyUp.ID || got[0].AIModelID != keyUp.ID {
		t.Errorf("candidate = %+v, want upstream %d", got[0], keyUp.ID)
	}
	if got[0].Scope != model.RouterScopeKey || got[0].Priority != 9 {
		t.Errorf("scope = %q, priority = %d, want key/9", got[0].Scope, got[0].Priority)
	}
}

// TestMatchTargetsDoesNotFallBackToWiderScope 最具体档内上游停用时返回 ErrNoUsableTarget，不降档。
func TestMatchTargetsDoesNotFallBackToWiderScope(t *testing.T) {
	f := newMatchTargetsFixture(t)
	keyUp := mustCreateRouteUpstream(t, f.store, "disabled-up", nil)
	globalUp := mustCreateRouteUpstream(t, f.store, "healthy-global-up", nil)
	mustDisableRouteUpstream(t, f.store, keyUp.ID)
	mustCreateRouteTarget(t, f.store, f.svc.ID, keyUp.ID, model.RouterScopeKey, f.key.ID, 1, true)
	mustCreateRouteTarget(t, f.store, f.svc.ID, globalUp.ID, model.RouterScopeGlobal, 0, 1, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if !errors.Is(err, model.ErrNoUsableTarget) {
		t.Fatalf("err = %v, want ErrNoUsableTarget", err)
	}
	if len(got) != 0 {
		t.Errorf("got candidates %v, want none (no global fallback)", candidateIDs(got))
	}
}

// TestMatchTargetsFiltersDisabledTarget 停用的边不进候选，但仍参与定档。
func TestMatchTargetsFiltersDisabledTarget(t *testing.T) {
	f := newMatchTargetsFixture(t)
	disabledUp := mustCreateRouteUpstream(t, f.store, "disabled-target-up", nil)
	keyUp := mustCreateRouteUpstream(t, f.store, "key-up", nil)
	globalUp := mustCreateRouteUpstream(t, f.store, "global-up", nil)
	// 同档内一条停用边、一条启用边；global 档另有启用边。
	mustCreateRouteTarget(t, f.store, f.svc.ID, disabledUp.ID, model.RouterScopeKey, f.key.ID, 1, false)
	mustCreateRouteTarget(t, f.store, f.svc.ID, keyUp.ID, model.RouterScopeKey, f.key.ID, 2, true)
	mustCreateRouteTarget(t, f.store, f.svc.ID, globalUp.ID, model.RouterScopeGlobal, 0, 1, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if err != nil {
		t.Fatalf("MatchTargets: %v", err)
	}
	if len(got) != 1 || got[0].ProviderModelID != keyUp.ID {
		t.Fatalf("got candidates %v, want only the enabled key-scope upstream %d", candidateIDs(got), keyUp.ID)
	}

	// 只有停用边的 key 档仍然定档：不降档到 global 档。
	other := mustCreateRouteServiceModel(t, f.store, "disabled-only")
	mustCreateRouteTarget(t, f.store, other.ID, disabledUp.ID, model.RouterScopeKey, f.key.ID, 1, false)
	mustCreateRouteTarget(t, f.store, other.ID, globalUp.ID, model.RouterScopeGlobal, 0, 1, true)
	got, err = f.store.MatchTargets(testCtx(), other.ID, f.key)
	if !errors.Is(err, model.ErrNoUsableTarget) {
		t.Fatalf("disabled-only key scope: err = %v, want ErrNoUsableTarget", err)
	}
	if len(got) != 0 {
		t.Errorf("disabled-only key scope got candidates %v, want none", candidateIDs(got))
	}
}

// TestMatchTargetsStableOrder 按 (priority, provider_model_id) 稳定定序。
func TestMatchTargetsStableOrder(t *testing.T) {
	f := newMatchTargetsFixture(t)
	first := mustCreateRouteUpstream(t, f.store, "up-1", nil)
	second := mustCreateRouteUpstream(t, f.store, "up-2", nil)
	third := mustCreateRouteUpstream(t, f.store, "up-3", nil)
	// 插入顺序与期望顺序相反；两条边同 priority，按上游 ID 升序打破并列。
	mustCreateRouteTarget(t, f.store, f.svc.ID, second.ID, model.RouterScopeGlobal, 0, 5, true)
	mustCreateRouteTarget(t, f.store, f.svc.ID, third.ID, model.RouterScopeGlobal, 0, 1, true)
	mustCreateRouteTarget(t, f.store, f.svc.ID, first.ID, model.RouterScopeGlobal, 0, 5, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if err != nil {
		t.Fatalf("MatchTargets: %v", err)
	}
	want := []uint{third.ID, first.ID, second.ID}
	ids := candidateIDs(got)
	if len(ids) != len(want) {
		t.Fatalf("order = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("order = %v, want %v", ids, want)
		}
	}
}

// TestMatchTargetsJoinsUpstreamFields 候选必须带上游字段与边上的作用域/顺序元数据。
func TestMatchTargetsJoinsUpstreamFields(t *testing.T) {
	f := newMatchTargetsFixture(t)
	up := mustCreateRouteUpstream(t, f.store, "gpt-4o", func(m *model.AIModel) {
		m.ModelName = "GPT-4o"
		m.Provider = "openai"
		m.ModelType = model.ModelTypeAnthropic
		m.Currency = "USD"
		m.ContextWindow = 128000
	})
	mustCreateRouteTarget(t, f.store, f.svc.ID, up.ID, model.RouterScopeUser, f.key.UserID, 3, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if err != nil {
		t.Fatalf("MatchTargets: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d candidates, want 1", len(got))
	}
	c := got[0]
	switch {
	case c.ProviderModelID != up.ID || c.AIModelID != up.ID:
		t.Errorf("provider_model_id = %d, ai_model_id = %d, want %d", c.ProviderModelID, c.AIModelID, up.ID)
	case c.ModelID != "gpt-4o" || c.ModelName != "GPT-4o" || c.Provider != "openai":
		t.Errorf("upstream names = %q/%q/%q", c.ModelID, c.ModelName, c.Provider)
	case c.ModelType != model.ModelTypeAnthropic || c.Currency != "USD":
		t.Errorf("model_type = %q, currency = %q", c.ModelType, c.Currency)
	case c.ContextWindow != 128000:
		t.Errorf("context_window = %d, want 128000", c.ContextWindow)
	case c.Priority != 3 || c.Scope != model.RouterScopeUser:
		t.Errorf("priority = %d, scope = %q, want 3/user", c.Priority, c.Scope)
	}
}

// TestMatchTargetsNoScopeHit 没有任何档命中时同样返回 ErrNoUsableTarget。
func TestMatchTargetsNoScopeHit(t *testing.T) {
	f := newMatchTargetsFixture(t)
	up := mustCreateRouteUpstream(t, f.store, "other-key-up", nil)
	mustCreateRouteTarget(t, f.store, f.svc.ID, up.ID, model.RouterScopeKey, f.key.ID+1000, 1, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if !errors.Is(err, model.ErrNoUsableTarget) {
		t.Fatalf("err = %v, want ErrNoUsableTarget", err)
	}
	if len(got) != 0 {
		t.Errorf("got candidates %v, want none", candidateIDs(got))
	}
}

// TestTargetsMatchScope 固定边作用域的命中口径，尤其是 group 档下未分组密钥不匹配。
func TestTargetsMatchScope(t *testing.T) {
	key := &model.APIKey{ID: 7, UserID: 8, GroupID: 9}
	cases := []struct {
		name   string
		target model.ServiceModelTarget
		key    *model.APIKey
		want   bool
	}{
		{"key hit", model.ServiceModelTarget{Scope: model.RouterScopeKey, ScopeID: 7}, key, true},
		{"key miss", model.ServiceModelTarget{Scope: model.RouterScopeKey, ScopeID: 70}, key, false},
		{"user hit", model.ServiceModelTarget{Scope: model.RouterScopeUser, ScopeID: 8}, key, true},
		{"user miss", model.ServiceModelTarget{Scope: model.RouterScopeUser, ScopeID: 80}, key, false},
		{"group hit", model.ServiceModelTarget{Scope: model.RouterScopeGroup, ScopeID: 9}, key, true},
		{"group miss", model.ServiceModelTarget{Scope: model.RouterScopeGroup, ScopeID: 90}, key, false},
		{"group ungrouped key", model.ServiceModelTarget{Scope: model.RouterScopeGroup, ScopeID: 0},
			&model.APIKey{ID: 7, UserID: 8}, false},
		{"global ignores scope id", model.ServiceModelTarget{Scope: model.RouterScopeGlobal, ScopeID: 99}, key, true},
		{"unknown scope", model.ServiceModelTarget{Scope: "elsewhere", ScopeID: 7}, key, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := model.TargetsMatchScope(tc.target, tc.key); got != tc.want {
				t.Errorf("TargetsMatchScope(%+v, %+v) = %v, want %v", tc.target, tc.key, got, tc.want)
			}
		})
	}
}
