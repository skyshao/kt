#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""节点间端口连通性探针（在每台节点上本地执行）。

为什么不用 nc / telnet：
    这两个工具都只能回答「通/不通」，分不清下面两种情况，而这两种的处置完全不同：
      - 对端回了 RST（ECONNREFUSED）：包已经到对端内核，路径与防火墙都放行了，
        只是那个端口上还没有进程在监听 —— 装 K8s 之前这是**正常状态**，不算问题。
      - 超时（没有任何回应）：包被中间设备或本机 netfilter DROP 掉了，或者路由不通 ——
        这是**真问题**，KubeKey 装到一半会卡在这里。
    本脚本用 connect_ex 的 errno 把两者分开，并把结论落到不同的 state 上。

输入：argv[1] 是 base64 的 JSON 作业描述（由 role 生成，避免引号地狱）：
    {
      "self": "bj-test-node01", "self_ip": "10.0.0.51",
      "timeout": 2, "threads": 64, "max_ports": 4, "mesh_limit": 40,
      "addr": {"bj-test-node01": "10.0.0.51", ...},
      "roles": {"all": ["bj-test-node01", ...], "control": [...]},
      "rules": [{"app": "ssh", "proto": "tcp", "ports": "22",
                 "from": "all", "to": "all", "required": true}, ...]
    }

