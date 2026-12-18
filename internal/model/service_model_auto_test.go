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
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"gorm.io/gorm"

	"aigate/internal/model"
)

func TestCreateProviderModelGroupAutoCreatesServiceModel(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{
		{Provider: "openai", ModelID: "gpt-5", ModelName: "GPT 5", URL: "https://up/v1", CredentialID: 1,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true, ContextWindow: 128000,
			MaxOutputTokens: 8192, SupportsImage: true, EffortLevels: "low,high"},
		{Provider: "openai", ModelID: "gpt-5", ModelName: "GPT 5", URL: "https://up/v1", CredentialID: 2,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true, ContextWindow: 128000,
			MaxOutputTokens: 8192, SupportsImage: true, EffortLevels: "low,high"},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("CreateProviderModelGroup: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "openai-gpt-5")
	if err != nil {
		t.Fatalf("GetServiceModelByNameKey: %v", err)
	}
	if svc.Name != "openai/gpt-5" || svc.DisplayName != "GPT 5" || !svc.Enabled ||
		svc.RoutingStrategy != model.AutoServiceModelStrategy || svc.RoutingStrategyArgs != "{}" ||
		svc.ContextWindow != 128000 || svc.MaxOutputTokens != 8192 || !svc.SupportsImage || svc.EffortLevels != "low,high" ||
		svc.AutoKey == nil || *svc.AutoKey != model.AutoServiceModelKey("openai", "gpt-5") {
		t.Fatalf("auto service model = %+v", svc)
	}
	targets, err := store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 2 {
		t.Fatalf("targets = %+v err=%v", targets, err)
	}
	for _, tg := range targets {
		if tg.Scope != model.RouterScopeGlobal || tg.ScopeID != 0 || tg.Priority != 0 ||
			!tg.Enabled || !tg.AutoCreated {
			t.Fatalf("auto target = %+v", tg)
		}
	}
}

func TestAddProviderModelVariantAppendsAutoTarget(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	created, err := store.AddProviderModelVariant(ctx, rows[0].ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("get service: %v", err)
	}
	targets, _ := store.ListAIModelTargets(ctx, svc.ID)
	if len(targets) != 2 || targets[1].UpstreamID != created.ID || !targets[1].AutoCreated {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestEnsureSkipsExistingManualSameNameServiceModel(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	existing := &model.AIModel{Name: "p/m", DisplayName: "Custom", Enabled: false,
		RoutingStrategy: "decision", RoutingStrategyArgs: `{"decision_model_id":1}`, ContextWindow: 1}
	if err := store.CreateServiceModel(ctx, existing); err != nil {
		t.Fatalf("create service: %v", err)
	}
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	got, err := store.GetServiceModel(ctx, existing.ID)
	if err != nil || got.DisplayName != "Custom" || got.Enabled || got.RoutingStrategy != "decision" ||
		got.ContextWindow != 1 || got.AutoKey != nil {
		t.Fatalf("existing manual service changed = %+v err=%v", got, err)
	}
	targets, _ := store.ListAIModelTargets(ctx, existing.ID)
	if len(targets) != 0 {
		t.Fatalf("manual service must not receive auto targets: %+v", targets)
	}
	// 不能创建同名自动实例。
	if _, err := store.GetServiceModelByNameKey(ctx, "p-m"); err != nil {
		t.Fatalf("manual service disappeared: %v", err)
	}
}

// TestEnsureAutoServiceModelUsesStoreNameKeyGuard 钉住 name_key 唯一性只由 Store 层
// checkNameKeyUnique 兜底（无库级唯一索引）后的不变量：自动 ensure 在「已有 down 行占用
// 同一 name_key」时必须以 Skipped 返回且不再插入第二条同名 down 行。
//
// 回归的是修复前的洞：自动路径做裸 Count 而不调用 Store 守卫，一旦 name_key 唯一索引
// 被移除（合并后 up 行 name_key 全为空串，不能建普通唯一索引），并发 ensure 或手工
// CreateServiceModel 与 ensure 竞争时双方都能通过检查并写出同名 down 行。
// 这里用一个不经 auto_key 归属的同名手工实例（auto_key 为空）占住 name_key，
// 再触发 ensure：修复后返回 Skipped，修复前会插入第二条同名 down 行。
func TestEnsureAutoServiceModelUsesStoreNameKeyGuard(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	// 手工实例占住自动实例会生成的 name_key（provider/model_id 归一化后）。
	manual := &model.AIModel{Name: "p/m", Enabled: true}
	if err := store.CreateServiceModel(ctx, manual); err != nil {
		t.Fatalf("create manual service model: %v", err)
	}
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	// ensure 必须跳过（Skipped）且不能写出同名 down 行，也不能给手工实例挂边。
	res, err := store.EnsureAutoServiceModelForGroup(ctx, "p", "m")
	if err != nil {
		t.Fatalf("EnsureAutoServiceModelForGroup: %v", err)
	}
	if res.ServiceModel != nil {
		t.Errorf("ensure returned service model %+v, want none (skipped)", res.ServiceModel)
	}
	if !res.Skipped {
		t.Errorf("ensure result = %+v, want Skipped", res)
	}
	list, err := store.ListServiceModels(ctx)
	if err != nil {
		t.Fatalf("list service models: %v", err)
	}
	if len(list) != 1 || list[0].ID != manual.ID {
		t.Fatalf("service models = %+v, want only the manual one %d", list, manual.ID)
	}
	targets, _ := store.ListAIModelTargets(ctx, manual.ID)
	if len(targets) != 0 {
		t.Fatalf("manual service must not receive auto targets: %+v", targets)
	}
}

func TestAutoServiceModelNameTruncatesLongNames(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	longModelID := strings.Repeat("m", 200)
	rows := []model.AIModel{{
		Provider: strings.Repeat("p", 60), ModelID: longModelID, ModelName: "Long",
		URL: "https://up/v1", CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	list, err := store.ListServiceModels(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if len([]rune(list[0].Name)) > 191 || len([]rune(list[0].NameKey)) > 191 {
		t.Fatalf("name/key too long: name=%d key=%d", len([]rune(list[0].Name)), len([]rune(list[0].NameKey)))
	}
	if !strings.HasSuffix(list[0].Name, "-"+model.AutoServiceModelKey(rows[0].Provider, longModelID)[:12]) {
		t.Fatalf("name = %q, want hash suffix", list[0].Name)
	}
}

func TestEnsureAfterAdminRenameStillMaintainsByAutoKey(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, _ := store.GetServiceModelByNameKey(ctx, "p-m")
	if _, err := store.UpdateServiceModel(ctx, svc.ID, map[string]any{"name": "renamed-by-admin"}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	created, err := store.AddProviderModelVariant(ctx, rows[0].ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	targets, _ := store.ListAIModelTargets(ctx, svc.ID)
	if len(targets) != 2 || targets[1].UpstreamID != created.ID {
		t.Fatalf("targets after rename = %+v", targets)
	}
	if n, _ := store.ListServiceModels(ctx); len(n) != 1 {
		t.Fatalf("auto service models = %+v, want 1", n)
	}
}

// TestAutoServiceModelKeyTrimsAndMatchesSha256 固定 auto_key 口径：trim 后的 provider 与 model_id
// 以 NUL 分隔取 sha256 十六进制。
func TestAutoServiceModelKeyTrimsAndMatchesSha256(t *testing.T) {
	const want = "77a2d7eefddf0a244a51bae6b5f9edf2cbb2c711decbd88cc76d42ca180c4f46"
	if got := model.AutoServiceModelKey("openai", "gpt-5"); got != want {
		t.Fatalf("AutoServiceModelKey = %q, want %q", got, want)
	}
	if got := model.AutoServiceModelKey(" openai ", "\tgpt-5 "); got != want {
		t.Fatalf("AutoServiceModelKey with spaces = %q, want %q", got, want)
	}
}

// TestEnsureAutoServiceModelForGroupIsIdempotent 覆盖导出 ensure 的幂等性：首次新建并挂边，
// 再次执行不重复建实例/边；不存在的组返回 gorm.ErrRecordNotFound。
func TestEnsureAutoServiceModelForGroupIsIdempotent(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	pm := newTestProviderModel("m1")
	pm.Provider = "grp"
	if err := store.CreateProviderModel(ctx, pm); err != nil {
		t.Fatalf("CreateProviderModel: %v", err)
	}
	res, err := store.EnsureAutoServiceModelForGroup(ctx, "grp", "m1")
	if err != nil {
		t.Fatalf("EnsureAutoServiceModelForGroup: %v", err)
	}
	if !res.Created || res.Skipped || res.ServiceModel == nil ||
		res.ServiceModel.AutoKey == nil || *res.ServiceModel.AutoKey != model.AutoServiceModelKey("grp", "m1") {
		t.Fatalf("first ensure = %+v", res)
	}
	if len(res.CreatedTargets) != 1 || res.CreatedTargets[0] != pm.ID {
		t.Fatalf("created targets = %v, want [%d]", res.CreatedTargets, pm.ID)
	}

	again, err := store.EnsureAutoServiceModelForGroup(ctx, "grp", "m1")
	if err != nil {
		t.Fatalf("second EnsureAutoServiceModelForGroup: %v", err)
	}
	if again.Created || again.Skipped || len(again.CreatedTargets) != 0 || again.ServiceModel == nil ||
		again.ServiceModel.ID != res.ServiceModel.ID {
		t.Fatalf("second ensure = %+v", again)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "grp-m1")
	if err != nil {
		t.Fatalf("get service: %v", err)
	}
	targets, err := store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets = %+v err=%v, want 1", targets, err)
	}

	if _, err := store.EnsureAutoServiceModelForGroup(ctx, "grp", "missing"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing group err = %v, want gorm.ErrRecordNotFound", err)
	}
}

// TestEnsurePreservesAutoServiceModelEdits 覆盖已存在的自动实例（按 auto_key 找到）不被覆盖：
// 名称、策略、参数、能力声明、启用状态均保留，只追加缺失的自动边。
func TestEnsurePreservesAutoServiceModelEdits(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("get auto service: %v", err)
	}
	fields := map[string]any{
		"name":                  "admin-renamed",
		"display_name":          "Admin",
		"enabled":               false,
		"routing_strategy":      "decision",
		"routing_strategy_args": `{"decision_model_id":1}`,
		"context_window":        7,
		"max_output_tokens":     8,
		"supports_image":        true,
		"effort_levels":         "low,high",
	}
	if _, err := store.UpdateServiceModel(ctx, svc.ID, fields); err != nil {
		t.Fatalf("update auto service: %v", err)
	}
	created, err := store.AddProviderModelVariant(ctx, rows[0].ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	got, err := store.GetServiceModel(ctx, svc.ID)
	if err != nil {
		t.Fatalf("get service after ensure: %v", err)
	}
	if got.Name != "admin-renamed" || got.NameKey != "admin-renamed" || got.DisplayName != "Admin" ||
		got.Enabled || got.RoutingStrategy != "decision" ||
		got.RoutingStrategyArgs != `{"decision_model_id":1}` ||
		got.ContextWindow != 7 || got.MaxOutputTokens != 8 || !got.SupportsImage ||
		got.EffortLevels != "low,high" || got.AutoKey == nil || *got.AutoKey != model.AutoServiceModelKey("p", "m") {
		t.Fatalf("auto service fields overwritten = %+v", got)
	}
	targets, err := store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 2 || targets[1].UpstreamID != created.ID || !targets[1].AutoCreated {
		t.Fatalf("targets = %+v err=%v", targets, err)
	}
	if n, _ := store.ListServiceModels(ctx); len(n) != 1 {
		t.Fatalf("service models = %+v, want 1", n)
	}
}

// TestEnsureAppendsOnlyMissingAutoEdges 覆盖已有四元组边（即使不是自动边）不被重复插入或改写，
// 只补挂缺失的自动边。
func TestEnsureAppendsOnlyMissingAutoEdges(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{
		{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
		{Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 2,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("get auto service: %v", err)
	}
	targets, err := store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 2 {
		t.Fatalf("initial targets = %+v err=%v", targets, err)
	}
	var secondTargetID uint
	for _, tg := range targets {
		if tg.UpstreamID == rows[1].ID {
			secondTargetID = tg.ID
		}
	}
	if secondTargetID == 0 {
		t.Fatalf("target for second row not found: %+v", targets)
	}
	if _, err := store.DeleteAIModelTarget(ctx, secondTargetID); err != nil {
		t.Fatalf("delete auto target: %v", err)
	}
	manual := &model.AIModelTarget{
		RouterID: svc.ID, UpstreamID: rows[1].ID,
		Scope: model.RouterScopeGlobal, Priority: 5, Enabled: false, AutoCreated: false,
	}
	if err := store.CreateAIModelTarget(ctx, manual); err != nil {
		t.Fatalf("create manual edge: %v", err)
	}
	created, err := store.AddProviderModelVariant(ctx, rows[0].ID, 3, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant: %v", err)
	}
	targets, err = store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 3 {
		t.Fatalf("targets after ensure = %+v err=%v, want 3", targets, err)
	}
	for _, tg := range targets {
		switch tg.UpstreamID {
		case rows[1].ID:
			if tg.AutoCreated || tg.Enabled || tg.Priority != 5 {
				t.Fatalf("existing edge overwritten = %+v", tg)
			}
		case created.ID:
			if !tg.AutoCreated || !tg.Enabled || tg.Priority != 0 || tg.Scope != model.RouterScopeGlobal || tg.ScopeID != 0 {
				t.Fatalf("new auto edge = %+v", tg)
			}
		}
	}
}

// TestAutoServiceModelNameTruncatesLongUnicodeNames 覆盖按 rune 截断（非字节）且保留合法 UTF-8。
func TestAutoServiceModelNameTruncatesLongUnicodeNames(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	modelID := strings.Repeat("模", 200)
	rows := []model.AIModel{{
		Provider: "上游", ModelID: modelID, ModelName: "Unicode",
		URL: "https://up/v1", CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	list, err := store.ListServiceModels(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if !utf8.ValidString(list[0].Name) {
		t.Fatalf("name is not valid UTF-8: %q", list[0].Name)
	}
	if n := len([]rune(list[0].Name)); n != 191 {
		t.Fatalf("name runes = %d, want 191: %q", n, list[0].Name)
	}
	if n := len([]rune(list[0].NameKey)); n > 191 {
		t.Fatalf("name_key runes = %d, want <= 191", n)
	}
	if !strings.HasSuffix(list[0].Name, "-"+model.AutoServiceModelKey("上游", modelID)[:12]) {
		t.Fatalf("name = %q, want hash suffix", list[0].Name)
	}
}

// TestEnsureAutoServiceModelDisplayNameFallback 覆盖模型名为空时回退到 model_id。
func TestEnsureAutoServiceModelDisplayNameFallback(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("get auto service: %v", err)
	}
	if svc.DisplayName != "m" {
		t.Fatalf("display name = %q, want model_id fallback", svc.DisplayName)
	}
}

func TestDeleteProviderModelCleansAutoTargetsAndKeepsManualRefusal(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, _ := store.GetServiceModelByNameKey(ctx, "p-m")
	if err := store.DeleteProviderModel(ctx, rows[0].ID); err != nil {
		t.Fatalf("DeleteProviderModel: %v", err)
	}
	if _, err := store.GetServiceModel(ctx, svc.ID); err == nil {
		t.Fatal("empty auto service model should be cascade-deleted")
	}

	// 自动下游仍有另一条候选边时不删除它。
	rows2 := []model.AIModel{{
		Provider: "other", ModelID: "m2", ModelName: "M2", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows2, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc2, _ := store.GetServiceModelByNameKey(ctx, "other-m2")
	extra := mustCreateProviderModel(t, store, "extra")
	if err := store.CreateAIModelTarget(ctx, &model.AIModelTarget{
		RouterID: svc2.ID, UpstreamID: extra.ID, Scope: model.RouterScopeGlobal, Enabled: true,
	}); err != nil {
		t.Fatalf("create extra target: %v", err)
	}
	if err := store.DeleteProviderModel(ctx, rows2[0].ID); err != nil {
		t.Fatalf("DeleteProviderModel with remaining edge: %v", err)
	}
	if _, err := store.GetServiceModel(ctx, svc2.ID); err != nil {
		t.Fatalf("auto service model with remaining edge should remain: %v", err)
	}

	// 删除被手工边引用的上游仍 409，且其自动下游保留。
	pmRows := []model.AIModel{{
		Provider: "manual", ModelID: "up", ModelName: "Up", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, pmRows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	pm := &pmRows[0]
	pmSvc, err := store.GetServiceModelByNameKey(ctx, "manual-up")
	if err != nil {
		t.Fatalf("get auto service for manual-up: %v", err)
	}
	other := mustCreateServiceModel(t, store, "manual-svc")
	manual := &model.AIModelTarget{RouterID: other.ID, UpstreamID: pm.ID,
		Scope: model.RouterScopeGlobal, Enabled: true}
	if err := store.CreateAIModelTarget(ctx, manual); err != nil {
		t.Fatalf("create manual target: %v", err)
	}
	err = store.DeleteProviderModel(ctx, pm.ID)
	var refErr *model.ProviderModelTargetRefsError
	if !errors.As(err, &refErr) || refErr.Count != 1 {
		t.Fatalf("DeleteProviderModel err = %v, want ProviderModelTargetRefsError{1}", err)
	}
	if _, gerr := store.GetProviderModel(ctx, pm.ID); gerr != nil {
		t.Fatalf("provider model should still exist: %v", gerr)
	}
	if _, gerr := store.GetServiceModel(ctx, pmSvc.ID); gerr != nil {
		t.Fatalf("auto service model of refused upstream should remain: %v", gerr)
	}
}

func TestDeleteProviderModelGroupCleansAutoTargets(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{Provider: "g", ModelID: "m", ModelName: "M", URL: "https://up/v1",
		CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "g-m")
	if err != nil {
		t.Fatalf("get auto service: %v", err)
	}
	deleted, err := store.DeleteProviderModelGroup(ctx, rows[0].ID)
	if err != nil {
		t.Fatalf("DeleteProviderModelGroup: %v", err)
	}
	if len(deleted.ProviderModelIDs) != 1 {
		t.Fatalf("provider model ids = %v, want 1", deleted.ProviderModelIDs)
	}
	if _, err := store.GetServiceModel(ctx, svc.ID); err == nil {
		t.Fatal("empty auto service model should be cascade-deleted")
	}
}

func TestRenameProviderModelSyncsAutoKey(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{Provider: "old", ModelID: "m1", ModelName: "M", URL: "https://up/v1",
		CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, _ := store.GetServiceModelByNameKey(ctx, "old-m1")
	oldKey := *svc.AutoKey
	if _, err := store.UpdateProviderModel(ctx, rows[0].ID, map[string]any{"provider": "new", "model_id": "m2"}); err != nil {
		t.Fatalf("UpdateProviderModel: %v", err)
	}
	got, _ := store.GetServiceModel(ctx, svc.ID)
	if got.AutoKey == nil || *got.AutoKey != model.AutoServiceModelKey("new", "m2") ||
		*got.AutoKey == oldKey || got.Name != "old/m1" {
		t.Fatalf("auto key/name after rename = %+v", got)
	}
	created, err := store.AddProviderModelVariant(ctx, rows[0].ID, 2, "", true)
	if err != nil {
		t.Fatalf("AddProviderModelVariant after rename: %v", err)
	}
	targets, _ := store.ListAIModelTargets(ctx, svc.ID)
	if len(targets) != 2 || targets[1].UpstreamID != created.ID {
		t.Fatalf("targets after rename = %+v", targets)
	}
}

func TestBackfillAutoServiceModelsOnce(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	for _, id := range []string{"m1", "m1", "m2"} {
		m := newTestProviderModel(id)
		m.Provider = "legacy"
		if err := store.CreateProviderModel(ctx, m); err != nil {
			t.Fatalf("create legacy model: %v", err)
		}
	}
	created, err := store.BackfillAutoServiceModels(ctx)
	if err != nil || created != 2 {
		t.Fatalf("BackfillAutoServiceModels = (%d, %v), want (2, nil)", created, err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "legacy-m1")
	if err != nil {
		t.Fatalf("backfilled service: %v", err)
	}
	if svc.AutoKey == nil {
		t.Fatal("backfilled service must have auto_key")
	}
	targets, _ := store.ListAIModelTargets(ctx, svc.ID)
	if len(targets) != 2 {
		t.Fatalf("m1 targets = %+v", targets)
	}
	st, _ := store.GetSettings(ctx)
	if !st.AutoServiceModelBackfillV1 {
		t.Fatal("backfill marker not set")
	}
	if err := store.DeleteServiceModel(ctx, svc.ID); err != nil {
		t.Fatalf("delete backfilled service: %v", err)
	}
	created2, err := store.BackfillAutoServiceModels(ctx)
	if err != nil || created2 != 0 {
		t.Fatalf("second backfill = (%d, %v), want (0, nil)", created2, err)
	}
	if _, err := store.GetServiceModelByNameKey(ctx, "legacy-m1"); err == nil {
		t.Fatal("backfill resurrected a deleted service model")
	}
}

func TestBackfillSkipsManualNameConflict(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	if err := store.CreateServiceModel(ctx, &model.AIModel{Name: "legacy/m1", Enabled: true, RoutingStrategy: "simple-shuffle"}); err != nil {
		t.Fatalf("create manual service: %v", err)
	}
	m := newTestProviderModel("m1")
	m.Provider = "legacy"
	if err := store.CreateProviderModel(ctx, m); err != nil {
		t.Fatalf("create legacy model: %v", err)
	}
	if _, err := store.BackfillAutoServiceModels(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "legacy-m1")
	if err != nil || svc.AutoKey != nil {
		t.Fatalf("manual service changed = %+v err=%v", svc, err)
	}
	targets, _ := store.ListAIModelTargets(ctx, svc.ID)
	if len(targets) != 0 {
		t.Fatalf("manual service got auto targets: %+v", targets)
	}
}

// TestPreviewAutoEnsure 固定只读预演与 ensure 同口径：缺组返回未找到；未创建时返回 Created 与组内全部行；
// 既有自动实例只补缺失边；同名手工实例返回 Skipped，且全程不写库。
func TestPreviewAutoEnsure(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	if _, err := store.PreviewAutoEnsure(ctx, "prev", "missing"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing group err = %v, want gorm.ErrRecordNotFound", err)
	}

	rows := []*model.AIModel{
		{Provider: "prev", ModelID: "m", ModelName: "M", URL: "https://up/v1",
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
		{Provider: "prev", ModelID: "m", ModelName: "M", URL: "https://up/v1",
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
	}
	for _, row := range rows {
		if err := store.CreateProviderModel(ctx, row); err != nil {
			t.Fatalf("create provider model: %v", err)
		}
	}
	res, err := store.PreviewAutoEnsure(ctx, "prev", "m")
	if err != nil {
		t.Fatalf("PreviewAutoEnsure: %v", err)
	}
	if !res.Created || res.Skipped || res.ServiceModel != nil || len(res.CreatedTargets) != 2 {
		t.Fatalf("preview new group = %+v, want created with 2 targets", res)
	}
	if services, _ := store.ListServiceModels(ctx); len(services) != 0 {
		t.Fatalf("preview persisted service models: %+v", services)
	}

	ensured, err := store.EnsureAutoServiceModelForGroup(ctx, "prev", "m")
	if err != nil || !ensured.Created || ensured.ServiceModel == nil {
		t.Fatalf("EnsureAutoServiceModelForGroup = (%+v, %v)", ensured, err)
	}
	third := &model.AIModel{Provider: "prev", ModelID: "m", ModelName: "M", URL: "https://up/v1",
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(ctx, third); err != nil {
		t.Fatalf("create third variant: %v", err)
	}
	res, err = store.PreviewAutoEnsure(ctx, "prev", "m")
	if err != nil {
		t.Fatalf("PreviewAutoEnsure existing: %v", err)
	}
	if res.Created || res.Skipped || res.ServiceModel == nil ||
		res.ServiceModel.ID != ensured.ServiceModel.ID ||
		len(res.CreatedTargets) != 1 || res.CreatedTargets[0] != third.ID {
		t.Fatalf("preview existing group = %+v, want only third target", res)
	}
	targets, _ := store.ListAIModelTargets(ctx, ensured.ServiceModel.ID)
	if len(targets) != 2 {
		t.Fatalf("preview persisted targets: %+v", targets)
	}

	manual := &model.AIModel{
		Name: "manual/m", Enabled: true,
		RoutingStrategy: "decision", RoutingStrategyArgs: `{"decision_model_id":1}`,
	}
	if err := store.CreateServiceModel(ctx, manual); err != nil {
		t.Fatalf("create manual service model: %v", err)
	}
	conflict := &model.AIModel{Provider: "manual", ModelID: "m", ModelName: "M", URL: "https://up/v1",
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(ctx, conflict); err != nil {
		t.Fatalf("create conflict provider model: %v", err)
	}
	res, err = store.PreviewAutoEnsure(ctx, "manual", "m")
	if err != nil {
		t.Fatalf("PreviewAutoEnsure conflict: %v", err)
	}
	if !res.Skipped || res.Created || res.ServiceModel != nil || len(res.CreatedTargets) != 0 {
		t.Fatalf("preview conflict = %+v, want skipped", res)
	}
	if got, err := store.GetServiceModelByNameKey(ctx, "manual-m"); err != nil || got.ID != manual.ID {
		t.Fatalf("manual service changed = %+v err=%v", got, err)
	}
	targets, _ = store.ListAIModelTargets(ctx, manual.ID)
	if len(targets) != 0 {
		t.Fatalf("manual service got targets: %+v", targets)
	}
}

// autoTargetIDs 返回 service model 下全部自动候选边的上游 ID 集合。
func autoTargetIDs(t *testing.T, store *model.Store, serviceModelID uint) map[uint]bool {
	t.Helper()
	targets, err := store.ListAIModelTargets(testCtx(), serviceModelID)
	if err != nil {
		t.Fatalf("ListAIModelTargets(%d): %v", serviceModelID, err)
	}
	out := make(map[uint]bool, len(targets))
	for _, tg := range targets {
		if !tg.AutoCreated {
			t.Fatalf("target %+v should be auto_created", tg)
		}
		out[tg.UpstreamID] = true
	}
	return out
}

func assertIDs(t *testing.T, label string, got map[uint]bool, want ...uint) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("%s = %v, want %v", label, got, want)
		}
	}
}

// TestRenameMultiVariantGroupKeepsOldAutoModelAndAttachesDestination 覆盖多行模型组重命名其中一行：
// 旧组仍保留原自动实例并挂剩余行；重命名行脱旧实例自动边后挂到目的地自动实例。
func TestRenameMultiVariantGroupKeepsOldAutoModelAndAttachesDestination(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{
		{Provider: "old", ModelID: "m1", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
		{Provider: "old", ModelID: "m1", ModelName: "M", URL: "https://up/v1", CredentialID: 2,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
	}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create old group: %v", err)
	}
	oldSvc, err := store.GetServiceModelByNameKey(ctx, "old-m1")
	if err != nil {
		t.Fatalf("get old auto service: %v", err)
	}
	if _, err := store.UpdateProviderModel(ctx, rows[0].ID,
		map[string]any{"provider": "dest", "model_id": "m2"}); err != nil {
		t.Fatalf("rename row: %v", err)
	}

	gotOld, err := store.GetServiceModel(ctx, oldSvc.ID)
	if err != nil {
		t.Fatalf("reload old auto service: %v", err)
	}
	if gotOld.Name != "old/m1" || gotOld.AutoKey == nil ||
		*gotOld.AutoKey != model.AutoServiceModelKey("old", "m1") {
		t.Fatalf("old auto service changed = %+v", gotOld)
	}
	assertIDs(t, "old auto targets", autoTargetIDs(t, store, oldSvc.ID), rows[1].ID)

	destSvc, err := store.GetServiceModelByNameKey(ctx, "dest-m2")
	if err != nil {
		t.Fatalf("get destination auto service: %v", err)
	}
	if destSvc.AutoKey == nil || *destSvc.AutoKey != model.AutoServiceModelKey("dest", "m2") {
		t.Fatalf("destination auto service = %+v", destSvc)
	}
	assertIDs(t, "destination auto targets", autoTargetIDs(t, store, destSvc.ID), rows[0].ID)

	list, err := store.ListServiceModels(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("service models = %+v err=%v, want 2", list, err)
	}
}

// TestRenameLastRowMigratesAutoKeyAndAttachesExistingDestinationRows 覆盖最后一行重命名：
// 旧实例 auto_key 迁到新组合（名称/实例/已有边保留），并为既有目的地行补挂自动边。
func TestRenameLastRowMigratesAutoKeyAndAttachesExistingDestinationRows(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	destRows := []*model.AIModel{
		{Provider: "dest", ModelID: "m2", ModelName: "M", URL: "https://up/v1", CredentialID: 2,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
		{Provider: "dest", ModelID: "m2", ModelName: "M", URL: "https://up/v1", CredentialID: 3,
			ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true},
	}
	for _, row := range destRows {
		if err := store.CreateProviderModel(ctx, row); err != nil {
			t.Fatalf("create pre-existing destination row: %v", err)
		}
	}
	rows := []model.AIModel{{Provider: "old", ModelID: "m1", ModelName: "M", URL: "https://up/v1",
		CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create old group: %v", err)
	}
	oldSvc, _ := store.GetServiceModelByNameKey(ctx, "old-m1")

	updated, err := store.UpdateProviderModel(ctx, rows[0].ID,
		map[string]any{"provider": "dest", "model_id": "m2"})
	if err != nil {
		t.Fatalf("rename row: %v", err)
	}
	if updated.Provider != "dest" || updated.ModelID != "m2" {
		t.Fatalf("updated row = %+v", updated)
	}
	got, err := store.GetServiceModel(ctx, oldSvc.ID)
	if err != nil {
		t.Fatalf("reload migrated auto service: %v", err)
	}
	if got.Name != "old/m1" || got.AutoKey == nil ||
		*got.AutoKey != model.AutoServiceModelKey("dest", "m2") {
		t.Fatalf("migrated auto service = %+v", got)
	}
	assertIDs(t, "migrated auto targets", autoTargetIDs(t, store, oldSvc.ID),
		rows[0].ID, destRows[0].ID, destRows[1].ID)
	list, err := store.ListServiceModels(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("service models = %+v err=%v, want 1 (migrated instance only)", list, err)
	}
}

// TestRenameLastRowWithDestinationKeyClashAttachesDestinationAndRetainsOld 覆盖目的地 auto_key 已被占用：
// 不覆盖目的地实例，旧实例保留旧 auto_key 与名称；本行脱旧实例自动边后挂到目的地自动实例。
func TestRenameLastRowWithDestinationKeyClashAttachesDestinationAndRetainsOld(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	destRows := []model.AIModel{{Provider: "dest", ModelID: "m2", ModelName: "M", URL: "https://up/v1",
		CredentialID: 2, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}}
	if err := store.CreateProviderModelGroup(ctx, destRows, nil); err != nil {
		t.Fatalf("create destination group: %v", err)
	}
	destSvc, _ := store.GetServiceModelByNameKey(ctx, "dest-m2")
	oldRows := []model.AIModel{{Provider: "old", ModelID: "m1", ModelName: "M", URL: "https://up/v1",
		CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}}
	if err := store.CreateProviderModelGroup(ctx, oldRows, nil); err != nil {
		t.Fatalf("create old group: %v", err)
	}
	oldSvc, _ := store.GetServiceModelByNameKey(ctx, "old-m1")

	if _, err := store.UpdateProviderModel(ctx, oldRows[0].ID,
		map[string]any{"provider": "dest", "model_id": "m2"}); err != nil {
		t.Fatalf("rename row: %v", err)
	}
	gotOld, err := store.GetServiceModel(ctx, oldSvc.ID)
	if err != nil {
		t.Fatalf("reload old auto service: %v", err)
	}
	if gotOld.Name != "old/m1" || gotOld.AutoKey == nil ||
		*gotOld.AutoKey != model.AutoServiceModelKey("old", "m1") {
		t.Fatalf("old auto service should be retained unmigrated: %+v", gotOld)
	}
	if ids := autoTargetIDs(t, store, oldSvc.ID); len(ids) != 0 {
		t.Fatalf("old auto service should lose the renamed row edge, got %v", ids)
	}
	gotDest, err := store.GetServiceModel(ctx, destSvc.ID)
	if err != nil {
		t.Fatalf("reload destination auto service: %v", err)
	}
	if gotDest.AutoKey == nil || *gotDest.AutoKey != model.AutoServiceModelKey("dest", "m2") {
		t.Fatalf("destination auto service rewritten = %+v", gotDest)
	}
	assertIDs(t, "destination auto targets", autoTargetIDs(t, store, destSvc.ID),
		destRows[0].ID, oldRows[0].ID)
	list, err := store.ListServiceModels(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("service models = %+v err=%v, want 2", list, err)
	}
}

// TestRenameWithoutOldAutoServiceModelOnlyEnsuresDestination 覆盖旧身份没有自动实例：
// 只 ensure 目的地组（这里新建目的地自动实例并挂上组内全部行）。
func TestRenameWithoutOldAutoServiceModelOnlyEnsuresDestination(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	destRow := &model.AIModel{Provider: "dest", ModelID: "m2", ModelName: "M", URL: "https://up/v1",
		CredentialID: 2, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(ctx, destRow); err != nil {
		t.Fatalf("create destination row: %v", err)
	}
	oldRow := &model.AIModel{Provider: "old", ModelID: "m1", ModelName: "M", URL: "https://up/v1",
		CredentialID: 1, ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(ctx, oldRow); err != nil {
		t.Fatalf("create old row: %v", err)
	}

	if _, err := store.UpdateProviderModel(ctx, oldRow.ID,
		map[string]any{"provider": "dest", "model_id": "m2"}); err != nil {
		t.Fatalf("rename row: %v", err)
	}
	destSvc, err := store.GetServiceModelByNameKey(ctx, "dest-m2")
	if err != nil {
		t.Fatalf("destination auto service not created: %v", err)
	}
	if destSvc.AutoKey == nil || *destSvc.AutoKey != model.AutoServiceModelKey("dest", "m2") {
		t.Fatalf("destination auto service = %+v", destSvc)
	}
	assertIDs(t, "destination auto targets", autoTargetIDs(t, store, destSvc.ID),
		oldRow.ID, destRow.ID)
	if list, _ := store.ListServiceModels(ctx); len(list) != 1 {
		t.Fatalf("service models = %+v, want 1", list)
	}
}

// TestConcurrentCreateProviderModelWithAutoServiceModelSameGroup 覆盖同一 (provider, model_id)
// 并发创建两行：组级写锁 + SQLite busy 重试后两行都挂到唯一自动实例的 auto_created 边上。
// MySQL 上冲突回读使用锁定当前读（见 ensureAutoServiceModelsTx），唯一索引仍作最终仲裁。
func TestConcurrentCreateProviderModelWithAutoServiceModelSameGroup(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	const n = 2
	models := make([]*model.AIModel, n)
	for i := range models {
		models[i] = &model.AIModel{
			Provider: "conc", ModelID: "m", ModelName: "M", URL: "https://up/v1",
			CredentialID: uint(i + 1), ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := range models {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = store.CreateProviderModelWithAutoServiceModel(ctx, models[i], nil)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent create %d: %v", i, err)
		}
	}
	list, err := store.ListProviderModels(ctx)
	if err != nil || len(list) != n {
		t.Fatalf("provider models = %+v err=%v, want %d", list, err, n)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "conc-m")
	if err != nil {
		t.Fatalf("get auto service model: %v", err)
	}
	if svc.AutoKey == nil || *svc.AutoKey != model.AutoServiceModelKey("conc", "m") {
		t.Fatalf("auto service model = %+v", svc)
	}
	services, err := store.ListServiceModels(ctx)
	if err != nil || len(services) != 1 {
		t.Fatalf("service models = %+v err=%v, want exactly 1", services, err)
	}
	ids := autoTargetIDs(t, store, svc.ID)
	if len(ids) != n {
		t.Fatalf("auto targets = %v, want %d rows attached", ids, n)
	}
	for _, m := range models {
		if !ids[m.ID] {
			t.Fatalf("provider model %d missing auto target edge: %v", m.ID, ids)
		}
	}
}

// TestDeleteProviderModelCascadeRemovesDependentRows 断言级联删除自动下游模型时，连带清理
// 它的密钥绑定、密钥级模型限流与 scope=model 护栏绑定（与 DeleteServiceModel 同口径）。
func TestDeleteProviderModelCascadeRemovesDependentRows(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	owner := mustCreateUser(t, store, "cascade-auto-owner")
	rows := []model.AIModel{{
		Provider: "dep", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "dep-m")
	if err != nil {
		t.Fatalf("get auto service: %v", err)
	}
	key, _ := newAPIKey(t, owner.ID)
	if err := store.CreateAPIKeyWithServiceModelsAndRateLimits(ctx, key, []uint{svc.ID},
		[]model.APIKeyModelRateLimit{{ServiceModelID: svc.ID, RPMLimit: 10, TPMLimit: 100}}); err != nil {
		t.Fatalf("create key with bindings and rate limits: %v", err)
	}
	guardrail := mustCreateGuardrail(t, store, "cascade-auto-guard")
	if err := store.ReplaceGuardrailBindings(ctx, guardrail.ID, []model.GuardrailBinding{
		{GuardrailID: guardrail.ID, Scope: model.GuardrailScopeModel, TargetID: svc.ID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace guardrail bindings: %v", err)
	}

	if err := store.DeleteProviderModel(ctx, rows[0].ID); err != nil {
		t.Fatalf("DeleteProviderModel: %v", err)
	}
	if _, err := store.GetServiceModel(ctx, svc.ID); err == nil {
		t.Fatal("empty auto service model should be cascade-deleted")
	}
	boundIDs, err := store.ListServiceModelIDsByOwner(ctx, owner.ID)
	if err != nil {
		t.Fatalf("list service model ids by owner: %v", err)
	}
	if len(boundIDs) != 0 {
		t.Errorf("api_key_service_models still references cascade-deleted service model: %v", boundIDs)
	}
	rateLimits, err := store.ListAPIKeyModelRateLimits(ctx, key.ID)
	if err != nil {
		t.Fatalf("list rate limits: %v", err)
	}
	if len(rateLimits) != 0 {
		t.Errorf("api_key_model_rate_limits survived cascade: %+v", rateLimits)
	}
	bindings, err := store.ListGuardrailBindings(ctx, guardrail.ID)
	if err != nil {
		t.Fatalf("list guardrail bindings: %v", err)
	}
	if len(bindings) != 0 {
		t.Errorf("scope=model guardrail binding survived cascade: %+v", bindings)
	}
}

func TestDeleteAIModelTargetCascadesEmptyAutoServiceModel(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	rows := []model.AIModel{{
		Provider: "p", ModelID: "m", ModelName: "M", URL: "https://up/v1", CredentialID: 1,
		ProtocolType: model.ModelTypeOpenAI, QuotaDay: -1, Enabled: true,
	}}
	if err := store.CreateProviderModelGroup(ctx, rows, nil); err != nil {
		t.Fatalf("create group: %v", err)
	}
	svc, err := store.GetServiceModelByNameKey(ctx, "p-m")
	if err != nil {
		t.Fatalf("get auto service: %v", err)
	}
	targets, err := store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets = %+v err=%v", targets, err)
	}
	deletedID, err := store.DeleteAIModelTarget(ctx, targets[0].ID)
	if err != nil {
		t.Fatalf("DeleteAIModelTarget: %v", err)
	}
	if deletedID != svc.ID {
		t.Fatalf("cascade-deleted service model id = %d, want %d", deletedID, svc.ID)
	}
	if _, err := store.GetServiceModel(ctx, svc.ID); err == nil {
		t.Fatal("empty auto service model should be cascade-deleted")
	}
}
