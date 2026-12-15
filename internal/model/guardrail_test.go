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

// 黑盒单测：护栏三张表（guardrails / guardrail_bindings / guardrail_runs）的 Store 方法。
// 删除模型/密钥/用户时的绑定级联清理在同包白盒测试 guardrail_internal_test.go 中覆盖。

import (
	"testing"
	"time"

	"aigate/internal/model"
)

// newTestGuardrail 构造一条字段齐全的护栏（未入库）。
func newTestGuardrail(name string) *model.Guardrail {
	return &model.Guardrail{
		Name:        name,
		Kind:        "keyword",
		Enabled:     true,
		EventHooks:  `["pre_call"]`,
		Action:      "block",
		FailureMode: "fail_closed",
		StreamMode:  "observe",
		TimeoutMS:   3000,
		Config:      `{"words":[{"value":"x","action":"block"}]}`,
	}
}

// mustCreateGuardrail 入库一条字段齐全的护栏。
func mustCreateGuardrail(t *testing.T, store *model.Store, name string) *model.Guardrail {
	t.Helper()
	g := newTestGuardrail(name)
	if err := store.CreateGuardrail(testCtx(), g); err != nil {
		t.Fatalf("create guardrail %q: %v", name, err)
	}
	return g
}

// TestGuardrailCRUD 覆盖建记录、字段往返、按名字查询与重名冲突。
func TestGuardrailCRUD(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	g := &model.Guardrail{Name: "pii", Kind: "keyword", Enabled: true,
		EventHooks: `["pre_call"]`, Action: "block", FailureMode: "fail_closed",
		StreamMode: "observe", TimeoutMS: 3000, Config: `{"words":[{"value":"x","action":"block"}]}`}
	if err := store.CreateGuardrail(ctx, g); err != nil {
		t.Fatalf("create: %v", err)
	}
	if g.ID == 0 {
		t.Fatal("ID 未回填")
	}
	got, err := store.GetGuardrailByName(ctx, "pii")
	if err != nil {
		t.Fatalf("get by name: %v", err)
	}
	if got.Kind != "keyword" {
		t.Errorf("Kind = %q, want keyword", got.Kind)
	}
	if got.FailureMode != "fail_closed" {
		t.Errorf("FailureMode = %q, want fail_closed", got.FailureMode)
	}
	if got.TimeoutMS != 3000 {
		t.Errorf("TimeoutMS = %d, want 3000", got.TimeoutMS)
	}
	if got.Config != `{"words":[{"value":"x","action":"block"}]}` {
		t.Errorf("Config = %q, want JSON 原样往返", got.Config)
	}
	// 重名必须冲突
	if err := store.CreateGuardrail(ctx, &model.Guardrail{Name: "pii", Kind: "keyword"}); !model.IsDuplicated(err) {
		t.Errorf("重名应返回 IsDuplicated，实得 %v", err)
	}
	// 按 ID 读取与按名字一致
	byID, err := store.GetGuardrail(ctx, g.ID)
	if err != nil {
		t.Fatalf("get by id: %v", err)
	}
	if byID.Name != "pii" {
		t.Errorf("GetGuardrail.Name = %q, want pii", byID.Name)
	}
	// 不存在的 ID 返回 IsNotFound（管理面据此映射 404）
	if _, err := store.GetGuardrail(ctx, 99999); !model.IsNotFound(err) {
		t.Errorf("不存在的 ID 应返回 IsNotFound，实得 %v", err)
	}
}

