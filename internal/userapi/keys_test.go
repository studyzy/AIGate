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

package userapi_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 响应结构（仅本文件使用）
// ---------------------------------------------------------------------------

type idResp struct {
	ID uint `json:"id"`
}

// keyBindingResp 是密钥绑定的下游模型视图（只表达可见性）。
type keyBindingResp struct {
	ServiceModelID uint   `json:"service_model_id"`
	Name           string `json:"name"`
	NameKey        string `json:"name_key"`
	DisplayName    string `json:"display_name"`
	Enabled        bool   `json:"enabled"`
}

type userKeyResp struct {
	ID               uint             `json:"id"`
	Name             string           `json:"name"`
	UserID           uint             `json:"user_id"`
	GroupID          uint             `json:"group_id"`
	ProxyTokenPrefix string           `json:"proxy_token_prefix"`
	MaxTokens        int              `json:"max_tokens"`
	Enabled          bool             `json:"enabled"`
	Bindings         []keyBindingResp `json:"bindings"`
	Token            string           `json:"token"`
}

type userKeyListResp struct {
	Keys []userKeyResp `json:"keys"`
}

type okBodyResp struct {
	OK bool `json:"ok"`
}

type errBodyResp struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// ---------------------------------------------------------------------------
// 夹具
// ---------------------------------------------------------------------------

// seedServiceModelViaAPI 经管理面创建下游模型（对外名 = 上游 model_id）并返回行 ID。
// 用户面的模型范围按「下游模型」收敛，因此夹具直接产下游名。
func seedServiceModelViaAPI(t *testing.T, srv *httptest.Server, adminToken, name string) uint {
	t.Helper()
	status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models", adminToken, map[string]any{
		"name":                  name,
		"routing_strategy":      "decision",
		"routing_strategy_args": `{"decision_model_id":1}`,
	})
	assertStatus(t, status, http.StatusCreated, body)
	return mustDecode[idResp](t, body).ID
}

