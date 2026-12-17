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
	svc   *model.AIModel
	key   *model.APIKey
}

func newMatchTargetsFixture(t *testing.T) matchTargetsFixture {
	t.Helper()
	store := newTestStore(t)
	svc := &model.AIModel{Name: "routed", Enabled: true}
	if err := store.CreateServiceModel(testCtx(), svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	key, _ := newAPIKey(t, 11)
	key.GroupID = 22
	if err := store.CreateAPIKeyWithServiceModels(testCtx(), key, nil); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	return matchTargetsFixture{store: store, svc: svc, key: key}
}

// mustCreateRouteServiceModel 在同一 store 内再造一个下游模型，用于隔离第二个场景。
func mustCreateRouteServiceModel(t *testing.T, store *model.Store, name string) *model.AIModel {
	t.Helper()
	svc := &model.AIModel{Name: name, Enabled: true}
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
	m := newTestProviderModel(modelID)
	if mutate != nil {
		mutate(m)
	}
	if err := store.CreateProviderModel(testCtx(), m); err != nil {
		t.Fatalf("create upstream %q: %v", modelID, err)
	}
	return m
}

// mustDisableRouteUpstream 停用上游模型（ProviderModel.Enabled 带 default 标签，创建时写不进 false）。
func mustDisableRouteUpstream(t *testing.T, store *model.Store, id uint) {
	t.Helper()
	if _, err := store.UpdateProviderModel(testCtx(), id, map[string]any{"enabled": false}); err != nil {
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
) *model.AIModelTarget {
	t.Helper()
	target := &model.AIModelTarget{
		RouterID: svcID, UpstreamID: upstreamID,
		Scope: scope, ScopeID: scopeID, Priority: priority, Enabled: enabled,
	}
	if err := store.CreateAIModelTarget(testCtx(), target); err != nil {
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
	if got[0].ProviderModelID != keyUp.ID {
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
		m.ProtocolType = model.ModelTypeAnthropic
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
	case c.ProviderModelID != up.ID:
		t.Errorf("provider_model_id = %d, want %d", c.ProviderModelID, up.ID)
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

// TestAIModelTargetRequiresDownRouter 校验 router_id 必须指向一条 down 行：
// 用 up 行当 router 创建关联边必须在创建前被拒绝（invalid input），不落库。
func TestAIModelTargetRequiresDownRouter(t *testing.T) {
	f := newMatchTargetsFixture(t)
	up := mustCreateRouteUpstream(t, f.store, "up-as-router", nil)
	upstream := mustCreateRouteUpstream(t, f.store, "up-as-upstream", nil)

	target := &model.AIModelTarget{
		RouterID: up.ID, UpstreamID: upstream.ID,
		Scope: model.RouterScopeGlobal, Enabled: true,
	}
	err := f.store.CreateAIModelTarget(testCtx(), target)
	if err == nil {
		t.Fatalf("CreateAIModelTarget with up router succeeded, want error")
	}
	if !model.IsValidationError(err) {
		t.Fatalf("err = %v, want validation error", err)
	}
	if target.ID != 0 {
		t.Errorf("target ID = %d, want 0 (must not be persisted)", target.ID)
	}
	if got, lerr := f.store.ListAIModelTargets(testCtx(), up.ID); lerr != nil {
		t.Fatalf("ListAIModelTargets: %v", lerr)
	} else if len(got) != 0 {
		t.Errorf("targets for up router = %d, want 0", len(got))
	}

	// down 行当 router 正常通过，边指向 up 行。
	edge := &model.AIModelTarget{
		RouterID: f.svc.ID, UpstreamID: upstream.ID,
		Scope: model.RouterScopeGlobal, Enabled: true,
	}
	if err := f.store.CreateAIModelTarget(testCtx(), edge); err != nil {
		t.Fatalf("CreateAIModelTarget with down router: %v", err)
	}
	if edge.ID == 0 {
		t.Errorf("target ID = 0, want persisted")
	}
}

// TestAIModelTargetRejectsUnknownRouterAndUpstream 校验 router 与 upstream 都必须指向
// 存在的 ai_model 行：不存在或种类不对都在同一事务内被拒绝为参数错误，不落库。
func TestAIModelTargetRejectsUnknownRouterAndUpstream(t *testing.T) {
	f := newMatchTargetsFixture(t)
	up := mustCreateRouteUpstream(t, f.store, "existing-up", nil)

	// router 不存在。
	unknownRouter := &model.AIModelTarget{RouterID: 999999, UpstreamID: up.ID, Scope: model.RouterScopeGlobal, Enabled: true}
	if err := f.store.CreateAIModelTarget(testCtx(), unknownRouter); err == nil {
		t.Fatal("CreateAIModelTarget with unknown router succeeded, want error")
	} else if !model.IsValidationError(err) {
		t.Fatalf("unknown router err = %v, want validation error", err)
	}
	if unknownRouter.ID != 0 {
		t.Errorf("unknown-router target ID = %d, want 0", unknownRouter.ID)
	}

	// upstream 不存在。
	unknownUpstream := &model.AIModelTarget{RouterID: f.svc.ID, UpstreamID: 999999, Scope: model.RouterScopeGlobal, Enabled: true}
	if err := f.store.CreateAIModelTarget(testCtx(), unknownUpstream); err == nil {
		t.Fatal("CreateAIModelTarget with unknown upstream succeeded, want error")
	} else if !model.IsValidationError(err) {
		t.Fatalf("unknown upstream err = %v, want validation error", err)
	}
	if unknownUpstream.ID != 0 {
		t.Errorf("unknown-upstream target ID = %d, want 0", unknownUpstream.ID)
	}
	if got, err := f.store.ListAIModelTargets(testCtx(), f.svc.ID); err != nil {
		t.Fatalf("ListAIModelTargets: %v", err)
	} else if len(got) != 0 {
		t.Errorf("targets for down router = %+v, want none persisted", got)
	}
}

// TestMatchTargetsJoinsAIModel 候选边指向 up 行与 down 行时都能取到候选：
// up 行的 ModelType 是协议值、IsDownstream=false；down 行 ModelType 为空串、
// IsDownstream=true 且 DownstreamID 为该行 ID（递归解析据此区分）。
func TestMatchTargetsJoinsAIModel(t *testing.T) {
	f := newMatchTargetsFixture(t)
	up := mustCreateRouteUpstream(t, f.store, "gpt-4o", func(m *model.AIModel) {
		m.ProtocolType = model.ModelTypeAnthropic
	})
	down := mustCreateRouteServiceModel(t, f.store, "nested-downstream")

	// 一条边指向 up 行，一条边指向 down 行；priority 决定顺序。
	mustCreateRouteTarget(t, f.store, f.svc.ID, up.ID, model.RouterScopeGlobal, 0, 1, true)
	mustCreateRouteTarget(t, f.store, f.svc.ID, down.ID, model.RouterScopeGlobal, 0, 2, true)

	got, err := f.store.MatchTargets(testCtx(), f.svc.ID, f.key)
	if err != nil {
		t.Fatalf("MatchTargets: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d candidates, want 2", len(got))
	}
	upCand, downCand := got[0], got[1]
	switch {
	case upCand.ProviderModelID != up.ID || upCand.IsDownstream || upCand.DownstreamID != 0:
		t.Errorf("up candidate = %+v, want upstream %d / not downstream", upCand, up.ID)
	case upCand.ModelType != model.ModelTypeAnthropic:
		t.Errorf("up candidate model_type = %q, want protocol %q", upCand.ModelType, model.ModelTypeAnthropic)
	case downCand.ProviderModelID != down.ID || !downCand.IsDownstream || downCand.DownstreamID != down.ID:
		t.Errorf("down candidate = %+v, want downstream %d", downCand, down.ID)
	case downCand.ModelType != "":
		t.Errorf("down candidate model_type = %q, want empty string", downCand.ModelType)
	}
}

// TestTargetsMatchScope 固定边作用域的命中口径，尤其是 group 档下未分组密钥不匹配。
func TestTargetsMatchScope(t *testing.T) {
	key := &model.APIKey{ID: 7, UserID: 8, GroupID: 9}
	cases := []struct {
		name   string
		target model.AIModelTarget
		key    *model.APIKey
		want   bool
	}{
		{"key hit", model.AIModelTarget{Scope: model.RouterScopeKey, ScopeID: 7}, key, true},
		{"key miss", model.AIModelTarget{Scope: model.RouterScopeKey, ScopeID: 70}, key, false},
		{"user hit", model.AIModelTarget{Scope: model.RouterScopeUser, ScopeID: 8}, key, true},
		{"user miss", model.AIModelTarget{Scope: model.RouterScopeUser, ScopeID: 80}, key, false},
		{"group hit", model.AIModelTarget{Scope: model.RouterScopeGroup, ScopeID: 9}, key, true},
		{"group miss", model.AIModelTarget{Scope: model.RouterScopeGroup, ScopeID: 90}, key, false},
		{"group ungrouped key", model.AIModelTarget{Scope: model.RouterScopeGroup, ScopeID: 0},
			&model.APIKey{ID: 7, UserID: 8}, false},
		{"global ignores scope id", model.AIModelTarget{Scope: model.RouterScopeGlobal, ScopeID: 99}, key, true},
		{"unknown scope", model.AIModelTarget{Scope: "elsewhere", ScopeID: 7}, key, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := model.TargetsMatchScope(tc.target, tc.key); got != tc.want {
				t.Errorf("TargetsMatchScope(%+v, %+v) = %v, want %v", tc.target, tc.key, got, tc.want)
			}
		})
	}
}
