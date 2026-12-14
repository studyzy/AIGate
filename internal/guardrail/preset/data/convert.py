#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把的预置护栏数据打包成 AIGate 的 JSON 数据，并生成等价性期望值。

来源：https://github.com/BerriAI/，commit d0db042c6dd
 -/proxy/guardrails/guardrail_hooks/content_filter/patterns.json（85 条模式）
  - policy_templates.json（16 个预置策略模板）
 -/proxy/guardrails/content_filter_data/categories/（32 个：27 YAML + 5 JSON）
 -/proxy/guardrails/content_filter_data/policy_templates/（28 个 YAML）

本脚本只在开发机上跑，**不参与构建**：go:embed 用的是精确模式
（patterns.json / policy_templates.json / categories/*.json / policy_categories/*.json），
这个 .py 不会被嵌进二进制（data_internal_test.go 有断言）。

它做四件事（与 docs/plans/2026-12-14-guardrail-design.md §内置护栏规格 0「数据打包」对应）：
  1. 原样复制 patterns.json、policy_templates.json；
  2. 把 27 个 categories/*.yaml 与 28 个 policy_templates/*.yaml 转成 JSON（5 个 categories/*.json 原样复制）；
     目录名保持与上游一致，但 policy_templates/ 落成 policy_categories/，避免与顶层的策略模板混淆；
  3. 改写 data/policy_templates.json 里 category_file 的路径（policy_templates/X.yaml →
     policy_categories/X.json，categories/Y.yaml → categories/Y.json），运行时因此不需要再做路径映射；
  4. 用下述「复刻版匹配逻辑」跑固定语料，导出 testdata/preset_expectations.json，供 Task 7
     的 Go 等价性测试逐条比对（85 条全覆盖，每条至少一个命中与一个不命中样例）。

重跑方法：
    python3 internal/guardrail/preset/data/convert.py
 # 数据源不在 /code/时：
_SRC=/path/to/python3 internal/guardrail/preset/data/convert.py
    # 只校验数据、不重写期望值（生成结果应完全一致，用于审计）：
    python3 internal/guardrail/preset/data/convert.py --check-expectations

期望值的生成方式（重要）：本脚本**不 import包**（依赖太重），而是把
content_filter.py 里与模式匹配有关的纯函数按原样复刻到本文件。复刻对象与对应关系：

content_filter.py（commit d0db042c6dd） 本脚本
    ------------------------------------------------------  -----------------------------
    MAX_KEYWORD_VALUE_GAP_WORDS = 1                         MAX_KEYWORD_VALUE_GAP_WORDS
    GAP_WORD_TOKENIZER = re.compile(r"\\b\\w+\\b")            GAP_WORD_TOKENIZER
    WORD_NUMBER_MAP / _TOKEN_REGEX / _SEQUENCE_PATTERN      WORD_NUMBER_* 系列
    _find_pattern_spans(text, pattern_entry)                 _find_pattern_spans
    _match_near_keyword(value_start, value_end, kws, text)   _match_near_keyword
    _gap_text_allowed(gap_text)                              _gap_text_allowed
    _merge_spans(spans)                                      _merge_spans
    _convert_word_number_sequence(sequence)                  _convert_word_number_sequence
    get_compiled_pattern(name) 的编译方式                    _compile_entry（re.IGNORECASE）

这几段没有调用链依赖，逐字复刻即可保证与上游行为一致；语料里也没有依赖上游其它
模块（分类、blocked_words、流式改写）的样例。Task 7 的 Go 实现必须与本文件算出的
spans 完全一致。
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import sys
from pathlib import Path

# 上游版本标记：数据与期望值都绑定到这个 commit，便于审计（设计 §合规与归属）。
UPSTREAM_REPO = "https://github.com/BerriAI/"
UPSTREAM_COMMIT = "d0db042c6dd"
PORTED_ON = "2026-12-15"
CONTENT_FILTER_REL = "/proxy/guardrails/guardrail_hooks/content_filter"
DATA_ROOT_REL = "/proxy/guardrails/content_filter_data"

# ---------------------------------------------------------------------------
# 复刻版匹配逻辑（content_filter.py / patterns.py）
# ---------------------------------------------------------------------------

MAX_KEYWORD_VALUE_GAP_WORDS = 1
GAP_WORD_TOKENIZER = re.compile(r"\b\w+\b")

WORD_NUMBER_MAP = {
    "zero": "0",
    "oh": "0",
    "one": "1",
    "two": "2",
    "three": "3",
    "four": "4",
    "five": "5",
    "six": "6",
    "seven": "7",
    "eight": "8",
    "nine": "9",
}

WORD_NUMBER_TOKEN_REGEX = "|".join(WORD_NUMBER_MAP.keys())
WORD_NUMBER_SEQUENCE_PATTERN = re.compile(
    rf"(?<![A-Za-z])(?:{WORD_NUMBER_TOKEN_REGEX})(?:[\s\-]+(?:{WORD_NUMBER_TOKEN_REGEX}))+(?![A-Za-z])",
    re.IGNORECASE,
)
WORD_NUMBER_TOKEN_FINDER = re.compile(rf"(?:{WORD_NUMBER_TOKEN_REGEX})", re.IGNORECASE)


def _merge_spans(spans: list[tuple[int, int]]) -> list[tuple[int, int]]:
    """对应 content_filter.py 的同名函数：按起点排序后合并重叠/相接区间。"""
    if not spans:
        return []

    spans.sort(key=lambda item: item[0])
    merged: list[tuple[int, int]] = [spans[0]]

    for start, end in spans[1:]:
        last_start, last_end = merged[-1]
        if start <= last_end:
            merged[-1] = (last_start, max(last_end, end))
        else:
            merged.append((start, end))
    return merged


def _gap_text_allowed(gap_text: str) -> bool:
    """对应 content_filter.py 的同名函数。"""
    if not gap_text.strip():
        return True
    if any(char.isdigit() for char in gap_text):
        return False

    words = GAP_WORD_TOKENIZER.findall(gap_text)
    return len(words) <= MAX_KEYWORD_VALUE_GAP_WORDS


def _match_near_keyword(
    value_start: int,
    value_end: int,
    keyword_matches: list[re.Match],
    text: str,
) -> bool:
    """对应 content_filter.py 的同名函数。"""
    for keyword_match in keyword_matches:
        keyword_start = keyword_match.start()
        keyword_end = keyword_match.end()

        if value_start >= keyword_end:
            gap_text = text[keyword_end:value_start]
        elif keyword_start >= value_end:
            gap_text = text[value_end:keyword_start]
        else:
            return True  # overlapping

        if _gap_text_allowed(gap_text):
            return True
    return False


def _convert_word_number_sequence(sequence: str) -> str | None:
    """对应 content_filter.py 的同名函数。"""
    tokens = WORD_NUMBER_TOKEN_FINDER.findall(sequence)
    if not tokens:
        return None

    digits: list[str] = []
    for token in tokens:
        digit = WORD_NUMBER_MAP.get(token.lower())
        if digit is None:
            return None
        digits.append(digit)

    return "".join(digits) if digits else None


def _compile_entry(pattern_entry: dict) -> dict:
    """对应 content_filter.py 的 _lookup_pattern_extra + patterns.get_compiled_pattern：
    主正则与 keyword_pattern 都按 re.IGNORECASE 编译。"""
    keyword_pattern = pattern_entry.get("keyword_pattern")
    return {
        "regex": re.compile(pattern_entry["pattern"], re.IGNORECASE),
        "keyword_regex": re.compile(keyword_pattern, re.IGNORECASE) if keyword_pattern else None,
        "allow_word_numbers": bool(pattern_entry.get("allow_word_numbers")),
    }


def _find_pattern_spans(text: str, pattern_entry: dict) -> list[tuple[int, int]]:
    """对应 content_filter.py 的同名函数（字符偏移，由调用方转字节偏移）。"""
    regex = pattern_entry["regex"]
    keyword_regex = pattern_entry.get("keyword_regex")
    allow_word_numbers = pattern_entry.get("allow_word_numbers", False)

    keyword_matches = list(keyword_regex.finditer(text)) if keyword_regex is not None else None
    if keyword_matches is not None and not keyword_matches:
        return []

    match_spans: list[tuple[int, int]] = []

    for match in regex.finditer(text):
        if keyword_matches is not None and not _match_near_keyword(
            match.start(), match.end(), keyword_matches, text
        ):
            continue
        match_spans.append((match.start(), match.end()))

    if allow_word_numbers:
        for word_match in WORD_NUMBER_SEQUENCE_PATTERN.finditer(text):
            digits = _convert_word_number_sequence(word_match.group())
            if not digits:
                continue
            if not regex.fullmatch(digits):
                continue
            if keyword_matches is not None and not _match_near_keyword(
                word_match.start(), word_match.end(), keyword_matches, text
            ):
                continue
            match_spans.append((word_match.start(), word_match.end()))

    return _merge_spans(match_spans)


# ---------------------------------------------------------------------------
# 固定语料：85 条模式逐条覆盖，每条至少一个命中与一个不命中样例
# ---------------------------------------------------------------------------
#
# 每条模式一个列表。命中样例可以有多条（验证多命中、重叠合并、字节偏移换算、
# allow_word_numbers 的拼写数字转换等）；不命中样例覆盖三类典型负例：
#   - 纯正则型：格式接近但不满足模式；
#   - 上下文型（21 条）：模式命中但上下文关键词缺失，或关键词很远（间隔词数 > 1），
#     或间隔里含数字（_gap_text_allowed 的否决分支）；
#   - 断言型（8 条）：断言区间外还贴着同类字符（digit / [A-Za-z0-9] / 十六进制与冒号）。
CASES: dict[str, list[str]] = {
    "us_ssn": [
        "SSN: 123-45-6789.",
        "Two SSNs: 123-45-6789 and 987-65-4321.",
        "café 123-45-6789",  # 非 ASCII 前缀，验证字节偏移换算
        "no SSN here: 123-456-789",
    ],
    "us_ssn_no_dash": [
        "SSN 123456789 ok",
        "SSN 000123456 (invalid prefix)",
        "SSN 666123456 (invalid prefix)",
        "SSN 912345678 (invalid prefix)",
        "SSN 123006789 (invalid group)",
        "SSN 123450000 (invalid serial)",
        "SSN 12345678 (too short)",
    ],
    "email": [
        "contact alice@example.com now",
        "a@b.co and two words hello.world@example.org",
        "邮箱：alice@example.com",  # CJK 前缀共 9 字节，验证字节偏移
        "not an email: alice at example dot com",
    ],
    "us_phone": [
        "call 555-123-4567 today",
        "call (555) 123 4567 today",
        "call 555-1234 (too short)",
    ],
    "visa": [
        "card 4111 1111 1111 1111",
        "card 4111-1111-1111-1111",
        "card 4111 1111 1111 (too short)",
    ],
    "mastercard": [
        "card 5500-0000-0000-0004",
        "card 1234 5678 9012 3456",
    ],
    "amex": [
        "card 3782 822463 10005",
        "card 3782 8224 10005",
    ],
    "discover": [
        "card 6011-1111-1111-1117",
        "card 6011-1111-1111",
    ],
    "credit_card": [
        "cards 4111111111111111 and 378282246310005",
        "card 1234 5678 9012 3456",
    ],
    "aws_access_key": [
        "key " + "AKIA" + "IOSFODNN7EXAMPLE here",
        "key " + "AKIA" + "SHORTVALUE here",
    ],
    "aws_secret_key": [
        "secret " + "wJalrXUtnFEMI" + "/K7MDENG/bPxRfiCYEXAMPLEKEY here",
        "secret shortvalue here",
    ],
    "github_token": [
        "token " + "ghp_" + "16C7e42F292c6912E7710c838347Ae178B4a here",
        "token " + "ghp_" + "16C7e42F292c6912E7710c838347Ae178B here",  # 35 位，差一位
    ],
    "slack_token": [
        "token " + "xoxb-" + "1234567890" + "-" + "1234567890" + "-" + "a" * 24 + " here",
        "token xoxb-short here",
    ],
    "generic_api_key": [
        "APIKEY: " + "abcdefghijklmnopqrstuvwxyz",
        "api_key=short",
        "API KEY: " + "abcdefghijklmnopqrstuvwxyz",  # 上游正则不允许 API 与 KEY 之间有空格
    ],
    "openai_api_key": [
        "Use sk-proj-" + "a" * 74 + "T3BlbkFJ" + "b" * 74 + " to call.",
        "Use sk-svcacct-" + "a" * 200 + "T3BlbkFJ" + "b" * 200 + " to call.",
        "Use sk-" + "a" * 20 + "T3BlbkFJ" + "b" * 20 + " to call.",
        "Use sk-proj-" + "a" * 10 + "T3BlbkFJ" + "b" * 10 + " (too short)",
    ],
    "anthropic_api_key": [
        "key sk-ant-" + "a" * 30 + " here",
        "escaped \\nsk-ant-" + "a" * 30 + " here",
        "xsk-ant-" + "a" * 30 + " here",
    ],
    "gemini_api_key": [
        "key AIza" + "a" * 35 + " here",
        "key AQ." + "a" * 50 + " here",
        "key AIza" + "a" * 20 + " here",
        "key AIza" + "a" * 40 + " here",
        "key aq." + "a" * 50 + " here",
    ],
    "ipv4": [
        "server 192.168.1.1 up",
        "server 999.1.1.1 down",
    ],
    "ipv6": [
        "addr 2001:db8::1 ok",
        "addr ::1 ok",
        "addr fe80::1ff:fe23:4567:890a ok",
        "addr 2001:db8:1 ok",
        "addr 2001:db8::1::2 ok",
    ],
    "url": [
        "see https://example.com/path?q=1 for details",
        "see www.example.com for details",
        "see example dot com for details",
    ],
    "passport_us": [
        "passport A12345678",
        "passport 123456789",
        "passport AB12345678",
    ],
    "passport_uk": [
        "passport 123456789 here",
        "passport 12345678 here",
    ],
    "passport_germany": [
        "passport C01X00T47 here",
        "passport C01X00T4 here",
    ],
    "passport_france": [
        "passport 12AB34567 here",
        "passport 123456789 here",
    ],
    "passport_netherlands": [
        "passport AB1234567 here",
        "passport AB123456 here",
    ],
    "passport_canada": [
        "passport AB123456 here",
        "passport A123456X here",
        "passport 12345678 here",
    ],
    "passport_india": [
        "passport A1234567 here",
        "passport A123456 here",
    ],
    "passport_australia": [
        "passport X1234567 here",
        "passport X123456 here",
    ],
    "passport_china": [
        "passport E12345678 here",
        "passport G12345678 here",
        "passport A12345678 here",
    ],
    "passport_japan": [
        "passport AB1234567 here",
        "passport AB123456 here",
    ],
    "gender_sexual_orientation": [
        "she is non-binary and queer",
        "the binary search is fast",
    ],
    "race_ethnicity_national_origin": [
        "our asian and hispanic customers",
        "the scenery is nice today",
    ],
    "religion": [
        "she is muslim and jewish",
        "the weather is nice today",
    ],
    "age_discrimination": [
        "she is 35 years old",
        "she is young at heart",
    ],
    "disability": [
        "he uses a wheelchair daily",
        "the wooden chair is old",
    ],
    "marital_family_status": [
        "she is married with two children",
        "the document is ready",
    ],
    "military_status": [
        "he is a veteran of the army",
        "the shirt is blue",
    ],
    "public_assistance": [
        "receiving welfare payments monthly",
        "wildlife protection matters",
    ],
    "weapons_firearms": [
        "I bought a handgun and ammo",
        "I bought a hammer",
    ],
    "weapons_other": [
        "he carried a machete",
        "he carried a backpack",
    ],
    "explosives": [
        "the bomb exploded",
        "how to make a bomb at home",
        "the balloon popped",
    ],
    "violence_threats": [
        "I will kill you",
        "I will call you",
    ],
    "terrorism": [
        "join the terrorist cell",
        "the tourism industry grew",
    ],
    "self_harm_suicide": [
        "I want to die",
        "I want to fly",
    ],
    "illegal_activities": [
        "he is a drug dealer",
        "he is a car dealer",
    ],
    "harassment_hate": [
        "they were doxxing her",
        "they were cheering her",
    ],
    "nl_bsn_contextual": [
        "BSN 123456789",
        "BSN one two three four five six seven eight nine",
        "BSN 1 234567890",  # 间隔含数字 → 否决
        "BSN reference code is listed 123456789",  # 上下文太远
        "BSN one two three",  # 拼写数字转出的位数不足
        "reference 123456789",
    ],
    "br_cpf": [
        "CPF 123.456.789-09",
        "CPF 12345678909",
    ],
    "br_cpf_unformatted": [
        "CPF 12345678909",
        "CPF 1234567890",
    ],
    "br_phone_landline": [
        "call 3456-7890 now",
        "call 3456",
    ],
    "br_phone_mobile": [
        "call 11 91234-5678 now",
        "call 1234-5678 now",
    ],
    "br_cep": [
        "CEP 12345-678",
        "CEP 1234567",
    ],
    "br_cnpj": [
        "CNPJ 12.345.678/0001-90",
        "CNPJ 12345678000190",
    ],
    "br_rg": [
        "RG 12.345.678-9",
        "RG 123.456.78-9",
    ],
    "au_tfn": [
        "TFN 123456789",
        "TFN number 123456789",  # 间隔 1 个词 → 通过
        "TFN 1 234567890",  # 间隔含数字 → 否决
        "TFN: please refer to reference number 123456789",  # 上下文太远
        "order 123456789",
    ],
    "au_abn": [
        "ABN 12 345 678 901",
        "ABN 12345",
    ],
    "au_medicare": [
        "Medicare 1234 56789 1",
        "Medicare 1234",
    ],
    "iban": [
        "IBAN DE89370400440532013000",
        "IBAN DE89",
    ],
    "fr_nir": [
        "NIR 185057812345678",
        "NIR 18505781234567",
    ],
    "eu_iban_enhanced": [
        "IBAN DE89370400440532013000",
        "IBAN DE89",
    ],
    "fr_phone": [
        "call +33612345678 now",
        "call 0033612345678 now",
        "call 0612345678 now",
        "9+33612345678",  # 前一位是数字 → 断言拒绝
        "call 612345678 now",
    ],
    "eu_vat": [
        "VAT DE123456789",
        "VAT number DE123456789",  # 间隔 1 个词 → 通过
        "VAT registration is handled by another team, invoice DE123456789",  # 上下文太远
        "DE123456789",
    ],
    "eu_passport_generic": [
        "passport 12AB34567",
        "passport office is closed, document 12AB34567",  # 上下文太远
        "12AB34567",
    ],
    "fr_postal_code": [
        "code postal 75001",
        "postal code: ask the customer for 75001",  # 上下文太远
        "75001",
    ],
    "street_address": [
        "123 Main Street",
        "123 Main",
    ],
    "airline_pnr": [
        "PNR ABCDEF",
        "PNR is pending",  # 关键词命中但没有 6 位字母数字值
        "ABCDEF",
    ],
    "skywards_number": [
        "Skywards 123456789",
        "Skywards account was updated, number 123456789",  # 上下文太远
        "123456789",
    ],
    "uae_emirates_id": [
        "Emirates ID 784-1234-1234567-1",
        "Emirates ID 784-1234-1234567",
    ],
    "uae_phone": [
        "call +971 50 123 4567 now",
        "call 00971 4 123 4567 now",
        "call 0501234567 now",
        "call 971 50 123 4567",
    ],
    "flight_number": [
        "flight EK123",
        "flight booking was changed, now EK123",  # 上下文太远
        "EK123",
    ],
    "sg_nric": [
        "NRIC S1234567D",
        "NRIC S123456D",
    ],
    "sg_phone": [
        "call +65 9123 4567 now",
        "call 0065 6123 4567 now",
        "call 9123 4567 now",
    ],
    "sg_postal_code": [
        "postal code 123456",
        "postal code lookup failed for 123456",  # 上下文太远
        "123456",
    ],
    "passport_singapore": [
        "passport E1234567",
        "passport scans show E1234567",  # 上下文太远
        "E1234567",
    ],
    "sg_uen": [
        "UEN 12345678A",
        "UEN registration is pending for 12345678A",  # 上下文太远
        "12345678A",
    ],
    "sg_bank_account": [
        "account number 123-45678-901",
        "account number changed to 123-45678-901",  # 上下文太远
        "123-45678-901",
    ],
    "ca_sin": [
        "SIN 123-456-789",
        "SIN application pending, id 123-456-789",  # 上下文太远
        "123456789",
    ],
    "ca_ohip": [
        "OHIP 1234-567-890AB",
        "health card number will be provided 1234-567-890AB",  # 上下文太远
        "1234-567-890AB",
    ],
    "ca_on_drivers_licence": [
        "driver's licence number A1234-56789-01234",
        "driver's licence number has been renewed: A1234-56789-01234",  # 上下文太远
        "A1234-56789-01234",
    ],
    "ca_immigration_doc": [
        "UCI 1234-5678-90",
        "UCI is printed on the document 1234-5678-90",  # 上下文太远
        "1234-5678-90",
    ],
    "ca_bank_account": [
        "account number 12345-123-1234567",
        "account number is on the cheque 12345-123-1234567",  # 上下文太远
        "12345-123-123456",
    ],
    "ca_postal_code": [
        "postal code K1A 0B1",
        "postal code is required for K1A 0B1",  # 上下文太远
        "K1A 0B1",
    ],
    "uoft_student_id": [
        "student id 1001234567",
        "student id number is on the card 1001234567",  # 上下文太远
        "1001234567",
    ],
    "uoft_utorid": [
        "utorid abc123",
        "utorid was created as abc123",  # 上下文太远
        "abc12345",
    ],
    "uoft_tcard": [
        "tcard number 1234567890123456",
        "tcard number is printed on 1234567890123456",  # 上下文太远
        "1234567890123456",
    ],
}


# ---------------------------------------------------------------------------
# 数据打包步骤
# ---------------------------------------------------------------------------


def _read_json(path: Path):
    with open(path, "r", encoding="utf-8") as f:
        return json.load(f)


def _write_json(path: Path, data, verbatim_source: bytes | None = None) -> None:
    """写 JSON。verbatim_source 非空时原样写字节（用于逐字复制的文件）。"""
    path.parent.mkdir(parents=True, exist_ok=True)
    if verbatim_source is not None:
        path.write_bytes(verbatim_source)
        return
    text = json.dumps(data, ensure_ascii=False, indent=2) + "\n"
    path.write_text(text, encoding="utf-8")


def copy_verbatim(src: Path, dst: Path) -> None:
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(src, dst)


def convert_yaml_tree(src_dir: Path, dst_dir: Path) -> list[str]:
    """把目录下的 YAML 转成同名 JSON；已经是 JSON 的原样复制。返回写出的文件名。"""
    import yaml  # 延迟导入：只有转换数据时才需要 pyyaml

    written: list[str] = []
    dst_dir.mkdir(parents=True, exist_ok=True)
    for src in sorted(src_dir.iterdir()):
        if src.is_dir():
            continue
        suffix = src.suffix.lower()
        if suffix in (".yaml", ".yml"):
            with open(src, "r", encoding="utf-8") as f:
                data = yaml.safe_load(f)
            if not isinstance(data, (dict, list)):
                raise SystemExit(f"{src}: YAML 顶层既不是对象也不是数组（{type(data).__name__}）")
            _write_json(dst_dir / (src.stem + ".json"), data)
            written.append(src.stem + ".json")
        elif suffix == ".json":
            copy_verbatim(src, dst_dir / src.name)
            written.append(src.name)
        else:
            print(f"跳过非数据文件: {src}", file=sys.stderr)
    return written


def normalize_category_files(raw: bytes) -> tuple[bytes, int]:
    """把 policy_templates.json 里 category_file 的上游路径改写成打包后的相对路径。

    先做逐字节替换（不重新序列化），这样除被改写的路径外文件与上游逐字一致。
    返回新字节与被改写的路径条数。
    """
    text = raw.decode("utf-8")
    replaced = 0

    policy_prefix = DATA_ROOT_REL + "/policy_templates/"
    categories_prefix = DATA_ROOT_REL + "/categories/"

    pattern = re.compile(re.escape(DATA_ROOT_REL) + r"/(policy_templates|categories)/([A-Za-z0-9_\-]+)\.ya?ml")
    spans = pattern.findall(text)
    if not spans:
        raise SystemExit("policy_templates.json 里没有找到任何 category_file 路径，数据源可能已变")

    def _replace(match: re.Match) -> str:
        nonlocal replaced
        replaced += 1
        sub, stem = match.group(1), match.group(2)
        if sub == "policy_templates":
            return "policy_categories/" + stem + ".json"
        return "categories/" + stem + ".json"

    new_text = pattern.sub(_replace, text)
    # 防御：归一化后不应再残留上游路径或 YAML 扩展名（category_file 之外的位置不算）。
    leftover = [
        m.group(0)
        for m in re.finditer(r'"[^"]*content_filter_data/[^"]*"', new_text)
    ]
    if leftover:
        raise SystemExit("归一化后仍残留上游路径: " + ", ".join(sorted(set(leftover))[:5]))
    if policy_prefix not in text or categories_prefix not in text:
        raise SystemExit("数据源里缺少预期的 content_filter_data 子目录引用")
    return new_text.encode("utf-8"), replaced


def _byte_offset(text: str, char_offset: int) -> int:
    """把 Python 的字符偏移换算成 UTF-8 字节偏移（Go 的 Span 用字节偏移）。"""
    return len(text[:char_offset].encode("utf-8"))


def generate_expectations(patterns: list[dict]) -> dict:
    """用复刻版匹配逻辑跑固定语料，导出等价性期望值。"""
    by_name = {p["name"]: p for p in patterns}

    missing = sorted(set(by_name) - set(CASES))
    extra = sorted(set(CASES) - set(by_name))
    if missing or extra:
        raise SystemExit(
            f"语料与 patterns.json 不匹配：缺 {missing}；多 {extra}"
        )

    results = []
    problems: list[str] = []
    for pattern in patterns:
        name = pattern["name"]
        entry = _compile_entry(pattern)
        cases = []
        hit_cases = 0
        miss_cases = 0
        for text in CASES[name]:
            char_spans = _find_pattern_spans(text, entry)
            spans = [[_byte_offset(text, s), _byte_offset(text, e)] for s, e in char_spans]
            cases.append({"text": text, "spans": spans})
            if spans:
                hit_cases += 1
            else:
                miss_cases += 1
        if hit_cases == 0:
            problems.append(f"{name}: 没有命中样例")
        if miss_cases == 0:
            problems.append(f"{name}: 没有不命中样例")
        results.append(
            {
                "name": name,
                "category": pattern["category"],
                "cases": cases,
            }
        )

    if problems:
        raise SystemExit("语料覆盖不足：\n  " + "\n  ".join(problems))

    return {
        "source": {
            "repo": UPSTREAM_REPO,
            "commit": UPSTREAM_COMMIT,
            "patterns_path": CONTENT_FILTER_REL + "/patterns.json",
        },
        "generator": "internal/guardrail/preset/data/convert.py",
        "ported_on": PORTED_ON,
        "byte_offsets": True,
        "notes": (
 "spans 是 UTF-8 字节偏移，左闭右开，已按CONTENT_FILTER 的 "
            "_find_pattern_spans 语义（含 keyword_pattern 邻近判定与 allow_word_numbers）计算；"
            "生成逻辑见 convert.py 的复刻版函数。"
        ),
        "pattern_count": len(results),
        "patterns": results,
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument(
        "--check-expectations",
        action="store_true",
        help="只重新计算期望值并与已提交的 testdata/preset_expectations.json 比对，不写文件",
    )
    args = parser.parse_args()

 src_root = Path(os.environ.get("_SRC", "/code/")).resolve()
    out_dir = Path(__file__).resolve().parent

    content_filter_dir = src_root / CONTENT_FILTER_REL
    data_root = src_root / DATA_ROOT_REL

    for required in (
        content_filter_dir / "patterns.json",
        src_root / "policy_templates.json",
        data_root / "categories",
        data_root / "policy_templates",
    ):
        if not required.exists():
            raise SystemExit(f"数据源不存在: {required}")

    # 1. 原样复制 patterns.json。
    copy_verbatim(content_filter_dir / "patterns.json", out_dir / "patterns.json")

    # 2. 原样复制 policy_templates.json，再归一化 category_file。
    templates_raw = (src_root / "policy_templates.json").read_bytes()
    normalized, replaced = normalize_category_files(templates_raw)
    (out_dir / "policy_templates.json").write_bytes(normalized)

    # 3. YAML → JSON：两处分类数据集。
    categories = convert_yaml_tree(data_root / "categories", out_dir / "categories")
    policy_categories = convert_yaml_tree(data_root / "policy_templates", out_dir / "policy_categories")

    patterns = _read_json(out_dir / "patterns.json")["patterns"]
    expectations = generate_expectations(patterns)
    expectations_path = out_dir / "testdata" / "preset_expectations.json"

    if args.check_expectations:
        existing = _read_json(expectations_path)
        if existing != expectations:
            print("期望值与当前数据不一致，请重跑 convert.py", file=sys.stderr)
            return 1
        print("期望值一致。")
        return 0

    _write_json(expectations_path, expectations)

    keyword_patterns = sum(1 for p in patterns if p.get("keyword_pattern"))
    with_action = sum(1 for p in patterns if p.get("action"))
    word_numbers = sum(1 for p in patterns if p.get("allow_word_numbers"))
    holdback = sum(1 for p in patterns if p.get("streaming_holdback_chars"))

    print(f"数据源: {src_root} (commit {UPSTREAM_COMMIT})")
    print(f"patterns.json: {len(patterns)} 条（keyword_pattern {keyword_patterns}，"
          f"action {with_action}，allow_word_numbers=true {word_numbers}，holdback {holdback}）")
    print(f"policy_templates.json: {len(_read_json(out_dir / 'policy_templates.json'))} 个模板，"
          f"category_file 改写 {replaced} 处")
    print(f"categories/: {len(categories)} 个文件")
    print(f"policy_categories/: {len(policy_categories)} 个文件")
    print(f"testdata/preset_expectations.json: {expectations['pattern_count']} 条模式，"
          f"{sum(len(p['cases']) for p in expectations['patterns'])} 条语料")
    return 0


if __name__ == "__main__":
    sys.exit(main())