// TestCreateGuardrailPersistsDisabled 覆盖显式 enabled=false 的落库。
// 模板实例化要求「恒停用」（设计 §安全要求 14），初值必须是我们传的 false，
// 不能被任何默认值（SQL 列的 DEFAULT 1 或 GORM 的 default 标签）顶回 true。
func TestCreateGuardrailPersistsDisabled(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	g := newTestGuardrail("from-template")
	g.Enabled = false
	if err := store.CreateGuardrail(ctx, g); err != nil {
		t.Fatalf("create disabled guardrail: %v", err)
	}
	if g.Enabled {
		t.Error("创建后实体 Enabled 应保持 false")
	}
	got, err := store.GetGuardrail(ctx, g.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Enabled {
		t.Fatal("显式的 enabled=false 落库后变成了 true")
	}
}

// TestUpdateGuardrail 覆盖局部更新与未传字段保持原值；enabled=false 必须真实落库。
func TestUpdateGuardrail(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	g := mustCreateGuardrail(t, store, "pii")

	updated, err := store.UpdateGuardrail(ctx, g.ID, map[string]any{
		"action":     "log",
		"timeout_ms": 8000,
		"enabled":    false,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Action != "log" {
		t.Errorf("Action = %q, want log", updated.Action)
	}
	if updated.TimeoutMS != 8000 {
		t.Errorf("TimeoutMS = %d, want 8000", updated.TimeoutMS)
	}
	if updated.Enabled {
		t.Error("enabled 应被更新为 false")
	}
	// 未传字段保持原值
	if updated.Kind != "keyword" || updated.FailureMode != "fail_closed" || updated.StreamMode != "observe" {
		t.Errorf("未传字段被改写：Kind=%q FailureMode=%q StreamMode=%q",
			updated.Kind, updated.FailureMode, updated.StreamMode)
	}
	// 更新后必须能从库里读回（不只改了返回对象）
	got, err := store.GetGuardrail(ctx, g.ID)
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if got.Action != "log" || got.Enabled || got.TimeoutMS != 8000 {
		t.Errorf("落库值不符：Action=%q Enabled=%v TimeoutMS=%d", got.Action, got.Enabled, got.TimeoutMS)
	}
}

// TestDeleteGuardrailCleansBindings 覆盖删除护栏时连带清空其绑定（设计 §6.3）。
func TestDeleteGuardrailCleansBindings(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	g := mustCreateGuardrail(t, store, "pii")
	kept := mustCreateGuardrail(t, store, "kept")
	if err := store.ReplaceGuardrailBindings(ctx, g.ID, []model.GuardrailBinding{{Scope: model.GuardrailScopeSite, Enabled: true}}); err != nil {
		t.Fatalf("replace deleted guardrail bindings: %v", err)
	}
	if err := store.ReplaceGuardrailBindings(ctx, kept.ID, []model.GuardrailBinding{{Scope: model.GuardrailScopeSite, Enabled: true}}); err != nil {
		t.Fatalf("replace kept guardrail bindings: %v", err)
	}

	if err := store.DeleteGuardrail(ctx, g.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.GetGuardrail(ctx, g.ID); !model.IsNotFound(err) {
		t.Errorf("删除后按 ID 读取应返回 IsNotFound，实得 %v", err)
	}
	own, err := store.ListGuardrailBindings(ctx, g.ID)
	if err != nil {
		t.Fatalf("list deleted guardrail bindings: %v", err)
	}
	if len(own) != 0 {
		t.Errorf("被删护栏仍留下 %d 条绑定", len(own))
	}
	// 其他护栏的绑定不受影响
	other, err := store.ListGuardrailBindings(ctx, kept.ID)
	if err != nil {
		t.Fatalf("list kept guardrail bindings: %v", err)
	}
	if len(other) != 1 {
		t.Errorf("其他护栏绑定数 = %d, want 1", len(other))
	}
}

// TestReplaceGuardrailBindings 覆盖整体替换与全部校验分支：
// scope 合法、site 的 target_id 必须为 0、model/key 目标必须存在、同护栏内 (scope,target_id) 不重复。
func TestReplaceGuardrailBindings(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	g := mustCreateGuardrail(t, store, "pii")
	m := mustCreateRouteServiceModel(t, store, "guardrail-target")
	owner := mustCreateUser(t, store, "guardrail-owner")
	key, _ := mustCreateAPIKey(t, store, owner.ID)

	all := []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
		{Scope: model.GuardrailScopeModel, TargetID: m.ID, Enabled: true},
		{Scope: model.GuardrailScopeKey, TargetID: key.ID, Enabled: true},
	}
	if err := store.ReplaceGuardrailBindings(ctx, g.ID, all); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}
	got, err := store.ListGuardrailBindings(ctx, g.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("绑定数 = %d, want 3", len(got))
	}
	for i, want := range all {
		if got[i].Scope != want.Scope || got[i].TargetID != want.TargetID {
			t.Errorf("第 %d 条绑定 = (%s,%d), want (%s,%d)",
				i, got[i].Scope, got[i].TargetID, want.Scope, want.TargetID)
		}
		if got[i].GuardrailID != g.ID {
			t.Errorf("第 %d 条绑定的 guardrail_id = %d, want %d", i, got[i].GuardrailID, g.ID)
		}
	}

	// 再次替换：旧行必须被清空，只剩新集合。
	if err := store.ReplaceGuardrailBindings(ctx, g.ID, []model.GuardrailBinding{{Scope: model.GuardrailScopeSite, Enabled: true}}); err != nil {
		t.Fatalf("replace again: %v", err)
	}
	replaced, err := store.ListGuardrailBindings(ctx, g.ID)
	if err != nil {
		t.Fatalf("list after replace: %v", err)
	}
	if len(replaced) != 1 || replaced[0].Scope != model.GuardrailScopeSite {
		t.Fatalf("替换后绑定 = %+v, want 仅 1 条 site", replaced)
	}

	// 校验失败：必须返回参数校验错误（管理面据此映射 400），且不破坏已有绑定。
	invalid := []struct {
		name     string
		bindings []model.GuardrailBinding
	}{
		{"unknown scope", []model.GuardrailBinding{{Scope: "global"}}},
		{"site with target id", []model.GuardrailBinding{{Scope: model.GuardrailScopeSite, TargetID: m.ID}}},
		{"model without target id", []model.GuardrailBinding{{Scope: model.GuardrailScopeModel}}},
		{"model target missing", []model.GuardrailBinding{{Scope: model.GuardrailScopeModel, TargetID: 99999}}},
		{"key without target id", []model.GuardrailBinding{{Scope: model.GuardrailScopeKey}}},
		{"key target missing", []model.GuardrailBinding{{Scope: model.GuardrailScopeKey, TargetID: 99999}}},
		{"duplicate target", []model.GuardrailBinding{
			{Scope: model.GuardrailScopeModel, TargetID: m.ID},
			{Scope: model.GuardrailScopeModel, TargetID: m.ID},
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := store.ReplaceGuardrailBindings(ctx, g.ID, tc.bindings)
			if err == nil {
				t.Fatalf("非法绑定应报错，实得 nil")
			}
			if !model.IsValidationError(err) {
				t.Errorf("错误应为 ValidationError，实得 %v", err)
			}
			remaining, lerr := store.ListGuardrailBindings(ctx, g.ID)
			if lerr != nil {
				t.Fatalf("list bindings after rejected replace: %v", lerr)
			}
			if len(remaining) != 1 || remaining[0].Scope != model.GuardrailScopeSite {
				t.Errorf("校验失败不应改动已有绑定，实得 %+v", remaining)
			}
		})
	}

	// 清空绑定是合法操作。
	if err := store.ReplaceGuardrailBindings(ctx, g.ID, nil); err != nil {
		t.Fatalf("clear bindings: %v", err)
	}
	cleared, err := store.ListGuardrailBindings(ctx, g.ID)
	if err != nil {
		t.Fatalf("list cleared bindings: %v", err)
	}
	if len(cleared) != 0 {
		t.Errorf("清空后仍有 %d 条绑定", len(cleared))
	}
}

// TestReplaceGuardrailBindingsPersistsDisabled 覆盖显式 enabled=false 的绑定落库。
// 「停用绑定」是请求方无法绕过的关停路径之一（设计 §安全要求 10），不能被默认值顶回 true。
func TestReplaceGuardrailBindingsPersistsDisabled(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	g := mustCreateGuardrail(t, store, "pii")

	if err := store.ReplaceGuardrailBindings(ctx, g.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: false},
	}); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}
	got, err := store.ListGuardrailBindings(ctx, g.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("绑定数 = %d, want 1", len(got))
	}
	if got[0].Enabled {
		t.Fatal("显式的绑定 enabled=false 落库后变成了 true")
	}
}

