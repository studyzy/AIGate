# 预置数据来源与再生成

本目录是 `internal/guardrail/preset` 包 `go:embed` 的预置数据。其中部分内容按 MIT 许可使用
第三方数据（`Copyright (c) 2023 Berri AI`），许可全文见同目录的
[`LICENSE.third-party-data`](./LICENSE.third-party-data)。

## 数据源结构

| 项 | 值 |
| --- | --- |
| 数据集版本 | `d0db042c6dd` |
| 本地化日期 | 2026-12-15 |
| 模式文件（相对数据源根） | `proxy/guardrails/guardrail_hooks/content_filter/patterns.json` |
| 模板文件（相对数据源根） | `policy_templates.json` |
| 分类文件（相对数据源根） | `proxy/guardrails/content_filter_data/categories/`、`proxy/guardrails/content_filter_data/policy_templates/` |

本目录里的文件与数据源的对应关系：

| 本目录 | 数据源文件 | 处理方式 |
| --- | --- | --- |
| `patterns.json` | `content_filter/patterns.json` | 结构与原文一致（85 条模式） |
| `policy_templates.json` | 数据源根 `policy_templates.json` | 字段命名本地化并改写 `category_file`（见下方改写项 3） |
| `policy_templates_zh.json` | —（本仓库新增） | 模板卡片展示字段的中文覆盖（见下方「本地新增」） |
| `categories/*.json` | `content_filter_data/categories/` 下 27 个 YAML 转 JSON、5 个 JSON 原样复制 | 字段名与原结构保留 |
| `policy_categories/*.json` | `content_filter_data/policy_templates/` 下 28 个 YAML 转 JSON | 字段名与原结构保留 |
| `testdata/preset_expectations.json` | `convert.py` 用参考匹配语义跑固定语料导出 | 派生数据 |
| `convert.py` | — | 转换脚本，**不参与构建** |
| `LICENSE.third-party-data` | 第三方数据的 MIT 许可全文 | 原样 |

`convert.py` 与 `LICENSE.third-party-data` 都不在 `go:embed` 的精确模式里，因此不会进入二进制
（`data_internal_test.go` 的 `TestEmbeddedSetExcludesNonDataFiles` 对此有断言）。

## 本地化与改写项

1. **YAML → JSON**。Go 标准库不能解析 YAML，本仓库也不为此引入依赖，因此 60 个分类文件
   在打包时一次性转成 JSON。转换保留字段名与原结构（`category_name` / `keywords` /
   `exceptions` / `identifier_words` / `additional_block_words` / `inherit_from` /
   `phrase_patterns` / `always_block_keywords` / `display_name` 等），不做语义改动。
   数据源的 `content_filter_data/policy_templates/` 目录在本仓库落成 `policy_categories/`，
   避免与顶层「策略模板」概念混淆。
2. **8 条 RE2 不兼容模式**。`patterns.json` 里 8 条模式含 Go RE2 不支持的负向先行/后行断言
   （`us_ssn_no_dash`、`openai_api_key`、`anthropic_api_key`、`gemini_api_key`、`ipv6`、
   `fr_phone`、`uae_phone`、`sg_phone`），在 Go 侧改写为「RE2 粗定位 + Go 边界校验」，
   实现见 `../../lookaround.go`。**这两个数据文件里的正则保持原文不动**，
   改写只发生在代码里，便于对照数据源；`testdata/preset_expectations.json` 中的期望值由
   原正则（Python `re` 的完整语法，含断言）算出，是这些改写的等价性证据。
3. **字段命名本地化与 `category_file` 归一化**。参数块键统一为 `guardrail_params`，
   内容过滤类型名统一为 `content_filter`；模板里的 `category_file` 是相对数据源根的路径
   （29 处：24 处指向 `content_filter_data/policy_templates/X.yaml`、5 处指向
   `content_filter_data/categories/Y.yaml`）。本仓库在数据打包时把它们改写成
   `policy_categories/X.json` 与 `categories/Y.json`，这样运行时直接按嵌入路径读取，
   不需要再做路径映射；网关自称也统一为 `this gateway`。

## 本地新增：模板展示字段覆盖

`policy_templates_zh.json` 是本仓库新增的模板卡片展示字段中文覆盖，不是数据源文件。顶层数组
按 `id` 对应 `policy_templates.json` 的模板，只含 `title`、`description`、`complexity`、`tags`
与可选的 `parameters[].label` / `placeholder`，不重复护栏定义。当前语言代码为 `zh-CN`，由
`preset.PolicyTemplatesLocalized` 按 `preset/policyTemplateLocales` 的映射读取；缺 `id` 或字段为空
时回退英文。`convert.py` 不生成也不改写该文件，重跑转换或 `--check` 不影响它；增加语种时新增
`policy_templates_<lang>.json`、在映射里登记并加入 `go:embed`。

## 重新生成

```bash
# DATASET_SRC 指向数据源根（其下应有 proxy/guardrails/... 结构与 policy_templates.json）
DATASET_SRC=/path/to/dataset python3 internal/guardrail/preset/data/convert.py

# 只读比对：把源数据重新算成内存中的目标内容，与已提交的数据文件逐字节比较；
# 全程不写任何文件，不一致时退出码非零（审计用）
DATASET_SRC=/path/to/dataset python3 internal/guardrail/preset/data/convert.py --check

# 语料分辨力自检：把已知的退化方向注入参考实现，验证语料确实能抓到它们（只读）
DATASET_SRC=/path/to/dataset python3 internal/guardrail/preset/data/convert.py --verify-sensitivity
```

脚本依赖 `pyyaml`（仅转换分类数据时需要），不依赖任何外部运行时：`patterns.json` 的匹配
语义由脚本内的参考实现提供（与数据集的 `_find_pattern_spans` /
`_match_near_keyword` / `_gap_text_allowed` / `_merge_spans` / `_convert_word_number_sequence`
一一对应，文件头部注释有对照表）。

数据源更新后的升级流程：

1. 确认 `patterns.json`、`policy_templates.json` 与两处分类目录仍在原路径；
2. 重跑 `convert.py`；
3. 若模式条数/名称有变，`data_internal_test.go` 的计数断言会失败，逐项核对后再更新断言；
4. 若正文有变，`testdata/preset_expectations.json` 会随之变化，`preset` 的等价性测试会指出
   Go 实现需要跟进的差异；
5. 同步更新本文件的版本与日期。

数据源新增或改名的模板需要手动补齐 `policy_templates_zh.json`，否则 `template` 包的覆盖完整性
测试会失败。

## 期望值（`testdata/preset_expectations.json`）

结构：

```json
{
  "source": {"dataset_version": "d0db042c6dd", "patterns_path": "proxy/.../patterns.json"},
  "generator": "internal/guardrail/preset/data/convert.py",
  "generated_on": "2026-12-15",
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
  只认 `'0'-'9'`）分别注入参考实现并重算全部语料，要求每个方向都至少产生 1 条不一致。
  早期 229 条语料对这三个方向**全部失明**（0 差异），补入大小写变体、非 ASCII 边界、
  全角/阿拉伯数字与 `①`/`²` 间隔用例后才具备分辨力；
- 8 条断言型各有负例覆盖断言拒绝分支（前/后贴同类字符）。
