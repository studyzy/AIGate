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

package config_test

import (
	"errors"
	"flag"
	"strings"
	"testing"
	"time"

	"aigate/internal/config"
)

// 非法配置必须以英文错误拒绝（开源口径：运行文本恒英文）。
func TestLoad_InvalidValues(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{"unsupported db-type", []string{"-db-type", "oracle"}, "unsupported db-type"},
		{"empty addr", []string{"-addr", ""}, "addr must not be empty"},
		{"bad timezone", []string{"-timezone", "Mars/Olympus"}, "invalid timezone"},
		{"bad usage buffer", []string{"-usage-buffer", "0"}, "usage-buffer must be >= 1"},
		{"bad webhook buffer", []string{"-webhook-buffer", "0"}, "webhook-buffer must be >= 1"},
		{
			"bad delivery retention",
			[]string{"-webhook-delivery-retention-days", "-1"},
			"webhook-delivery-retention-days must be >= 0",
		},
		{"bad quota status", []string{"-quota-exceeded-status", "500"}, "quota-exceeded-status must be 429 or 403"},
		{"zero max request body", []string{"-max-request-body-mb", "0"}, "max-request-body-mb must be between 1 and"},
		{"huge max request body", []string{"-max-request-body-mb", "4096"}, "max-request-body-mb must be between 1 and"},
		{
			"bad response retention",
			[]string{"-response-retention-days", "-1"},
			"response-retention-days must be >= 0",
		},
		{
			"overflowing response retention",
			[]string{"-response-retention-days", "9223372036854775807"},
			"response-retention-days must be <=",
		},
		{
			// 同一类溢出（同源修复）：装配层同样是 time.Duration(days) * 24h。
			"overflowing webhook delivery retention",
			[]string{"-webhook-delivery-retention-days", "9223372036854775807"},
			"webhook-delivery-retention-days must be <=",
		},
		{
			"webhook delivery retention just above the bound",
			[]string{"-webhook-delivery-retention-days", "36501"},
			"webhook-delivery-retention-days must be <=",
		},
		{
			"response retention just above the bound",
			[]string{"-response-retention-days", "36501"},
			"response-retention-days must be <=",
		},
		{
			"non-positive background timeout",
			[]string{"-response-background-timeout", "0s"},
			"response-background-timeout must be positive",
		},
		{
			"malformed background timeout",
			[]string{"-response-background-timeout", "30"},
			"invalid value \"30\" for flag -response-background-timeout",
		},
		{"bad redis url", []string{"-redis-url", "://not-a-url"}, "redis-url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Load(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Load(%v) err = %v, want substring %q", tc.args, err, tc.wantSub)
			}
		})
	}
}

// TestLoad_RedisURL：默认空（进程内限流）；env 生效；flag 覆盖 env；
// 合法 redis:// 与 rediss:// 通过启动校验，非法值见 TestLoad_InvalidValues。
func TestLoad_RedisURL(t *testing.T) {
	// 显式清空环境变量，避免外部 env 干扰默认值断言。
	t.Setenv("AIGATE_REDIS_URL", "")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) err = %v", err)
	}
	if cfg.RedisURL != "" {
		t.Fatalf("默认 RedisURL = %q，want 空", cfg.RedisURL)
	}

	t.Setenv("AIGATE_REDIS_URL", "redis://env-host:6379/0")
	cfg, err = config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) err = %v", err)
	}
	if cfg.RedisURL != "redis://env-host:6379/0" {
		t.Fatalf("env 未生效：RedisURL = %q", cfg.RedisURL)
	}

	cfg, err = config.Load([]string{"-redis-url", "redis://flag-host:6379/1"})
	if err != nil {
		t.Fatalf("Load(flags) err = %v", err)
	}
	if cfg.RedisURL != "redis://flag-host:6379/1" {
		t.Fatalf("flag 未覆盖 env：RedisURL = %q", cfg.RedisURL)
	}

	for _, u := range []string{"redis://localhost:6379/0", "rediss://user:pass@redis.example.com:6380/2"} {
		cfg, err = config.Load([]string{"-redis-url", u})
		if err != nil {
			t.Fatalf("合法 Redis URL %q 被拒绝：%v", u, err)
		}
		if cfg.RedisURL != u {
			t.Fatalf("URL %q 未生效：RedisURL = %q", u, cfg.RedisURL)
		}
	}
}

