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

package cli_test

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// docsCommandRow 是 docs/CLI.md 命令总表里的一行：命令 token 序列 + 端点方法/路径。
type docsCommandRow struct {
	command string
	method  string
	path    string
}

// docsCommandRowRe 抽取表格前两列：`| 12 | `keys list` | `GET /admin/keys` → ...`。
var docsCommandRowRe = regexp.MustCompile("^\\| *\\d+ *\\| *`([^`]+)` *\\| *`([A-Z]+) ([^`]+)`")

// parseDocsCommands 读取 docs/CLI.md 的命令总表，返回每一行的命令与端点。
// 只解析 §3「命令总表」，因此按「| # | 命令 | 方法 · 路径 |」行首数字定位即可；
// 表格之外的命令行（代码块、帮助示例）不会被匹配。
func parseDocsCommands(t *testing.T) []docsCommandRow {
	t.Helper()
	data, err := os.ReadFile("../../docs/CLI.md")
	if err != nil {
		t.Fatalf("读 docs/CLI.md 失败: %v", err)
	}
	var rows []docsCommandRow
	for _, line := range strings.Split(string(data), "\n") {
		m := docsCommandRowRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		rows = append(rows, docsCommandRow{command: m[1], method: m[2], path: m[3]})
	}
	if len(rows) == 0 {
		t.Fatal("docs/CLI.md 的命令总表为空，表格格式可能已变")
	}
	return rows
}

// helpResourceCommands 返回 `aigatectl <resource> --help` 列出的命令名集合。
// 单 token 命令（health / build-info）由 printHelpForPath 特判为一行说明而非
// 「Commands:」列表，此时把资源名本身当作唯一命令返回。
func helpResourceCommands(t *testing.T, resource string) map[string]bool {
	t.Helper()
	got := runCLI(t, resource, "--help")
	if got.code != 0 {
		t.Fatalf("%s --help 退出码 = %d, 期望 0 (stderr=%q)", resource, got.code, got.stderr)
	}
	names := map[string]bool{}
	if !strings.Contains(got.stdout, "Commands:") {
		if strings.TrimSpace(got.stdout) != "" {
			names[resource] = true
		}
		return names
	}
	for _, line := range strings.Split(got.stdout, "\n") {
		if strings.HasPrefix(line, "  ") {
			names[strings.TrimSpace(line)] = true
		}
	}
	return names
}

// TestCLIPathsMatchDocs 是文档与实现的单一事实源断言：docs/CLI.md 的命令总表
// 与实际注册表逐条一致——总数、每个资源下的命令集合，以及每条命令真实发出的
// 方法与路径。退役的 `models` / `routers` 命令不得再出现在任何一侧。
func TestCLIPathsMatchDocs(t *testing.T) {
	rows := parseDocsCommands(t)

	// 总数：56 条管理面 + 12 条用户面 + health + build-info = 70。
	if len(rows) != 70 {
		t.Fatalf("docs/CLI.md 命令总表 = %d 条, 期望 70", len(rows))
	}

	// 资源 → 文档声明的命令集合；同时拒绝退役命令名。
	docsByResource := map[string]map[string]bool{}
	for _, row := range rows {
		tokens := strings.Fields(row.command)
		if len(tokens) < 1 || len(tokens) > 3 {
			t.Fatalf("文档命令 %q 的 token 数异常", row.command)
		}
		switch tokens[0] {
		case "models", "routers":
			t.Fatalf("文档仍列退役命令 %q", row.command)
		}
		// 单 token 命令（health / build-info）走「默认 action」约定：命令名与资源同名。
		name := tokens[0]
		if len(tokens) > 1 {
			name = tokens[1]
		}
		if docsByResource[tokens[0]] == nil {
			docsByResource[tokens[0]] = map[string]bool{}
		}
		docsByResource[tokens[0]][name] = true
	}

	for resource, want := range docsByResource {
		got := helpResourceCommands(t, resource)
		for name := range want {
			if !got[name] {
				t.Errorf("%s --help 缺少文档声明的命令 %q", resource, name)
			}
		}
		for name := range got {
			if !want[name] {
				t.Errorf("%s --help 多出文档未声明的命令 %q", resource, name)
			}
		}
	}

	// 逐条命令断言真实请求；--id 由路径占位符决定，带 body 的方法统一给空 JSON
	// （各命令对请求体内容不做本地校验，此处只校验方法、路径与是否发出请求）。
	for _, row := range rows {
		t.Run(row.command, func(t *testing.T) {
			tokens := strings.Fields(row.command)
			args := append([]string{}, tokens...)
			if strings.Contains(row.path, "{") {
				if strings.Contains(row.path, "{date}") {
					args = append(args, "--id", "2026-10-01")
				} else {
					args = append(args, "--id", "7")
				}
			}
			if row.method == http.MethodPost || row.method == http.MethodPut {
				args = append(args, "--data", `{}`)
			}
			srv, ch := newRecordingServer(t, http.StatusOK, []byte(`{"ok":true}`))
			got := runCLI(t, append([]string{"--url", srv.URL}, args...)...)
			if got.code != 0 {
				t.Fatalf("code = %d, 期望 0 (args=%q stderr=%q)", got.code, args, got.stderr)
			}
			rec := recvRecorded(t, ch)
			wantPath := expandDocPath(row.path)
			if rec.method != row.method || rec.path != wantPath {
				t.Fatalf("实际请求 = %s %s, 文档声明 %s %s（展开后 %s）", rec.method, rec.path, row.method, row.path, wantPath)
			}
		})
	}
}