// TestListAllGuardrailBindings 覆盖全量绑定查询（引擎快照加载用）。
func TestListAllGuardrailBindings(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	first := mustCreateGuardrail(t, store, "first")
	second := mustCreateGuardrail(t, store, "second")
	m := mustCreateRouteServiceModel(t, store, "guardrail-target")

	if err := store.ReplaceGuardrailBindings(ctx, first.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
		{Scope: model.GuardrailScopeModel, TargetID: m.ID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace first bindings: %v", err)
	}
	if err := store.ReplaceGuardrailBindings(ctx, second.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
	}); err != nil {
		t.Fatalf("replace second bindings: %v", err)
	}

	all, err := store.ListAllGuardrailBindings(ctx)
	if err != nil {
		t.Fatalf("list all bindings: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("全量绑定数 = %d, want 3", len(all))
	}
	counts := map[uint]int{}
	for _, b := range all {
		counts[b.GuardrailID]++
		if !b.Enabled {
			t.Errorf("护栏 %d 的绑定 enabled = false, want true", b.GuardrailID)
		}
	}
	if counts[first.ID] != 2 || counts[second.ID] != 1 {
		t.Errorf("按护栏分组的绑定数 = %v, want {%d:2, %d:1}", counts, first.ID, second.ID)
	}
}

// TestCreateGuardrailRun 覆盖单条运行记录往返（含可空 score 与 detail）。
func TestCreateGuardrailRun(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	score := 0.87
	run := &model.GuardrailRun{
		RequestID:     "req-1",
		APIKeyID:      3,
		UserID:        2,
		GroupID:       1,
		Model:         "gpt-4o",
		GuardrailID:   7,
		GuardrailName: "pii",
		Kind:          "keyword",
		Stage:         "pre_call",
		Action:        "block",
		LatencyMS:     12,
		Score:         &score,
		Detail:        `{"input_type":"request","stream":false,"categories":["secret"]}`,
	}
	if err := store.CreateGuardrailRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if run.ID == 0 {
		t.Fatal("run ID 未回填")
	}
	if run.CreatedAt.IsZero() {
		t.Fatal("CreatedAt 未回填")
	}

	rows, total, err := store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{RequestID: "req-1"})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d, want 1/1", total, len(rows))
	}
	got := rows[0]
	if got.RequestID != "req-1" || got.GuardrailName != "pii" || got.Stage != "pre_call" || got.LatencyMS != 12 {
		t.Errorf("字段往返不符：%+v", got)
	}
	if got.Score == nil || *got.Score != score {
		t.Errorf("Score = %v, want %v", got.Score, score)
	}
	if got.Detail != run.Detail {
		t.Errorf("Detail = %q, want %q", got.Detail, run.Detail)
	}

	// score 为空（数据库 NULL）同样要能往返。
	plain := &model.GuardrailRun{RequestID: "req-2", GuardrailID: 8, Action: "allow", Detail: "{}"}
	if err := store.CreateGuardrailRun(ctx, plain); err != nil {
		t.Fatalf("create run without score: %v", err)
	}
	rows, _, err = store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{RequestID: "req-2"})
	if err != nil {
		t.Fatalf("list runs without score: %v", err)
	}
	if len(rows) != 1 || rows[0].Score != nil {
		t.Fatalf("nil score 往返 = %+v, want Score=nil", rows)
	}
}