// 合法的最小配置可加载（默认值就位）；-h 返回 flag.ErrHelp（由 main 以成功退出处理）。
func TestLoad_DefaultsAndHelp(t *testing.T) {
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) err = %v", err)
	}
	if cfg.Addr != ":8080" || cfg.DBType != "sqlite" || cfg.DBDSN != "aigate.db" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Timezone != "Asia/Shanghai" || cfg.UsageBuffer != 256 || cfg.WebhookBuffer != 256 ||
		cfg.WebhookDeliveryRetentionDays != 7 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.QuotaExceededStatus != 429 || !cfg.AllowPrivateUpstreams {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	// Responses 有状态能力：存储默认开启、保留期默认 7 天（design §7）。
	if !cfg.AllowResponseStorage || cfg.ResponseRetentionDays != 7 {
		t.Fatalf("unexpected responses defaults: allow=%v retention=%d", cfg.AllowResponseStorage, cfg.ResponseRetentionDays)
	}
	// background 后台执行超时默认 30 分钟（design §5.6）。
	if cfg.ResponseBackgroundTimeout != 30*time.Minute {
		t.Fatalf("response background timeout default = %v, want 30m", cfg.ResponseBackgroundTimeout)
	}

	if _, err := config.Load([]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("Load(-h) err = %v, want flag.ErrHelp", err)
	}
}

// TestLoad_AllowPrivateUpstreams：私网/回环上游默认放行（自托管常见场景），
// 置 false（env 或 flag）收紧为严格模式，flag 优先。
func TestLoad_AllowPrivateUpstreams(t *testing.T) {
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load() err = %v", err)
	}
	if !cfg.AllowPrivateUpstreams {
		t.Fatalf("default AllowPrivateUpstreams = false, want true")
	}

	t.Setenv("AIGATE_ALLOW_PRIVATE_UPSTREAMS", "false")
	if cfg, err = config.Load(nil); err != nil || cfg.AllowPrivateUpstreams {
		t.Fatalf("env value not applied: allow=%v (err=%v)", cfg.AllowPrivateUpstreams, err)
	}
	if cfg, err = config.Load([]string{"-allow-private-upstreams=true"}); err != nil || !cfg.AllowPrivateUpstreams {
		t.Fatalf("flag must win over env: allow=%v (err=%v)", cfg.AllowPrivateUpstreams, err)
	}
}

// 环境变量非法时给出英文错误（含变量名与取值）。
func TestLoad_InvalidEnv(t *testing.T) {
	t.Setenv("AIGATE_USAGE_BUFFER", "not-a-number")
	_, err := config.Load(nil)
	if err == nil || !strings.Contains(err.Error(), "invalid integer in environment variable AIGATE_USAGE_BUFFER") {
		t.Fatalf("Load() err = %v, want invalid integer error", err)
	}
}

// TestLoad_MaxRequestBodyMB：默认 200 MiB；环境变量与 flag 都能调整，flag 优先。
func TestLoad_MaxRequestBodyMB(t *testing.T) {
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load() err = %v", err)
	}
	if cfg.MaxRequestBodyMB != 200 {
		t.Fatalf("default MaxRequestBodyMB = %d, want 200", cfg.MaxRequestBodyMB)
	}
	t.Setenv("AIGATE_MAX_REQUEST_BODY_MB", "512")
	if cfg, err = config.Load(nil); err != nil || cfg.MaxRequestBodyMB != 512 {
		t.Fatalf("env MaxRequestBodyMB = %d (err=%v), want 512", cfg.MaxRequestBodyMB, err)
	}
	if cfg, err = config.Load([]string{"-max-request-body-mb", "64"}); err != nil || cfg.MaxRequestBodyMB != 64 {
		t.Fatalf("flag MaxRequestBodyMB = %d (err=%v), want 64", cfg.MaxRequestBodyMB, err)
	}
}

