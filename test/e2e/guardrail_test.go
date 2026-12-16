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

// 护栏端到端冒烟：真实二进制 + MySQL + mock 上游 + 直连数据库断言。
//
// 场景（任务 24）：创建 keyword 护栏并绑定站点 → 命中词返回 400 且错误体/响应头正确
// → guardrail_runs 异步落库 → 把同一条规则切成 log 动作 → 同一请求返回 200。
// 带 e2e build tag，make test 不执行；由 test/e2e/run.sh 驱动。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	guardrailE2EName     = "e2e-guardrail-keyword"
	guardrailE2EModelID  = "e2e-guardrail-model"
	guardrailE2EBlockSay = "e2e-guardrail-blockme"

	// guardrailRunPollTimeout 覆盖运行记录写入器的 2 秒刷写周期。
	guardrailRunPollTimeout = 10 * time.Second
)

var guardrailRequestIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// postGuardrailChat 向数据面发一次非流式 chat 请求，返回状态码、响应头与响应体。
func postGuardrailChat(t *testing.T, baseURL, apiKey, content string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions",
		bytes.NewReader(mustJSON(t, map[string]any{
			"model":    guardrailE2EModelID,
			"messages": []map[string]string{{"role": "user", "content": content}},
		})))
	if err != nil {
		t.Fatalf("failed to build the chat request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := e2eHTTPClient.Do(req)
	if err != nil {
		t.Fatalf("request %s failed: %v", req.URL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read the chat response: %v", err)
	}
	return resp.StatusCode, resp.Header.Clone(), body
}

// guardrailErrorBody 是护栏错误体的最小解析目标（type 与补充字段是本次断言对象）。
type guardrailErrorBody struct {
	Error struct {
		Message       string   `json:"message"`
		Type          string   `json:"type"`
		Code          int      `json:"code"`
		GuardrailName string   `json:"guardrail_name"`
		GuardrailKind string   `json:"guardrail_kind"`
		Stage         string   `json:"stage"`
		Categories    []string `json:"categories"`
	} `json:"error"`
}

// guardrailRunListResponse 是 GET /admin/guardrail-runs 的分页信封。
type guardrailRunListResponse struct {
	Runs []struct {
		GuardrailName string `json:"guardrail_name"`
		Action        string `json:"action"`
	} `json:"runs"`
	Total    int `json:"total"`
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
}

func TestE2E_GuardrailKeywordBlockThenLog(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)
	if dbType() != dbTypeMySQL {
		t.Skipf("guardrail e2e requires MySQL (current %s=%q)", envDBTypeKey, dbType())
	}

	upstream := newUpstreamMock(kindOpenAI)
	t.Cleanup(upstream.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	db := openE2EDB(t, dsn)
	waitFor(t, "database reachable", usagePollTimeout, db.Ping)

	var apiKey string
	t.Run("1. create a model and a data-plane key", func(t *testing.T) {
		modelRowID := createModel(t, gw.baseURL, adminAuth, map[string]any{
			"provider":   "mock",
			"model_id":   guardrailE2EModelID,
			"model_name": guardrailE2EModelID,
			"url":        upstream.URL() + "/v1",
			"api_key":    upstreamAPIKey,
			"model_type": "openai-completions",
			"quota_day":  -1,
			"enabled":    true,
		})
		status, body := doRequest(t, http.MethodPost, gw.baseURL+"/admin/keys", adminAuth,
			mustJSON(t, map[string]any{
				"name":    "e2e-guardrail-key",
				"user_id": 1,
				"bindings": []map[string]any{
					{"provider_model_id": modelRowID, "role": "primary"},
				},
			}))
		if status != http.StatusCreated {
			t.Fatalf("POST /admin/keys expected 201, got %d, response: %s", status, body)
		}
		var out createKeyResponse
		if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
			t.Fatalf("failed to parse /admin/keys response: %v, response: %s", err, body)
		}
		apiKey = out.Token
	})

	var guardrailID int64
	t.Run("2. create a keyword guardrail bound to the site", func(t *testing.T) {
		status, body := doRequest(t, http.MethodPost, gw.baseURL+"/admin/guardrails", adminAuth,
			mustJSON(t, map[string]any{
				"name":         guardrailE2EName,
				"kind":         "keyword",
				"enabled":      true,
				"event_hooks":  []string{"pre_call"},
				"action":       "block",
				"failure_mode": "fail_closed",
				"stream_mode":  "observe",
				"timeout_ms":   3000,
				"config": map[string]any{
					"words": []map[string]string{{"value": guardrailE2EBlockSay, "action": "block"}},
				},
				"bindings": []map[string]any{
					{"scope": "site", "target_id": 0, "enabled": true},
				},
			}))
		if status != http.StatusCreated {
			t.Fatalf("POST /admin/guardrails expected 201, got %d, response: %s", status, body)
		}
		var out struct {
			ID       int64 `json:"id"`
			Bindings []struct {
				Scope    string `json:"scope"`
				TargetID int64  `json:"target_id"`
				Enabled  bool   `json:"enabled"`
			} `json:"bindings"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.ID == 0 {
			t.Fatalf("failed to parse /admin/guardrails response: %v, response: %s", err, body)
		}
		if len(out.Bindings) != 1 || out.Bindings[0].Scope != "site" ||
			out.Bindings[0].TargetID != 0 || !out.Bindings[0].Enabled {
			t.Fatalf("site binding missing from create response: %s", body)
		}
		guardrailID = out.ID
		t.Logf("guardrail id=%d", guardrailID)
	})

	var blockedRequestID string
	t.Run("3. a matching request is blocked with the guardrail headers", func(t *testing.T) {
		status, headers, body := postGuardrailChat(t, gw.baseURL, apiKey,
			"please "+guardrailE2EBlockSay+" now")
		if status != http.StatusBadRequest {
			t.Fatalf("blocked chat expected 400, got %d, response: %s", status, body)
		}
		var detail guardrailErrorBody
		if err := json.Unmarshal(body, &detail); err != nil {
			t.Fatalf("failed to decode guardrail error body %q: %v", body, err)
		}
		if detail.Error.Type != "guardrail_violation" || detail.Error.Code != http.StatusBadRequest {
			t.Errorf("error type/code = %q/%d, want guardrail_violation/400 (body=%s)",
				detail.Error.Type, detail.Error.Code, body)
		}
		if detail.Error.GuardrailName != guardrailE2EName || detail.Error.GuardrailKind != "keyword" ||
			detail.Error.Stage != "pre_call" {
			t.Errorf("unexpected guardrail fields: %+v (body=%s)", detail.Error, body)
		}
		if got := headers.Get("X-AIGate-Guardrails"); got != guardrailE2EName {
			t.Errorf("X-AIGate-Guardrails = %q, want %q", got, guardrailE2EName)
		}
		if got := headers.Get("X-AIGate-Guardrail-Outcome"); got != "block" {
			t.Errorf("X-AIGate-Guardrail-Outcome = %q, want block", got)
		}
		blockedRequestID = headers.Get("X-AIGate-Request-Id")
		if !guardrailRequestIDPattern.MatchString(blockedRequestID) {
			t.Errorf("X-AIGate-Request-Id = %q, want 32 lowercase hex digits", blockedRequestID)
		}
	})

	t.Run("4. the run is persisted and correlated with the request id", func(t *testing.T) {
		var (
			requestID, name, kind, stage, action, detail string
			guardrailIDInDB                              int64
		)
		waitFor(t, "guardrail_runs has the block row", guardrailRunPollTimeout, func() error {
			err := db.QueryRow(
				`SELECT request_id, guardrail_id, guardrail_name, kind, stage, action, detail `+
					`FROM guardrail_runs WHERE guardrail_id = ? AND action = 'block' ORDER BY id DESC LIMIT 1`,
				guardrailID,
			).Scan(&requestID, &guardrailIDInDB, &name, &kind, &stage, &action, &detail)
			if err != nil {
				return fmt.Errorf("query guardrail_runs: %w", err)
			}
			return nil
		})
		if requestID != blockedRequestID {
			t.Errorf("guardrail_runs.request_id = %q, want the X-AIGate-Request-Id header %q",
				requestID, blockedRequestID)
		}
		if guardrailIDInDB != guardrailID || name != guardrailE2EName || kind != "keyword" ||
			stage != "pre_call" || action != "block" {
			t.Errorf("unexpected run row: id=%d name=%q kind=%q stage=%q action=%q",
				guardrailIDInDB, name, kind, stage, action)
		}
		if strings.Contains(detail, guardrailE2EBlockSay) {
			t.Errorf("guardrail_runs.detail must not contain the original text: %s", detail)
		}
	})

	t.Run("5. switching the rule to log lets the same request through", func(t *testing.T) {
		status, body := doRequest(t, http.MethodPut,
			fmt.Sprintf("%s/admin/guardrails/%d", gw.baseURL, guardrailID), adminAuth,
			mustJSON(t, map[string]any{
				"config": map[string]any{
					"words": []map[string]string{{"value": guardrailE2EBlockSay, "action": "log"}},
				},
			}))
		if status != http.StatusOK {
			t.Fatalf("PUT /admin/guardrails/{id} expected 200, got %d, response: %s", status, body)
		}

		status, headers, body := postGuardrailChat(t, gw.baseURL, apiKey,
			"please "+guardrailE2EBlockSay+" now")
		if status != http.StatusOK {
			t.Fatalf("chat after switching to log expected 200, got %d, response: %s", status, body)
		}
		if !bytes.Contains(body, []byte(openAIContent)) {
			t.Errorf("response should contain the upstream text %q, got: %s", openAIContent, body)
		}
		if got := headers.Get("X-AIGate-Guardrails"); got != guardrailE2EName {
			t.Errorf("X-AIGate-Guardrails = %q, want %q", got, guardrailE2EName)
		}
		// 非流式最终结论由 sink 在响应侧确定：只有 pre_call 护栏时是 allow，
		// 有 post_call 命中时才是 flag；这里只守住「不再是 block / error」。
		if got := headers.Get("X-AIGate-Guardrail-Outcome"); got != "allow" && got != "flag" {
			t.Errorf("X-AIGate-Guardrail-Outcome = %q, want allow or flag (log rule)", got)
		}
		if got := upstream.lastRequest().Path; got != "/v1/chat/completions" {
			t.Errorf("the allowed request should reach the upstream, got path %q", got)
		}
	})

	t.Run("6. the admin run list exposes both runs", func(t *testing.T) {
		// 运行记录异步刷写（最多 2 秒），列表断言同样轮询。
		var out guardrailRunListResponse
		url := fmt.Sprintf("%s/admin/guardrail-runs?guardrail_id=%d", gw.baseURL, guardrailID)
		waitFor(t, "the admin run list exposes block and flag", guardrailRunPollTimeout, func() error {
			status, body := doRequest(t, http.MethodGet, url, adminAuth, nil)
			if status != http.StatusOK {
				return fmt.Errorf("GET /admin/guardrail-runs = %d, body=%s", status, body)
			}
			out = guardrailRunListResponse{}
			if err := json.Unmarshal(body, &out); err != nil {
				return fmt.Errorf("decode /admin/guardrail-runs response: %w (body=%s)", err, body)
			}
			seen := map[string]bool{}
			for _, r := range out.Runs {
				if r.GuardrailName != guardrailE2EName {
					return fmt.Errorf("unexpected guardrail in run list: %q", r.GuardrailName)
				}
				seen[r.Action] = true
			}
			if !seen["block"] || !seen["flag"] {
				return fmt.Errorf("run list should contain both block and flag actions, got: %s", body)
			}
			return nil
		})
		if out.Total < 2 || out.Page != 1 || out.PageSize <= 0 {
			t.Errorf("unexpected pagination envelope: total=%d page=%d page_size=%d",
				out.Total, out.Page, out.PageSize)
		}
	})
}
