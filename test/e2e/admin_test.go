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

//go:build e2e

package e2e

// 管理面用例：模型、凭据、导入、密钥 TTL、配额分组等。当前经真实 HTTP 走 /admin/*，
// 第二阶段统一改为 aigatectl；数据面转发与落库断言仍然真实执行。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// m2PostChatWithHeader 发起非流式对话请求并返回（状态码, 响应头, 响应体）。
func m2PostChatWithHeader(t *testing.T, baseURL, key string, payload map[string]any) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(mustJSON(t, payload)))
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e2eHTTPClient.Do(req)
	if err != nil {
		t.Fatalf("request %s failed: %v", req.URL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	return resp.StatusCode, resp.Header, body
}

// connectivityResult 是连通性探测端点（POST /admin/provider-models/{id}/connectivity）的响应。
type connectivityResult struct {
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
	ErrorKind string `json:"error_kind"`
	Message   string `json:"message"`
}

// importSummaryResponse 是 POST /admin/import 响应中本用例需要的最小字段。
type importSummaryResponse struct {
	DryRun  bool `json:"dry_run"`
	Summary struct {
		Created int `json:"created"`
		Skipped int `json:"skipped"`
		Errors  int `json:"errors"`
	} `json:"summary"`
}

// selfKeyListResponse 是 GET /api/user/keys 的响应。
type selfKeyListResponse struct {
	Keys []struct {
		ID     int64 `json:"id"`
		UserID int64 `json:"user_id"`
	} `json:"keys"`
}

// m3bImportPayload 构造 M3b 的导入载荷（五段业务实体 + 分组 + 用户）。
//
// 处理顺序：groups → users → credentials → provider-models → service-models → targets → keys。
// 引用一律按名字（credential/service_model/provider+model_id），因此这里不需要预知自增 ID。
//
// 注意 decision 是当前唯一已注册的路由策略，且要求 decision_model_id 指向决策协议模型；
// 因此载荷里既有一个 chat 上游（真正转发目标），也有一个决策上游（策略配置用）。
func m3bImportPayload(dryRun bool, upstreamURL string) map[string]any {
	return map[string]any{
		"dry_run": dryRun,
		"user_groups": []map[string]any{
			{"name": "m3b-g", "token_quota_rules": "[]"},
		},
		"users": []map[string]any{
			{"username": "m3b-u", "role": "user", "group": "m3b-g"},
		},
		"credentials": []map[string]any{
			{
				// 与第 1 步手工建的 "m3b-cred" 刻意不同名：同名会被幂等键判为已存在而 skipped，
				// 那样既测不到「凭据被导入」，也会让 created 的计数断言失真。
				"name": "m3b-legacy-cred",
				"secrets": []map[string]any{
					{"key": "Authorization", "value": "sk-legacy-upstream", "location": "header"},
				},
				"enabled": true,
			},
		},
		"provider_models": []map[string]any{ // renamed:asserts-absence
			{
				"provider": "mock", "model_id": "m3b-legacy", "model_name": "m3b-legacy",
				"url": upstreamURL + "/v1", "credential": "m3b-legacy-cred",
				"model_type": "openai-completions", "quota_day": -1, "enabled": true,
			},
			{
				"provider": "mock", "model_id": "m3b-decider", "model_name": "m3b-decider",
				"url": upstreamURL + "/v1", "credential": "m3b-legacy-cred",
				"model_type": "openai-decisions", "quota_day": -1, "enabled": true,
			},
		},
		"service_models": []map[string]any{ // renamed:asserts-absence
			{
				"name": "m3b-legacy", "enabled": true, "routing_strategy": "decision",
				// 站点级决策模型引用：这里填一个不存在的 ID 也能通过（ValidateConfig 只做
				// 必填/未知字段/取值校验，不做表引用检查）。真正转发不经过决策模型，因为
				// 候选集只有一个边，selectCandidate 会直接选它。
				"routing_strategy_args": `{"decision_model_id":1}`,
			},
		},
		"targets": []map[string]any{
			{
				"service_model": "m3b-legacy", "provider": "mock", "model_id": "m3b-legacy",
				"scope": "global", "scope_id": 0, "priority": 0, "enabled": true,
			},
		},
		"keys": []map[string]any{
			{
				"name": "m3b-legacy-key", "user": "m3b-u", "group": "m3b-g", "max_tokens": 0,
				"token":          legacyTokenE2E,
				"service_models": []string{"m3b-legacy"}, // renamed:asserts-absence
			},
		},
	}
}

func TestE2E_Admin_QuotaAndUsage(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	mock := newUpstreamMock(kindOpenAI)
	t.Cleanup(mock.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	// 数据面请求的 model 是下游名：先建上游部署、下游名与关联边，再把它绑到密钥上。
	_, serviceModelID, downstreamName := newDownstream(t, gw.baseURL, openAIModelID, mock.URL()+"/v1",
		"openai-completions", nil)

	var (
		userID   int64
		userTok  string
		limitedG int64
		unlimG   int64
	)

	t.Run("1. create the user and the groups (limited day=5 / explicitly unlimited)", func(t *testing.T) {
		limitedG = m2CreateGroup(t, gw.baseURL, adminAuth, "m2-limited", `[{"mode":"day","limit":5}]`)
		unlimG = m2CreateGroup(t, gw.baseURL, adminAuth, "m2-unlimited", `[]`)

		u := createUser(t, gw.baseURL, "m2-user", limitedG)
		userID, userTok = u.ID, u.Token
		t.Logf("user id=%d, groups limited=%d / unlimited=%d", userID, limitedG, unlimG)
	})

	t.Run(
		"2. limited-group key: the first request is allowed, exceeding the quota returns 429 (with Retry-After)",
		func(t *testing.T) {
			_, key := m2CreateKey(t, gw.baseURL, adminAuth, userID, limitedG, serviceModelID)

			status, _, body := m2PostChatWithHeader(t, gw.baseURL, key, map[string]any{
				"model":    downstreamName,
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			})
			if status != http.StatusOK {
				t.Fatalf("the first request from the limited group expected 200, got %d, response: %s", status, body)
			}

			// 日限 5，本次即将记入 18 tokens；等待异步落库后再发第二次。
			waitFor(t, "the limited-group usage is persisted", usagePollTimeout, func() error {
				var resp struct {
					Total int64 `json:"total"`
				}
				if err := adminQueryJSON(t, gw.baseURL, &resp, "usage", "logs", "--group-id", strconv.FormatInt(limitedG, 10)); err != nil {
					return err
				}
				if resp.Total < 1 {
					return fmt.Errorf("the usage of this group is not persisted yet (total=%d)", resp.Total)
				}
				return nil
			})

			status, header, body := m2PostChatWithHeader(t, gw.baseURL, key, map[string]any{
				"model":    downstreamName,
				"messages": []map[string]string{{"role": "user", "content": "hi again"}},
			})
			if status != http.StatusTooManyRequests {
				t.Fatalf("the exceeding request expected 429, got %d, response: %s", status, body)
			}
			if !bytes.Contains(body, []byte("User token quota exceeded")) {
				t.Errorf("the 429 response should contain %q, response: %s", "User token quota exceeded", body)
			}
			var secs int
			ra := header.Get("Retry-After")
			if _, err := fmt.Sscanf(ra, "%d", &secs); err != nil || secs <= 0 {
				t.Errorf("Retry-After should be a positive number of seconds, got %q (err=%v)", ra, err)
			}
		},
	)

	t.Run("3. keys in the explicitly unlimited group are not affected by the policy", func(t *testing.T) {
		_, key := m2CreateKey(t, gw.baseURL, adminAuth, userID, unlimG, serviceModelID)
		status, _, body := m2PostChatWithHeader(t, gw.baseURL, key, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("the request from the explicitly unlimited group expected 200, got %d, response: %s", status, body)
		}
	})

	t.Run("4. admin usage queries (summary / logs)", func(t *testing.T) {
		waitFor(t, "all usage is persisted", usagePollTimeout, func() error {
			st, b := doRequest(t, http.MethodGet, gw.baseURL+"/admin/usage/logs?page_size=50", adminAuth, nil)
			if st != http.StatusOK {
				return fmt.Errorf("GET /admin/usage/logs returned %d: %s", st, b)
			}
			var resp struct {
				Total int64 `json:"total"`
			}
			if err := json.Unmarshal(b, &resp); err != nil {
				return err
			}
			if resp.Total < 2 {
				return fmt.Errorf("the usage logs have not reached 2 entries yet (total=%d)", resp.Total)
			}
			return nil
		})

		st, b := doRequest(t, http.MethodGet, gw.baseURL+"/admin/usage/summary?group_by=model", adminAuth, nil)
		if st != http.StatusOK {
			t.Fatalf("GET /admin/usage/summary expected 200, got %d, response: %s", st, b)
		}
		var resp struct {
			GroupBy string `json:"group_by"`
			Rows    []struct {
				ProviderModelID int64 `json:"provider_model_id"`
				TotalTokens     int64 `json:"total_tokens"`
				RequestCount    int64 `json:"request_count"`
			} `json:"rows"`
		}
		if err := json.Unmarshal(b, &resp); err != nil {
			t.Fatalf("failed to parse summary response: %v, response: %s", err, b)
		}
		if resp.GroupBy != "model" || len(resp.Rows) == 0 {
			t.Fatalf("summary should be grouped by model and contain rows, got: %+v", resp)
		}
		if resp.Rows[0].TotalTokens <= 0 || resp.Rows[0].RequestCount <= 0 {
			t.Errorf("summary rows should contain a positive token count and request count, got: %+v", resp.Rows[0])
		}
	})

	t.Run("5. user-facing API: identity / quota view / row-level isolation", func(t *testing.T) {
		st, b := doRequest(t, http.MethodGet, gw.baseURL+"/api/user/me", userTok, nil)
		if st != http.StatusOK {
			t.Fatalf("GET /api/user/me expected 200, got %d, response: %s", st, b)
		}
		var me struct {
			ID      int64 `json:"id"`
			GroupID int64 `json:"group_id"`
		}
		if err := json.Unmarshal(b, &me); err != nil || me.ID != userID || me.GroupID != limitedG {
			t.Fatalf("unexpected me response: %+v (err=%v), response: %s", me, err, b)
		}

		// 配额视图：解析组策略（day/5），用量为该用户全部用量（>0）。
		st, b = doRequest(t, http.MethodGet, gw.baseURL+"/api/user/quota", userTok, nil)
		if st != http.StatusOK {
			t.Fatalf("GET /api/user/quota expected 200, got %d, response: %s", st, b)
		}
		var q struct {
			UserID int64 `json:"user_id"`
			Usages []struct {
				Mode   string `json:"mode"`
				Limit  int    `json:"limit"`
				Used   string `json:"used"`
				Active bool   `json:"active"`
			} `json:"usages"`
		}
		if err := json.Unmarshal(b, &q); err != nil {
			t.Fatalf("failed to parse /api/user/quota response: %v, response: %s", err, b)
		}
		if q.UserID != userID || len(q.Usages) != 1 {
			t.Fatalf("unexpected quota view: %+v, response: %s", q, b)
		}
		if u := q.Usages[0]; u.Mode != "day" || u.Limit != 5 || !u.Active {
			t.Errorf("unexpected quota entry: %+v", u)
		}
		used, err := strconv.ParseInt(q.Usages[0].Used, 10, 64)
		if err != nil || used <= 0 {
			t.Errorf("the quota used field should be a positive integer string, got %q (err=%v)", q.Usages[0].Used, err)
		}

		// 行级隔离：user 角色传他人 user_id 被忽略，仍只返回自己的记录。
		// 用量为异步写入，且 ListUsageLogs 的 Count 与 Find 是两条独立 SQL：
		// 必须轮询到 total 与 logs 数组一致且都达到 2 条，避免读到「total 落后于 rows」的中间态。
		var logs struct {
			Total int64 `json:"total"`
			Logs  []struct {
				UserID int64 `json:"user_id"`
			} `json:"logs"`
		}
		waitFor(t, "user-facing usage logs settle (total and rows agree)", usagePollTimeout, func() error {
			st, b := doRequest(
				t,
				http.MethodGet,
				gw.baseURL+"/api/user/usage/logs?user_id=999999&page_size=50",
				userTok,
				nil,
			)
			if st != http.StatusOK {
				return fmt.Errorf("GET /api/user/usage/logs returned %d: %s", st, b)
			}
			if err := json.Unmarshal(b, &logs); err != nil {
				return err
			}
			if logs.Total < 2 || int64(len(logs.Logs)) < 2 || logs.Total != int64(len(logs.Logs)) {
				return fmt.Errorf("usage not settled yet (total=%d rows=%d)", logs.Total, len(logs.Logs))
			}
			return nil
		})
		for i, row := range logs.Logs {
			if row.UserID != userID {
				t.Errorf("the user-facing log entry[%d] contains another user's data, user_id=%d", i, row.UserID)
			}
		}

		// 管理员可显式查询指定用户；同样等异步写入稳定后再断言。
		var adminLogs struct {
			Total int64 `json:"total"`
			Logs  []struct {
				UserID int64 `json:"user_id"`
			} `json:"logs"`
		}
		waitFor(t, "admin usage logs for that user settle", usagePollTimeout, func() error {
			st, b := doRequest(
				t,
				http.MethodGet,
				fmt.Sprintf("%s/api/user/usage/logs?user_id=%d&page_size=50", gw.baseURL, userID),
				adminAuth,
				nil,
			)
			if st != http.StatusOK {
				return fmt.Errorf("GET /api/user/usage/logs returned %d: %s", st, b)
			}
			if err := json.Unmarshal(b, &adminLogs); err != nil {
				return err
			}
			if adminLogs.Total < 2 || int64(len(adminLogs.Logs)) < 2 || adminLogs.Total != int64(len(adminLogs.Logs)) {
				return fmt.Errorf("usage not settled yet (total=%d rows=%d)", adminLogs.Total, len(adminLogs.Logs))
			}
			return nil
		})

		// by-model 固定按模型聚合。
		st, b = doRequest(t, http.MethodGet, gw.baseURL+"/api/user/usage/by-model", userTok, nil)
		if st != http.StatusOK {
			t.Fatalf("GET /api/user/usage/by-model expected 200, got %d, response: %s", st, b)
		}
		var byModel struct {
			GroupBy string `json:"group_by"`
			Rows    []struct {
				TotalTokens int64 `json:"total_tokens"`
			} `json:"rows"`
		}
		if err := json.Unmarshal(b, &byModel); err != nil || byModel.GroupBy != "model" || len(byModel.Rows) == 0 ||
			byModel.Rows[0].TotalTokens <= 0 {
			t.Fatalf("unexpected by-model response: %+v (err=%v), response: %s", byModel, err, b)
		}
	})
}

func TestE2E_Admin_KeyLevelQuota(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	mock := newUpstreamMock(kindOpenAI)
	t.Cleanup(mock.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	_, serviceModelID, downstreamName := newDownstream(t, gw.baseURL, openAIModelID, mock.URL()+"/v1",
		"openai-completions", nil)

	t.Run("6. key-level quota: token_quota_rules on the key -> 429 with Retry-After", func(t *testing.T) {
		// 独立用户（无分组，避免用户级规则干扰），仅密钥级 day=5。
		u := createUser(t, gw.baseURL, "m2-keyquota-user", 0)

		created := createKey(t, gw.baseURL, map[string]any{
			"name": "m2-keyquota", "user_id": u.ID,
			"token_quota_rules": `[{"mode":"day","limit":5}]`,
			"bindings":          []map[string]any{{"service_model_id": serviceModelID}},
		})
		if created.Token == "" {
			t.Fatal("keys create response is missing the one-time plaintext token")
		}

		st, _, b := m2PostChatWithHeader(t, gw.baseURL, created.Token, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if st != http.StatusOK {
			t.Fatalf("the first key-level request expected 200, got %d, response: %s", st, b)
		}
		// 日限 5，本次即将记入 18 tokens；等待该密钥用量异步落库后再发第二次。
		waitFor(t, "the key usage is persisted", usagePollTimeout, func() error {
			st, b := doRequest(
				t,
				http.MethodGet,
				fmt.Sprintf("%s/admin/usage/logs?api_key_id=%d", gw.baseURL, created.ID),
				adminAuth,
				nil,
			)
			if st != http.StatusOK {
				return fmt.Errorf("GET /admin/usage/logs returned %d: %s", st, b)
			}
			var resp struct {
				Total int64 `json:"total"`
			}
			if err := json.Unmarshal(b, &resp); err != nil {
				return err
			}
			if resp.Total < 1 {
				return fmt.Errorf("the key usage is not persisted yet (total=%d)", resp.Total)
			}
			return nil
		})

		st, header, b := m2PostChatWithHeader(t, gw.baseURL, created.Token, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi again"}},
		})
		if st != http.StatusTooManyRequests {
			t.Fatalf("the key-level exceeding request expected 429, got %d, response: %s", st, b)
		}
		if !bytes.Contains(b, []byte("Key token quota exceeded")) {
			t.Errorf("the 429 response should contain %q, response: %s", "Key token quota exceeded", b)
		}
		if ra := header.Get("Retry-After"); ra == "" {
			t.Error("Retry-After should be present on a key-level quota rejection")
		}
	})
}

func TestE2E_Admin_GroupQuotaOverride(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	mock := newUpstreamMock(kindOpenAI)
	t.Cleanup(mock.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	_, serviceModelID, downstreamName := newDownstream(t, gw.baseURL, openAIModelID, mock.URL()+"/v1",
		"openai-completions", nil)

	t.Run("7. group-level global quota override: the group's own rules apply and count per group", func(t *testing.T) {
		// 组 G 显式全局规则（day=5）；站点保持默认不限 → 只有组规则生效。
		g := struct{ ID int64 }{ID: createGroupWith(t, gw.baseURL, "m2-goverride", map[string]any{
			"global_token_quota_rules": `[{"mode":"day","limit":5}]`,
		})}
		var body []byte
		_ = body

		u := createUser(t, gw.baseURL, "m2-goverride-user", g.ID)

		_, key := m2CreateKey(t, gw.baseURL, adminAuth, u.ID, g.ID, serviceModelID)

		st, _, b := m2PostChatWithHeader(t, gw.baseURL, key, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if st != http.StatusOK {
			t.Fatalf("the first request under the group override expected 200, got %d, response: %s", st, b)
		}
		waitFor(t, "the group usage is persisted", usagePollTimeout, func() error {
			st, b := doRequest(
				t,
				http.MethodGet,
				fmt.Sprintf("%s/admin/usage/logs?group_id=%d", gw.baseURL, g.ID),
				adminAuth,
				nil,
			)
			if st != http.StatusOK {
				return fmt.Errorf("GET /admin/usage/logs returned %d: %s", st, b)
			}
			var resp struct {
				Total int64 `json:"total"`
			}
			if err := json.Unmarshal(b, &resp); err != nil {
				return err
			}
			if resp.Total < 1 {
				return fmt.Errorf("the group usage is not persisted yet (total=%d)", resp.Total)
			}
			return nil
		})

		st, _, b = m2PostChatWithHeader(t, gw.baseURL, key, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi again"}},
		})
		if st != http.StatusTooManyRequests {
			t.Fatalf("the group-override exceeding request expected 429, got %d, response: %s", st, b)
		}
		if !bytes.Contains(b, []byte("Global token quota exceeded")) {
			t.Errorf("the 429 response should contain %q, response: %s", "Global token quota exceeded", b)
		}
	})
}

func TestE2E_Admin_CredentialAndImport(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	openAIMock := newUpstreamMock(kindOpenAI)
	t.Cleanup(openAIMock.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	db := openE2EDB(t, dsn)
	waitFor(t, "database reachable", usagePollTimeout, db.Ping)

	var (
		credModelRowID     int64
		credServiceModelID int64
		downModelRowID     int64
		credModelName      string
	)
	const credModelID = "mock-cred-e2e"
	t.Run(
		"1. credential + encrypted storage: forwarding uses the credential secret and stores it as ciphertext",
		func(t *testing.T) {
			credID := m3bCreateCredential(t, gw.baseURL, adminAuth, "m3b-cred", credSecretE2E)
			// 上游鉴权只经 credential_id：模型行不自带任何密钥。
			credModelRowID, credServiceModelID, credModelName = newDownstream(
				t, gw.baseURL, credModelID, openAIMock.URL()+"/v1", "openai-completions",
				map[string]any{"credential_id": credID},
			)

			credKey := createKey(t, gw.baseURL, map[string]any{
				"name": "m3b-cred-key", "user_id": 1,
				"bindings": []map[string]any{{"service_model_id": credServiceModelID}},
			})
			key := credKey
			if key.Token == "" {
				t.Fatal("keys create response is missing the one-time plaintext token")
			}

			// 转发成功，且 mock 收到的是凭据中的 header 密钥。
			status, respBody := postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
				"model":    credModelName,
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			})
			if status != http.StatusOK {
				t.Fatalf(
					"forwarding to a model that references a credential expected 200, got %d, response: %s",
					status,
					respBody,
				)
			}
			got := openAIMock.lastRequest()
			if auth := got.Headers.Get("Authorization"); auth != "Bearer "+credSecretE2E {
				t.Errorf(
					"upstream Authorization expected the credential value %q, got %q",
					"Bearer "+credSecretE2E,
					auth,
				)
			}

			// 直连数据库：凭据落库为密文，且不出现明文。
			var secrets string
			if err := db.QueryRow(`SELECT secrets_json FROM credentials WHERE id = ?`, credID).Scan(&secrets); err != nil {
				t.Fatalf("failed to read credentials.secrets_json directly: %v", err)
			}
			if !strings.HasPrefix(secrets, "enc:v1:") {
				t.Errorf("credentials.secrets_json expected ciphertext with the enc:v1: prefix, got %q", secrets)
			}
			if strings.Contains(secrets, credSecretE2E) {
				t.Errorf("credentials.secrets_json contains plaintext: %q", secrets)
			}

			// ai_model 上根本没有密钥列（双通道删除后密钥只在凭据里）。
			// 直接问 schema 要列清单，比「读到空串」更强：列要是回来了就会红。
			for _, gone := range []string{"api_key", "user_key_required"} { // renamed:asserts-absence
				if tableHasColumn(t, db, "ai_model", gone) {
					t.Errorf("ai_model still carries the removed secret column %q", gone)
				}
			}
		},
	)

	t.Run(
		"2. legacy import: dry run persists nothing, the real run takes effect, a rerun is idempotent, and the imported t"+
			"oken can forward",
		func(t *testing.T) {
			tables := []string{
				"user_groups", "users", "credentials",
				"ai_model", "ai_model_targets", "api_keys",
			}
			before := make(map[string]int, len(tables))
			for _, tb := range tables {
				before[tb] = m3bCount(t, db, tb)
			}

			// 预演：只给计划，不写库。
			status, body := doRequest(t, http.MethodPost, gw.baseURL+"/admin/import", adminAuth,
				mustJSON(t, m3bImportPayload(true, openAIMock.URL())))
			if status != http.StatusOK {
				t.Fatalf("POST /admin/import(dry_run) expected 200, got %d, response: %s", status, body)
			}
			var dry importSummaryResponse
			if err := json.Unmarshal(body, &dry); err != nil {
				t.Fatalf("failed to parse the dry_run response: %v, response: %s", err, body)
			}
			if !dry.DryRun || dry.Summary.Created <= 0 {
				t.Fatalf("dry_run expected created>0, got %+v", dry)
			}
			for _, tb := range tables {
				if got := m3bCount(t, db, tb); got != before[tb] {
					t.Errorf("dry_run should not persist anything: %s row count %d -> %d", tb, before[tb], got)
				}
			}

			// 正式导入：counted 的 6 张表各新建至少一条（groups/users/credentials/ai_model/ai_model_targets/keys）。
			status, body = doRequest(t, http.MethodPost, gw.baseURL+"/admin/import", adminAuth,
				mustJSON(t, m3bImportPayload(false, openAIMock.URL())))
			if status != http.StatusOK {
				t.Fatalf("POST /admin/import expected 200, got %d, response: %s", status, body)
			}
			var real importSummaryResponse
			if err := json.Unmarshal(body, &real); err != nil {
				t.Fatalf("failed to parse the real import response: %v, response: %s", err, body)
			}
			// 显式载荷共 8 条实体：1 分组 + 1 用户 + 1 凭据 + 2 上游 + 1 下游 + 1 边 + 1 密钥；
			// 两个新建上游组各自动创建 1 个路由实例与 1 条候选边（再 4 条）。
			if real.Summary.Created != 12 || real.Summary.Errors != 0 {
				t.Fatalf("the real import expected created=12 errors=0, got %+v", real.Summary)
			}
			for _, tb := range tables {
				if got := m3bCount(t, db, tb); got <= before[tb] {
					t.Errorf(
						"after the real import the row count of %s did not increase: %d -> %d",
						tb,
						before[tb],
						got,
					)
				}
			}

			// 用导入的明文 token 转发成功。
			status, respBody := postChatCompletion(t, gw.baseURL, legacyTokenE2E, map[string]any{
				"model":    "m3b-legacy",
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			})
			if status != http.StatusOK {
				t.Fatalf("forwarding with the imported key expected 200, got %d, response: %s", status, respBody)
			}

			// 重跑：全部跳过、无新建。
			status, body = doRequest(t, http.MethodPost, gw.baseURL+"/admin/import", adminAuth,
				mustJSON(t, m3bImportPayload(false, openAIMock.URL())))
			if status != http.StatusOK {
				t.Fatalf("the repeated import expected 200, got %d, response: %s", status, body)
			}
			var again importSummaryResponse
			if err := json.Unmarshal(body, &again); err != nil {
				t.Fatalf("failed to parse the repeated import response: %v, response: %s", err, body)
			}
			if again.Summary.Created != 0 || again.Summary.Skipped <= 0 {
				t.Errorf("the repeated import expected created=0 skipped>0, got %+v", again.Summary)
			}
		},
	)

	t.Run(
		"3. connectivity: a reachable model returns latency, an unreachable one is classified as network_unreachable",
		func(t *testing.T) {
			var okResp connectivityResult
			adminCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, &okResp,
				"provider-models", "connectivity", "--id", strconv.FormatInt(credModelRowID, 10))
			if !okResp.OK || okResp.LatencyMS < 1 {
				t.Errorf("the reachable model expected ok=true and latency_ms>=1, got %+v", okResp)
			}

			downModelRowID = createModel(t, gw.baseURL, adminAuth, map[string]any{
				"provider":   "mock",
				"model_id":   "mock-down-e2e",
				"model_name": "mock-down-e2e",
				"url":        "http://127.0.0.1:1/v1",
				"model_type": "openai-completions",
				"quota_day":  -1,
				"enabled":    true,
			})
			// 不可达也是 HTTP 200（结论在响应体里），因此 CLI 仍应退出 0 并原样输出该结论。
			var down connectivityResult
			adminCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, &down,
				"provider-models", "connectivity", "--id", strconv.FormatInt(downModelRowID, 10))
			if down.OK || down.ErrorKind != "network_unreachable" {
				t.Errorf("the unreachable model expected ok=false kind=network_unreachable, got %+v", down)
			}
		},
	)

	t.Run("8. usage export (CSV/JSON) and single-key usage trend", func(t *testing.T) {
		// 导出：CSV 表头 + JSON 结构 + 非法格式 400（此时 M3b 已产生多条用量）。
		status, body := doRequest(t, http.MethodGet, gw.baseURL+"/admin/usage/export", adminAuth, nil)
		if status != http.StatusOK {
			t.Fatalf("GET /admin/usage/export expected 200, got %d, response: %s", status, body)
		}
		lines := strings.Split(strings.TrimSpace(string(body)), "\n")
		if len(lines) < 2 || !strings.HasPrefix(lines[0], "id,api_key_id,user_id,group_id") {
			t.Fatalf("unexpected CSV header/first rows: %q", lines[0])
		}
		status, body = doRequest(t, http.MethodGet, gw.baseURL+"/admin/usage/export?format=json", adminAuth, nil)
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"logs"`)) {
			t.Fatalf("GET /admin/usage/export?format=json expected 200 with logs, got %d, response: %s", status, body)
		}
		status, _ = doRequest(t, http.MethodGet, gw.baseURL+"/admin/usage/export?format=xml", adminAuth, nil)
		if status != http.StatusBadRequest {
			t.Fatalf("an invalid export format expected 400, got %d", status)
		}

		// 单密钥趋势：建用户 + 密钥 + 一次真实转发，再按用户 token 查询。
		u := createUser(t, gw.baseURL, "m3b-trend-user", 0)
		trendKeyID, keyTok := m2CreateKey(t, gw.baseURL, adminAuth, u.ID, 0, credServiceModelID)
		status, respBody := postChatCompletion(t, gw.baseURL, keyTok, map[string]any{
			"model":    credModelName,
			"messages": []map[string]string{{"role": "user", "content": "trend"}},
		})
		if status != http.StatusOK {
			t.Fatalf("the trend sample request expected 200, got %d, response: %s", status, respBody)
		}
		// 等用量落库后查询该用户自己的密钥趋势（行级隔离路径）。
		waitFor(t, "the trend usage is persisted", usagePollTimeout, func() error {
			st, b := doRequest(
				t,
				http.MethodGet,
				fmt.Sprintf("%s/admin/usage/logs?user_id=%d", gw.baseURL, u.ID),
				adminAuth,
				nil,
			)
			if st != http.StatusOK {
				return fmt.Errorf("GET /admin/usage/logs returned %d: %s", st, b)
			}
			var resp struct {
				Total int64 `json:"total"`
			}
			if err := json.Unmarshal(b, &resp); err != nil {
				return err
			}
			if resp.Total < 1 {
				return fmt.Errorf("usage not persisted yet (total=%d)", resp.Total)
			}
			return nil
		})
		status, body = doRequest(
			t,
			http.MethodGet,
			fmt.Sprintf("%s/api/user/keys/%d/usage", gw.baseURL, trendKeyID),
			u.Token,
			nil,
		)
		if status != http.StatusOK {
			t.Fatalf("GET /api/user/keys/{id}/usage expected 200, got %d, response: %s", status, body)
		}
		var trend struct {
			KeyID uint `json:"key_id"`
			Rows  []struct {
				TotalTokens int64 `json:"total_tokens"`
			} `json:"rows"`
		}
		if err := json.Unmarshal(body, &trend); err != nil || len(trend.Rows) == 0 || trend.Rows[0].TotalTokens <= 0 {
			t.Fatalf("unexpected trend response: %+v (err=%v), response: %s", trend, err, body)
		}
	})
}

func TestE2E_Admin_KeyTTLAndBindingPromotion(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	openAIMock := newUpstreamMock(kindOpenAI)
	t.Cleanup(openAIMock.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	db := openE2EDB(t, dsn)
	waitFor(t, "database reachable", usagePollTimeout, db.Ping)

	// 本组共享的夹具：一个引用凭据的可用下游名（TTL 用例的绑定目标）。
	credID := m3bCreateCredential(t, gw.baseURL, adminAuth, "m3b-ttl-cred", credSecretE2E)
	_, credServiceModelID, credModelName := newDownstream(
		t, gw.baseURL, "m3b-ttl-model", openAIMock.URL()+"/v1", "openai-completions",
		map[string]any{"credential_id": credID},
	)
	t.Run("5. key TTL: an expired key is rejected and recorded; clearing the TTL restores access", func(t *testing.T) {
		key := createKey(t, gw.baseURL, map[string]any{
			"name": "m3b-ttl-key", "user_id": 1,
			"expires_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			"bindings":   []map[string]any{{"service_model_id": credServiceModelID}},
		})
		if key.Token == "" {
			t.Fatal("keys create response is missing the one-time plaintext token")
		}

		// 数据面：过期密钥按「无效凭据」口径拒绝。
		status, respBody := postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
			"model":    credModelName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusUnauthorized {
			t.Fatalf("an expired key expected 401, got %d, response: %s", status, respBody)
		}

		// 管理面：expires_at 与首次过期观测（expired_at）均已记录。
		var detail struct {
			ExpiresAt *string `json:"expires_at"`
			ExpiredAt *string `json:"expired_at"`
		}
		adminCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, &detail,
			"keys", "get", "--id", strconv.FormatInt(key.ID, 10))
		if detail.ExpiresAt == nil || detail.ExpiredAt == nil {
			t.Fatalf("the admin detail should expose expires_at and expired_at, got %+v", detail)
		}

		// 非法格式 → CLI 退出码 4；显式 null 清除有效期 → 恢复访问。
		code, out, errOut := runCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, cliEnv{adminToken: adminToken},
			"keys", "update", "--id", strconv.FormatInt(key.ID, 10),
			"--data", "@"+cliDataFile(t, "bad-ttl.json", map[string]any{"expires_at": "not-a-timestamp"}))
		cliFailure(t, "keys update with an invalid expires_at", cliExitRemoteFail, code, out, errOut)

		adminCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, nil,
			"keys", "update", "--id", strconv.FormatInt(key.ID, 10),
			"--data", "@"+cliDataFile(t, "clear-ttl.json", map[string]any{"expires_at": nil}))

		status, respBody = postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
			"model":    credModelName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("after clearing the TTL the key should work again, got %d, response: %s", status, respBody)
		}
	})

	// 「删除 primary 后 fallback 提升」这条用例在新契约里没有对象：绑定不再有
	// role / sort_order，密钥只声明「可见哪个下游名」，具体走哪个上游由该下游名的
	// 关联边按 (priority, provider_model_id) 决定。等价的语义改写为：
	//   1) 一个下游名挂两条边，priority 小的先被选中；
	//   2) 被边引用的上游不许删（409 引用保护，避免下游名静默变成「无可用上游」）；
	//   3) 摘掉那条边之后，同一请求改由剩下的边承接。
	t.Run("6. a downstream name follows its edge priority, and a referenced upstream cannot be deleted", func(t *testing.T) {
		_, serviceModelID, downstreamName := newDownstream(
			t, gw.baseURL, "m3b-priority", openAIMock.URL()+"/v1", "openai-completions", nil)
		modelB := createModel(t, gw.baseURL, adminAuth, map[string]any{
			"provider": "mock", "model_id": "m3b-priority-b", "model_name": "m3b-priority-b",
			"url":        openAIMock.URL() + "/v1",
			"model_type": "openai-completions", "quota_day": -1, "enabled": true,
		})
		// 第二条边优先级更大：候选按 (priority, provider_model_id) 排序，它排在后面。
		createTarget(t, gw.baseURL, serviceModelID, modelB, "global", 5)

		key := createKey(t, gw.baseURL, map[string]any{
			"name": "m3b-priority-key", "user_id": 1,
			"bindings": []map[string]any{{"service_model_id": serviceModelID}},
		})
		if key.Token == "" {
			t.Fatal("keys create response is missing the one-time plaintext token")
		}

		upstreamModel := func() any {
			var sent map[string]any
			if err := json.Unmarshal(openAIMock.lastRequest().Body, &sent); err != nil {
				t.Fatalf("failed to parse the recorded upstream body: %v", err)
			}
			return sent["model"]
		}

		// 第一条边（priority=0）先被选中。
		status, respBody := postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("forwarding before detaching expected 200, got %d, response: %s", status, respBody)
		}
		if got := upstreamModel(); got != "m3b-priority" {
			t.Errorf("the first edge should serve the request, upstream model = %v, want m3b-priority", got)
		}

		// 被边引用的上游不许删：删掉会让下游名静默变成「无可用上游」。
		edges := listTargets(t, gw.baseURL, serviceModelID)
		if len(edges) != 2 {
			t.Fatalf("the downstream should carry 2 edges before detaching, got %d: %+v", len(edges), edges)
		}
		firstProviderID := edges[0].ProviderModelID
		delStatus, delBody := doRequest(t, http.MethodDelete,
			fmt.Sprintf("%s/admin/provider-models/%d", gw.baseURL, firstProviderID), adminToken, nil)
		if delStatus != http.StatusConflict {
			t.Fatalf("deleting an upstream referenced by a service model target expected 409, got %d, response: %s",
				delStatus, delBody)
		}

		// 摘掉优先级最高的那条边，同一请求改由剩下的边承接。
		detachTarget(t, gw.baseURL, serviceModelID, firstProviderID)
		status, respBody = postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
			"model":    downstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("forwarding after detaching expected 200, got %d, response: %s", status, respBody)
		}
		if got := upstreamModel(); got != "m3b-priority-b" {
			t.Errorf("the remaining edge should serve the request, upstream model = %v, want m3b-priority-b", got)
		}
	})
}

func TestE2E_Admin_ModelsAndForwardingFixture(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	openAIMock := newUpstreamMock(kindOpenAI)
	t.Cleanup(openAIMock.Close)
	anthropicMock := newUpstreamMock(kindAnthropic)
	t.Cleanup(anthropicMock.Close)

	gw := startGateway(t, bin, dsn)

	var (
		openAIModelRowID        int64
		anthropicModelRowID     int64
		openAIServiceModelID    int64
		anthropicServiceModelID int64
		openAIDownstreamName    string
		anthropicDownstreamName string
		apiKeyPlaintext         string
		apiKeyPrefix            string
	)

	t.Run("1. create two models", func(t *testing.T) {
		// OpenAI 兼容端点的 base url 带 /v1，网关会拼 /chat/completions。
		openAIModelRowID, openAIServiceModelID, openAIDownstreamName = newDownstream(
			t, gw.baseURL, openAIModelID, openAIMock.URL()+"/v1", "openai-completions", nil)
		t.Logf("OpenAI-type model row id=%d", openAIModelRowID)

		// Anthropic 端点不带 /v1，网关会拼 /v1/messages。
		anthropicModelRowID, anthropicServiceModelID, anthropicDownstreamName = newDownstream(
			t, gw.baseURL, anthropicModelID, anthropicMock.URL(), "anthropic-messages", nil)
		t.Logf("Anthropic-type model row id=%d", anthropicModelRowID)

		if openAIModelRowID == anthropicModelRowID {
			t.Errorf("the two models should get different ids, both got %d", openAIModelRowID)
		}
	})

	t.Run("2. create a key bound to the primary/fallback models", func(t *testing.T) {
		resp := createKey(t, gw.baseURL, map[string]any{
			"name":       "e2e",
			"user_id":    1,
			"group_id":   0,
			"max_tokens": 0,
			"bindings": []map[string]any{
				{"service_model_id": openAIServiceModelID},
				{"service_model_id": anthropicServiceModelID},
			},
		})
		if !strings.HasPrefix(resp.Token, "sk-") {
			t.Fatalf("the token returned by key creation should start with sk-, got: %q", resp.Token)
		}
		if resp.ProxyTokenPrefix == "" {
			t.Fatal("key creation response is missing proxy_token_prefix")
		}
		apiKeyPlaintext = resp.Token
		apiKeyPrefix = resp.ProxyTokenPrefix
		t.Logf("key id=%d, proxy_token_prefix=%s", resp.ID, apiKeyPrefix)
	})

	t.Run("3. the key list does not echo the plaintext", func(t *testing.T) {
		if apiKeyPlaintext == "" {
			t.Fatal("the previous step did not obtain the key plaintext, cannot assert non-echo")
		}
		keyListRaw := listKeysRaw(t, gw.baseURL)
		if bytes.Contains(keyListRaw, []byte(apiKeyPlaintext)) {
			t.Fatalf("keys list response echoed the key plaintext, response: %s", keyListRaw)
		}
		if !bytes.Contains(keyListRaw, []byte(apiKeyPrefix)) {
			t.Errorf("keys list response should contain proxy_token_prefix %q, response: %s", apiKeyPrefix, keyListRaw)
		}
	})

	t.Run("4. the model list returns the bound models", func(t *testing.T) {
		status, respBody := doRequest(t, http.MethodGet, gw.baseURL+"/v1/models", apiKeyPlaintext, nil)
		if status != http.StatusOK {
			t.Fatalf("GET /v1/models expected 200, got %d, response: %s", status, respBody)
		}
		// /v1/models 下发的是**下游名**（客户端请求它），不是上游 model_id。
		for _, want := range []string{openAIDownstreamName, anthropicDownstreamName} {
			if !bytes.Contains(respBody, []byte(want)) {
				t.Errorf("GET /v1/models should contain model %q, response: %s", want, respBody)
			}
		}
	})

	t.Run("5. non-streaming forward to an OpenAI-type upstream", func(t *testing.T) {
		status, headers, respBody := m2PostChatWithHeader(t, gw.baseURL, apiKeyPlaintext, map[string]any{
			"model":    openAIDownstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("non-streaming /v1/chat/completions expected 200, got %d, response: %s", status, respBody)
		}

		var resp chatCompletionResponse
		if err := json.Unmarshal(respBody, &resp); err != nil {
			t.Fatalf("failed to parse chat completion response: %v, response: %s", err, respBody)
		}
		if len(resp.Choices) == 0 {
			t.Fatalf("response is missing choices, response: %s", respBody)
		}
		if resp.Choices[0].Message.Content != openAIContent {
			t.Errorf(
				"forwarded content expected %q, got %q (response: %s)",
				openAIContent,
				resp.Choices[0].Message.Content,
				respBody,
			)
		}
		// X-AIGate-Routed-Model 报告的是**实际选中的上游 model_id**，
		// 与请求里的下游名是两条刻意不同的口径（响应体回显由 mock 报文决定，
		// 固定报文没有 model 字段，故这里用响应头断言这条契约）。
		if got := headers.Get("X-AIGate-Routed-Model"); got != openAIModelID {
			t.Errorf("X-AIGate-Routed-Model = %q, want the upstream model id %q", got, openAIModelID)
		}

		got := openAIMock.lastRequest()
		if len(got.Body) == 0 {
			t.Fatal("the OpenAI mock received no request body")
		}
		var upstreamReq struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(got.Body, &upstreamReq); err != nil {
			t.Fatalf(
				"failed to parse the request body received by the OpenAI mock: %v, request body: %s",
				err,
				got.Body,
			)
		}
		// 上游收到的是 ai_model.model_id（部署里的原始模型名）。
		if upstreamReq.Model != openAIModelID {
			t.Errorf(
				"the model received by the upstream should be %q, got %q (request body: %s)",
				openAIModelID,
				upstreamReq.Model,
				got.Body,
			)
		}
	})

	t.Run("6. streaming forward returns SSE chunks", func(t *testing.T) {
		status, respBody := postChatCompletion(t, gw.baseURL, apiKeyPlaintext, map[string]any{
			"model":    openAIDownstreamName,
			"stream":   true,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("streaming /v1/chat/completions expected 200, got %d, response: %s", status, respBody)
		}
		if !bytes.Contains(respBody, []byte("data:")) {
			t.Errorf("streaming response should contain data: chunks, response: %s", respBody)
		}
		if !bytes.Contains(respBody, []byte("data: [DONE]")) {
			t.Errorf("streaming response should end with data: [DONE], response: %s", respBody)
		}
	})

	t.Run("7. Anthropic path request and response conversion", func(t *testing.T) {
		status, respBody := postChatCompletion(t, gw.baseURL, apiKeyPlaintext, map[string]any{
			"model":    anthropicDownstreamName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("Anthropic path expected 200, got %d, response: %s", status, respBody)
		}

		var resp chatCompletionResponse
		if err := json.Unmarshal(respBody, &resp); err != nil {
			t.Fatalf("failed to parse chat completion response: %v, response: %s", err, respBody)
		}
		if len(resp.Choices) == 0 {
			t.Fatalf("response is missing choices, response: %s", respBody)
		}
		if resp.Choices[0].Message.Content != anthropicContent {
			t.Errorf(
				"forwarded content expected %q, got %q (response: %s)",
				anthropicContent,
				resp.Choices[0].Message.Content,
				respBody,
			)
		}

		got := anthropicMock.lastRequest()
		if len(got.Body) == 0 {
			t.Fatal("the Anthropic mock received no request body")
		}
		if got.Path != "/v1/messages" {
			t.Errorf("the Anthropic upstream path should be /v1/messages, got %q", got.Path)
		}
		var upstreamReq map[string]json.RawMessage
		if err := json.Unmarshal(got.Body, &upstreamReq); err != nil {
			t.Fatalf(
				"failed to parse the request body received by the Anthropic mock: %v, request body: %s",
				err,
				got.Body,
			)
		}
		if _, ok := upstreamReq["messages"]; !ok {
			t.Errorf("the Anthropic request body should contain the messages field, request body: %s", got.Body)
		}
		if _, ok := upstreamReq["max_tokens"]; !ok {
			t.Errorf("the Anthropic request body should contain the max_tokens field, request body: %s", got.Body)
		}
	})

	t.Run("8. authentication failure returns 401", func(t *testing.T) {
		status, respBody := doRequest(t, http.MethodGet, gw.baseURL+"/v1/models", "sk-this-key-does-not-exist", nil)
		if status != http.StatusUnauthorized {
			t.Errorf("accessing /v1/models with an invalid key expected 401, got %d, response: %s", status, respBody)
		}

		status, respBody = doRequest(t, http.MethodGet, gw.baseURL+"/v1/models", "", nil)
		if status != http.StatusUnauthorized {
			t.Errorf("accessing /v1/models without Authorization expected 401, got %d, response: %s", status, respBody)
		}
	})

	t.Run("9. usage is persisted asynchronously", func(t *testing.T) {
		db := openE2EDB(t, dsn)
		waitFor(t, "database reachable", usagePollTimeout, db.Ping)

		waitFor(
			t,
			"llm_usage_logs has at least 3 rows and at least one with total_tokens>0",
			usagePollTimeout,
			func() error {
				var total int
				if err := db.QueryRow(`SELECT COUNT(*) FROM llm_usage_logs`).Scan(&total); err != nil {
					return err
				}
				if total < 3 {
					return fmt.Errorf("currently %d rows, expected >= 3", total)
				}
				var positive int
				if err := db.QueryRow(`SELECT COUNT(*) FROM llm_usage_logs WHERE total_tokens > 0`).Scan(&positive); err != nil {
					return err
				}
				if positive == 0 {
					return fmt.Errorf("no usage log row with total_tokens>0 yet")
				}
				return nil
			},
		)

		waitFor(t, "daily_usage_summaries has at least 1 row with total_tokens>0", usagePollTimeout, func() error {
			var positive int
			if err := db.QueryRow(`SELECT COUNT(*) FROM daily_usage_summaries WHERE total_tokens > ` +
				`0`).Scan(&positive); err != nil {
				return err
			}
			if positive < 1 {
				return fmt.Errorf("currently %d rows with total_tokens>0, expected >= 1", positive)
			}
			return nil
		})

		var (
			model    string
			apiKeyID int64
		)
		err := db.QueryRow(`SELECT model, api_key_id FROM llm_usage_logs WHERE total_tokens > 0 LIMIT 1`).
			Scan(&model, &apiKeyID)
		if err != nil {
			t.Fatalf("failed to sample a usage log row: %v", err)
		}
		if model == "" {
			t.Error("the sampled usage log row has an empty model")
		}
		if apiKeyID == 0 {
			t.Error("the sampled usage log row has api_key_id equal to 0")
		}
	})
}

// m2CreateGroup 经 aigatectl 创建分组，返回分组 id。
func m2CreateGroup(t *testing.T, baseURL, adminAuth, name, rules string) int64 {
	t.Helper()
	payload := map[string]any{"name": name}
	if rules != "" {
		payload["token_quota_rules"] = rules
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	adminCLI(t, requireEnv(t, envCLIBinKey), baseURL, &resp,
		"groups", "create", "--data", "@"+cliDataFile(t, "group.json", payload))
	if resp.ID == 0 {
		t.Fatalf("groups create response is missing id for %q", name)
	}
	return resp.ID
}

// m2CreateKey 经 aigatectl 创建一把绑定下游模型的密钥，返回 (id, 一次性明文 token)。
// serviceModelID 是下游名（ai_model 的 down 行）的 id：绑定只表达可见性，与上游无关。
func m2CreateKey(t *testing.T, baseURL, adminAuth string, ownerID, groupID, serviceModelID int64) (int64, string) {
	t.Helper()
	payload := map[string]any{
		"name":     "m2-key",
		"user_id":  ownerID,
		"group_id": groupID,
		"bindings": []map[string]any{{"service_model_id": serviceModelID}},
	}
	var resp createKeyResponse
	adminCLI(t, requireEnv(t, envCLIBinKey), baseURL, &resp,
		"keys", "create", "--data", "@"+cliDataFile(t, "key.json", payload))
	if resp.Token == "" {
		t.Fatal("keys create response is missing the one-time plaintext token")
	}
	return resp.ID, resp.Token
}

// m3bCreateCredential 经 aigatectl 创建一条 header 密钥凭据，返回凭据 id。
func m3bCreateCredential(t *testing.T, baseURL, adminAuth, name, secret string) int64 {
	t.Helper()
	payload := map[string]any{
		"name": name,
		"secrets": []map[string]any{
			{"key": "Authorization", "value": secret, "location": "header"},
		},
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	adminCLI(t, requireEnv(t, envCLIBinKey), baseURL, &resp,
		"credentials", "create", "--data", "@"+cliDataFile(t, "credential.json", payload))
	if resp.ID == 0 {
		t.Fatal("credentials create response is missing id")
	}
	return resp.ID
}

// m3bCreateSelfKey 以用户身份经 aigatectl self 创建一把绑定指定下游名的密钥，
// 返回退出码、stdout 与 stderr：非 2xx 时 aigatectl 把服务端错误文案写 stderr 并返回退出码 4，
// 调用方据此既能断言退出码也能断言文案。
func m3bCreateSelfKey(t *testing.T, baseURL, userToken string, serviceModelID int64, name string) (int, []byte, []byte) {
	t.Helper()
	payload := map[string]any{
		"name":       name,
		"max_tokens": 0,
		"bindings":   []map[string]any{{"service_model_id": serviceModelID}},
	}
	code, out, errOut := runCLI(t, requireEnv(t, envCLIBinKey), baseURL,
		cliEnv{adminToken: adminToken, userToken: userToken},
		"self", "keys", "create", "--data", "@"+cliDataFile(t, "self-key.json", payload))
	return code, out, errOut
}

// TestE2E_Admin_AutoServiceModelFlow 覆盖「创建上游模型即自动生成路由实例」的端到端链路：
// 新建 provider model 后，GET /admin/service-models 能读到 provider/model_id 且策略默认为
// simple-shuffle；其 targets 恰好 1 条 auto_created=true 的自动候选边，且边上不带 weight
// （权重只存在 ai_model.routing_strategy_args）；随后经该自动路由实例发起的 chat
// 请求成功，写入 routing_strategy_args.weights 后再次请求仍然成功。
func TestE2E_Admin_AutoServiceModelFlow(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	mock := newUpstreamMock(kindOpenAI)
	t.Cleanup(mock.Close)

	gw := startGateway(t, bin, dsn)
	cliBin := cliBinPath(t)

	// provider/model_id 必须唯一：自动路由实例按 (provider, model_id) 归属，复用别的用例的
	// 上游会共享同一个自动实例并累积多条自动候选边，这里要断言「恰好一条」。
	modelID := uniqueServiceModelName("auto-flow")
	providerModelID := createModel(t, gw.baseURL, adminToken, map[string]any{
		"provider":   "mock",
		"model_id":   modelID,
		"model_name": modelID,
		"url":        mock.URL() + "/v1",
		"model_type": "openai-completions",
		"quota_day":  -1,
		"enabled":    true,
	})
	autoName := "mock/" + modelID

	var autoServiceModelID int64
	t.Run("1. creating a provider model auto-creates a simple-shuffle service model named provider/model_id", func(t *testing.T) {
		var list struct {
			ServiceModels []struct {
				ID              int64  `json:"id"`
				Name            string `json:"name"`
				RoutingStrategy string `json:"routing_strategy"`
			} `json:"service_models"` // renamed:asserts-absence
		}
		adminCLI(t, cliBin, gw.baseURL, &list, "service-models", "list")

		matches := 0
		for _, sm := range list.ServiceModels {
			if sm.Name != autoName {
				continue
			}
			matches++
			autoServiceModelID = sm.ID
			if sm.RoutingStrategy != "simple-shuffle" {
				t.Errorf("auto service model %q routing_strategy = %q, want simple-shuffle",
					autoName, sm.RoutingStrategy)
			}
		}
		if matches != 1 {
			t.Fatalf("GET /admin/service-models should contain exactly one %q, got %d", autoName, matches)
		}
	})

	t.Run("2. the auto service model has exactly one auto_created target without weight", func(t *testing.T) {
		if autoServiceModelID == 0 {
			t.Fatal("the previous step did not find the auto-created service model")
		}
		status, body := doRequest(t, http.MethodGet,
			fmt.Sprintf("%s/admin/service-models/%d/targets", gw.baseURL, autoServiceModelID), adminToken, nil)
		if status != http.StatusOK {
			t.Fatalf("GET targets expected 200, got %d, response: %s", status, body)
		}
		var out struct {
			Targets []map[string]json.RawMessage `json:"targets"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("failed to parse targets response: %v, response: %s", err, body)
		}
		if len(out.Targets) != 1 {
			t.Fatalf("the auto service model should have exactly 1 target, got %d, response: %s",
				len(out.Targets), body)
		}
		target := out.Targets[0]
		var gotProviderModelID int64
		if err := json.Unmarshal(target["provider_model_id"], &gotProviderModelID); err != nil {
			t.Fatalf("failed to parse the target provider_model_id: %v, response: %s", err, body)
		}
		if gotProviderModelID != providerModelID {
			t.Errorf("the auto target provider_model_id = %d, want %d", gotProviderModelID, providerModelID)
		}
		var autoCreated bool
		if err := json.Unmarshal(target["auto_created"], &autoCreated); err != nil {
			t.Fatalf("failed to parse the target auto_created: %v, response: %s", err, body)
		}
		if !autoCreated {
			t.Errorf("the auto target should have auto_created=true, response: %s", body)
		}
		// 权重只存在 ai_model.routing_strategy_args 里：候选边不得出现 weight 字段。
		if _, ok := target["weight"]; ok {
			t.Errorf("the auto target must not expose a weight field, response: %s", body)
		}
	})

	if autoServiceModelID == 0 {
		t.Fatal("the auto service model was not found, cannot continue the flow")
	}
	// 密钥只绑定下游名（自动路由实例），与上游无关。
	key := createKey(t, gw.baseURL, map[string]any{
		"name":     "auto-flow-key",
		"user_id":  1,
		"bindings": []map[string]any{{"service_model_id": autoServiceModelID}},
	})
	if key.Token == "" {
		t.Fatal("keys create response is missing the one-time plaintext token")
	}

	chat := func(t *testing.T) {
		t.Helper()
		status, respBody := postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
			"model":    autoName,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		if status != http.StatusOK {
			t.Fatalf("chat through the auto service model expected 200, got %d, response: %s", status, respBody)
		}
		var resp chatCompletionResponse
		if err := json.Unmarshal(respBody, &resp); err != nil {
			t.Fatalf("failed to parse the chat response: %v, response: %s", err, respBody)
		}
		if len(resp.Choices) == 0 || resp.Choices[0].Message.Content != openAIContent {
			t.Errorf("forwarded chat response = %s, want content %q", respBody, openAIContent)
		}
	}

	t.Run("3. a chat request through the auto service model succeeds", func(t *testing.T) {
		chat(t)
		var sent struct {
			Model string `json:"model"`
		}
		got := mock.lastRequest()
		if err := json.Unmarshal(got.Body, &sent); err != nil {
			t.Fatalf("failed to parse the request body received by the mock: %v, body: %s", err, got.Body)
		}
		if sent.Model != modelID {
			t.Errorf("the upstream should receive the provider model id %q, got %q", modelID, sent.Model)
		}
	})

	t.Run("4. weights in routing_strategy_args are accepted and a second chat succeeds", func(t *testing.T) {
		payload := map[string]any{
			"routing_strategy_args": string(mustJSON(t, map[string]any{
				"weights":        map[string]int{strconv.FormatInt(providerModelID, 10): 5},
				"default_weight": 1,
			})),
		}
		var updated struct {
			RoutingStrategy     string `json:"routing_strategy"`
			RoutingStrategyArgs string `json:"routing_strategy_args"`
		}
		adminCLI(t, cliBin, gw.baseURL, &updated,
			"service-models", "update", "--id", strconv.FormatInt(autoServiceModelID, 10),
			"--data", "@"+cliDataFile(t, "auto-flow-weights.json", payload))
		if updated.RoutingStrategy != "simple-shuffle" {
			t.Errorf("routing_strategy after the update = %q, want simple-shuffle", updated.RoutingStrategy)
		}
		wantArgs := fmt.Sprintf(`"weights":{"%d":5}`, providerModelID)
		if !strings.Contains(updated.RoutingStrategyArgs, wantArgs) {
			t.Errorf("routing_strategy_args = %s, want it to contain %s", updated.RoutingStrategyArgs, wantArgs)
		}
		chat(t)
	})
}