// TestLoad_ResponseBackgroundTimeout：flag 与环境变量都能设置后台执行超时，flag 优先。
func TestLoad_ResponseBackgroundTimeout(t *testing.T) {
	t.Setenv("AIGATE_RESPONSE_BACKGROUND_TIMEOUT", "45m")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load() err = %v", err)
	}
	if cfg.ResponseBackgroundTimeout != 45*time.Minute {
		t.Fatalf("env value not applied: %v", cfg.ResponseBackgroundTimeout)
	}

	cfg, err = config.Load([]string{"-response-background-timeout", "90s"})
	if err != nil {
		t.Fatalf("Load() err = %v", err)
	}
	if cfg.ResponseBackgroundTimeout != 90*time.Second {
		t.Fatalf("flag value not applied (flag must win): %v", cfg.ResponseBackgroundTimeout)
	}

	t.Setenv("AIGATE_RESPONSE_BACKGROUND_TIMEOUT", "not-a-duration")
	if _, err := config.Load(nil); err == nil ||
		!strings.Contains(err.Error(), "AIGATE_RESPONSE_BACKGROUND_TIMEOUT") {
		t.Fatalf("Load() err = %v, want invalid duration error", err)
	}
}

// Responses 有状态的两个配置项：flag > 环境变量 > 默认，非法环境变量拒绝启动。
func TestLoad_ResponseStorageOptions(t *testing.T) {
	cfg, err := config.Load([]string{"-allow-response-storage=false", "-response-retention-days=0"})
	if err != nil {
		t.Fatalf("Load() err = %v", err)
	}
	if cfg.AllowResponseStorage || cfg.ResponseRetentionDays != 0 {
		t.Fatalf("flags not applied: allow=%v retention=%d", cfg.AllowResponseStorage, cfg.ResponseRetentionDays)
	}

	t.Setenv("AIGATE_ALLOW_RESPONSE_STORAGE", "false")
	t.Setenv("AIGATE_RESPONSE_RETENTION_DAYS", "30")
	cfg, err = config.Load(nil)
	if err != nil {
		t.Fatalf("Load() err = %v", err)
	}
	if cfg.AllowResponseStorage || cfg.ResponseRetentionDays != 30 {
		t.Fatalf("env not applied: allow=%v retention=%d", cfg.AllowResponseStorage, cfg.ResponseRetentionDays)
	}

	t.Setenv("AIGATE_ALLOW_RESPONSE_STORAGE", "not-a-bool")
	if _, err := config.Load(nil); err == nil || !strings.Contains(err.Error(), "AIGATE_ALLOW_RESPONSE_STORAGE") {
		t.Fatalf("Load() err = %v, want invalid boolean error", err)
	}
}

// TestLoad_RetentionBoundsAreInclusive：上界本身的边界口径——上界值可用，上界 +1 拒绝。
// 两个按天计的保留期共用 maxRetentionDays，这条用例同时钉住「都能停下界内合法值」。
func TestLoad_RetentionBoundsAreInclusive(t *testing.T) {
	cfg, err := config.Load([]string{
		"-response-retention-days", "36500",
		"-webhook-delivery-retention-days", "36500",
	})
	if err != nil {
		t.Fatalf("Load() at the bound err = %v, want it to be accepted", err)
	}
	if cfg.ResponseRetentionDays != 36500 || cfg.WebhookDeliveryRetentionDays != 36500 {
		t.Fatalf("bound values not applied: %+v", cfg)
	}
}