// seedAdminKeyForUser 经管理面为该用户建一把绑定指定下游模型的密钥
// （绕过自助口径，用于准备「已获批模型」）。
func seedAdminKeyForUser(t *testing.T, srv *httptest.Server, adminToken string, ownerID, serviceModelID uint) userKeyResp {
	t.Helper()
	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", adminToken, map[string]any{
		"name":     "seed-key",
		"user_id":  ownerID,
		"bindings": []map[string]any{{"service_model_id": serviceModelID}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	return mustDecode[userKeyResp](t, body)
}

// createSelfKey 以用户身份创建一把绑定指定下游模型的密钥。
func createSelfKey(t *testing.T, srv *httptest.Server, userToken string, serviceModelIDs ...uint) (int, []byte) {
	t.Helper()
	bindings := make([]map[string]any, 0, len(serviceModelIDs))
	for _, id := range serviceModelIDs {
		bindings = append(bindings, map[string]any{"service_model_id": id})
	}
	return doRequest(t, srv, http.MethodPost, "/api/user/keys", userToken, map[string]any{
		"name":     "self-key",
		"bindings": bindings,
	})
}

// setUserKeyLimit 经管理面设置 user_key_limit。
func setUserKeyLimit(t *testing.T, srv *httptest.Server, adminToken string, limit int) {
	t.Helper()
	status, body := doRequest(t, srv, http.MethodPut, "/admin/settings", adminToken, map[string]any{
		"user_key_limit": limit,
	})
	assertStatus(t, status, http.StatusOK, body)
}

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// TestUserKeys_CreateAndList 覆盖创建成功（模型取自既有密钥绑定）、响应形状、一次性明文与列表不回显明文。
func TestUserKeys_CreateAndList(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)

	status, body := doRequest(t, srv, http.MethodPost, "/api/user/keys", userToken, map[string]any{
		"name":       "my-key",
		"max_tokens": 128,
		"bindings":   []map[string]any{{"service_model_id": m1}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[userKeyResp](t, body)

	if !strings.HasPrefix(created.Token, model.TokenPrefixKey) {
		t.Fatalf("created token should start with %q, got %q", model.TokenPrefixKey, created.Token)
	}
	if created.ProxyTokenPrefix == "" {
		t.Fatalf("created response missing proxy_token_prefix, response: %s", body)
	}
	if created.UserID != uid {
		t.Errorf("user_id: want %d, got %d", uid, created.UserID)
	}
	if created.Name != "my-key" || created.MaxTokens != 128 || !created.Enabled {
		t.Errorf("created response fields mismatch: %+v", created)
	}
	if len(created.Bindings) != 1 || created.Bindings[0].ServiceModelID != m1 ||
		created.Bindings[0].Name != "uk-m1" {
		t.Errorf("binding view mismatch: %+v", created.Bindings)
	}

	t.Run("list contains only own keys and no plaintext", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodGet, "/api/user/keys", userToken, nil)
		assertStatus(t, status, http.StatusOK, body)
		if bytes.Contains(body, []byte(created.Token)) {
			t.Fatalf("list echoed plaintext token, response: %s", body)
		}
		list := mustDecode[userKeyListResp](t, body)
		if len(list.Keys) != 2 {
			t.Fatalf("list: want 2 (seeded + self-service), got %d", len(list.Keys))
		}
		for i := range list.Keys {
			if list.Keys[i].UserID != uid {
				t.Errorf("list[%d] contains another owner's key: %+v", i, list.Keys[i])
			}
			if list.Keys[i].Token != "" {
				t.Errorf("list[%d] should not contain plaintext token", i)
			}
			if len(list.Keys[i].Bindings) != 1 {
				t.Errorf("list[%d] should contain binding view: %+v", i, list.Keys[i].Bindings)
			}
		}
	})

	t.Run("detail contains bindings without plaintext", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodGet, "/api/user/keys/"+itoa(created.ID), userToken, nil)
		assertStatus(t, status, http.StatusOK, body)
		got := mustDecode[userKeyResp](t, body)
		if got.Token != "" {
			t.Errorf("detail should not contain plaintext token, got %q", got.Token)
		}
		if got.ID != created.ID || len(got.Bindings) != 1 || got.Bindings[0].ServiceModelID != m1 {
			t.Errorf("detail mismatch: %+v", got)
		}
	})
}

// TestUserKeys_ModelScopeRejections 覆盖模型范围收敛：无任何获批模型 → 400；引用集合外模型 → 400。
func TestUserKeys_ModelScopeRejections(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	m2 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m2")

	t.Run("no approved models", func(t *testing.T) {
		status, body := createSelfKey(t, srv, userToken, m1)
		assertStatus(t, status, http.StatusBadRequest, body)
		if msg := mustDecode[errBodyResp](t, body).Error.Message; !strings.Contains(msg, "no available models") {
			t.Errorf("400 message should tell to contact an admin, got %q", msg)
		}
	})

	t.Run("reference model outside allowed set", func(t *testing.T) {
		seedAdminKeyForUser(t, srv, adminToken, uid, m1) // 获批集合 = {m1}

		status, body := createSelfKey(t, srv, userToken, m2)
		assertStatus(t, status, http.StatusBadRequest, body)
		if msg := mustDecode[errBodyResp](t, body).Error.Message; !strings.Contains(msg, "model not available") {
			t.Errorf("400 message should say model unavailable, got %q", msg)
		}

		// 获批模型仍可创建；失败的那次未落库。
		status, body = createSelfKey(t, srv, userToken, m1)
		assertStatus(t, status, http.StatusCreated, body)
	})
}

