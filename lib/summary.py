#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把一次执行的结论渲染成终端里的一屏概览。

输入：reports/prep-summary-<run_id>.json（roles/report/templates/summary.json.j2 产出）
      {
        "run_id": "...", "mode": "check", "generated_at": "...",
        "report": "reports/prep-report-<run_id>.md",
        "addr":  {"主机名": "地址"},
        "hosts": {"主机名": [{"module","level","item","detail"}...] }
      }

输出（stdout）：
    主机            地址            通过  告警  阻塞  结论
    bj-test-node01  192.168.136.131   58     2     0  通过
    bj-test-node02  192.168.136.132   56     2     2  不通过

    阻塞项：
      bj-test-node02 · 端口 etcd（TCP 2379-2380）
        2/2 条路径不通：...

为什么不在 playbook 里拼这张表：ansible-core < 2.19 下模板出来的标量都是字符串，
`> 0` 这种比较会抛 TypeError（1.3.0 就是这么崩的）；而且中文列宽在 Jinja 里没法算。
判定与排版放在这里，与 ansible 版本无关，也能单独测。
"""

import json
import os
import sys
import unicodedata

LEVEL_ORDER = {"fail": 0, "warn": 1, "ok": 2, "info": 3}
VERDICT_PASS = "通过"
VERDICT_FAIL = "不通过"
VERDICT_NONE = "未检查"

# 明细最多列几条：一屏能看完比列全更重要，剩下的去报告里看
MAX_ITEMS_PER_HOST = 3
DETAIL_WIDTH = 56  # 阻塞项说明截断到多少显示宽度（中文算 2）


def width(text):
    """显示宽度：CJK 与全角字符算 2。"""
    return sum(2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1 for ch in text)


def pad(text, target):
    return text + " " * max(0, target - width(text))


def trunc(text, limit):
    """按显示宽度截断，超了补省略号。"""
    text = " ".join(str(text).split())
    if width(text) <= limit:
        return text
    out, used = "", 0
    for ch in text:
        w = 2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1
        if used + w > limit - 1:
            break
        out += ch
        used += w
    return out + "…"


class Palette:
    """只在终端里上色；重定向到文件/管道时给纯文本，方便 grep。"""

    def __init__(self, enabled):
        self.enabled = enabled

    def _wrap(self, code, text):
        return "\033[%sm%s\033[0m" % (code, text) if self.enabled else text

    def red(self, text):
        return self._wrap("31", text)

    def green(self, text):
        return self._wrap("32", text)

    def yellow(self, text):
        return self._wrap("33", text)

    def bold(self, text):
        return self._wrap("1", text)

    def dim(self, text):
        return self._wrap("2", text)


def load(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


def tally(findings):
    counts = {"ok": 0, "warn": 0, "fail": 0, "info": 0}
    for it in findings:
        level = it.get("level", "info")
        if level not in counts:
            counts[level] = 0
        counts[level] += 1
    return counts


def verdict(counts, findings):
    if not findings:
        return VERDICT_NONE
    return VERDICT_FAIL if counts.get("fail", 0) > 0 else VERDICT_PASS


def render(data, color=True):
    pal = Palette(color)
    hosts = data.get("hosts") or {}
    addr = data.get("addr") or {}
    names = sorted(hosts)

    rows = []
    for name in names:
        findings = hosts.get(name) or []
        counts = tally(findings)
        rows.append({
            "name": name,
            "addr": str(addr.get(name) or "—"),
            "ok": counts.get("ok", 0),
            "warn": counts.get("warn", 0),
            "fail": counts.get("fail", 0),
            "verdict": verdict(counts, findings),
            "fail_items": [f for f in findings if f.get("level") == "fail"],
        })

    if not rows:
        print(pal.yellow("本轮没有任何检查结论"))
        print(pal.dim("  可能原因：只跑了 report 标签，或各检查模块都被跳过"))
        return 0

    name_w = max(width("主机"), max(width(r["name"]) for r in rows))
    addr_w = max(width("地址"), max(width(r["addr"]) for r in rows))

    head = "  %s  %s  %s  %s  %s  %s" % (
        pad("主机", name_w), pad("地址", addr_w),
        pad("通过", 4), pad("告警", 4), pad("阻塞", 4), "结论")
    print()
    print(pal.bold(head))
    for r in rows:
        line = "  %s  %s  %4d  %4d  %4d  " % (
            pad(r["name"], name_w), pad(r["addr"], addr_w), r["ok"], r["warn"], r["fail"])
        if r["verdict"] == VERDICT_FAIL:
            line += pal.red(r["verdict"])
        elif r["verdict"] == VERDICT_PASS:
            line += pal.green(r["verdict"])
        else:
            line += pal.dim(r["verdict"])
        print(line)

    bad = [r for r in rows if r["verdict"] == VERDICT_FAIL]
    if bad:
        print()
        print(pal.bold("  阻塞项："))
        for r in bad:
            for it in r["fail_items"][:MAX_ITEMS_PER_HOST]:
                mod = it.get("module") or ""
                item = it.get("item") or "（未命名检查项）"
                label = "%s · %s" % (mod, item) if mod else item
                print("    %s %s" % (pal.red("✗"), label))
                detail = trunc(it.get("detail") or "", DETAIL_WIDTH)
                if detail:
                    print(pal.dim("      " + detail))
            rest = len(r["fail_items"]) - MAX_ITEMS_PER_HOST
            if rest > 0:
                print(pal.dim("      … 另有 %d 条阻塞，见报告" % rest))

    total_fail = sum(r["fail"] for r in rows)
    total_warn = sum(r["warn"] for r in rows)
    bad_n = len(bad)
    print()
    if total_fail == 0:
        summary = "GO —— %d 台主机全部通过" % len(rows)
        if total_warn:
            summary += "，%d 项告警（不阻断安装）" % total_warn
        print("  " + pal.green(summary))
    else:
        summary = "NO-GO —— %d 项阻塞，%d 台主机中 %d 台不通过" % (total_fail, len(rows), bad_n)
        if total_warn:
            summary += "，另有 %d 项告警" % total_warn
        print("  " + pal.red(summary))

    report = data.get("report")
    if report:
        print("  " + pal.dim("明细：" + report))
    return 0


def main(argv):
    if len(argv) < 2:
        sys.stderr.write("usage: summary.py <summary.json> [--no-color]\n")
        return 2
    path = argv[1]
    if not os.path.exists(path):
        # 用 --no-report 跑的时候本来就没有这份文件，不该刷错误
        return 0
    try:
        data = load(path)
    except (OSError, ValueError) as exc:
        sys.stderr.write("概览跳过：读不了 %s（%s）\n" % (path, exc))
        return 0
    color = "--no-color" not in argv and sys.stdout.isatty()
    return render(data, color=color)


if __name__ == "__main__":
    sys.exit(main(sys.argv))