// 请求日志三项配置的默认值：none / "" / ""。
func TestLoad_RequestLogDefaults(t *testing.T) {
	// 显式清空相关环境变量，避免外部 env 干扰默认值断言。
	t.Setenv("AIGATE_REQUEST_LOG", "")
	t.Setenv("AIGATE_REQUEST_LOG_CONFIG", "")
	t.Setenv("AIGATE_REQUEST_LOG_CONFIG_FILE", "")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) 失败：%v", err)
	}
	if cfg.RequestLog != "none" || cfg.RequestLogConfig != "" || cfg.RequestLogConfigFile != "" {
		t.Fatalf("请求日志默认值不符：log=%q config=%q file=%q",
			cfg.RequestLog, cfg.RequestLogConfig, cfg.RequestLogConfigFile)
	}
}

// 非法 request-log-config（flag 与 env 覆盖）都在启动期以含 "request-log-config" 的错误拒绝。
func TestLoad_RequestLogInvalidJSON(t *testing.T) {
	for _, bad := range []string{"[]", "not-json", "{bad}"} {
		_, err := config.Load([]string{"-request-log-config", bad})
		if err == nil || !strings.Contains(err.Error(), "request-log-config") {
			t.Errorf("非法 request-log-config %q 应返回含 'request-log-config' 的错误，实得 %v", bad, err)
		}
	}
	// 非法 env 覆盖同口径。
	t.Setenv("AIGATE_REQUEST_LOG_CONFIG", "not-json")
	_, err := config.Load(nil)
	if err == nil || !strings.Contains(err.Error(), "request-log-config") {
		t.Errorf("非法 env 覆盖应同样拒绝，实得 %v", err)
	}
}

// 三项配置遵循 flag > env > 默认，合法值可加载。
func TestLoad_RequestLogOptions(t *testing.T) {
	t.Setenv("AIGATE_REQUEST_LOG", "sqlite")
	t.Setenv("AIGATE_REQUEST_LOG_CONFIG", `{"env":true}`)
	t.Setenv("AIGATE_REQUEST_LOG_CONFIG_FILE", "/env/rl.json")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load() 失败：%v", err)
	}
	if cfg.RequestLog != "sqlite" || cfg.RequestLogConfig != `{"env":true}` || cfg.RequestLogConfigFile != "/env/rl.json" {
		t.Fatalf("env 未生效：log=%q config=%q file=%q",
			cfg.RequestLog, cfg.RequestLogConfig, cfg.RequestLogConfigFile)
	}

	// flag 覆盖 env。
	cfg, err = config.Load([]string{
		"-request-log", "none",
		"-request-log-config", `{"flag":true}`,
		"-request-log-config-file", "/flag/rl.json",
	})
	if err != nil {
		t.Fatalf("Load() 失败：%v", err)
	}
	if cfg.RequestLog != "none" || cfg.RequestLogConfig != `{"flag":true}` || cfg.RequestLogConfigFile != "/flag/rl.json" {
		t.Fatalf("flag 未覆盖 env：log=%q config=%q file=%q",
			cfg.RequestLog, cfg.RequestLogConfig, cfg.RequestLogConfigFile)
	}
}

// request-log 为空时拒绝，禁止静默归一成 "none"。
func TestLoad_RequestLogNotEmpty(t *testing.T) {
	_, err := config.Load([]string{"-request-log", ""})
	if err == nil || !strings.Contains(err.Error(), "request-log must not be empty") {
		t.Fatalf("空 request-log 应拒绝，实得 %v", err)
	}
}

// request-log-config-file 非空但为空白路径时拒绝；合法非空路径通过。
func TestLoad_RequestLogConfigFilePath(t *testing.T) {
	_, err := config.Load([]string{"-request-log-config-file", "   "})
	if err == nil || !strings.Contains(err.Error(), "request-log-config-file") {
		t.Fatalf("空白路径应拒绝（禁止静默归一），实得 %v", err)
	}
	cfg, err := config.Load([]string{"-request-log-config-file", "/tmp/rl.json"})
	if err != nil {
		t.Fatalf("合法非空路径被拒绝：%v", err)
	}
	if cfg.RequestLogConfigFile != "/tmp/rl.json" {
		t.Fatalf("路径未生效：%q", cfg.RequestLogConfigFile)
	}
}

