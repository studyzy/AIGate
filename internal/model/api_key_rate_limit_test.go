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
	"testing"

	"gorm.io/gorm"

	"aigate/internal/model"
)

// readRateLimitRows 经第二条连接直读限流表，绕过 Store 的筛选口径做落库断言。
func readRateLimitRows(t *testing.T, db *gorm.DB) []model.APIKeyModelRateLimit {
	t.Helper()
	var rows []model.APIKeyModelRateLimit
	if err := db.Table("api_key_model_rate_limits").Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("read api_key_model_rate_limits: %v", err)
	}
	return rows
}

// TestAPIKeyModelRateLimit_TableName 钉住显式表名，避免 GORM 默认复数化与 init.sql 漂移。
func TestAPIKeyModelRateLimit_TableName(t *testing.T) {
	if got := (model.APIKeyModelRateLimit{}).TableName(); got != "api_key_model_rate_limits" {
		t.Errorf("TableName() = %q, want api_key_model_rate_limits", got)
	}
}

// TestAPIKeyModelRateLimit_ReplaceAndLookup 覆盖整体替换、单行/列表/批量查询与清空。
func TestAPIKeyModelRateLimit_ReplaceAndLookup(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	first := mustCreateServiceModel(t, store, "rate-first")
	second := mustCreateServiceModel(t, store, "rate-second")
	key, _ := mustCreateAPIKey(t, store, 1, first.ID, second.ID)
	otherKey, _ := mustCreateAPIKey(t, store, 2, first.ID)

	// 故意乱序、且把 APIKeyID 塞错，验证覆盖入参 keyID 与列表定序。
	rows := []model.APIKeyModelRateLimit{
		{APIKeyID: 999999, ServiceModelID: second.ID, RPMLimit: 6, TPMLimit: 600},
		{APIKeyID: 999999, ServiceModelID: first.ID, RPMLimit: 3, TPMLimit: 300},
	}
	if err := store.ReplaceAPIKeyModelRateLimits(ctx, key.ID, rows); err != nil {
		t.Fatalf("ReplaceAPIKeyModelRateLimits: %v", err)
	}
	if err := store.ReplaceAPIKeyModelRateLimits(ctx, otherKey.ID, []model.APIKeyModelRateLimit{
		{ServiceModelID: first.ID, RPMLimit: 9, TPMLimit: 900},
	}); err != nil {
		t.Fatalf("ReplaceAPIKeyModelRateLimits(other): %v", err)
	}

	got, err := store.GetAPIKeyModelRateLimit(ctx, key.ID, first.ID)
	if err != nil {
		t.Fatalf("GetAPIKeyModelRateLimit: %v", err)
	}
	if got == nil || got.APIKeyID != key.ID || got.ServiceModelID != first.ID ||
		got.RPMLimit != 3 || got.TPMLimit != 300 {
		t.Errorf("GetAPIKeyModelRateLimit = %+v, want key %d / svc %d / 3 / 300", got, key.ID, first.ID)
	}
	missing, err := store.GetAPIKeyModelRateLimit(ctx, key.ID, 999999)
	if err != nil || missing != nil {
		t.Errorf("GetAPIKeyModelRateLimit(missing) = (%+v, %v), want (nil, nil)", missing, err)
	}

	list, err := store.ListAPIKeyModelRateLimits(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListAPIKeyModelRateLimits: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListAPIKeyModelRateLimits len = %d, want 2", len(list))
	}
	if list[0].ServiceModelID != first.ID || list[0].RPMLimit != 3 || list[0].TPMLimit != 300 ||
		list[1].ServiceModelID != second.ID || list[1].RPMLimit != 6 || list[1].TPMLimit != 600 {
		t.Errorf("ListAPIKeyModelRateLimits = %+v, want ascending service_model_id with original values", list)
	}

	byKeys, err := store.ListAPIKeyModelRateLimitsByKeyIDs(ctx, []uint{key.ID, otherKey.ID})
	if err != nil {
		t.Fatalf("ListAPIKeyModelRateLimitsByKeyIDs: %v", err)
	}
	if len(byKeys[key.ID]) != 2 || len(byKeys[otherKey.ID]) != 1 {
		t.Errorf("ByKeyIDs groups = %+v, want 2 rows for key %d and 1 for key %d", byKeys, key.ID, otherKey.ID)
	}
	if byKeys[otherKey.ID][0].RPMLimit != 9 || byKeys[otherKey.ID][0].TPMLimit != 900 {
		t.Errorf("other key rows = %+v, want 9 / 900", byKeys[otherKey.ID])
	}
	empty, err := store.ListAPIKeyModelRateLimitsByKeyIDs(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("ByKeyIDs(nil) = (%+v, %v), want empty map", empty, err)
	}

	// 用「从库里读出的旧行」再次替换（管理面合并限流配置的真实入参）。
	existing := append([]model.APIKeyModelRateLimit(nil), list...)
	existing[0].RPMLimit = 33
	if err := store.ReplaceAPIKeyModelRateLimits(ctx, key.ID, existing); err != nil {
		t.Fatalf("ReplaceAPIKeyModelRateLimits(existing rows): %v", err)
	}
	replaced, err := store.GetAPIKeyModelRateLimit(ctx, key.ID, first.ID)
	if err != nil || replaced == nil || replaced.RPMLimit != 33 {
		t.Errorf("replace with existing rows = (%+v, %v), want RPMLimit 33", replaced, err)
	}

	// 不存在的下游模型：整次替换连同「删旧」一起回滚。
	if err := store.ReplaceAPIKeyModelRateLimits(ctx, key.ID, []model.APIKeyModelRateLimit{
		{ServiceModelID: 999999, RPMLimit: 1},
	}); err == nil {
		t.Error("ReplaceAPIKeyModelRateLimits(unknown service model) succeeded, want error")
	}
	after, err := store.ListAPIKeyModelRateLimits(ctx, key.ID)
	if err != nil || len(after) != 2 {
		t.Errorf("failed replace should roll back: rows = %+v, err = %v", after, err)
	}

	// 空切片清空。
	if err := store.ReplaceAPIKeyModelRateLimits(ctx, key.ID, nil); err != nil {
		t.Fatalf("ReplaceAPIKeyModelRateLimits(clear): %v", err)
	}
	cleared, err := store.ListAPIKeyModelRateLimits(ctx, key.ID)
	if err != nil || len(cleared) != 0 {
		t.Errorf("after clear = (%+v, %v), want no rows", cleared, err)
	}
	if got, err := store.GetAPIKeyModelRateLimit(ctx, key.ID, first.ID); err != nil || got != nil {
		t.Errorf("GetAPIKeyModelRateLimit after clear = (%+v, %v), want (nil, nil)", got, err)
	}
}