输出：单行 JSON（stdout），结构见 main() 末尾。不写任何文件、不改本机配置。
"""

import base64
import errno
import json
import socket
import sys
import time
from concurrent.futures import ThreadPoolExecutor

# 表里复制出来的端口串可能带零宽字符（U+200C 之类），不清掉会导致整条规则解析失败
_ZERO_WIDTH = ("\u200b", "\u200c", "\u200d", "\u2060", "\ufeff")

STATE_TEXT = {
    "open": "监听中",
    "refused": "可达（未监听）",
    "timeout": "超时（疑似被 DROP）",
    "unreachable": "路由不可达",
    "error": "探测出错",
    "reply": "有应答",
    "silent": "无应答（UDP 无法判定）",
    "dnsfail": "地址解析失败",
}


def clean(s):
    s = str(s)
    for ch in _ZERO_WIDTH:
        s = s.replace(ch, "")
    return s.strip()


def expand_ports(spec, max_ports):
    """把 '22' / '2379-2380' / '111/2049/20048' 展开成端口列表。

    超过 max_ports 时按等距抽样（含首尾），并标记 sampled，避免把 NodePort
    那两万多个端口全扫一遍 —— 扫全段既慢又没意义，能否穿过防火墙只要几个样本。
    """
    if spec is None:
        return [], False
    text = clean(spec)
    if not text:
        return [], False

    ports = []
    for part in text.replace(",", "/").split("/"):
        part = part.strip()
        if not part:
            continue
        if "-" in part:
            lo, _, hi = part.partition("-")
            if lo.strip().isdigit() and hi.strip().isdigit():
                lo, hi = int(lo), int(hi)
                if lo > hi:
                    lo, hi = hi, lo
                ports.extend(range(lo, hi + 1))
        elif part.isdigit():
            ports.append(int(part))

    seen = set()
    uniq = []
    for p in ports:
        if p not in seen:
            seen.add(p)
            uniq.append(p)

    if max_ports and max_ports > 0 and len(uniq) > max_ports:
        if max_ports == 1:
            return [uniq[0]], True
        step = (len(uniq) - 1) / float(max_ports - 1)
        picked = [uniq[int(round(i * step))] for i in range(max_ports)]
        out = []
        for p in picked:
            if p not in out:
                out.append(p)
        return out, True
    return uniq, False


def _family(ip):
    return socket.AF_INET6 if ":" in ip else socket.AF_INET


def tcp_probe(ip, port, timeout):
    """返回 (state, 毫秒)。state 的语义见文件头注释。"""
    t0 = time.time()
    s = None
    try:
        s = socket.socket(_family(ip), socket.SOCK_STREAM)
        s.settimeout(timeout)
        s.connect((ip, port))
        return "open", int((time.time() - t0) * 1000)
    except ConnectionRefusedError:
        # 收到 RST：包到了对端，只是没进程监听 —— 路径与防火墙都是通的
        return "refused", int((time.time() - t0) * 1000)
    except socket.timeout:
        return "timeout", int((time.time() - t0) * 1000)
    except socket.gaierror:
        return "dnsfail", int((time.time() - t0) * 1000)
    except OSError as e:
        if e.errno in (errno.EHOSTUNREACH, errno.ENETUNREACH, errno.EHOSTDOWN, errno.ENETDOWN):
            return "unreachable", int((time.time() - t0) * 1000)
        return "error", int((time.time() - t0) * 1000)
    finally:
        if s is not None:
            try:
                s.close()
            except OSError:
                pass


def udp_probe(ip, port, timeout):
    """UDP 没有握手，只能看有没有 ICMP port unreachable 回来。

    - refused（收到 ICMP unreachable）：路径通、没有服务在听 —— 对 4789 / 123 这类
      由内核或后台服务处理的端口，说明包到了对端；
    - silent（没有任何回应）：可能通也可能不通，**不能据此判失败**，只作为提示。

    各平台把 ICMP unreachable 报成不同异常（Linux 是 ECONNREFUSED，Windows 是
    WSAECONNRESET），所以这里把 ConnectionResetError 也当作 refused；其余无法归类的
    错误一律按 silent 处理 —— UDP 本来就判不准，不能因为一个 errno 就报阻塞。
    """
    t0 = time.time()
    s = None
    try:
        s = socket.socket(_family(ip), socket.SOCK_DGRAM)
        s.settimeout(timeout)
        s.connect((ip, port))
        s.send(b"\x00")
        s.recv(1)
        return "reply", int((time.time() - t0) * 1000)
    except (ConnectionRefusedError, ConnectionResetError):
        return "refused", int((time.time() - t0) * 1000)
    except socket.timeout:
        return "silent", int((time.time() - t0) * 1000)
    except socket.gaierror:
        return "dnsfail", int((time.time() - t0) * 1000)
    except OSError as e:
        if e.errno in (errno.EHOSTUNREACH, errno.ENETUNREACH, errno.EHOSTDOWN, errno.ENETDOWN):
            return "unreachable", int((time.time() - t0) * 1000)
        return "silent", int((time.time() - t0) * 1000)
    finally:
        if s is not None:
            try:
                s.close()
            except OSError:
                pass


def run_probe(job, probe):
    proto, ip, port = probe["proto"], probe["ip"], probe["port"]
    if proto == "udp":
        state, ms = udp_probe(ip, port, job["timeout"])
    else:
        state, ms = tcp_probe(ip, port, job["timeout"])
    return state, ms


def main():
    if len(sys.argv) < 2:
        sys.stderr.write("usage: netcheck_probe.py <base64-json>\n")
        return 2
    job = json.loads(base64.b64decode(sys.argv[1]).decode("utf-8"))

    self_name = job.get("self", "")
    self_ip = job.get("self_ip", "")
    addr = job.get("addr", {})
    roles = job.get("roles", {})
    timeout = float(job.get("timeout", 2))
    threads = int(job.get("threads", 64))
    max_ports = int(job.get("max_ports", 4))
    mesh_limit = int(job.get("mesh_limit", 40))
    all_nodes = roles.get("all", []) or []

    def ip_of(name):
        # 清单里的名字优先换成 ansible_host；现场直接填的 IP / VIP 原样使用
        return addr.get(name) or name

    out_rules = []
    started = time.time()

    for idx, rule in enumerate(job.get("rules", [])):
        app = rule.get("app", "?")
        proto = (rule.get("proto") or "tcp").lower()
        src_role = rule.get("from", "all")
        dst_role = rule.get("to", "all")
        result = {
            "i": idx,
            "app": app,
            "proto": proto,
            "ports_spec": clean(rule.get("ports", "")),
            "required": bool(rule.get("required", True)),
            "checked_ports": [],
            "sampled": False,
            "targets": 0,
            "probes": 0,
            "counts": {},
            "fail": [],
            "fail_total": 0,
            "note": "",
        }

        # IPIP 这类协议没有端口号，socket 探不到（要 raw socket + CAP_NET_RAW），直接说明
        if proto == "ipip":
            result["note"] = "IP 协议 4（IPENCAP）无端口号，端口探测覆盖不了，需网络侧放通协议 4"
            out_rules.append(result)
            continue

        srcs = roles.get(src_role, []) or []
        if self_name not in srcs and self_ip not in srcs:
            result["note"] = "本机不在访问源「%s」内" % src_role
            out_rules.append(result)
            continue

        dsts = []
        for name in (roles.get(dst_role, []) or []):
            ip = ip_of(name)
            if name == self_name or ip == self_ip:
                continue  # 不同主机名指向同一台机器的，也一并跳过
            if ip not in [d[1] for d in dsts]:
                dsts.append((name, ip))
        if not dsts:
            result["note"] = "访问目标「%s」没有配置地址（跳过）" % dst_role
            out_rules.append(result)
            continue

        # 大集群不做全互联：只验「每台 → 控制面」，否则 N² 条路径会把检查拖成小时级
        if dst_role == "all" and mesh_limit and len(all_nodes) > mesh_limit:
            control = roles.get("control", []) or []
            if control:
                dsts = []
                for name in control:
                    ip = ip_of(name)
                    if name == self_name or ip == self_ip:
                        continue
                    if ip not in [d[1] for d in dsts]:
                        dsts.append((name, ip))
                result["note"] = "节点数 %d 超过阈值 %d，本规则只探测控制面" % (len(all_nodes), mesh_limit)

        ports, sampled = expand_ports(rule.get("ports", ""), max_ports)
        if not ports:
            result["note"] = (result["note"] + "；" if result["note"] else "") + "未配置端口号（跳过）"
            out_rules.append(result)
            continue
        if sampled:
            result["note"] = (result["note"] + "；" if result["note"] else "") + \
                             "端口区间过大，按 %d 个样本抽查" % len(ports)

        result["checked_ports"] = ports
        result["sampled"] = sampled
        result["targets"] = len(dsts)

        probes = []
        for name, ip in dsts:
            for port in ports:
                probes.append({"proto": proto, "ip": ip, "port": port, "name": name})
        result["probes"] = len(probes)

        counts = {}
        fails = []
        workers = max(1, min(threads, len(probes)))
        with ThreadPoolExecutor(max_workers=workers) as pool:
            futures = [(p, pool.submit(run_probe, job, p)) for p in probes]
            for p, fut in futures:
                try:
                    state, _ms = fut.result()
                except Exception:  # noqa: BLE001 —— 单条探测异常不影响整批
                    state = "error"
                counts[state] = counts.get(state, 0) + 1
                if state in ("timeout", "unreachable", "error", "dnsfail"):
                    result["fail_total"] += 1
                    if len(fails) < 30:
                        fails.append({"dst": p["name"], "ip": p["ip"], "port": p["port"], "state": state})

        result["counts"] = counts
        result["fail"] = fails
        out_rules.append(result)

    payload = {
        "host": self_name,
        "self_ip": self_ip,
        "elapsed": round(time.time() - started, 2),
        "rules": out_rules,
        "state_text": STATE_TEXT,
    }
    sys.stdout.write(json.dumps(payload, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
