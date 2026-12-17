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

package model

// 白盒单测：GORM 模型与 sql/init.sql 的 schema 一致性。
//
// MySQL 生产不跑 AutoMigrate，全新安装建表完全由 sql/init.sql 负责，它是单一事实源。
// 而 SQLite 本地开发走 AutoMigrate，两条路径各自演进时极易漂移：模型加了字段忘记改
// init.sql，MySQL 上就会在运行期报 Unknown column。这里把漂移挡在单测阶段。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const initSQLPath = "../../sql/init.sql"

// TestInitSQLRenameIsComplete 断言 ai_model 合并后的表集合在 MySQL 建表脚本侧完成：
// 合并表 ai_model、关联边表 ai_model_targets 必须存在，两张被合并的旧表与旧边表不得残留；
// 只服务已删 BYOK 结构的两个列（ai_model.api_key 与已退役的 BYOK 开关列）同样不得残留。
//
// 两张旧表与 settings 的 auto_router_* 列属 Task 12 的删除清单，
// 其断言在 TestInitSQLDropsLegacyStructures（legacy_structure_internal_test.go）。
//
// 断言里的旧名字一律用字符串拼接写出或带 renamed:asserts-absence 标记，避免本文件自身
// 命中 TestNoRawSQLLegacyIdentifiers 的文本扫描——那条断言禁的是**代码与裸 SQL** 里的
// 旧字面量，而这里恰恰要断言它已消失。
//
// 与 TestInitSQLMatchesModels 的区别：后者是「模型 ↔ init.sql」的双向精确比对，
// 会在 GORM 与 SQL 同时漏改时依旧通过；这里直接把旧名字钉死为不存在。
func TestInitSQLRenameIsComplete(t *testing.T) {
	tables := initSQLTables(t)

	if _, ok := tables["ai_model"]; !ok {
		t.Error("sql/init.sql 缺少表 ai_model")
	}
	if _, ok := tables["ai_model_targets"]; !ok {
		t.Error("sql/init.sql 缺少表 ai_model_targets")
	}
	if _, ok := tables["api_key_service_models"]; !ok {
		t.Error("sql/init.sql 缺少表 api_key_service_models")
	}
	if _, ok := tables["api_key_model_rate_limits"]; !ok {
		t.Error("sql/init.sql 缺少表 api_key_model_rate_limits")
	}
	if _, ok := tables["ai_models"]; ok { // renamed:asserts-absence
		t.Error("sql/init.sql 仍定义旧表 ai_models（应为 ai_model）") // renamed:asserts-absence
	}
	for _, gone := range []string{"provider_models", "service_models", "service_model_targets"} { // renamed:asserts-absence
		if _, ok := tables[gone]; ok {
			t.Errorf("sql/init.sql 仍定义旧表 %s（合并为 ai_model / ai_model_targets）", gone)
		}
	}

	// 已无读写者的两列：与 GORM 字段一起删除，保持双向精确比对。
	for _, gone := range []struct{ table, column string }{
		{"ai_model", "api_key"},
		{"ai_model", "user_key_required"}, // renamed:asserts-absence
	} {
		cols, ok := tables[gone.table]
		if !ok {
			t.Errorf("sql/init.sql 缺少表 %q", gone.table)
			continue
		}
		if cols[gone.column] {
			t.Errorf("sql/init.sql 的表 %q 仍保留已废弃的列 %q", gone.table, gone.column)
		}
	}
}

// modelTables 返回 SQLite 上由 AutoMigrate 建出的真实表名与列集合，作为「模型一侧」的事实。
func modelTables(t *testing.T, store *Store) map[string]map[string]bool {
	t.Helper()

	db, err := store.db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	tableRows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("list sqlite tables: %v", err)
	}
	var names []string
	for tableRows.Next() {
		var name string
		if err := tableRows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		names = append(names, name)
	}
	if err := tableRows.Err(); err != nil {
		t.Fatalf("iterate table names: %v", err)
	}
	_ = tableRows.Close()

	out := map[string]map[string]bool{}
	for _, table := range names {
		colRows, err := db.Query("PRAGMA table_info(`" + table + "`)")
		if err != nil {
			t.Fatalf("pragma table_info(%s): %v", table, err)
		}
		out[table] = map[string]bool{}
		for colRows.Next() {
			var (
				cid       int
				name, typ string
				notNull   int
				dflt      any
				pk        int
			)
			if err := colRows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
				t.Fatalf("scan column of %s: %v", table, err)
			}
			out[table][name] = true
		}
		if err := colRows.Err(); err != nil {
			t.Fatalf("iterate columns of %s: %v", table, err)
		}
		_ = colRows.Close()
	}
	return out
}

