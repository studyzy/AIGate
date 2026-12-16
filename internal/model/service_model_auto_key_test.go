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
	"strings"
	"testing"

	"aigate/internal/model"
)

func TestServiceModelTargetAutoCreatedPersists(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	svc := mustCreateServiceModel(t, store, "svc-a")
	pm := mustCreateProviderModel(t, store, "up-a")

	tgt := &model.ServiceModelTarget{
		ServiceModelID:  svc.ID,
		ProviderModelID: pm.ID,
		Scope:           model.RouterScopeGlobal,
		Priority:        0,
		Enabled:         true,
		AutoCreated:     true,
	}
	if err := store.CreateServiceModelTarget(ctx, tgt); err != nil {
		t.Fatalf("create target: %v", err)
	}
	rows, err := store.ListServiceModelTargets(ctx, svc.ID)
	if err != nil || len(rows) != 1 || !rows[0].AutoCreated {
		t.Fatalf("targets = %+v err=%v", rows, err)
	}
}

func TestServiceModelAutoKeyNullableAndUnique(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	// 手工实例 auto_key 为 NULL，多个 NULL 不冲突。
	if err := store.CreateServiceModel(ctx, &model.ServiceModel{Name: "manual-a", Enabled: true, RoutingStrategy: "decision"}); err != nil {
		t.Fatalf("manual-a: %v", err)
	}
	if err := store.CreateServiceModel(ctx, &model.ServiceModel{Name: "manual-b", Enabled: true, RoutingStrategy: "decision"}); err != nil {
		t.Fatalf("manual-b: %v", err)
	}
	key := strings.Repeat("a", 64)
	if err := store.CreateServiceModel(ctx, &model.ServiceModel{Name: "auto-a", Enabled: true, RoutingStrategy: "simple-shuffle", AutoKey: &key}); err != nil {
		t.Fatalf("auto-a: %v", err)
	}
	if err := store.CreateServiceModel(ctx, &model.ServiceModel{Name: "auto-b", Enabled: true, RoutingStrategy: "simple-shuffle", AutoKey: &key}); err == nil {
		t.Fatal("duplicate auto_key should be rejected")
	}
}

func TestSettingsAutoServiceModelBackfillFlag(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	st, err := store.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if st.AutoServiceModelBackfillV1 {
		t.Fatal("backfill flag must default false")
	}
	updated, err := store.UpdateSettings(ctx, map[string]any{"auto_service_model_backfill_v1": true})
	if err != nil || !updated.AutoServiceModelBackfillV1 {
		t.Fatalf("UpdateSettings = %+v err=%v", updated, err)
	}
}