// TestGetGuardrailRun 覆盖详情接口按自增 ID 取单条运行记录，以及不存在的 ID。
func TestGetGuardrailRun(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	run := &model.GuardrailRun{RequestID: "req-detail", GuardrailID: 7, GuardrailName: "pii",
		Kind: "keyword", Stage: "pre_call", Action: "block", Detail: `{"rule":"r1"}`}
	if err := store.CreateGuardrailRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	got, err := store.GetGuardrailRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.ID != run.ID || got.RequestID != "req-detail" || got.Detail != run.Detail {
		t.Errorf("GetGuardrailRun = %+v, want id %d / req-detail / detail 原样", got, run.ID)
	}
	if _, err := store.GetGuardrailRun(ctx, 99999); !model.IsNotFound(err) {
		t.Errorf("不存在的 ID 应返回 IsNotFound，实得 %v", err)
	}
}

// TestCreateGuardrailRuns 覆盖批量写入（异步 writer 的落库路径）与空批次。
func TestCreateGuardrailRuns(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	if err := store.CreateGuardrailRuns(ctx, nil); err != nil {
		t.Fatalf("empty batch should be a no-op: %v", err)
	}

	runs := []model.GuardrailRun{
		{RequestID: "batch", GuardrailID: 1, GuardrailName: "a", Kind: "keyword", Stage: "pre_call", Action: "allow", Detail: "{}"},
		{RequestID: "batch", GuardrailID: 2, GuardrailName: "b", Kind: "llm_judge", Stage: "post_call", Action: "block", Detail: "{}"},
	}
	if err := store.CreateGuardrailRuns(ctx, runs); err != nil {
		t.Fatalf("create runs batch: %v", err)
	}
	rows, total, err := store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{RequestID: "batch"})
	if err != nil {
		t.Fatalf("list batch runs: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("total/len = %d/%d, want 2/2", total, len(rows))
	}
	for _, r := range rows {
		if r.ID == 0 {
			t.Error("批量写入后 ID 未回填")
		}
		if r.CreatedAt.IsZero() {
			t.Error("批量写入后 CreatedAt 未回填")
		}
	}
}

