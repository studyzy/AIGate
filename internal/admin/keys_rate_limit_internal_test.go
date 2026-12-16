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

package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"aigate/internal/model"
)

// TestResolveModelRateLimitMaps_LookupFailure 覆盖下游名查询的「真故障」：
// 已取消的 context 不是 record-not-found，必须传播成 500 而不是误导性的 400。
// httptest+SQLite 夹具无法在服务端的 handler 里注入 DB 故障，故用同包白盒直接驱动 handler。
func TestResolveModelRateLimitMaps_LookupFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	store, err := model.Open(model.DBTypeSQLite, path)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/admin/keys", strings.NewReader(
		`{"name":"k","user_id":1,"model_rpm_limit":{"svc-a":1}}`,
	)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleCreateKey(store)(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body: %s", w.Code, w.Body.String())
	}
	if msg := w.Body.String(); strings.Contains(msg, "unknown service model") ||
		!strings.Contains(msg, "internal server error") {
		t.Errorf("server failure misreported as validation error: %s", msg)
	}
}
