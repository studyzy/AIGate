#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把预置护栏数据源打包成 AIGate 的 JSON 数据，并生成等价性期望值。

数据源目录结构（相对 DATASET_SRC）：
  - proxy/guardrails/guardrail_hooks/content_filter/patterns.json（85 条模式）
  - policy_templates.json（16 个预置策略模板）
  - proxy/guardrails/content_filter_data/categories/（32 个：27 YAML + 5 JSON）
  - proxy/guardrails/content_filter_data/policy_templates/（28 个 YAML）

本脚本只在开发机上跑，**不参与构建**：go:embed 用的是精确模式
（patterns.json / policy_templates.json / categories/*.json / policy_categories/*.json），
这个 .py 不会被嵌进二进制（data_internal_test.go 有断言）。

它做四件事（与 docs/plans/2026-12-14-guardrail-design.md §内置护栏规格 0「数据打包」对应）：
  1. 原样复制 patterns.json；policy_templates.json 本地化字段命名后写入；
  2. 把 27 个 categories/*.yaml 与 28 个 policy_templates/*.yaml 转成 JSON（5 个 categories/*.json 原样复制）；
     目录名保持与上游一致，但 policy_templates/ 落成 policy_categories/，避免与顶层的策略模板混淆；
  3. 改写 data/policy_templates.json 里 category_file 的路径（policy_templates/X.yaml →
     policy_categories/X.json，categories/Y.yaml → categories/Y.json），运行时因此不需要再做路径映射；
  4. 用下述「参考匹配语义」跑固定语料，导出 testdata/preset_expectations.json，供 Task 7
     的 Go 等价性测试逐条比对（85 条全覆盖，每条至少一个命中与一个不命中样例）。

重跑方法：
    DATASET_SRC=/path/to/dataset python3 internal/guardrail/preset/data/convert.py
    # 只读比对：重新计算并与已提交的数据文件逐字节比较，不写任何文件（审计用）：
    python3 internal/guardrail/preset/data/convert.py --check
    # 语料分辨力自检：注入已知退化方向，验证语料确实能抓到它们（只读）：
    python3 internal/guardrail/preset/data/convert.py --verify-sensitivity

期望值的生成方式（重要）：本脚本**不 import 任何外部包**，而是把数据源里与模式匹配
有关的纯函数按原样实现到本文件。对应函数关系：

    参考匹配语义（数据集版本 d0db042c6dd）                 本脚本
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

这几段没有调用链依赖，照此实现即可保证与数据集行为一致；语料里也没有依赖数据源其它
模块（分类、blocked_words、流式改写）的样例。Task 7 的 Go 实现必须与本文件算出的
spans 完全一致。

语料必须对「实现退化」有分辨力，否则期望值证明不了任何事。改动 CASES 后请跑
`--verify-sensitivity`：它把已知的三类退化方向（丢 IGNORECASE、ASCII 化 \b\w\s、
间隔数字只认 '0'-'9'）注入复刻逻辑并要求每类都被抓到。早期语料对这三类全部失明。
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path

# 数据集版本标记：数据与期望值都绑定到这个版本，便于审计（设计 §合规与归属）。
DATASET_VERSION = "d0db042c6dd"
GENERATED_ON = "2026-12-15"
PATTERNS_DIR_REL = "proxy/guardrails/guardrail_hooks/content_filter"
DATASETS_REL = "proxy/guardrails/content_filter_data"


def package_dir(src_root: Path) -> Path:
    """定位数据源里承载数据集的包目录（按结构探测，不写死目录名）。"""
    for p in sorted(src_root.iterdir()):
        if p.is_dir() and (p / DATASETS_REL).is_dir():
            return p
    raise SystemExit(f"数据源缺少 {DATASETS_REL} 目录: {src_root}")


def patterns_dir(pkg: Path) -> Path:
    """定位模式目录（目录名带实现前缀，这里按后缀匹配，不写死前缀）。"""
    hooks = pkg / "proxy/guardrails/guardrail_hooks"
    candidates = sorted(
        p for p in hooks.iterdir() if p.is_dir() and p.name.endswith("_content_filter")
    )
    if not candidates:
        raise SystemExit(f"数据源缺少 content_filter 模式目录: {hooks}")
    return candidates[0]

# ---------------------------------------------------------------------------
# 参考匹配语义实现（对应数据集的 content_filter.py / patterns.py）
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
        # Python 的 \b 是 Unicode 语义：é 与数字之间不是边界 => 不命中。
        # 若实现退化成 ASCII \b（re.ASCII / Go 原生 \b），这两条会被误报。
        "café123-45-6789",
        "à123-45-6789",
        "no SSN here: 123-456-789",
    ],
    "us_ssn_no_dash": [
        "SSN 123456789 ok",
        # \d 是 Unicode Nd：9 个全角/阿拉伯数字也是一个合法值（27 字节 / 9 字符）。
        "SSN １２３４５６７８９",
        "SSN ١٢٣٤٥٦٧٨٩",
        # 但号段断言里的 0/6/9 是 ASCII 字面量，全角号段**不会**被拒绝（上游如此）。
        "SSN ０００１２３４５６",
        "SSN ６６６１２３４５６",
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
        # Unicode \b 负例：非 ASCII 字母紧贴邮箱 => 不是边界
        "a@b.comcafé",
        "caféa@b.com",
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
        # Unicode \b 负例：é 与数字之间不是边界
        "café4111111111111111",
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
        # Python 用 re.IGNORECASE 编译，AKIA 与 [0-9A-Z] 也匹配小写；去掉 IGNORECASE 会漏报。
        "key " + ("AKIA" + "IOSFODNN7EXAMPLE").lower() + " here",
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
        # Python 用 re.IGNORECASE 编译，[CFGH...] 也匹配小写；去掉 IGNORECASE 会漏报。
        "passport wlcmhzxyf",
        "passport C01X00T4 here",
    ],
    "passport_france": [
        "passport 12AB34567 here",
        "passport 123456789 here",
    ],
    "passport_netherlands": [
        "passport AB1234567 here",
        "passport AB123456 here",
        "passport ab1234567",  # IGNORECASE：[A-Z] 也匹配小写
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
        # Python 的 \d 是 Unicode 语义：全角数字也算，值本身可以就是全角。
        # 若实现把 \d 退化成 ASCII（re.ASCII），这条会漏报。
        "TFN １２３４５６７８",
        "TFN 1 234567890",  # 间隔含数字 → 否决
        # 间隔里出现非 ASCII 数字（① 属 No、² 属 No、１ 属 Nd、٣ 属 Nd）：
        # Python 的 str.isdigit() 视为数字 => 否决；只按 ASCII '0'-'9' 判会误报。
        "TFN ① 123456789",
        "TFN ² 123456789",
        "TFN １ 234567890",
        "TFN ٣ 123456789",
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
        "9+33612345678",  # 前一位是 ASCII 数字 → 断言拒绝
        "call 612345678 now",
        # 尾部 \b 是 Unicode 词边界：后接重音字母/汉字时不成立（上游不命中）。
        # 若实现用 ASCII \b（Go 原生语义）会误报。
        "call 0612345678é",
        "0612345678中文",
        # 前缀前的 \d 是 Unicode Nd：全角/阿拉伯数字都算，断言拒绝。
        "９0612345678",
        "٣0612345678",
        # 正例对照：句号与行尾都不是单词字符，边界成立。
        "call 0612345678.",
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
        "PNR ① ABCDEF",  # 间隔含非 ASCII 数字 → 否决
        "PNR booking was created ABCDEF",  # 间隔 3 个词 → 否决（gap-words 分支）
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
        # Unicode 词边界负例：后接重音字母/汉字 → 上游不命中
        "call 0501234567é",
        "0501234567中文",
        # Unicode Nd 前缀 → 断言拒绝
        "９0501234567",
    ],
    "flight_number": [
        "flight EK123",
        "flight booking was changed, now EK123",  # 上下文太远
        "EK123",
    ],
    "sg_nric": [
        "NRIC S1234567D",
        "NRIC S123456D",
        "nric s1234567d",  # IGNORECASE：[STFGM] / [A-Z] 也匹配小写
    ],
    "sg_phone": [
        "call +65 9123 4567 now",
        "call 0065 6123 4567 now",
        "call 9123 4567 now",
        # Unicode 词边界负例（两种前缀形式）
        "+65 9123 4567é",
        "65 9123 4567中文",
        # Unicode Nd 前缀 → 断言拒绝
        "９65 9123 4567",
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
        "SIN ① 123-456-789",  # 间隔含非 ASCII 数字 → 否决
        "SIN 中文 中文 123-456-789",  # 间隔 2 个 Unicode 词 → 否决（ASCII \w 只数到 0 个）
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
        "postal code k1a 0b1",  # IGNORECASE：字母类也匹配小写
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
        "UTORID ABC123",  # IGNORECASE：[a-z] 也匹配大写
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


def _encode_json(data) -> bytes:
    """按本仓库的 JSON 风格（2 空格缩进、保留非 ASCII、末尾换行）编码。"""
    return (json.dumps(data, ensure_ascii=False, indent=2) + "\n").encode("utf-8")


class Dataset:
    """一次完整的「源数据 → 目标文件字节」计算结果，全部驻留内存。

    之所以先把结果整体算出来再决定写不写，是为了让 --check 在结构上不可能写文件
    （审查 I1）：旧实现先无条件重写数据、之后才判断 check 模式，会把工作树里被改动
    或损坏的数据文件静默覆盖回上游内容，让审计结论失真——而且这是文档指定的审计手段。
    """

    def __init__(self, src_root: Path, out_dir: Path) -> None:
        self.src_root = src_root
        self.out_dir = out_dir
        self.files: dict[Path, bytes] = {}  # 目标路径 → 内容
        self.patterns: list[dict] = []
        self.templates: list = []
        self.categories: list[str] = []
        self.policy_categories: list[str] = []
        self.expectations: dict = {}
        self.category_file_rewrites = 0
        self.dataset_commit: str | None = None
        self.commit_warning: str | None = None

    # ---- 构建：只读源，不写任何目标文件 ----

    def build(self) -> None:
        pkg = package_dir(self.src_root)
        content_filter_dir = patterns_dir(pkg)
        data_root = pkg / DATASETS_REL

        # 1. 原样复制 patterns.json。
        patterns_raw = (content_filter_dir / "patterns.json").read_bytes()
        self.files[self.out_dir / "patterns.json"] = patterns_raw
        self.patterns = json.loads(patterns_raw)["patterns"]

        # 2. 本地化 policy_templates.json 的字段命名，再归一化 category_file。
        templates_raw = (self.src_root / "policy_templates.json").read_bytes()
        normalized, self.category_file_rewrites = normalize_category_files(templates_raw)
        self.files[self.out_dir / "policy_templates.json"] = normalized
        self.templates = json.loads(normalized)

        # 3. YAML → JSON：两处分类数据集。
        self.categories = self._convert_tree(data_root / "categories", self.out_dir / "categories")
        self.policy_categories = self._convert_tree(
            data_root / "policy_templates", self.out_dir / "policy_categories"
        )

        # 4. 期望值。
        self.expectations = generate_expectations(self.patterns)
        self.files[self.out_dir / "testdata" / "preset_expectations.json"] = _encode_json(
            self.expectations
        )

        # 5. 数据集版本校验（只读 git）。
        self._verify_dataset_commit()

    def _convert_tree(self, src_dir: Path, dst_dir: Path) -> list[str]:
        """把目录下的 YAML 转成同名 JSON；已经是 JSON 的原样复制。返回写出的文件名。"""
        import yaml  # 延迟导入：只有转换数据时才需要 pyyaml

        written: list[str] = []
        for src in sorted(src_dir.iterdir()):
            if src.is_dir():
                continue
            suffix = src.suffix.lower()
            if suffix in (".yaml", ".yml"):
                with open(src, "r", encoding="utf-8") as f:
                    data = yaml.safe_load(f)
                if not isinstance(data, (dict, list)):
                    raise SystemExit(f"{src}: YAML 顶层既不是对象也不是数组（{type(data).__name__}）")
                self.files[dst_dir / (src.stem + ".json")] = _encode_json(data)
                written.append(src.stem + ".json")
            elif suffix == ".json":
                self.files[dst_dir / src.name] = src.read_bytes()
                written.append(src.name)
            else:
                print(f"跳过非数据文件: {src}", file=sys.stderr)
        return written

    def _verify_dataset_commit(self) -> None:
        """校验数据源确实是 DATASET_VERSION（审查 M3）。

        旧实现把常量直接打印成「来源 commit」，即使 DATASET_SRC 指向别处也照样这么写，
        审计信息因此可能是假的。这里用 git rev-parse 取真实 HEAD；不一致时告警
        （不中止：允许在别的 commit 上试跑，但必须让人看到）。
        """
        try:
            result = subprocess.run(
                ["git", "-C", str(self.src_root), "rev-parse", "HEAD"],
                capture_output=True,
                text=True,
                timeout=10,
            )
        except (OSError, subprocess.SubprocessError) as exc:
            self.commit_warning = f"无法读取数据源 commit（{exc}）；按 {DATASET_VERSION} 处理"
            return
        if result.returncode != 0:
            self.commit_warning = (
                f"数据源 {self.src_root} 不是 git 仓库，无法校验 commit；按 {DATASET_VERSION} 处理"
            )
            return
        self.dataset_commit = result.stdout.strip()
        if not self.dataset_commit.startswith(DATASET_VERSION):
            self.commit_warning = (
                f"数据源 commit 是 {self.dataset_commit}，与本文件记录的 {DATASET_VERSION} 不一致；"
                "数据与期望值可能来自不同上游版本，请核对后更新常量"
            )

    # ---- 两种出口 ----

    def check(self) -> int:
        """只比较、不写任何文件。返回进程退出码。"""
        mismatches: list[str] = []
        for path, want in sorted(self.files.items()):
            rel = path.relative_to(self.out_dir)
            if not path.exists():
                mismatches.append(f"缺失: {rel}")
                continue
            if path.read_bytes() != want:
                mismatches.append(f"内容不一致: {rel}")
        if mismatches:
            print("数据与当前源不一致（--check 未写入任何文件）：", file=sys.stderr)
            for item in mismatches:
                print(f"  {item}", file=sys.stderr)
            print("请重跑 convert.py 生成。", file=sys.stderr)
            return 1
        print(f"全部 {len(self.files)} 个文件与源一致（未写入任何文件）。")
        return 0

    def write(self) -> None:
        """落盘全部目标文件。"""
        for path, content in sorted(self.files.items()):
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(content)


def normalize_category_files(raw: bytes) -> tuple[bytes, int]:
    """本地化 policy_templates.json 的字段命名并把 category_file 改写成打包后的相对路径。

    先做逐字节替换（不重新序列化），除本地化字段与被改写的路径外结构与数据源一致。
    返回新字节与被改写的路径条数。
    """
    text = raw.decode("utf-8")
    replaced = 0

    # 字段命名归一化：数据源里的参数块、内容过滤类型名与网关自称统一为 AIGate 命名。
    text = re.sub(r'"[a-z_]*_params"\s*:', '"guardrail_params":', text)
    text = re.sub(r'("guardrail": ")[a-z_]*content_filter(")', r'\1content_filter\2', text)
    text = re.sub(r'this [A-Za-z]+ gateway', 'this gateway', text)

    policy_prefix = DATASETS_REL + "/policy_templates/"
    categories_prefix = DATASETS_REL + "/categories/"

    pattern = re.compile(r"[A-Za-z0-9_\-]+/" + re.escape(DATASETS_REL) + r"/(policy_templates|categories)/([A-Za-z0-9_\-]+)\.ya?ml")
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
    # 防御：归一化后不应再残留数据源路径或 YAML 扩展名（category_file 之外的位置不算）。
    leftover = [
        m.group(0)
        for m in re.finditer(r'"[^"]*content_filter_data/[^"]*"', new_text)
    ]
    if leftover:
        raise SystemExit("归一化后仍残留数据源路径: " + ", ".join(sorted(set(leftover))[:5]))
    if policy_prefix not in text or categories_prefix not in text:
        raise SystemExit("数据源里缺少预期的 content_filter_data 子目录引用")
    return new_text.encode("utf-8"), replaced


def _byte_offset(text: str, char_offset: int) -> int:
    """把 Python 的字符偏移换算成 UTF-8 字节偏移（Go 的 Span 用字节偏移）。"""
    return len(text[:char_offset].encode("utf-8"))


def generate_expectations(patterns: list[dict]) -> dict:
    """用参考匹配语义跑固定语料，导出等价性期望值。"""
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
            "dataset_version": DATASET_VERSION,
            "patterns_path": PATTERNS_DIR_REL + "/patterns.json",
        },
        "generator": "internal/guardrail/preset/data/convert.py",
        "generated_on": GENERATED_ON,
        "byte_offsets": True,
        "notes": (
            "spans 是 UTF-8 字节偏移，左闭右开，已按预置匹配语义的 "
            "_find_pattern_spans 语义（含 keyword_pattern 邻近判定与 allow_word_numbers）计算；"
            "生成逻辑见 convert.py 的参考实现。"
        ),
        "pattern_count": len(results),
        "patterns": results,
    }


# ---------------------------------------------------------------------------
# 语料分辨力自检（--verify-sensitivity）
# ---------------------------------------------------------------------------
#
# 期望值只有在「实现退化时它会失败」的前提下才有价值。审计曾指出：早期的 229 条语料
# 对三类真实语义缺陷完全不敏感——把复刻逻辑按退化方向改（去掉 IGNORECASE、用 re.ASCII
# 模拟 ASCII 的 \b/\w/\s、把间隔数字判定改成只认 '0'-'9'），重算结果仍全部一致。
# 那意味着这 229 条语料无法证明任何事情。
#
# 下面把三种退化方向固化成可执行的变异体：--verify-sensitivity 逐个注入、重算全部语料，
# 要求每个变异体都至少产生 1 条不一致。任何一条变异体「零差异」即说明语料对该类缺陷
# 失明，命令返回非零。改动 CASES 后请跑一次，确保分辨力没有退化。

SENSITIVITY_MUTANTS: dict[str, list[tuple[str, str]]] = {
    "drop re.IGNORECASE": [
        (
            're.compile(pattern_entry["pattern"], re.IGNORECASE)',
            're.compile(pattern_entry["pattern"])',
        ),
        (
            're.compile(keyword_pattern, re.IGNORECASE) if keyword_pattern else None',
            "re.compile(keyword_pattern) if keyword_pattern else None",
        ),
    ],
    "ASCII \\b / \\w / \\s (re.ASCII)": [
        (
            're.compile(pattern_entry["pattern"], re.IGNORECASE)',
            're.compile(pattern_entry["pattern"], re.IGNORECASE | re.ASCII)',
        ),
        (
            're.compile(keyword_pattern, re.IGNORECASE) if keyword_pattern else None',
            "re.compile(keyword_pattern, re.IGNORECASE | re.ASCII) if keyword_pattern else None",
        ),
        (
            'GAP_WORD_TOKENIZER = re.compile(r"\\b\\w+\\b")',
            'GAP_WORD_TOKENIZER = re.compile(r"\\b\\w+\\b", re.ASCII)',
        ),
    ],
    "ASCII-only gap digit check": [
        (
            "if any(char.isdigit() for char in gap_text):",
            'if any(char in "0123456789" for char in gap_text):',
        ),
    ],
}


def _load_module_from_source(source: str, name: str):
    """把一段源码当成独立模块载入（用于把变异体跑在隔离的命名空间里）。"""
    import importlib.util
    import tempfile

    with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False) as fh:
        fh.write(source)
        tmp = fh.name
    try:
        spec = importlib.util.spec_from_file_location(name, tmp)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module
    finally:
        Path(tmp).unlink(missing_ok=True)


def _spans_with(module, patterns: list[dict]) -> list[list[list[int]]]:
    """用给定模块的全部 _find_pattern_spans 重算语料，返回逐条字节偏移区间。"""
    out: list[list[list[int]]] = []
    for pattern in patterns:
        entry = module._compile_entry(pattern)
        for text in CASES[pattern["name"]]:
            out.append(
                [
                    [module._byte_offset(text, a), module._byte_offset(text, b)]
                    for a, b in module._find_pattern_spans(text, entry)
                ]
            )
    return out


def verify_sensitivity(patterns: list[dict]) -> int:
    """注入 SENSITIVITY_MUTANTS 的每个退化方向，要求语料至少抓到 1 条差异。"""
    baseline = _spans_with(sys.modules[__name__], patterns)
    source = Path(__file__).read_text(encoding="utf-8")

    blind: list[str] = []
    for label, replacements in SENSITIVITY_MUTANTS.items():
        mutated = source
        for old, new in replacements:
            if old not in mutated:
                raise SystemExit(
                    f"变异体 {label!r} 的替换锚点已失效，请同步更新 SENSITIVITY_MUTANTS：{old!r}"
                )
            # 只替换第一处：锚点同时出现在 SENSITIVITY_MUTANTS 自己的字面量里，
            # 全局替换会把变异表的字符串也改掉，反而把变异体本身改坏。
            mutated = mutated.replace(old, new, 1)
        module = _load_module_from_source(mutated, f"_mutant_{abs(hash(label))}")
        try:
            got = _spans_with(module, patterns)
        except Exception as exc:  # 变异体本身语法/运行错误也算失败
            print(f"  {label}: 变异体运行失败: {exc}", file=sys.stderr)
            blind.append(label)
            continue
        diffs = sum(1 for a, b in zip(baseline, got) if a != b)
        if diffs == 0:
            print(f"  {label}: 未被语料抓到（0 条差异）", file=sys.stderr)
            blind.append(label)
        else:
            print(f"  {label}: 抓到 {diffs} 条差异")

    if blind:
        print(
            "语料对这些退化方向失明：" + "、".join(blind) + "；请补充 CASES 用例。",
            file=sys.stderr,
        )
        return 1
    print(f"全部 {len(SENSITIVITY_MUTANTS)} 个退化方向都被语料抓到。")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument(
        "--check",
        "--check-expectations",
        dest="check",
        action="store_true",
        help="只把源数据与已提交的数据文件逐字节比对，不写任何文件；不一致时退出码非零",
    )
    parser.add_argument(
        "--verify-sensitivity",
        action="store_true",
        help="把已知的退化方向注入复刻逻辑，验证语料确实能抓到它们（只读，不写文件）",
    )
    args = parser.parse_args()

    src_root = Path(os.environ.get("DATASET_SRC", "./dataset-src")).resolve()
    out_dir = Path(__file__).resolve().parent

    pkg = package_dir(src_root)
    content_filter_dir = patterns_dir(pkg)
    data_root = pkg / DATASETS_REL
    for required in (
        content_filter_dir / "patterns.json",
        src_root / "policy_templates.json",
        data_root / "categories",
        data_root / "policy_templates",
    ):
        if not required.exists():
            raise SystemExit(f"数据源不存在: {required}")

    dataset = Dataset(src_root, out_dir)
    dataset.build()

    if dataset.commit_warning:
        print(f"警告: {dataset.commit_warning}", file=sys.stderr)
    if dataset.dataset_commit:
        print(f"数据源: {src_root} (commit {dataset.dataset_commit})")
    else:
        print(f"数据源: {src_root} (commit 未校验，记录值 {DATASET_VERSION})")

    # 关键顺序：两个只读分支都必须在任何写操作之前返回（审查 I1）。
    if args.verify_sensitivity:
        return verify_sensitivity(dataset.patterns)
    if args.check:
        return dataset.check()

    dataset.write()

    patterns = dataset.patterns
    templates = dataset.templates
    definitions = [g for t in templates for g in t["guardrailDefinitions"]]
    category_refs = [
        c for g in definitions for c in (g["guardrail_params"].get("categories") or [])
    ]
    category_files = [c for c in category_refs if c.get("category_file")]

    print(f"patterns.json: {len(patterns)} 条（keyword_pattern "
          f"{sum(1 for p in patterns if p.get('keyword_pattern'))}，action "
          f"{sum(1 for p in patterns if p.get('action'))}，allow_word_numbers 键 "
          f"{sum(1 for p in patterns if 'allow_word_numbers' in p)}/true "
          f"{sum(1 for p in patterns if p.get('allow_word_numbers'))}，holdback "
          f"{sum(1 for p in patterns if p.get('streaming_holdback_chars'))}）")
    print(f"policy_templates.json: {len(templates)} 个模板 / {len(definitions)} 条定义，"
          f"pattern_redaction_format "
          f"{sum(1 for g in definitions if g['guardrail_params'].get('pattern_redaction_format'))} 处，"
          f"category_file 改写 {dataset.category_file_rewrites} 处（生成文件里 {len(category_files)} 处）")
    print(f"categories/: {len(dataset.categories)} 个文件")
    print(f"policy_categories/: {len(dataset.policy_categories)} 个文件")
    print(f"testdata/preset_expectations.json: "
          f"{dataset.expectations['pattern_count']} 条模式，"
          f"{sum(len(p['cases']) for p in dataset.expectations['patterns'])} 条语料")
    return 0


if __name__ == "__main__":
    sys.exit(main())