// TestCreateGuardrailRunsMixedScore 覆盖同一批次里「有分数」与「无分数」混排。
//
// 这是异步 writer 的必然形态：keyword（无 Score）与 llm_judge（有 Score）落在同一批。
// Score 若带 gorm default 标签会被归入 FieldsWithDefaultDBValue，nil 元素在批量 INSERT
// 中被渲染成 SQL 关键字 DEFAULT，整批以 `near "DEFAULT": syntax error` 失败——
// 记录静默丢失，且单条/全 nil 批次的用例都发现不了。同时覆盖 batch 边界（100 行）。
func TestCreateGuardrailRunsMixedScore(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	score := 0.87

	// 1) 最小混合批次：一条无分数、一条有分数、一条无分数。
	trio := []model.GuardrailRun{
		{RequestID: "mixed", GuardrailID: 1, Kind: "keyword", Action: "allow", Detail: "{}"},
		{RequestID: "mixed", GuardrailID: 2, Kind: "llm_judge", Action: "block", Score: &score, Detail: "{}"},
		{RequestID: "mixed", GuardrailID: 3, Kind: "keyword", Action: "allow", Detail: "{}"},
	}
	if err := store.CreateGuardrailRuns(ctx, trio); err != nil {
		t.Fatalf("混合 score 批次写入失败: %v", err)
	}
	rows, total, err := store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{RequestID: "mixed"})
	if err != nil {
		t.Fatalf("list mixed runs: %v", err)
	}
	if total != 3 || len(rows) != 3 {
		t.Fatalf("total/len = %d/%d, want 3/3", total, len(rows))
	}
	scored, unscored := 0, 0
	for _, r := range rows {
		if r.GuardrailID == 2 {
			if r.Score == nil || *r.Score != score {
				t.Errorf("有分数的行 Score = %v, want %v", r.Score, score)
			}
			scored++
			continue
		}
		if r.Score != nil {
			t.Errorf("无分数的行 %d Score = %v, want nil", r.GuardrailID, *r.Score)
		}
		unscored++
	}
	if scored != 1 || unscored != 2 {
		t.Fatalf("scored/unscored 行数 = %d/%d, want 1/2", scored, unscored)
	}

	// 2) 批大小边界：100 行 50/50 混排，跨过 guardrailRunInsertBatch。
	bulk := make([]model.GuardrailRun, 0, 100)
	for i := 0; i < 100; i++ {
		row := model.GuardrailRun{RequestID: "bulk", GuardrailID: uint(i + 1), Action: "allow", Detail: "{}"}
		if i%2 == 0 {
			row.Score = &score
		}
		bulk = append(bulk, row)
	}
	if err := store.CreateGuardrailRuns(ctx, bulk); err != nil {
		t.Fatalf("100 行混合批次写入失败: %v", err)
	}
	_, total, err = store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{RequestID: "bulk"})
	if err != nil {
		t.Fatalf("count bulk runs: %v", err)
	}
	if total != 100 {
		t.Fatalf("bulk total = %d, want 100", total)
	}
}

