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

// 三张下游实体表的唯一约束：表名 → 唯一键名 → 列集合。
// TestInitSQLMatchesModels 只比对表与列、不解析 UNIQUE KEY，故在此单独钉住。
var newTableUniqueKeys = map[string]map[string]map[string]bool{
	"service_models": {
		"uk_service_models_name_key": {"name_key": true},
	},
	"api_key_service_models": {
		"uk_api_key_service_model": {"api_key_id": true, "service_model_id": true},
	},
	"service_model_targets": {
		"uk_service_model_targets": {
			"service_model_id": true, "provider_model_id": true, "scope": true, "scope_id": true,
		},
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

// TestInitSQLUniqueKeys 断言三张新表的唯一键在 MySQL 建表脚本与 GORM 模型两侧同名同列。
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
