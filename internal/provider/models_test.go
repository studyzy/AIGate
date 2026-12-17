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

package provider_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"aigate/internal/protocol"
	"aigate/internal/provider"
)

// newListingServer 起一个返回固定响应体的上游，并放行私网地址供 SSRF 校验通过。
func newListingServer(t *testing.T, body string) string {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Gemini 的列表接口响应是 models[].name 而不是 data[].id。
func TestListModels_Gemini(t *testing.T) {
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
	var gotPath, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-flash"},{"name":"models/gemini-2.5-pro"}]}`)
	}))
	t.Cleanup(srv.Close)

	ids, err := provider.ListModels(context.Background(), protocol.TypeGeminiGenerateContent, "sk", srv.URL+"/v1beta")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if gotPath != "/v1beta/models" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotKey != "sk" {
		t.Fatalf("x-goog-api-key = %q", gotKey)
	}
	if len(ids) != 2 || ids[0].ID != "gemini-2.5-flash" || ids[1].ID != "gemini-2.5-pro" {
		t.Fatalf("ids = %v（应去掉 models/ 前缀）", ids)
	}
}

// TestListModels_DiscoveredModels 覆盖各上游形状归一到能力真值形状。
func TestListModels_DiscoveredModels(t *testing.T) {
	cases := []struct {
		name      string
		modelType string
		basePath  string
		body      string
		want      []provider.DiscoveredModel
	}{
		{
			name:      "DeepSeek 标准形状",
			modelType: protocol.TypeOpenAICompletions,
			basePath:  "/v1",
			body: `{"object":"list","data":[{"id":"deepseek-flash","object":"model","owned_by":"deepseek",` +
				`"name":"DeepSeek-V4.1-Flash","context_window":1048576,"max_output_tokens":393216,` +
				`"input_modalities":["text","image"],"output_modalities":["text"],` +
				`"effort":{"supported_levels":["low","high","max"],"default_level":"high"}}]}`,
			want: []provider.DiscoveredModel{{
				ID: "deepseek-flash", Name: "DeepSeek-V4.1-Flash",
				ContextWindow: 1048576, MaxOutputTokens: 393216,
				SupportsImage: true, EffortLevels: []string{"low", "high", "max"},
			}},
		},
		{
			name:      "能力字段形状",
			modelType: protocol.TypeOpenAICompletions,
			basePath:  "/v1",
			body:      `{"data":[{"id":"deepseek-flash","max_input_tokens":524288,"max_output_tokens":393216,"mode":"chat"}]}`,
			want: []provider.DiscoveredModel{{
				ID: "deepseek-flash", ContextWindow: 524288, MaxOutputTokens: 393216, Mode: "chat",
			}},
		},
		{
			name:      "OpenAI 老形状",
			modelType: protocol.TypeOpenAICompletions,
			basePath:  "/v1",
			body:      `{"data":[{"id":"gpt-a"}]}`,
			want:      []provider.DiscoveredModel{{ID: "gpt-a"}},
		},
		{
			name:      "Anthropic 形状",
			modelType: protocol.TypeAnthropicMessages,
			body:      `{"data":[{"id":"claude-x","display_name":"Claude X"}]}`,
			want:      []provider.DiscoveredModel{{ID: "claude-x", Name: "Claude X"}},
		},
		{
			name:      "Gemini 形状带 token 上限",
			modelType: protocol.TypeGeminiGenerateContent,
			basePath:  "/v1beta",
			body:      `{"models":[{"name":"models/gemini-2.5-flash","inputTokenLimit":1048576,"outputTokenLimit":65536}]}`,
			want: []provider.DiscoveredModel{{
				ID: "gemini-2.5-flash", ContextWindow: 1048576, MaxOutputTokens: 65536,
			}},
		},
		{
			name:      "models 对象映射",
			modelType: protocol.TypeOpenAICompletions,
			basePath:  "/v1",
			body:      `{"models":{"gpt-map":{"display_name":"Mapped"}}}`,
			want:      []provider.DiscoveredModel{{ID: "gpt-map", Name: "Mapped"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newListingServer(t, tc.body)
			got, err := provider.ListModels(context.Background(), tc.modelType, "sk", base+tc.basePath)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestListModels_Mode 覆盖上游 mode 的识别与归一：只保留 chat / embedding / decisions，
// evaluation 归一到 decisions，缺失或未知值忽略。
func TestListModels_Mode(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []provider.DiscoveredModel
	}{
		{
			name: "LiteLLM 三种 mode 与无 mode 混排",
			body: `{"object":"list","data":[` +
				`{"id":"deepseek-flash","mode":"chat","max_input_tokens":524288,"max_output_tokens":393216},` +
				`{"id":"Qwen3-Embedding-8B","mode":"embedding"},` +
				`{"id":"laya-rl-agent","mode":"decisions"},` +
				`{"id":"auto-router"}]}`,
			want: []provider.DiscoveredModel{
				{ID: "deepseek-flash", ContextWindow: 524288, MaxOutputTokens: 393216, Mode: "chat"},
				{ID: "Qwen3-Embedding-8B", Mode: "embedding"},
				{ID: "laya-rl-agent", Mode: "decisions"},
				{ID: "auto-router"},
			},
		},
		{
			name: "evaluation 归一为 decisions 且大小写空白不敏感",
			body: `{"data":[{"id":"eval","mode":" Evaluation "},{"id":"upper","mode":"CHAT"}]}`,
			want: []provider.DiscoveredModel{
				{ID: "eval", Mode: "decisions"},
				{ID: "upper", Mode: "chat"},
			},
		},
		{
			name: "未知值与非字符串值忽略",
			body: `{"data":[{"id":"weird","mode":"weird"},{"id":"num","mode":1},{"id":"nil","mode":null}]}`,
			want: []provider.DiscoveredModel{{ID: "weird"}, {ID: "num"}, {ID: "nil"}},
		},
		{
			name: "嵌套 model_info.mode 别名",
			body: `{"data":[{"id":"nested","model_info":{"mode":"embedding"}}]}`,
			want: []provider.DiscoveredModel{{ID: "nested", Mode: "embedding"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newListingServer(t, tc.body)
			got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestListModels_AliasPriority 固定别名优先级：context_window 先于 max_input_tokens。
func TestListModels_AliasPriority(t *testing.T) {
	base := newListingServer(t, `{"data":[{"id":"p","context_window":200000,"max_input_tokens":524288,`+
		`"max_output_tokens":64000,"max_tokens":999}]}`)
	got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []provider.DiscoveredModel{{ID: "p", ContextWindow: 200000, MaxOutputTokens: 64000}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %+v, want %+v", got, want)
	}
}

// TestListModels_MalformedCapabilityValues 单行脏值只跳过该字段，不影响其他行与整次请求。
func TestListModels_MalformedCapabilityValues(t *testing.T) {
	base := newListingServer(t, `{"data":[{"id":"dirty","context_window":"1M","max_output_tokens":0,`+
		`"input_modalities":null,"effort":{"supported_levels":["bogus"]}},`+
		`{"id":"clean","context_window":128000,"max_output_tokens":8192,"input_modalities":["text"]}]}`)
	got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []provider.DiscoveredModel{
		{ID: "dirty"},
		{ID: "clean", ContextWindow: 128000, MaxOutputTokens: 8192},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %+v, want %+v", got, want)
	}
}

// TestListModels_AliasFallbackForDirtyArrays 覆盖 null / 空 / 全非法的数组别名不挡住低优先级别名。
func TestListModels_AliasFallbackForDirtyArrays(t *testing.T) {
	cases := []struct {
		name string
		body string
		want provider.DiscoveredModel
	}{
		{
			name: "input_modalities 为 null",
			body: `{"data":[{"id":"m","input_modalities":null,"input":["text","image"]}]}`,
			want: provider.DiscoveredModel{ID: "m", SupportsImage: true},
		},
		{
			name: "input_modalities 为空数组",
			body: `{"data":[{"id":"m","input_modalities":[],"input":["text","image"]}]}`,
			want: provider.DiscoveredModel{ID: "m", SupportsImage: true},
		},
		{
			name: "effort.supported_levels 为 null",
			body: `{"data":[{"id":"m","effort":{"supported_levels":null},"supported_reasoning_levels":["low","high"]}]}`,
			want: provider.DiscoveredModel{ID: "m", EffortLevels: []string{"low", "high"}},
		},
		{
			name: "effort.supported_levels 全是非法等级",
			body: `{"data":[{"id":"m","effort":{"supported_levels":["bogus"]},"effort_levels":["low","high"]}]}`,
			want: provider.DiscoveredModel{ID: "m", EffortLevels: []string{"low", "high"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newListingServer(t, tc.body)
			got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			want := []provider.DiscoveredModel{tc.want}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("models = %+v, want %+v", got, want)
			}
		})
	}
}

// TestListModels_DirtyDataRows 覆盖 data[] 里的非对象行与 data 不是数组的情形。
func TestListModels_DirtyDataRows(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []provider.DiscoveredModel
	}{
		{
			name: "data[] 混入标量行",
			body: `{"data":[{"id":"good"},123,{"id":"also-good"}]}`,
			want: []provider.DiscoveredModel{{ID: "good"}, {ID: "also-good"}},
		},
		{
			name: "data[] 混入 null 行",
			body: `{"data":[{"id":"good"},null,{"id":"also-good"}]}`,
			want: []provider.DiscoveredModel{{ID: "good"}, {ID: "also-good"}},
		},
		{
			name: "data 不是数组时回退 models 映射",
			body: `{"data":{"id":"ignored"},"models":{"gpt-map":{}}}`,
			want: []provider.DiscoveredModel{{ID: "gpt-map"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newListingServer(t, tc.body)
			got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestListModels_ModelsArrayRequiresGemini 覆盖非 Gemini 协议误用 models[] 时不把展示名当 id。
func TestListModels_ModelsArrayRequiresGemini(t *testing.T) {
	base := newListingServer(t, `{"models":[{"id":"foo","name":"Foo Display"}]}`)
	got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []provider.DiscoveredModel{{ID: "foo", Name: "Foo Display"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %+v, want %+v", got, want)
	}
}

// TestListModels_UnknownModalityIsIgnored 覆盖数组里的未知模态只被忽略，不会抹掉图片能力。
func TestListModels_UnknownModalityIsIgnored(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "input_modalities 含 file",
			body: `{"data":[{"id":"m","input_modalities":["text","image","file"]}]}`,
		},
		{
			name: "architecture.input_modalities 含 audio",
			body: `{"data":[{"id":"m","architecture":{"input_modalities":["text","image","audio"]}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newListingServer(t, tc.body)
			got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if len(got) != 1 || !got[0].SupportsImage {
				t.Fatalf("models = %+v, want SupportsImage=true", got)
			}
		})
	}
}

// TestListModels_FloatTokenLimits 覆盖 JSON 浮点/科学计数法形式的 token 上限也能解析。
func TestListModels_FloatTokenLimits(t *testing.T) {
	base := newListingServer(t, `{"data":[{"id":"a","context_window":200000.0,"max_output_tokens":1.048576e6}]}`)
	got, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []provider.DiscoveredModel{{ID: "a", ContextWindow: 200000, MaxOutputTokens: 1048576}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %+v, want %+v", got, want)
	}
}

// TestListModels_MalformedBodyIsUpstreamClient 覆盖无法解析的响应体归类为 upstream_client。
func TestListModels_MalformedBodyIsUpstreamClient(t *testing.T) {
	base := newListingServer(t, `<html>not json</html>`)
	_, err := provider.ListModels(context.Background(), protocol.TypeOpenAICompletions, "sk", base+"/v1")
	if err == nil {
		t.Fatal("err = nil, want a connectivity error")
	}
	var connErr *provider.ConnectivityError
	if !errors.As(err, &connErr) {
		t.Fatalf("err = %v, want *provider.ConnectivityError", err)
	}
	if connErr.Kind != provider.ErrUpstreamClient {
		t.Fatalf("kind = %v, want %v", connErr.Kind, provider.ErrUpstreamClient)
	}
}

// TestListModels_EmptyKeyOmitsAuthHeaders 覆盖空密钥匿名拉取时不发送鉴权头。
func TestListModels_EmptyKeyOmitsAuthHeaders(t *testing.T) {
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })

	cases := []struct {
		name      string
		modelType string
		body      string
		check     func(t *testing.T, h http.Header)
	}{
		{
			name: "openai", modelType: protocol.TypeOpenAICompletions, body: `{"data":[]}`,
			check: func(t *testing.T, h http.Header) {
				if h.Get("Authorization") != "" {
					t.Fatalf("Authorization = %q, want empty", h.Get("Authorization"))
				}
			},
		},
		{
			name: "anthropic", modelType: protocol.TypeAnthropicMessages, body: `{"data":[]}`,
			check: func(t *testing.T, h http.Header) {
				if h.Get("x-api-key") != "" {
					t.Fatalf("x-api-key = %q, want empty", h.Get("x-api-key"))
				}
				if h.Get("anthropic-version") == "" {
					t.Fatal("anthropic-version must still be set")
				}
			},
		},
		{
			name: "gemini", modelType: protocol.TypeGeminiGenerateContent, body: `{"models":[]}`,
			check: func(t *testing.T, h http.Header) {
				if h.Get("x-goog-api-key") != "" {
					t.Fatalf("x-goog-api-key = %q, want empty", h.Get("x-goog-api-key"))
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotHeaders := make(chan http.Header, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeaders <- r.Header.Clone()
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			url := srv.URL + "/v1"
			if tc.modelType == protocol.TypeAnthropicMessages {
				url = srv.URL
			}
			if tc.modelType == protocol.TypeGeminiGenerateContent {
				url = srv.URL + "/v1beta"
			}
			if _, err := provider.ListModels(context.Background(), tc.modelType, "", url); err != nil {
				t.Fatalf("ListModels: %v", err)
			}
			select {
			case h := <-gotHeaders:
				tc.check(t, h)
			default:
				t.Fatal("upstream received no request")
			}
		})
	}
}
