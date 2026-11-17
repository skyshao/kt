#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""读取 modules/registry.yml，供 k8s-prep 主脚本使用。

子命令：
  names [--default-only|--check-only|--apply-only]   输出模块名（换行分隔）
  has <name>                                         存在返回 0
  supports-apply <name>                              支持 apply 返回 0
  title <name>                                       输出标题
  list [--long]                                      输出人读表格
"""
import os
import sys
import unicodedata

try:
    import yaml
except ImportError:
    sys.stderr.write("需要 PyYAML（安装 ansible-core 时会自动装好）\n")
    sys.exit(2)


def _dwidth(s):
    """按终端显示宽度算长度：中文占两列。

    %-22s 数的是字符数，中文标题会被补得过窄，整个表格错位。
    """
    return sum(2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1 for ch in s)


def _pad(s, width):
    return s + " " * max(0, width - _dwidth(s))

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REGISTRY = os.path.join(ROOT, "modules", "registry.yml")


def load():
    with open(REGISTRY, encoding="utf-8") as fh:
        data = yaml.safe_load(fh) or {}
    mods = data.get("modules") or []
    if not isinstance(mods, list):
        raise SystemExit("registry.yml 的 modules 必须是列表")
    return mods


def main(argv):
    if not argv:
        sys.stderr.write(__doc__)
        return 2
    cmd, args = argv[0], argv[1:]
    mods = load()
    by_name = {m.get("name"): m for m in mods}

    if cmd == "names":
        out = mods
        if "--default-only" in args:
            out = [m for m in out if m.get("default")]
        if "--check-only" in args:
            out = [m for m in out if m.get("check")]
        if "--apply-only" in args:
            out = [m for m in out if m.get("apply")]
        print("\n".join(m["name"] for m in out if m.get("name")))
        return 0

    if cmd == "has":
        return 0 if (args and args[0] in by_name) else 1

    if cmd == "supports-apply":
        m = by_name.get(args[0]) if args else None
        return 0 if (m and m.get("apply")) else 1

    if cmd == "supports-check":
        m = by_name.get(args[0]) if args else None
        return 0 if (m and m.get("check")) else 1

    if cmd == "title":
        m = by_name.get(args[0]) if args else None
        if not m:
            return 1
        print(m.get("title", m["name"]))
        return 0

    if cmd == "list":
        long_fmt = "--long" in args
        widths = (14, 26, 6, 6, 6)
        print("  ".join(_pad(h, w) for h, w in zip(("模块", "名称", "检查", "配置", "默认"), widths)) + "  风险")
        print("-" * 82)
        for m in mods:
            print("  ".join(_pad(v, w) for v, w in zip((
                m.get("name", ""),
                m.get("title", ""),
                "yes" if m.get("check") else "-",
                "yes" if m.get("apply") else "-",
                "yes" if m.get("default") else "-",
            ), widths)) + "  " + m.get("risk", "low"))
            if long_fmt and m.get("summary"):
                print(" " * 16 + m["summary"])
        return 0

    sys.stderr.write("未知子命令：%s\n" % cmd)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