// TestUserKeys_KeyLimit 覆盖 settings.user_key_limit：默认放行、超限 400、0 = 不限。
func TestUserKeys_KeyLimit(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	seedAdminKeyForUser(t, srv, adminToken, uid, m1) // 已有 1 把

	// 默认上限 5：放行（1 → 2）。
	status, body := createSelfKey(t, srv, userToken, m1)
	assertStatus(t, status, http.StatusCreated, body)

	// 上限 1：已达上限（2 >= 1）→ 400 且提示上限值。
	setUserKeyLimit(t, srv, adminToken, 1)
	status, body = createSelfKey(t, srv, userToken, m1)
	assertStatus(t, status, http.StatusBadRequest, body)
	if msg := mustDecode[errBodyResp](t, body).Error.Message; !strings.Contains(msg, "key limit reached (limit 1)") {
		t.Errorf("400 message should mention the limit, got %q", msg)
	}

	// 上限 0：不限，放行。
	setUserKeyLimit(t, srv, adminToken, 0)
	status, body = createSelfKey(t, srv, userToken, m1)
	assertStatus(t, status, http.StatusCreated, body)

	// 上限对 admin 代创建（/admin/keys）不生效。
	setUserKeyLimit(t, srv, adminToken, 1)
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)
}

// TestUserKeys_CrossOwnerIsolation 覆盖行级隔离：越权访问他人密钥一律 404 且不产生修改。
func TestUserKeys_CrossOwnerIsolation(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid1, token1 := seedUser(t, store, "u1", model.RoleUser, 0, true)
	uid2, token2 := seedUser(t, store, "u2", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	k1 := seedAdminKeyForUser(t, srv, adminToken, uid1, m1)

	path := "/api/user/keys/" + itoa(k1.ID)
	requests := []struct {
		method string
		body   any
	}{
		{http.MethodGet, nil},
		{http.MethodPut, map[string]any{"name": "hacked"}},
		{http.MethodDelete, nil},
		{http.MethodPost, nil}, // rotate 见下（路径不同）
	}
	for _, req := range requests {
		p := path
		if req.method == http.MethodPost {
			p = path + "/rotate"
		}
		status, body := doRequest(t, srv, req.method, p, token2, req.body)
		if status != http.StatusNotFound {
			t.Errorf("%s %s cross-owner access: want 404, got %d, response: %s", req.method, p, status, body)
		}
	}

	// 即便显式传他人 user_id（user 角色被忽略）仍 404。
	status, body := doRequest(t, srv, http.MethodGet, path+"?user_id="+itoa(uid1), token2, nil)
	if status != http.StatusNotFound {
		t.Errorf("user role passing another user_id: want 404, got %d, response: %s", status, body)
	}

	// 属主本人仍可访问，且未被越权请求改动。
	status, body = doRequest(t, srv, http.MethodGet, path, token1, nil)
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[userKeyResp](t, body)
	if got.Name != "seed-key" {
		t.Errorf("key mutated by cross-owner request, name = %q", got.Name)
	}

	// 列表按属主隔离。
	for _, tc := range []struct {
		token string
		owner uint
		want  int
	}{{token1, uid1, 1}, {token2, uid2, 0}} {
		status, body := doRequest(t, srv, http.MethodGet, "/api/user/keys", tc.token, nil)
		assertStatus(t, status, http.StatusOK, body)
		list := mustDecode[userKeyListResp](t, body)
		if len(list.Keys) != tc.want {
			t.Errorf("token(owner=%d) list: want %d, got: %+v", tc.owner, tc.want, list.Keys)
		}
		for i := range list.Keys {
			if list.Keys[i].UserID != tc.owner {
				t.Errorf("token(owner=%d) list[%d] contains another owner's key: %+v", tc.owner, i, list.Keys[i])
			}
		}
	}
}

// TestUserKeys_UpdateRotateDelete 覆盖局部更新、绑定整体替换（含范围校验）、rotate 失效旧 token、删除。
func TestUserKeys_UpdateRotateDelete(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	m2 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m2")
	m3 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m3")
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)
	seedAdminKeyForUser(t, srv, adminToken, uid, m2) // 获批集合 = {m1, m2}

	status, body := createSelfKey(t, srv, userToken, m1)
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[userKeyResp](t, body)
	path := "/api/user/keys/" + itoa(created.ID)

	t.Run("partial scalar field update", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodPut, path, userToken, map[string]any{
			"name": "renamed", "max_tokens": 512, "enabled": false,
		})
		assertStatus(t, status, http.StatusOK, body)
		got := mustDecode[userKeyResp](t, body)
		if got.Name != "renamed" || got.MaxTokens != 512 || got.Enabled {
			t.Errorf("scalar update mismatch: %+v", got)
		}
		if len(got.Bindings) != 1 || got.Bindings[0].ServiceModelID != m1 {
			t.Errorf("bindings should not change when bindings omitted: %+v", got.Bindings)
		}
	})

	t.Run("bindings fully replaced", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodPut, path, userToken, map[string]any{
			"bindings": []map[string]any{{"service_model_id": m2}},
		})
		assertStatus(t, status, http.StatusOK, body)
		got := mustDecode[userKeyResp](t, body)
		if len(got.Bindings) != 1 || got.Bindings[0].ServiceModelID != m2 {
			t.Fatalf("bindings after replace mismatch: %+v", got.Bindings)
		}
	})

	t.Run("out-of-scope model binding 400 and original bindings unchanged", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodPut, path, userToken, map[string]any{
			"bindings": []map[string]any{{"service_model_id": m3}},
		})
		assertStatus(t, status, http.StatusBadRequest, body)

		status, body = doRequest(t, srv, http.MethodGet, path, userToken, nil)
		assertStatus(t, status, http.StatusOK, body)
		if got := mustDecode[userKeyResp](t, body); len(got.Bindings) != 1 || got.Bindings[0].ServiceModelID != m2 {
			t.Errorf("rejected replace should not change bindings: %+v", got.Bindings)
		}
	})

	t.Run("rotate invalidates old token", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodPost, path+"/rotate", userToken, nil)
		assertStatus(t, status, http.StatusOK, body)
		rotated := mustDecode[userKeyResp](t, body)
		if !strings.HasPrefix(rotated.Token, model.TokenPrefixKey) || rotated.Token == created.Token {
			t.Fatalf("rotate should return a new sk- plaintext, got %q", rotated.Token)
		}
		if _, err := store.GetAPIKeyByTokenHash(context.Background(), model.HashToken(created.Token)); !model.IsNotFound(
			err,
		) {
			t.Errorf("old token should be invalidated, got err=%v", err)
		}
		key, err := store.GetAPIKeyByTokenHash(context.Background(), model.HashToken(rotated.Token))
		if err != nil || key.ID != created.ID {
			t.Fatalf("new token should resolve to key %d, got (%+v, %v)", created.ID, key, err)
		}
	})

	t.Run("query after delete returns 404", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodDelete, path, userToken, nil)
		assertStatus(t, status, http.StatusOK, body)
		if !mustDecode[okBodyResp](t, body).OK {
			t.Errorf("delete response: want ok=true, response: %s", body)
		}
		status, body = doRequest(t, srv, http.MethodGet, path, userToken, nil)
		assertStatus(t, status, http.StatusNotFound, body)
	})

	t.Run("invalid id returns 400", func(t *testing.T) {
		status, body := doRequest(t, srv, http.MethodGet, "/api/user/keys/abc", userToken, nil)
		assertStatus(t, status, http.StatusBadRequest, body)
	})
}

