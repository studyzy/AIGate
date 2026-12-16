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

// 白盒单测：background 任务在 logUsage 之前提前终止时，兜底路径必须忽略 transferred，
// 全额退回密钥与上游两份 TPM 预留（设计 §5.4d 异常终止由兜底路径结算）。

package proxy

import (
	"path/filepath"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/ratelimit"
)

func TestRateLimitState_BackgroundEarlyReturnForceRefunds(t *testing.T) {
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "rl-background.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &Handler{store: store}
	if err := h.SetResponseBackgroundTimeout(time.Minute); err != nil {
		t.Fatalf("set background timeout: %v", err)
	}

	lim := ratelimit.NewMemory()
	keyScope := ratelimit.Scope{Kind: ratelimit.TPM, Key: "test:bg:key:tpm", Limit: 2000, Class: rateLimitClassKey}
	upScope := ratelimit.Scope{Kind: ratelimit.TPM, Key: "test:bg:up:tpm", Limit: 2000, Class: rateLimitClassUpstream}
	for _, scope := range []ratelimit.Scope{keyScope, upScope} {
		if d := reserveForTest(t, lim, scope, 1025); !d.Allowed {
			t.Fatalf("seed %s = %+v, want allowed", scope.Key, d)
		}
	}
	// 模拟准入 + background 上游占用后交由后台任务结算的状态。
	st := &rateLimitState{limiter: lim, reserved: 1025}
	st.setKey(&rateLimitLease{scopes: []ratelimit.Scope{keyScope}, reserved: 1025})
	st.setUpstream(&rateLimitLease{scopes: []ratelimit.Scope{upScope}, reserved: 1025, providerModelID: 9})
	st.transfer()
	bg := &responsesBackgroundRequest{
		key:       &model.APIKey{ID: 3},
		resolved:  &model.Resolved{ProviderModelID: 9},
		state:     &responsesStatefulInput{},
		respID:    "resp_gone",
		rateLimit: st,
	}

	// 行不存在：闸门二提前返回，根本不发起上游请求、也不经过 logUsage 结算点。
	h.runResponseBackground(bg)

	// 两份预留必须都被退回（整窗 2000 重新可用）；transferred 不该挡住后台兜底。
	for _, scope := range []ratelimit.Scope{keyScope, upScope} {
		if d := reserveForTest(t, lim, scope, 2000); !d.Allowed {
			t.Errorf("bucket %s still holds a reservation: %+v", scope.Key, d)
		}
	}
}