var (
	createTableRe = regexp.MustCompile("(?s)CREATE TABLE IF NOT EXISTS `(\\w+)` \\((.*?)\\n\\) ENGINE")
	columnLineRe  = regexp.MustCompile("^\\s+`(\\w+)`\\s+\\w")
	uniqueKeyRe   = regexp.MustCompile("^\\s+UNIQUE KEY `(\\w+)` \\(([^)]+)\\)")
)

// initSQLTables 解析 sql/init.sql 中每张表的列名。
func initSQLTables(t *testing.T) map[string]map[string]bool {
	t.Helper()

	path, err := filepath.Abs(initSQLPath)
	if err != nil {
		t.Fatalf("resolve %s: %v", initSQLPath, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	out := map[string]map[string]bool{}
	for _, m := range createTableRe.FindAllStringSubmatch(string(raw), -1) {
		table, body := m[1], m[2]
		out[table] = map[string]bool{}
		for _, line := range strings.Split(body, "\n") {
			if c := columnLineRe.FindStringSubmatch(line); c != nil {
				out[table][c[1]] = true
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no CREATE TABLE statement parsed from %s", path)
	}
	return out
}

// TestInitSQLMatchesModels 断言 MySQL 建表脚本与 GORM 模型在表、列两个层面完全一致。
// 任何一侧多出或缺少表/列都会失败，并指出具体名称。
func TestInitSQLMatchesModels(t *testing.T) {
	store, err := Open(DBTypeSQLite, "file:"+filepath.Join(t.TempDir(), "schema.db")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}

	fromModels := modelTables(t, store)
	fromSQL := initSQLTables(t)

	for table, wantCols := range fromModels {
		gotCols, ok := fromSQL[table]
		if !ok {
			t.Errorf("sql/init.sql 缺少表 %q（GORM 模型已定义）", table)
			continue
		}
		for col := range wantCols {
			if !gotCols[col] {
				t.Errorf("表 %q 的列 %q 存在于 GORM 模型但 sql/init.sql 未定义", table, col)
			}
		}
		for col := range gotCols {
			if !wantCols[col] {
				t.Errorf("表 %q 的列 %q 存在于 sql/init.sql 但 GORM 模型未定义", table, col)
			}
		}
	}
	for table := range fromSQL {
		if _, ok := fromModels[table]; !ok {
			t.Errorf("sql/init.sql 多出表 %q（GORM 模型未定义，全新安装会建出无人使用的表）", table)
		}
	}
}

// 下游实体表与计费快照表的唯一约束：表名 → 唯一键名 → 列集合。
// TestInitSQLMatchesModels 只比对表与列、不解析 UNIQUE KEY，故在此单独钉住。
var newTableUniqueKeys = map[string]map[string]map[string]bool{
	"ai_model": {
		"uk_ai_model_auto_key": {"auto_key": true},
	},
	"api_key_service_models": {
		"uk_api_key_service_model": {"api_key_id": true, "model_id": true},
	},
	"ai_model_targets": {
		"uk_ai_model_targets": {
			"router_id": true, "upstream_id": true, "scope": true, "scope_id": true,
		},
	},
	"ai_model_prices": {
		"uk_ai_model_prices_effective": {"provider_model_id": true, "effective_at": true},
	},
	"ai_model_price_rates": {
		"uk_ai_model_price_rates_combo": {
			"price_id": true, "component": true, "period": true, "context_min_tokens": true,
		},
	},
	"api_key_model_rate_limits": {
		"uk_api_key_model_rate_limits": {"api_key_id": true, "model_id": true},
	},
}

// initSQLUniqueKeys 解析 sql/init.sql 的 UNIQUE KEY 声明（只保留有唯一键的表）。
func initSQLUniqueKeys(t *testing.T) map[string]map[string]map[string]bool {
	t.Helper()

	path, err := filepath.Abs(initSQLPath)
	if err != nil {
		t.Fatalf("resolve %s: %v", initSQLPath, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	out := map[string]map[string]map[string]bool{}
	for _, m := range createTableRe.FindAllStringSubmatch(string(raw), -1) {
		table, body := m[1], m[2]
		for _, line := range strings.Split(body, "\n") {
			u := uniqueKeyRe.FindStringSubmatch(line)
			if u == nil {
				continue
			}
			if out[table] == nil {
				out[table] = map[string]map[string]bool{}
			}
			cols := map[string]bool{}
			for _, col := range strings.Split(u[2], ",") {
				cols[strings.Trim(strings.TrimSpace(col), "`")] = true
			}
			out[table][u[1]] = cols
		}
	}
	return out
}

// sqliteUniqueKeys 读取 AutoMigrate 建出的真实唯一索引（表名 → 索引名 → 列集合）。
func sqliteUniqueKeys(t *testing.T, store *Store) map[string]map[string]map[string]bool {
	t.Helper()

	db, err := store.db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	out := map[string]map[string]map[string]bool{}
	for table := range newTableUniqueKeys {
		rows, err := db.Query("PRAGMA index_list(`" + table + "`)")
		if err != nil {
			t.Fatalf("pragma index_list(%s): %v", table, err)
		}
		var names []string
		for rows.Next() {
			var (
				seq, unique, partial int
				name, origin         string
			)
			if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
				t.Fatalf("scan index of %s: %v", table, err)
			}
			if unique == 1 {
				names = append(names, name)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate indexes of %s: %v", table, err)
		}
		_ = rows.Close()

		for _, name := range names {
			colRows, err := db.Query("PRAGMA index_info(`" + name + "`)")
			if err != nil {
				t.Fatalf("pragma index_info(%s): %v", name, err)
			}
			cols := map[string]bool{}
			for colRows.Next() {
				var seqno, cid int
				var col string
				if err := colRows.Scan(&seqno, &cid, &col); err != nil {
					t.Fatalf("scan index column of %s: %v", name, err)
				}
				cols[col] = true
			}
			if err := colRows.Err(); err != nil {
				t.Fatalf("iterate index columns of %s: %v", name, err)
			}
			_ = colRows.Close()
			if out[table] == nil {
				out[table] = map[string]map[string]bool{}
			}
			out[table][name] = cols
		}
	}
	return out
}

func sameCols(a, b map[string]bool) bool {
	for col := range a {
		if !b[col] {
			return false
		}
	}
	for col := range b {
		if !a[col] {
			return false
		}
	}
	return true
}

// TestInitSQLUniqueKeys 断言下游实体表、计费快照表与限流表的唯一键在 MySQL 建表脚本与 GORM 模型两侧同名同列。
func TestInitSQLUniqueKeys(t *testing.T) {
	store, err := Open(DBTypeSQLite, "file:"+filepath.Join(t.TempDir(), "schema.db")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}

	sides := map[string]map[string]map[string]map[string]bool{
		"sql/init.sql": initSQLUniqueKeys(t),
		"GORM 模型":      sqliteUniqueKeys(t, store),
	}
	for table, wantKeys := range newTableUniqueKeys {
		for side, tables := range sides {
			got := tables[table]
			if got == nil {
				t.Errorf("%s 缺少表 %q 的唯一键定义", side, table)
				continue
			}
			for keyName, wantCols := range wantKeys {
				if !sameCols(got[keyName], wantCols) {
					t.Errorf("%s 表 %q 的唯一键 %q 列集合不符：got %v, want %v", side, table, keyName, got[keyName], wantCols)
				}
			}
			for keyName := range got {
				if _, ok := wantKeys[keyName]; !ok {
					t.Errorf("%s 表 %q 多出唯一键 %q", side, table, keyName)
				}
			}
		}
	}
}