// TestUserKeys_AdminTargetsUser 覆盖 admin 用 ?user_id= 代管：可创建/列出/读取指定用户密钥，
// 不指定 user_id 时按自己名下处理（他人 id → 404）。
func TestUserKeys_AdminTargetsUser(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, _ := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)

	// admin 指定 user_id 创建。
	status, body := doRequest(t, srv, http.MethodPost, "/api/user/keys?user_id="+itoa(uid), adminToken, map[string]any{
		"name":     "admin-made",
		"bindings": []map[string]any{{"service_model_id": m1}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[userKeyResp](t, body)
	if created.UserID != uid {
		t.Errorf("admin-created user_id: want %d, got %d", uid, created.UserID)
	}

	// admin 指定 user_id 列出与读取。
	status, body = doRequest(t, srv, http.MethodGet, "/api/user/keys?user_id="+itoa(uid), adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	if list := mustDecode[userKeyListResp](t, body); len(list.Keys) != 2 {
		t.Errorf("admin list: want 2, got %+v", list.Keys)
	}
	status, body = doRequest(
		t,
		srv,
		http.MethodGet,
		"/api/user/keys/"+itoa(created.ID)+"?user_id="+itoa(uid),
		adminToken,
		nil,
	)
	assertStatus(t, status, http.StatusOK, body)

	// admin 不指定 user_id：目标为自己，访问他人密钥 id → 404。
	status, body = doRequest(t, srv, http.MethodGet, "/api/user/keys/"+itoa(created.ID), adminToken, nil)
	if status != http.StatusNotFound {
		t.Errorf("admin without user_id accessing another's key: want 404, got %d, response: %s", status, body)
	}

	// 非法 user_id → 400。
	status, body = doRequest(t, srv, http.MethodGet, "/api/user/keys?user_id=abc", adminToken, nil)
	assertStatus(t, status, http.StatusBadRequest, body)

	// 不存在的 user_id → 404。
	status, body = doRequest(t, srv, http.MethodGet, "/api/user/keys?user_id=999999", adminToken, nil)
	assertStatus(t, status, http.StatusNotFound, body)
}

// TestUserKeys_RequiresAuth 覆盖用户面鉴权：无 token 一律 401。
func TestUserKeys_RequiresAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	requests := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/user/keys"},
		{http.MethodGet, "/api/user/keys"},
		{http.MethodGet, "/api/user/keys/1"},
		{http.MethodPut, "/api/user/keys/1"},
		{http.MethodDelete, "/api/user/keys/1"},
		{http.MethodPost, "/api/user/keys/1/rotate"},
	}
	for _, req := range requests {
		status, body := doRequest(t, srv, req.method, req.path, "", nil)
		if status != http.StatusUnauthorized {
			t.Errorf("%s %s: want 401, got %d, response: %s", req.method, req.path, status, body)
		}
	}
}

// TestUserKeyBindingsUseServiceModelIDs 钉住密钥绑定的字段名与语义：绑定用
// `service_model_id`（下游模型），响应按下游模型视图回显；字段名不同的绑定项不被
// 识别，因此只带未声明字段的请求不会静默绑到别的模型上。
func TestUserKeyBindingsUseServiceModelIDs(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)

	status, body := doRequest(t, srv, http.MethodPost, "/api/user/keys", userToken, map[string]any{
		"name":     "svc-binding",
		"bindings": []map[string]any{{"service_model_id": m1}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[userKeyResp](t, body)
	if len(created.Bindings) != 1 || created.Bindings[0].ServiceModelID != m1 {
		t.Fatalf("bindings should echo service_model_id: %+v", created.Bindings)
	}
	if created.Bindings[0].NameKey == "" {
		t.Errorf("binding view should carry the downstream name_key: %+v", created.Bindings[0])
	}

	// 未声明的绑定字段不被识别：服务端看不到显式 service_model_id，绑定项为零值，
	// 由自助接口的通配前置检查以 403 拒绝，不会静默绑到别的模型上。
	status, body = doRequest(t, srv, http.MethodPost, "/api/user/keys", userToken, map[string]any{
		"name":     "unknown-field-binding",
		"bindings": []map[string]any{{"model_id": m1}},
	})
	assertStatus(t, status, http.StatusForbidden, body)
}

// TestUserModelScopeFromServiceModels 钉住「用户可绑定的模型集合 = 该用户名下所有
// 已有密钥绑定的下游模型并集」：两把各自只绑一个下游模型的既有密钥，能让用户自建
// 密钥同时绑定两者；集合外的下游模型仍被拒。
func TestUserModelScopeFromServiceModels(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m1")
	m2 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m2")
	m3 := seedServiceModelViaAPI(t, srv, adminToken, "uk-m3")
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)
	seedAdminKeyForUser(t, srv, adminToken, uid, m2) // 并集 = {m1, m2}，没有任何一把同时绑两者

	status, body := createSelfKey(t, srv, userToken, m1, m2)
	assertStatus(t, status, http.StatusCreated, body)
	got := mustDecode[userKeyResp](t, body)
	if len(got.Bindings) != 2 {
		t.Fatalf("self key should bind the union {m1,m2}, got %+v", got.Bindings)
	}
	seen := map[uint]bool{}
	for _, b := range got.Bindings {
		seen[b.ServiceModelID] = true
	}
	if !seen[m1] || !seen[m2] {
		t.Fatalf("bindings = %+v, want m1=%d and m2=%d", got.Bindings, m1, m2)
	}

	status, body = createSelfKey(t, srv, userToken, m3)
	assertStatus(t, status, http.StatusBadRequest, body)
}

// TestUserKeyWildcardDoesNotExpandScope 钉住用户级范围裁决 B：管理员建的通配密钥
// 只在响应中只读回显 0 项，不扩散自助可绑定的模型并集；空绑定集合也不得静默提权。
func TestUserKeyWildcardDoesNotExpandScope(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-wild-m1")
	m2 := seedServiceModelViaAPI(t, srv, adminToken, "uk-wild-m2")
	wildcard := seedAdminKeyForUser(t, srv, adminToken, uid, 0) // 通配哨兵
	seedAdminKeyForUser(t, srv, adminToken, uid, m1)            // 显式绑定并集 = {m1}

	status, body := doRequest(t, srv, http.MethodGet, "/api/user/keys", userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[userKeyListResp](t, body)
	if len(list.Keys) != 2 {
		t.Fatalf("key list = %+v, want the wildcard key and the m1 key", list.Keys)
	}
	var sawAllModels bool
	for _, k := range list.Keys {
		if k.ID != wildcard.ID {
			continue
		}
		for _, b := range k.Bindings {
			if b.ServiceModelID == 0 {
				sawAllModels = true
			}
		}
	}
	if !sawAllModels {
		t.Fatalf("wildcard key bindings = %+v, want the read-only service_model_id 0 item", list.Keys)
	}

	status, body = createSelfKey(t, srv, userToken, m2)
	assertStatus(t, status, http.StatusBadRequest, body)
	if msg := mustDecode[errBodyResp](t, body).Error.Message; msg != "model not available for this user" {
		t.Fatalf("error = %q, want model not available for this user", msg)
	}

	// 空绑定集合仍表示不可调用任何模型，不会被当成通配项提权。
	status, body = createSelfKey(t, srv, userToken)
	assertStatus(t, status, http.StatusCreated, body)
	if got := mustDecode[userKeyResp](t, body); len(got.Bindings) != 0 {
		t.Fatalf("empty bindings = %+v, want no bindings", got.Bindings)
	}
}

// TestUserKeyNoAvailableModelsUnchanged 覆盖「用户只有一把通配密钥」时自助建密钥
// 仍明确返回无可用模型，而不是因通配哨兵被误当作获批范围而放行。
func TestUserKeyNoAvailableModelsUnchanged(t *testing.T) {
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	m1 := seedServiceModelViaAPI(t, srv, adminToken, "uk-only-wild-m1")
	seedAdminKeyForUser(t, srv, adminToken, uid, 0)

	for _, tc := range []struct {
		name string
		ids  []uint
	}{
		{"explicit binding", []uint{m1}},
		{"empty bindings", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := createSelfKey(t, srv, userToken, tc.ids...)
			assertStatus(t, status, http.StatusBadRequest, body)
			if msg := mustDecode[errBodyResp](t, body).Error.Message; msg != "no available models, please contact an administrator" {
				t.Fatalf("error = %q, want no available models, please contact an administrator", msg)
			}
		})
	}
}