// TestListGuardrailRunsFilters 覆盖 request_id / guardrail_id / action / 半开时间窗与分页。
func TestListGuardrailRunsFilters(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	now := time.Now().UTC().Truncate(time.Millisecond)
	seed := []model.GuardrailRun{
		{RequestID: "req-a", GuardrailID: 1, Action: "block", CreatedAt: now.Add(-3 * time.Hour), Detail: "{}"},
		{RequestID: "req-a", GuardrailID: 2, Action: "allow", CreatedAt: now.Add(-2 * time.Hour), Detail: "{}"},
		{RequestID: "req-b", GuardrailID: 1, Action: "block", CreatedAt: now.Add(-time.Hour), Detail: "{}"},
	}
	if err := store.CreateGuardrailRuns(ctx, seed); err != nil {
		t.Fatalf("seed runs: %v", err)
	}

	cases := []struct {
		name string
		q    model.GuardrailRunQuery
		want int64
	}{
		{"no filter", model.GuardrailRunQuery{}, 3},
		{"request id", model.GuardrailRunQuery{RequestID: "req-a"}, 2},
		{"guardrail id", model.GuardrailRunQuery{GuardrailID: 1}, 2},
		{"action", model.GuardrailRunQuery{Action: "allow"}, 1},
		{"start inclusive", model.GuardrailRunQuery{Start: now.Add(-2 * time.Hour)}, 2},
		{"end exclusive", model.GuardrailRunQuery{End: now.Add(-time.Hour)}, 2},
		{"window", model.GuardrailRunQuery{Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour)}, 1},
		{"combined", model.GuardrailRunQuery{RequestID: "req-a", Action: "block"}, 1},
		{"no match", model.GuardrailRunQuery{RequestID: "missing"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, total, err := store.ListGuardrailRuns(ctx, tc.q)
			if err != nil {
				t.Fatalf("list runs: %v", err)
			}
			if total != tc.want || int64(len(rows)) != tc.want {
				t.Fatalf("total/len = %d/%d, want %d", total, len(rows), tc.want)
			}
		})
	}

	// 默认分页：page/page_size 缺省为 1/50，按 created_at 倒序。
	rows, total, err := store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list default page: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if rows[0].RequestID != "req-b" || rows[2].RequestID != "req-a" {
		t.Errorf("默认排序不符：first=%q last=%q", rows[0].RequestID, rows[2].RequestID)
	}

	// 显式分页：page=2&page_size=2 → 只剩第 3 条（total 仍是 3）。
	rows, total, err = store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{Page: 2, PageSize: 2})
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	if total != 3 || len(rows) != 1 {
		t.Fatalf("page 2 total/len = %d/%d, want 3/1", total, len(rows))
	}
	if rows[0].RequestID != "req-a" {
		t.Errorf("第 2 页首行 = %q, want req-a", rows[0].RequestID)
	}
}

// TestDeleteGuardrailRunsBefore 覆盖运行记录按时间清理（保留默认不清理，由配置驱动）。
func TestDeleteGuardrailRunsBefore(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	now := time.Now().UTC().Truncate(time.Millisecond)
	seed := []model.GuardrailRun{
		{RequestID: "old", CreatedAt: now.Add(-2 * time.Hour), Detail: "{}"},
		{RequestID: "fresh", CreatedAt: now.Add(-30 * time.Minute), Detail: "{}"},
	}
	if err := store.CreateGuardrailRuns(ctx, seed); err != nil {
		t.Fatalf("seed runs: %v", err)
	}

	deleted, err := store.DeleteGuardrailRunsBefore(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("delete runs before cutoff: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	rows, total, err := store.ListGuardrailRuns(ctx, model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if total != 1 || rows[0].RequestID != "fresh" {
		t.Fatalf("清理后剩余 = %d 条（首条 %q），want 仅 fresh", total, rows[0].RequestID)
	}

	// cutoff 之前没有数据后再次清理返回 0。
	deleted, err = store.DeleteGuardrailRunsBefore(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if deleted != 0 {
		t.Errorf("second delete = %d, want 0", deleted)
	}
}
