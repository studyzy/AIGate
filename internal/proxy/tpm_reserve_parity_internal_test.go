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

package proxy

// 白盒单测：钉住「路由策略 TPM 预过滤」与「限流准入强制」使用同一预留量。
// 覆盖输出预留导致的旧公式低估、以及密钥/密钥模型/候选上限封顶；用真实内存限流器
// 在边界两侧验证 filterByUpstreamLimits 与 Reserve 的放行/拒绝完全一致。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/ratelimit"
)

func newParityStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "tpm-parity.db"))
	if err != nil {
		t.Fatalf("open parity store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate parity store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestRoutingTPMReserveMatchesAdmissionAndFilterBoundaries(t *testing.T) {
	store := newParityStore(t)
	ctx := context.Background()
	body := map[string]any{
		"messages":   []any{map[string]any{"role": "user", "content": "hello tpm parity"}},
		"max_tokens": float64(2048),
	}
	estInput := estimateInputTokens(body)
	uncapped := estInput + 2048

	cases := []struct {
		name       string
		keyTPM     int
		rowTPM     int
		candidates []model.Candidate
		// boundaryCandidateID 是用于验证过滤/限流边界的目标候选（TPMLimit=10000）。
		boundaryCandidateID uint
		wantReserve         int64
	}{
		{
			name: "output reserve exposes old estimated-input under-filter",
			candidates: []model.Candidate{
				{ProviderModelID: 11, TPMLimit: 10000},
			},
			boundaryCandidateID: 11,
			wantReserve:         int64(uncapped),
		},
		{
			name:   "key TPM cap lowers reserve",
			keyTPM: 1500,
			candidates: []model.Candidate{
				{ProviderModelID: 12, TPMLimit: 10000},
			},
			boundaryCandidateID: 12,
			wantReserve:         1500,
		},
		{
			name:   "key model TPM cap lowers reserve",
			rowTPM: 800,
			candidates: []model.Candidate{
				{ProviderModelID: 13, TPMLimit: 10000},
			},
			boundaryCandidateID: 13,
			wantReserve:         800,
		},
		{
			name: "smallest candidate TPM caps reserve",
			candidates: []model.Candidate{
				{ProviderModelID: 14, TPMLimit: 500},
				{ProviderModelID: 15, TPMLimit: 10000},
			},
			boundaryCandidateID: 15,
			wantReserve:         500,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantReserve >= int64(uncapped) && i > 0 {
				t.Fatalf("test case reserve %d must be capped below uncapped %d", tc.wantReserve, uncapped)
			}
			keyID := uint(9000 + i)
			svc := &model.AIModel{
				Name: "parity-svc-" + tc.name, Enabled: true,
				RoutingStrategy: "simple-shuffle", RoutingStrategyArgs: "{}",
			}
			if err := store.CreateServiceModel(ctx, svc); err != nil {
				t.Fatalf("create service model: %v", err)
			}
			if err := store.ReplaceAPIKeyModelRateLimits(ctx, keyID,
				[]model.APIKeyModelRateLimit{{ServiceModelID: svc.ID, TPMLimit: tc.rowTPM}}); err != nil {
				t.Fatalf("set key model rate limit: %v", err)
			}
			key := &model.APIKey{ID: keyID, TPMLimit: tc.keyTPM}
			h := &Handler{store: store, rateLimiter: ratelimit.NewMemory()}

			routed := h.routingTPMReserve(ctx, key, svc.ID, tc.candidates, body, KindChat)
			if routed != tc.wantReserve {
				t.Fatalf("routingTPMReserve = %d, want %d", routed, tc.wantReserve)
			}
			resolved := &model.Resolved{
				ProviderModelID: tc.boundaryCandidateID,
				ServiceModelID:  svc.ID,
				Candidates:      tc.candidates,
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			st, ok := h.admitKeyRateLimit(httptest.NewRecorder(), r, key, resolved, body, KindChat)
			if !ok || st == nil {
				t.Fatalf("admitKeyRateLimit = (%+v, %v), want allowed", st, ok)
			}
			if admitted := st.reserve(); admitted != routed {
				t.Fatalf("admission reserve = %d, routing reserve = %d, want equal", admitted, routed)
			}

			// 旧公式只按估算输入判断：在 used+estInput 恰等于上限时它仍保留候选，
			// 而按真实预留量（输入估算 + 输出预留）该候选会被过滤/拒绝。
			if i == 0 {
				oldUsed := int64(10000 - estInput)
				if oldUsed+int64(estInput) > 10000 {
					t.Fatalf("old formula boundary setup invalid: %d+%d > 10000", oldUsed, estInput)
				}
				kept := filterByUpstreamLimits(tc.candidates,
					map[uint]CandidateRuntime{tc.boundaryCandidateID: {TPM: oldUsed}},
					int(tc.wantReserve))
				if len(kept) != 0 {
					t.Fatalf("new reserve must filter at old estimated-input boundary, got %v", candidateIDs(kept))
				}
			}

			// 过滤与真实限流器在同一 TPM 边界两侧必须一致。
			limit := 10000
			candidate := model.Candidate{ProviderModelID: tc.boundaryCandidateID, TPMLimit: limit}
			scope := ratelimit.Scope{
				Kind: ratelimit.TPM, Key: upstreamTPMKey(tc.boundaryCandidateID),
				Limit: limit, Class: rateLimitClassUpstream,
			}
			atBoundary := int64(limit) - routed
			for _, used := range []int64{atBoundary, atBoundary + 1} {
				runtime := map[uint]CandidateRuntime{
					tc.boundaryCandidateID: {TPM: used},
				}
				filtered := filterByUpstreamLimits([]model.Candidate{candidate}, runtime, int(routed))
				filterAllowed := len(filtered) == 1

				lim := ratelimit.NewMemory()
				if d, err := lim.Reserve(ctx, []ratelimit.Scope{scope}, int(used), time.Now()); err != nil || !d.Allowed {
					t.Fatalf("seed limiter used=%d = (%+v, %v)", used, d, err)
				}
				d, err := lim.Reserve(ctx, []ratelimit.Scope{scope}, int(routed), time.Now())
				if err != nil {
					t.Fatalf("reserve limiter used=%d: %v", used, err)
				}
				if filterAllowed != d.Allowed {
					t.Fatalf("parity mismatch at used=%d: filter allowed=%v, limiter allowed=%v",
						used, filterAllowed, d.Allowed)
				}
			}
		})
	}
}

func TestDefaultRequestShapeReserveUsesOutputReserve(t *testing.T) {
	body := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	}
	shape := requestShape(body)
	want := estimateInputTokens(body) + defaultOutputReserve
	if shape.TPMReserveTokens != want {
		t.Fatalf("requestShape TPMReserveTokens = %d, want %d", shape.TPMReserveTokens, want)
	}
}
