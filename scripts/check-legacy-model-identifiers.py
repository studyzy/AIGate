#!/usr/bin/env python3
#
#
# Tencent is pleased to support the open source community by making Tencent Cloud AIGate available.
#
# Copyright (C) 2026 Tencent.
# All rights reserved.
#
# If you have downloaded a copy of the Tencent Cloud AIGate source code from Tencent,
# please note that Tencent Cloud AIGate source code is licensed under the Apache 2.0 License,
# A copy of the Apache 2.0 License is included in this file.
#
#
"""扫描文档中残留的旧模型路由标识。

重构后 `ai_models` 拆成 `provider_models`（上游）与 `service_models`（下游），
`model_routers` 表与 `user_key_required` / BYOK 一并删除。本脚本防止旧标识
重新出现在面向用户的文档里。

只用逐字匹配已知的旧标识，不做宽泛的 `primary` / `fallback` 匹配——那些词在
价目与优先级描述里仍然合法。

退出码：0 表示干净，1 表示有残留。
"""

from __future__ import annotations

import sys
from pathlib import Path

# 扫描范围：面向用户的文档与演示脚本。
# 刻意排除 docs/plans/ 与 docs/superpowers/（gitignored 的设计稿会误报），
# 以及本脚本自身。
TARGETS = [
    "docs/API.md",
    "docs/API.zh-CN.md",
    "docs/openapi.yaml",
    "docs/CLI.md",
    "docs/CLI.zh-CN.md",
    "docs/deploy.md",
    "docs/deploy.zh-CN.md",
    "docs/guardrail.zh-CN.md",
    "docs/mcp.md",
    "docs/mcp.zh-CN.md",
    "docs/log-callback.md",
    "docs/log-callback.zh-CN.md",
    "docs/request-log.md",
    "docs/request-log.zh-CN.md",
    "AGENTS.md",
    "README.md",
    "README.zh-CN.md",
    "demo/quickstart.sh",
]

# 旧标识 -> 为什么禁止。
FORBIDDEN = {
    "model-routers": "model_routers 管理页与端点已删除，改用 service-models",
    "model_routers": "model_routers 表已删除，改用 service_models / service_model_targets",
    "user_key_required": "BYOK 已删除，上游凭据只经 credential_id 关联",
    "ai_models": "表已改名 provider_models",
    "X-AIGate-Router-Id": "响应头已删除，路由信息见 X-AIGate-Routed-Model",
    # Spec §7 的旧错误文案。
    "unknown model for this key": "旧文案，改为 unknown model / model not allowed for this key",
    "no available model for this key": "旧文案，改为 no available upstream model for this model",
    "model is not bound to this key": "旧文案，改为 model not allowed for this key",
    "upstream model unavailable": "旧文案，改为 no available upstream model for this model",
}


def main() -> int:
    root = Path(__file__).resolve().parent.parent
    findings: list[str] = []

    for rel in TARGETS:
        path = root / rel
        if not path.is_file():
            findings.append(f"{rel}: 文件不存在（扫描清单需要同步）")
            continue
        text = path.read_text(encoding="utf-8")
        for lineno, line in enumerate(text.splitlines(), start=1):
            for token, reason in FORBIDDEN.items():
                if token in line:
                    findings.append(f"{rel}:{lineno}: 命中 {token!r} —— {reason}")

    if findings:
        print("发现旧模型路由标识：", file=sys.stderr)
        for item in findings:
            print(f"  {item}", file=sys.stderr)
        return 1

    print(f"检查通过：{len(TARGETS)} 个文件无旧标识残留。")
    return 0


if __name__ == "__main__":
    sys.exit(main())