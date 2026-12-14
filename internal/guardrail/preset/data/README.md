# 预置数据来源与再生成

本目录是 `internal/guardrail/preset` 包 `go:embed` 的预置数据，全部移植自
[](https://github.com/BerriAI/)（MIT，`Copyright (c) 2023 Berri AI`），
许可全文见同目录的 [`LICENSE.third-party-data`](./LICENSE.third-party-data)。

## 来源

| 项 | 值 |
| --- | --- |
| 上游仓库 | https://github.com/BerriAI/|
| 上游 commit | `d0db042c6dd` |
| 移植日期 | 2026-12-15 |
| 上游路径（模式） | `/proxy/guardrails/guardrail_hooks/content_filter/patterns.json` |
| 上游路径（模板） | `policy_templates.json`（仓库根） |
| 上游路径（分类） | `/proxy/guardrails/content_filter_data/categories/`（32 个）、`/proxy/guardrails/content_filter_data/policy_templates/`（28 个） |

本目录里的文件与上游的对应关系：

| 本目录 | 来源 | 是否逐字 |
| --- | --- | --- |
| `patterns.json` | `content_filter/patterns.json` | **逐字复制**（85 条模式） |
| `policy_templates.json` | 仓库根 `policy_templates.json` | 除 `category_file` 路径外**逐字**（见下方改写项 3） |
| `categories/*.json` | `content_filter_data/categories/` 下 27 个 YAML 转 JSON、5 个 JSON 原样复制 | 字段名与原结构保留 |
| `policy_categories/*.json` | `content_filter_data/policy_templates/` 下 28 个 YAML 转 JSON | 字段名与原结构保留 |
| `testdata/preset_expectations.json` | `convert.py` 用复刻版匹配逻辑跑固定语料导出 | 派生数据 |
| `convert.py` | — | 转换脚本，**不参与构建** |
| `LICENSE.third-party-data` | 上游 `LICENSE` | 逐字 |

`convert.py` 与 `LICENSE.third-party-data` 都不在 `go:embed` 的精确模式里，因此不会进入二进制
（`data_internal_test.go` 的 `TestEmbeddedSetExcludesNonDataFiles` 对此有断言）。

## 被改写项

1. **YAML → JSON**。Go 标准库不能解析 YAML，本仓库也不为此引入依赖，因此 60 个分类文件
   在移植时一次性转成 JSON。转换保留字段名与原结构（`category_name` / `keywords` /
   `exceptions` / `identifier_words` / `additional_block_words` / `inherit_from` /
   `phrase_patterns` / `always_block_keywords` / `display_name` 等），不做语义改动。
   上游 `content_filter_data/policy_templates/` 目录在本仓库落成 `policy_categories/`，
   避免与顶层「策略模板」概念混淆。
2. **8 条 RE2 不兼容模式**。`patterns.json` 里 8 条模式含 Go RE2 不支持的负向先行/后行断言
   （`us_ssn_no_dash`、`openai_api_key`、`anthropic_api_key`、`gemini_api_key`、`ipv6`、
   `fr_phone`、`uae_phone`、`sg_phone`），在 Go 侧改写为「RE2 粗定位 + Go 边界校验」，
   实现见 `../../lookaround.go`。**这两个数据文件里的正则保持上游原文不动**，
   改写只发生在代码里，便于对照上游；`testdata/preset_expectations.json` 中的期望值由
   上游正则（Python `re` 的完整语法，含断言）算出，是这些改写的等价性证据。
3. **`category_file` 归一化**。上游模板里的 `category_file` 是相对仓库根的路径（29 处：
   24 处指向 `content_filter_data/policy_templates/X.yaml`、5 处指向
   `content_filter_data/categories/Y.yaml`）。本仓库在数据打包时把它们改写成
   `policy_categories/X.json` 与 `categories/Y.json`，这样运行时直接按嵌入路径读取，
   不需要再做路径映射。除这些字符串以外 `policy_templates.json` 与上游逐字一致。

## 重新生成

```bash
# 默认数据源为 /code/（仓库检出，commit d0db042c6dd）
python3 internal/guardrail/preset/data/convert.py

# 数据源在别处时用环境变量指定
_SRC=/path/to/python3 internal/guardrail/preset/data/convert.py

# 只读比对：把源数据重新算成内存中的目标内容，与已提交的数据文件逐字节比较；
# 全程不写任何文件，不一致时退出码非零（审计用）
python3 internal/guardrail/preset/data/convert.py --check

# 语料分辨力自检：把已知的退化方向注入复刻逻辑，验证语料确实能抓到它们（只读）
python3 internal/guardrail/preset/data/convert.py --verify-sensitivity
```

脚本依赖 `pyyaml`（仅转换分类数据时需要），不依赖包本身：`patterns.json` 的匹配
语义由脚本内的复刻版函数实现（与上游 `content_filter.py` 的 `_find_pattern_spans` /
`_match_near_keyword` / `_gap_text_allowed` / `_merge_spans` / `_convert_word_number_sequence`
一一对应，文件头部注释有对照表）。

上游更新后的升级流程：

1. 切到新的上游 commit，确认 `patterns.json`、`policy_templates.json` 与两处分类目录仍在原路径；
2. 重跑 `convert.py`；
3. 若模式条数/名称有变，`data_internal_test.go` 的计数断言会失败，逐项核对后再更新断言；
4. 若正文有变，`testdata/preset_expectations.json` 会随之变化，`preset` 的等价性测试会指出
   Go 实现需要跟进的差异；
5. 同步更新本文件的 commit 与日期。

## 期望值（`testdata/preset_expectations.json`）

结构：

```json
{
  "source": {"repo": "...", "commit": "d0db042c6dd", "patterns_path": "..."},
  "generator": "internal/guardrail/preset/data/convert.py",
  "ported_on": "2026-12-15",
  "byte_offsets": true,
  "pattern_count": 85,
  "patterns": [
    {"name": "au_tfn", "category": "PII Patterns",
     "cases": [{"text": "TFN 123456789", "spans": [{"start": 4, "end": 13}]}]}
  ]
}
```

约束：

- **覆盖全部 85 条**，每条至少一个命中样例与一个不命中样例（脚本在没有命中或不命中样例时
  直接失败）；
- `spans` 是 **UTF-8 字节偏移、左闭右开**，与 Go 的 `Span` 一致（含非 ASCII 前缀的样例
  就是为验证这一点）；
- 21 条上下文型的负例覆盖情况（实测，**不是每条都覆盖三类**）：关键词缺失/值不完整
  21/21；间隔词数 > 1 共 21/21（含 `airline_pnr`）；间隔含数字 4/21
  （`nl_bsn_contextual`、`au_tfn`、`airline_pnr`、`ca_sin`）。其余上下文型的关键词很具体，
  间隔里插入数字的用例不具备额外判别力，故未逐条铺满；
- **语料分辨力有机器验证**：`--verify-sensitivity` 会把三个已知退化方向（去掉
  `re.IGNORECASE`、用 `re.ASCII` 把 `\b`/`\w`/`\s` 退化成 ASCII、把间隔数字判定退化成
  只认 `'0'-'9'`）分别注入复刻逻辑并重算全部语料，要求每个方向都至少产生 1 条不一致。
  早期 229 条语料对这三个方向**全部失明**（0 差异），补入大小写变体、非 ASCII 边界、
  全角/阿拉伯数字与 `①`/`²` 间隔用例后才具备分辨力；
- 8 条断言型各有负例覆盖断言拒绝分支（前/后贴同类字符）。