// 日志回调三项配置：默认 none；空实现名与非法内联配置都拒绝启动。
func TestLoad_CallbackDefaultsAndValidation(t *testing.T) {
	// 显式清空相关环境变量，避免外部 env 干扰默认值断言。
	t.Setenv("AIGATE_CALLBACK", "")
	t.Setenv("AIGATE_CALLBACK_CONFIG", "")
	t.Setenv("AIGATE_CALLBACK_CONFIG_FILE", "")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) err = %v", err)
	}
	if cfg.Callback != "none" {
		t.Errorf("默认 callback 应为 none，实得 %q", cfg.Callback)
	}

	cases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{"empty callback", []string{"-callback", ""}, "callback must not be empty"},
		{"bad inline", []string{"-callback", "langfuse", "-callback-config", "[]"}, "callback-config must be a valid JSON object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Load(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v，want 含 %q", err, tc.wantSub)
			}
		})
	}
}

// 三项回调配置遵循 flag > env > 默认；非法内联配置与空白路径一律拒绝启动。
func TestLoad_CallbackOptions(t *testing.T) {
	t.Setenv("AIGATE_CALLBACK", "langfuse")
	t.Setenv("AIGATE_CALLBACK_CONFIG", `{"env":true}`)
	t.Setenv("AIGATE_CALLBACK_CONFIG_FILE", "/env/cb.json")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load() 失败：%v", err)
	}
	if cfg.Callback != "langfuse" || cfg.CallbackConfig != `{"env":true}` || cfg.CallbackConfigFile != "/env/cb.json" {
		t.Fatalf("env 未生效：callback=%q config=%q file=%q",
			cfg.Callback, cfg.CallbackConfig, cfg.CallbackConfigFile)
	}

	// flag 覆盖 env。
	cfg, err = config.Load([]string{
		"-callback", "none",
		"-callback-config", `{"flag":true}`,
		"-callback-config-file", "/flag/cb.json",
	})
	if err != nil {
		t.Fatalf("Load() 失败：%v", err)
	}
	if cfg.Callback != "none" || cfg.CallbackConfig != `{"flag":true}` || cfg.CallbackConfigFile != "/flag/cb.json" {
		t.Fatalf("flag 未覆盖 env：callback=%q config=%q file=%q",
			cfg.Callback, cfg.CallbackConfig, cfg.CallbackConfigFile)
	}

	// 非法 env 覆盖同口径。
	t.Setenv("AIGATE_CALLBACK_CONFIG", "[]")
	_, err = config.Load(nil)
	if err == nil || !strings.Contains(err.Error(), "callback-config") {
		t.Fatalf("非法 env 内联配置应拒绝，实得 %v", err)
	}
	t.Setenv("AIGATE_CALLBACK_CONFIG", "")

	// 空白路径拒绝，禁止静默归一；合法非空路径通过。
	_, err = config.Load([]string{"-callback-config-file", "   "})
	if err == nil || !strings.Contains(err.Error(), "callback-config-file") {
		t.Fatalf("空白路径应拒绝，实得 %v", err)
	}
	cfg, err = config.Load([]string{"-callback-config-file", "/tmp/cb.json"})
	if err != nil {
		t.Fatalf("合法非空路径被拒绝：%v", err)
	}
	if cfg.CallbackConfigFile != "/tmp/cb.json" {
		t.Fatalf("路径未生效：%q", cfg.CallbackConfigFile)
	}
}

// MCP 网关的两个配置项默认关闭/30 天（design §8.13）。
func TestConfigMCPDefaults(t *testing.T) {
	// 显式清空相关环境变量，避免外部 env 干扰默认值断言。
	t.Setenv("AIGATE_MCP_ENABLED", "")
	t.Setenv("AIGATE_MCP_CALL_RETENTION_DAYS", "")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) 失败：%v", err)
	}
	if cfg.MCPEnabled {
		t.Fatalf("默认 MCPEnabled = true，want false")
	}
	if cfg.MCPCallRetentionDays != 30 {
		t.Fatalf("默认 MCPCallRetentionDays = %d，want 30", cfg.MCPCallRetentionDays)
	}
}