// expandDocPath 把文档里的路径占位符换成测试实际发送的段值。
func expandDocPath(path string) string {
	path = strings.ReplaceAll(path, "{date}", "2026-10-01")
	return strings.ReplaceAll(path, "{id}", "7")
}

// TestCLIDocsDeclareEndpointExclusions 钉住文档对「端点总数 ≠ 命令数」的说明口径：
// 网关注册的管理面路由多于 aigatectl 暴露的命令，未暴露部分必须在文档里点名，
// 不能再用「69 个端点变成 69 条命令」这种 1:1 措辞。
func TestCLIDocsDeclareEndpointExclusions(t *testing.T) {
	for _, path := range []string{"../../docs/CLI.md", "../../docs/CLI.zh-CN.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", path, err)
		}
		doc := string(data)
		if strings.Contains(doc, "69 endpoints") || strings.Contains(doc, "69 个端点") ||
			strings.Contains(doc, "69 条命令") || strings.Contains(doc, "62 条命令") {
			t.Errorf("%s 仍含过时的 69/62 计数", path)
		}
		for _, want := range []string{"70", "85"} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s 缺少端点/命令计数 %s", path, want)
			}
		}
		// 未暴露的 22 条 MCP/护栏端点必须明确说明不进 aigatectl。
		for _, want := range []string{"MCP", "22"} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s 未说明 %s 端点不进 aigatectl", path, want)
			}
		}
		for _, banned := range []string{"/admin/model-routers", "/admin/models/", "`models list`", "`routers list`"} {
			if strings.Contains(doc, banned) {
				t.Errorf("%s 仍含退役路径/命令 %q", path, banned)
			}
		}
	}
}

// TestLegacyCommandNamesRetired 断言退役资源名在注册表中彻底消失：命令分发
// 与帮助都必须报未知资源，而不是静默命中旧路径。
func TestLegacyCommandNamesRetired(t *testing.T) {
	for _, resource := range []string{"models", "routers"} {
		t.Run(resource, func(t *testing.T) {
			srv, hits := newMockServer(t)
			got := runCLI(t, "--url", srv.URL, resource, "list")
			if got.code != 2 {
				t.Fatalf("退役资源 %s 的退出码 = %d, 期望 2 (stdout=%q)", resource, got.code, got.stdout)
			}
			if !strings.Contains(got.stderr, "unknown resource") {
				t.Fatalf("stderr = %q, 期望含 unknown resource", got.stderr)
			}
			if *hits != 0 {
				t.Fatalf("退役资源不应发出请求，实际 %d 次", *hits)
			}
		})
	}
}

// TestAllResourcesHaveHelp 保证每个资源都能通过 --help 列出命令（文档表新增资源
// 时若忘记注册会被这里发现）。
func TestAllResourcesHaveHelp(t *testing.T) {
	rows := parseDocsCommands(t)
	resources := map[string]bool{}
	for _, row := range rows {
		resources[strings.Fields(row.command)[0]] = true
	}
	names := make([]string, 0, len(resources))
	for r := range resources {
		names = append(names, r)
	}
	sort.Strings(names)
	for _, r := range names {
		if got := helpResourceCommands(t, r); len(got) == 0 {
			t.Errorf("资源 %s 的 --help 没有列出任何命令", r)
		}
	}
}