// TestAPIKeyModelRateLimit_DeleteKeyCascade 覆盖删除密钥时同一事务清理限流行。
func TestAPIKeyModelRateLimit_DeleteKeyCascade(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	svc := mustCreateServiceModel(t, store, "cascade-svc")
	key, _ := mustCreateAPIKey(t, store, 1, svc.ID)
	keptKey, _ := mustCreateAPIKey(t, store, 2, svc.ID)
	for _, keyID := range []uint{key.ID, keptKey.ID} {
		if err := store.ReplaceAPIKeyModelRateLimits(ctx, keyID, []model.APIKeyModelRateLimit{
			{ServiceModelID: svc.ID, RPMLimit: 4, TPMLimit: 400},
		}); err != nil {
			t.Fatalf("ReplaceAPIKeyModelRateLimits(%d): %v", keyID, err)
		}
	}

	if err := store.DeleteAPIKey(ctx, key.ID); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}

	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.APIKeyModelRateLimit{}, "api_key_id = ?", key.ID); n != 0 {
		t.Errorf("删除密钥后残留 %d 条限流行", n)
	}
	if n := countRows(t, db, &model.APIKeyModelRateLimit{}, "api_key_id = ?", keptKey.ID); n != 1 {
		t.Errorf("其他密钥的限流行数 = %d, want 1", n)
	}
}

// TestAPIKeyModelRateLimit_DeleteServiceModelCascade 覆盖删除下游模型时清理引用它的限流行。
func TestAPIKeyModelRateLimit_DeleteServiceModelCascade(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	deleted := mustCreateServiceModel(t, store, "cascade-deleted")
	kept := mustCreateServiceModel(t, store, "cascade-kept")
	key, _ := mustCreateAPIKey(t, store, 1, deleted.ID, kept.ID)
	if err := store.ReplaceAPIKeyModelRateLimits(ctx, key.ID, []model.APIKeyModelRateLimit{
		{ServiceModelID: deleted.ID, RPMLimit: 5, TPMLimit: 500},
		{ServiceModelID: kept.ID, RPMLimit: 7, TPMLimit: 700},
	}); err != nil {
		t.Fatalf("ReplaceAPIKeyModelRateLimits: %v", err)
	}

	if err := store.DeleteServiceModel(ctx, deleted.ID); err != nil {
		t.Fatalf("DeleteServiceModel: %v", err)
	}

	db := openReadDB(t, dsn)
	rows := readRateLimitRows(t, db)
	if len(rows) != 1 || rows[0].ServiceModelID != kept.ID {
		t.Errorf("级联后限流行 = %+v, want only the kept service model %d", rows, kept.ID)
	}
	if n := countRows(t, db, &model.APIKeyModelRateLimit{}, "service_model_id = ?", deleted.ID); n != 0 {
		t.Errorf("删除下游模型后残留 %d 条限流行", n)
	}
}