// 两项 MCP 配置遵循 flag > env > 默认（design §8.13）。
func TestConfigMCPEnvAndFlag(t *testing.T) {
	t.Setenv("AIGATE_MCP_ENABLED", "true")
	t.Setenv("AIGATE_MCP_CALL_RETENTION_DAYS", "90")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) 失败：%v", err)
	}
	if !cfg.MCPEnabled || cfg.MCPCallRetentionDays != 90 {
		t.Fatalf("env 未生效：enabled=%v retention=%d", cfg.MCPEnabled, cfg.MCPCallRetentionDays)
	}

	cfg, err = config.Load([]string{"-mcp-enabled=false", "-mcp-call-retention-days", "0"})
	if err != nil {
		t.Fatalf("Load(flags) 失败：%v", err)
	}
	if cfg.MCPEnabled || cfg.MCPCallRetentionDays != 0 {
		t.Fatalf("flag 未覆盖 env：enabled=%v retention=%d", cfg.MCPEnabled, cfg.MCPCallRetentionDays)
	}
}

// MCP 调用记录保留期复用 maxRetentionDays 的上下界校验（design §8.13）。
func TestConfigMCPRetentionValidation(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{"negative", []string{"-mcp-call-retention-days", "-1"}, "mcp-call-retention-days must be >= 0"},
		{"just above bound", []string{"-mcp-call-retention-days", "36501"}, "mcp-call-retention-days must be <= 36500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Load(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Load(%v) err = %v，want 含 %q", tc.args, err, tc.wantSub)
			}
		})
	}
	// 上界 36500 本身可用（闭区间）。
	cfg, err := config.Load([]string{"-mcp-call-retention-days", "36500"})
	if err != nil {
		t.Fatalf("上界值被拒绝：%v", err)
	}
	if cfg.MCPCallRetentionDays != 36500 {
		t.Fatalf("上界值未生效：retention=%d", cfg.MCPCallRetentionDays)
	}
}

// 护栏运行记录保留期：与另两个按天计的保留期共用 >= 0 与 <= 36500 校验；
// 默认 0 = 不清理，flag 优先于 env。
func TestGuardrailRetentionValidation(t *testing.T) {
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) err = %v", err)
	}
	if cfg.GuardrailRunRetentionDays != 0 {
		t.Fatalf("default GuardrailRunRetentionDays = %d, want 0 (不清理)", cfg.GuardrailRunRetentionDays)
	}

	cases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{
			"negative retention",
			[]string{"-guardrail-run-retention-days", "-1"},
			"guardrail-run-retention-days must be >= 0",
		},
		{
			"retention just above the bound",
			[]string{"-guardrail-run-retention-days", "36501"},
			"guardrail-run-retention-days must be <= 36500",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Load(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Load(%v) err = %v, want substring %q", tc.args, err, tc.wantSub)
			}
		})
	}
	t.Run("zero passes", func(t *testing.T) {
		cfg, err := config.Load([]string{"-guardrail-run-retention-days", "0"})
		if err != nil || cfg.GuardrailRunRetentionDays != 0 {
			t.Fatalf("0 应通过且不清理：retention=%v err=%v", cfg, err)
		}
	})

	t.Setenv("AIGATE_GUARDRAIL_RUN_RETENTION_DAYS", "30")
	cfg, err = config.Load(nil)
	if err != nil || cfg.GuardrailRunRetentionDays != 30 {
		t.Fatalf("env 未生效：retention=%v err=%v", cfg, err)
	}
	cfg, err = config.Load([]string{"-guardrail-run-retention-days", "7"})
	if err != nil || cfg.GuardrailRunRetentionDays != 7 {
		t.Fatalf("flag 应覆盖 env：retention=%v err=%v", cfg, err)
	}
}