// TestAPIKeyModelRateLimit_DeleteUserCascade 覆盖删用户时裸 SQL 批量删密钥后的限流行清理。
func TestAPIKeyModelRateLimit_DeleteUserCascade(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	svc := mustCreateServiceModel(t, store, "user-cascade-svc")
	owner := mustCreateUser(t, store, "user-cascade-owner")
	keptOwner := mustCreateUser(t, store, "user-cascade-kept-owner")
	key, _ := mustCreateAPIKey(t, store, owner.ID, svc.ID)
	keptKey, _ := mustCreateAPIKey(t, store, keptOwner.ID, svc.ID)
	for _, keyID := range []uint{key.ID, keptKey.ID} {
		if err := store.ReplaceAPIKeyModelRateLimits(ctx, keyID, []model.APIKeyModelRateLimit{
			{ServiceModelID: svc.ID, RPMLimit: 3, TPMLimit: 300},
		}); err != nil {
			t.Fatalf("ReplaceAPIKeyModelRateLimits(%d): %v", keyID, err)
		}
	}

	if err := store.DeleteUser(ctx, owner.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.APIKeyModelRateLimit{}, "api_key_id = ?", key.ID); n != 0 {
		t.Errorf("删除用户后残留 %d 条限流行", n)
	}
	if n := countRows(t, db, &model.APIKeyModelRateLimit{}, "api_key_id = ?", keptKey.ID); n != 1 {
		t.Errorf("其他用户密钥的限流行数 = %d, want 1", n)
	}
}

// TestCreateAPIKeyWithServiceModelsAndRateLimits 覆盖限流行与密钥同事务创建及失败回滚。
func TestCreateAPIKeyWithServiceModelsAndRateLimits(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	svc := mustCreateServiceModel(t, store, "with-rate-limits")

	key, _ := newAPIKey(t, 1)
	if err := store.CreateAPIKeyWithServiceModelsAndRateLimits(
		ctx, key, []uint{svc.ID}, []model.APIKeyModelRateLimit{
			{APIKeyID: 999999, ServiceModelID: svc.ID, RPMLimit: 8, TPMLimit: 800},
		},
	); err != nil {
		t.Fatalf("CreateAPIKeyWithServiceModelsAndRateLimits: %v", err)
	}
	rows, err := store.ListAPIKeyModelRateLimits(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListAPIKeyModelRateLimits: %v", err)
	}
	if len(rows) != 1 || rows[0].APIKeyID != key.ID || rows[0].ServiceModelID != svc.ID ||
		rows[0].RPMLimit != 8 || rows[0].TPMLimit != 800 {
		t.Errorf("created rate limit rows = %+v, want one row for key %d / svc %d / 8 / 800", rows, key.ID, svc.ID)
	}

	// 非法 service_model_id：密钥行与限流行都不落库。
	badKey, plain := newAPIKey(t, 1)
	if err := store.CreateAPIKeyWithServiceModelsAndRateLimits(
		ctx, badKey, []uint{svc.ID}, []model.APIKeyModelRateLimit{
			{ServiceModelID: 999999, RPMLimit: 1},
		},
	); err == nil {
		t.Error("CreateAPIKeyWithServiceModelsAndRateLimits(unknown service model) succeeded, want error")
	}
	db := openReadDB(t, dsn)
	if n := countRows(t, db, &model.APIKey{}, "proxy_token_hash = ?", model.HashToken(plain)); n != 0 {
		t.Errorf("失败创建仍落库 %d 条 api_keys 行", n)
	}
	if n := countRows(t, db, &model.APIKeyModelRateLimit{}, "api_key_id = ?", badKey.ID); n != 0 {
		t.Errorf("失败创建仍落库 %d 条限流行", n)
	}
	if _, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken(plain)); !model.IsNotFound(err) {
		t.Errorf("rejected key should not be persisted: err = %v", err)
	}
}

// TestResolvedCarriesRateLimits 覆盖限流列从 provider_models 传到 Resolved 与 Candidate。
func TestResolvedCarriesRateLimits(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	up := newTestProviderModel("limited-upstream")
	up.RPMLimit = 12
	up.TPMLimit = 12000
	if err := store.CreateProviderModel(ctx, up); err != nil {
		t.Fatalf("CreateProviderModel: %v", err)
	}

	resolved, err := store.ResolveProviderModelByID(ctx, up.ID)
	if err != nil {
		t.Fatalf("ResolveProviderModelByID: %v", err)
	}
	if resolved.RPMLimit != 12 || resolved.TPMLimit != 12000 {
		t.Errorf("Resolved = %+v, want RPMLimit 12 / TPMLimit 12000", resolved)
	}

	svc := mustCreateServiceModel(t, store, "limited-downstream")
	key, _ := mustCreateAPIKey(t, store, 1, svc.ID)
	mustCreateRouteTarget(t, store, svc.ID, up.ID, model.RouterScopeGlobal, 0, 1, true)
	_, candidates, err := store.LookupServiceModel(ctx, key, svc.NameKey)
	if err != nil {
		t.Fatalf("LookupServiceModel: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates len = %d, want 1", len(candidates))
	}
	if candidates[0].RPMLimit != 12 || candidates[0].TPMLimit != 12000 {
		t.Errorf("Candidate = %+v, want RPMLimit 12 / TPMLimit 12000", candidates[0])
	}
}
