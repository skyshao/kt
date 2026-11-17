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

    两种判定模式（job.expect）：
      - path（默认，安装前）：只验证「路径 + 防火墙是否放行」。RST 判 ok，
        因为端口没启动、收到 RST 恰恰证明包到了对端内核且没有被拦。
      - listen（安装后验收）：端口此时必须已经在听，同一个 RST 判为阻塞。

输入：argv[1] 是 base64 的 JSON 作业描述（由 role 生成，避免引号地狱）：
    {
      "self": "bj-test-node01", "self_ip": "10.0.0.51",
      "timeout": 2, "threads": 64, "max_ports": 4, "mesh_limit": 40,
      "expect": "path",                       # path（安装前）| listen（安装后验收）
      "addr": {"bj-test-node01": "10.0.0.51", ...},
      "roles": {"all": ["bj-test-node01", ...], "control": [...]},
      "rules": [{"app": "ssh", "proto": "tcp", "ports": "22",
                 "from": "all", "to": "all", "required": true}, ...]
    }

输出：单行 JSON（stdout），结构见 main() 末尾。不写任何文件、不改本机配置。
"""

import base64
import errno
import ipaddress
import json
import socket
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor

# 表里复制出来的端口串可能带零宽字符（U+200C 之类），不清掉会导致整条规则解析失败
_ZERO_WIDTH = ("\u200b", "\u200c", "\u200d", "\u2060", "\ufeff")

STATE_TEXT = {
    "open": "监听中",
    "refused": "可达（未监听）",
    "timeout": "超时（疑似被 DROP）",
    "rejected": "被防火墙拒绝（REJECT）",
    "notlisten": "未监听（验收要求已启动）",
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


class JobParamError(Exception):
    """作业参数本身不对（不是网络不通）。"""


def num(job, key, cast, default):
    """把作业里的数值参数转回数值类型。

    为什么非要转一次：role 里的 `_nc_job` 是用 `{{ ... }}` 拼出来的 dict，
    在 ansible-core < 2.19（默认非 native jinja2）下，每个被模板化的**标量**
    都变成 AnsibleUnsafeText 字符串，`to_json` 出来就是 `"timeout": "2.0"`。
    `socket.settimeout("2.0")` 抛的是 TypeError，而 TypeError 不是 OSError，
    tcp_probe 接不住，会被 run_probe 的兜底 except 吞成 state=error ——
    表现是**每一条规则都显示「探测出错」**，看着像网络全坏，其实是参数类型不对。
    （1.3.4 现场踩过：一份报告 16 项阻塞全部由这一个字符串造成。）

    转不了就直接报错退出：宁可让 role 出一条「探针无法执行」，
    也不要拿错误的 timeout 去探测、再产出一堆假结论。
    """
    raw = job.get(key, default)
    try:
        if cast is int:
            f = float(raw)
            if f != int(f):
                raise ValueError("不是整数")
            return int(f)
        return cast(raw)
    except (TypeError, ValueError) as exc:
        raise JobParamError(
            "%s=%r（%s，%s）转不成数字" % (key, raw, type(raw).__name__, exc))


def tcp_probe(ip, port, timeout):
    """返回 (state, 毫秒)。state 的语义见文件头注释。"""
    # 兜底再转一次：即使上层漏了，也不能让 TypeError 变成「探测出错」
    port, timeout = int(port), float(timeout)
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
        # iptables/firewalld 用 REJECT --reject-with icmp-admin-prohibited 时，
        # connect() 拿到的是 EACCES —— 包被对端明确拒绝了，是阻塞项，但和
        # 「超时（DROP）」处置不同：说明规则是显式写的，直接去放行那一条即可
        if e.errno in (errno.EACCES, errno.EPERM):
            return "rejected", int((time.time() - t0) * 1000)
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
    port, timeout = int(port), float(timeout)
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
    timeout = float(job.get("timeout", 2))
    if proto == "udp":
        state, ms = udp_probe(ip, port, timeout)
    else:
        state, ms = tcp_probe(ip, port, timeout)
    return state, ms


JUDGE_NOTE = (
    "收到 RST = 包到对端、路径与防火墙通（端口没启动属正常，这正是安装前应有的状态）；"
    "超时 = 被 DROP 或路由不通（真问题）；"
    "被拒绝（REJECT）= 对端防火墙显式拦了这一条，去放行即可；"
    "UDP 只做弱判定：有 ICMP unreachable 视为通，完全没回应不判失败。"
    "本次验证的是「路径与防火墙是否放行」，不是「服务是否已启动」；"
    "装完 kubekey 后用 -e netcheck_expect=listen 复查服务是否真的在听"
)

# 一条规则「整条全不通」时才有必要给排查方向，否则太吵
STATE_HINT = {
    "timeout": "对端一点回应都没有：中间设备 DROP、对端防火墙 DROP，或者这个地址在对端根本不存在",
    "rejected": "对端防火墙用 REJECT 明确拒绝了：firewall-cmd / iptables 里放行这一条端口即可",
    "notlisten": "验收模式下端口必须是「在听」的：服务没起来，查 systemctl status kubelet / kubectl get pod",
    "unreachable": "ICMP 不可达：网段 / 路由 / 网关不对，先 ip route get 一下这个地址",
    "error": "探测本身出错（socket 报错但不是超时/拒绝）：看本机 ulimit -n 和网络栈，少量出现可忽略",
    "dnsfail": "地址解析不了：清单里没写 ansible_host，探的是主机名，而节点上没有 hosts 记录",
}


def is_ip(text):
    try:
        ipaddress.ip_address(str(text))
        return True
    except ValueError:
        return False


def local_ipv4():
    """本机 IPv4 地址表 [(地址, 前缀长度, 网卡)]。

    只用来做两件事：核对清单里给这台机器写的地址是不是本机真有的地址，以及判断探测目标
    是否落在本机某个网段内。都用只读命令，不改任何配置。
    """
    out = []
    try:
        txt = subprocess.check_output(
            ["ip", "-4", "-o", "addr", "show"], stderr=subprocess.DEVNULL
        ).decode("utf-8", "replace")
    except (OSError, subprocess.SubprocessError):
        txt = ""
    for line in txt.splitlines():
        parts = line.split()
        if "inet" not in parts:
            continue
        cidr = parts[parts.index("inet") + 1]
        iface = parts[parts.index("scope") + 2] if "scope" in parts else "?"
        try:
            net = ipaddress.ip_interface(cidr)
        except ValueError:
            continue
        out.append((str(net.ip), net.network.prefixlen, iface))
    if not out:
        # 没有 ip 命令（极简镜像）时退回主机名解析，至少能给个大概
        try:
            for info in socket.getaddrinfo(socket.gethostname(), None, socket.AF_INET):
                out.append((info[4][0], 32, "?"))
        except OSError:
            pass
    return out


def default_gateway():
    """默认网关地址，取不到返回空串。"""
    try:
        txt = subprocess.check_output(
            ["ip", "-4", "route", "show", "default"], stderr=subprocess.DEVNULL
        ).decode("utf-8", "replace")
    except (OSError, subprocess.SubprocessError):
        return ""
    parts = txt.split()
    return parts[parts.index("via") + 1] if "via" in parts else ""


def in_local_subnet(ip, locals_):
    """目标 IP 是否落在本机某个网段内（同网段才是二层直连，跨网段得看中间设备）。"""
    if not is_ip(ip):
        return True  # 不是 IP 就无从判断，别乱加提示
    try:
        addr = ipaddress.ip_address(str(ip))
    except ValueError:
        return True
    for lip, plen, _iface in locals_:
        try:
            if addr in ipaddress.ip_network("%s/%d" % (lip, plen), strict=False):
                return True
        except ValueError:
            continue
    return False


def rule_label(r):
    """规则标题，例如『端口 etcd（TCP 2379-2380）』。"""
    spec = r.get("ports_spec") or ""
    return "端口 %s（%s%s）" % (r["app"], r["proto"].upper(), (" " + spec) if spec else "")


def rule_level(r):
    if r["probes"] == 0:
        return "info"
    if r["fail_total"] > 0:
        # required 的规则不通就是阻塞项；按需开放的端口（harbor / nodePort / 外部组件）只告警
        return "fail" if r["required"] else "warn"
    return "ok"


def rule_detail(r):
    """把一条规则的探测结果写成一句人话。

    这份文案直接进报告，交接时是要被逐行读的，所以宁可啰嗦。
    """
    probes = r["probes"]
    bad = r["fail_total"]
    counts = r["counts"] or {}
    note = r.get("note") or ""
    # 用两个空格 + ← 把「探针侧的补充说明」和「结论」分开，避免读成一件事
    suffix = ("  ← " + note) if note else ""

    if probes == 0:
        return note or "未探测（跳过）"

    if bad > 0:
        pairs = "、".join(
            "%s:%s(%s)" % (f["dst"], f["port"], STATE_TEXT.get(f["state"], f["state"]))
            for f in (r["fail"] or [])[:6]
        )
        more = (" 等 %d 条" % bad) if bad > 6 else ""
        text = "%d/%d 条路径不通：%s%s" % (bad, probes, pairs, more)
        # 整条规则全不通时才给排查方向 —— 只挂一两条时多半是对端单个服务没起，不用引导
        if bad >= probes:
            worst = max(STATE_HINT, key=lambda s: counts.get(s, 0)) if counts else ""
            if worst and counts.get(worst, 0) >= probes:
                text += "  提示：" + STATE_HINT[worst]
        return text + suffix

    # UDP 没有握手，全部无应答时不能报失败，只能说明「判不了」
    if r["proto"] == "udp" and counts.get("silent", 0) >= probes:
        return ("%d 条 UDP 探测全部无应答：UDP 无握手，无法据此判断通断（至少没收到 ICMP 拒绝），"
                "需要时在对端抓包或用应用侧自检确认%s" % (probes, suffix))

    text = "%d 条路径全部可达（监听 %d，可达但未监听 %d）" % (
        probes, counts.get("open", 0), counts.get("refused", 0))
    silent = counts.get("silent", 0)
    if silent > 0:
        text += "，UDP 无应答 %d 条（无握手，不判失败）" % silent
    return text + suffix


def build_findings(out_rules, elapsed, targets=None, self_name="", locals_=None, self_ip="",
                   bad_targets=None, expect="path"):
    """把探测结果编译成结论列表（level / item / detail）。

    判定放在这里而不是 role 的 Jinja 里，是被 ansible 的模板语义逼出来的：
    ansible-core < 2.19 默认非 native jinja2，`vars:` 里 `{{ ... | int }}` 这种
    **标量**模板结果会变回 AnsibleUnsafeText 字符串（容器类型才保留），
    于是 `{% if _probes == 0 %}` 恒假、`_bad > 0` 直接抛
    『'>' not supported between instances of 'AnsibleUnsafeText' and 'int'』。
    判定在 Python 里做，与 ansible 版本无关，也能离线单测。

    targets:     [(对端主机名, 实际探测用的地址)]，只含对端，不含本机。
    locals_:     [(本机地址, 前缀, 网卡)]，用于核对清单地址与判断目标是否同网段。
    bad_targets: {主机名: 地址}，清单里有、但节点解析不了的机器（机器不存在，不是端口不通）。
    """
    findings = []
    locals_ = locals_ or []
    bad_targets = bad_targets or {}
    local_ips = [ip for ip, _p, _i in locals_]
    gw = default_gateway()

    # 清单里给这台机器写的地址，本机根本没有 —— 这时每条规则都只会超时，
    # 结论「全阻塞」是地址填错造成的假象，不是网络问题。现场最常见的就这一类：
    # 把 hosts.yml.example 里的 10.0.0.x 示例值直接抄进了自己的清单。
    self_mismatch = bool(self_ip) and is_ip(self_ip) and local_ips and self_ip not in local_ips
    any_fail = any(r["fail_total"] > 0 for r in out_rules)
    if self_mismatch:
        real = "、".join("%s/%d(%s)" % (ip, plen, ifc) for ip, plen, ifc in locals_[:6])
        findings.append({
            "level": "fail" if any_fail else "warn",
            "item": "清单地址与本机不符",
            "detail": (
                "清单里给 %s 写的是 %s，但本机实际的 IPv4 地址是：%s。"
                "用不存在的地址探测没有任何意义 —— 每条规则都会超时，看着像「网络全不通」，"
                "其实是地址错了（常见于直接抄了 hosts.yml.example 里的 10.0.0.x 示例值）。"
                "修法：① inventory/hosts.yml 里把该主机的 ansible_host 改成上面这些真实地址"
                "（先 `./k8s-prep exec -g all -a 'hostname -I'` 把各机真实地址抄下来）；"
                "② 或给主机加 netcheck_addr 指定节点互通用的网卡地址；"
                "③ 临时验证可加 -e netcheck_addr_source=auto，改用各机默认路由地址探测。"
                "（若这个地址是 NAT / 浮动地址，且规则实际都可达，可忽略本条）"
                % (self_name or "本机", self_ip, real)
            ),
        })

    # 清单里有、但既没有地址又解析不了的机器：这是「机器不存在」，不是「端口不通」。
    # 现场最常见的是直接 cp hosts.yml.example 后，示例里的 worker 名单没删干净 ——
    # 这些名字会挂在 k8s_worker 组里，于是每条规则都多出十来条"地址解析失败"，
    # 一条真问题被埋在中间看不见。
    if bad_targets:
        names = "、".join(sorted(bad_targets))
        findings.append({
            "level": "fail",
            "item": "清单主机无法解析",
            "detail": (
                "清单里有 %d 台主机没有地址，本机也解析不了：%s。"
                "它们已经**从端口探测里剔除**（不是端口不通，是机器不存在，"
                "否则每条规则都会被它们拖成阻塞）。"
                "修法：给这些主机补 ansible_host，或从 inventory/hosts.yml 的组里删掉 —— "
                "直接抄 hosts.yml.example 时最容易残留这批示例机器名。"
                % (len(bad_targets), names)
            ),
        })

    # 把「到底拨的是哪个地址」写进报告。现场次常见的误判是：节点之间用业务网互通，
    # 而 ansible_host 写的是管理网 / NAT 地址，于是每条规则都超时，看着像"全阻塞"。
    if targets:
        items = []
        offnet = 0
        for n, ip in targets:
            if not in_local_subnet(ip, locals_):
                offnet += 1
                items.append("%s=%s（不在本机网段%s）" % (n, ip, ("，经网关 " + gw) if gw else ""))
            else:
                items.append("%s=%s" % (n, ip))
        findings.append({
            "level": "info",
            "item": "探测目标",
            "detail": "本机拨的是：" + "、".join(items) +
                      "（取清单里的 netcheck_addr，没配就用 ansible_host；"
                      "地址不对就在清单里给主机加 netcheck_addr）",
        })
        named = [n for n, ip in targets if not is_ip(ip)]
        if named:
            findings.append({
                "level": "warn",
                "item": "探测目标是主机名",
                "detail": "%s 没有 ansible_host / netcheck_addr，只能拿主机名当目标；"
                          "节点之间若没有 /etc/hosts 或 DNS 记录，会全部『地址解析失败』。"
                          "修法：在 inventory/hosts.yml 里给这些主机补 ansible_host"
                          "（节点互通用的那个 IP）" % "、".join(named),
            })
        # 跨网段本身不是错（L3 组网很常见），但整批目标都跨网段、且一条都不通时，
        # 更可能是地址填错而不是策略问题 —— 提一句让人先去核对网卡，别一上来就查防火墙
        if offnet and offnet == len(targets) and any_fail:
            findings.append({
                "level": "warn",
                "item": "目标全部跨网段",
                "detail": "全部 %d 个目标都不在本机任何网段内%s。跨网段组网是允许的，"
                          "但一条都不通时先核对地址是否正确（对照对端 ip -4 addr），"
                          "再查中间设备策略" % (len(targets), ("，统一经网关 " + gw) if gw else ""),
            })

    total = sum(r["probes"] for r in out_rules)
    covered = len([r for r in out_rules if r["probes"] > 0])
    findings.append({
        "level": "info",
        "item": "探测范围",
        "detail": "本机发起 %d 条探测，覆盖 %d 条规则，耗时 %s 秒" % (total, covered, elapsed),
    })

    for r in out_rules:
        findings.append({
            "level": rule_level(r),
            "item": rule_label(r),
            "detail": rule_detail(r),
        })

    # 条件性端口（harbor / NFS / 外部组件 / LB）没配地址时逐条说一遍太吵，合并成一条
    skipped = []
    for r in out_rules:
        if r["probes"] == 0 and "没有配置地址" in (r.get("note") or "") and r["app"] not in skipped:
            skipped.append(r["app"])
    if skipped:
        findings.append({
            "level": "info",
            "item": "未配置的目标",
            "detail": "未探测：%s  ← 条件性端口（harbor / NFS / NTP / 外部组件 / LB），"
                      "在 group_vars/all/vars.yml 的 netcheck_roles 里补上 hosts 才会探测" % "、".join(skipped),
        })

    if expect == "listen":
        note = ("验收模式（netcheck_expect=listen）：端口必须已经在听。"
                "收到 RST 判为阻塞（服务没起来），超时 = 被 DROP 或路由不通，"
                "REJECT = 对端防火墙显式拦下。UDP 只做弱判定。")
    else:
        note = JUDGE_NOTE
    findings.append({"level": "info", "item": "判定口径", "detail": note})
    return findings


def main():
    if len(sys.argv) < 2:
        sys.stderr.write("usage: netcheck_probe.py <base64-json>\n")
        return 2
    job = json.loads(base64.b64decode(sys.argv[1]).decode("utf-8"))

    self_name = job.get("self", "")
    self_ip = job.get("self_ip", "")
    addr = job.get("addr", {})
    roles = job.get("roles", {})
    try:
        timeout = num(job, "timeout", float, 2.0)
        threads = max(1, num(job, "threads", int, 64))
        max_ports = max(1, num(job, "max_ports", int, 4))
        mesh_limit = num(job, "mesh_limit", int, 40)
    except JobParamError as exc:
        # 退出码 3：role 侧会命中「探针无法执行」，把 stderr 原样给人看，
        # 而不是产出一份每条都「探测出错」的假报告
        sys.stderr.write("作业参数错误：%s\n" % exc)
        return 3
    # run_probe / expand_ports 都直接读 job 里的值，转换结果必须写回去
    job["timeout"] = timeout
    job["threads"] = threads
    job["max_ports"] = max_ports
    job["mesh_limit"] = mesh_limit
    all_nodes = roles.get("all", []) or []
    # path（默认，安装前）：只验路径与防火墙是否放行，端口没起是正常态
    # listen（安装后验收）：端口必须在听，收到 RST 视为阻塞
    expect = str(job.get("expect") or "path").strip().lower()
    if expect not in ("path", "listen"):
        expect = "path"

    def ip_of(name):
        # 清单里的名字优先换成 ansible_host；现场直接填的 IP / VIP 原样使用
        return addr.get(name) or name

    _resolve_cache = {}

    def resolve_ok(host):
        if is_ip(host):
            return True
        if host in _resolve_cache:
            return _resolve_cache[host]
        try:
            socket.getaddrinfo(host, None, socket.AF_INET)
            ok = True
        except OSError:
            ok = False
        _resolve_cache[host] = ok
        return ok

    # 先认一遍目标：清单里没写 ansible_host、节点上又解析不了的主机，说明这台机器根本不存在
    # （示例清单里的 worker 名单残留是最常见的来源）。这类目标直接剔出探测范围，
    # 单独出一条结论，不再让它们在每条规则里各报一次「地址解析失败」。
    bad_targets = {}
    for _name, _ip in addr.items():
        if _name == self_name:
            continue
        if not resolve_ok(_ip):
            bad_targets[_name] = _ip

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
            if name in bad_targets or ip in bad_targets.values():
                continue  # 清单里有、但解析不了的机器，见上面的 bad_targets
            if ip not in [d[1] for d in dsts]:
                dsts.append((name, ip))
        if not dsts:
            # 「只含本机」和「根本没配」要分开说：前者是正常的（自身不探自己），
            # 后者是现场漏配了角色地址，混在一句话里会让人以为自己去填了却没生效
            if roles.get(dst_role):
                result["note"] = "访问目标「%s」只包含本机，自身不探测自己（跳过）" % dst_role
            else:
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
                # 验收模式（netcheck_expect=listen）：装了 K8s 之后端口就该在听，
                # 这时「可达但未监听」是真问题 —— 同一个 RST，安装前是正常态，
                # 安装后是服务没起来，靠模式区分，不能靠探针猜
                if expect == "listen" and state == "refused":
                    state = "notlisten"
                counts[state] = counts.get(state, 0) + 1
                if state in ("timeout", "unreachable", "rejected", "notlisten", "error", "dnsfail"):
                    result["fail_total"] += 1
                    if len(fails) < 30:
                        fails.append({"dst": p["name"], "ip": p["ip"], "port": p["port"], "state": state})

        result["counts"] = counts
        result["fail"] = fails
        out_rules.append(result)

    elapsed = round(time.time() - started, 2)
    locals_ = local_ipv4()
    targets = [(name, ip) for name, ip in addr.items()
               if name != self_name and ip != self_ip and name not in bad_targets]
    payload = {
        "host": self_name,
        "self_ip": self_ip,
        "local_addrs": [[ip, plen, ifc] for ip, plen, ifc in locals_],
        "elapsed": elapsed,
        "targets": targets,
        "bad_targets": sorted(bad_targets),
        "rules": out_rules,
        "findings": build_findings(out_rules, elapsed, targets=targets, self_name=self_name,
                                   locals_=locals_, self_ip=self_ip, bad_targets=bad_targets,
                                   expect=expect),
        "expect": expect,
        "state_text": STATE_TEXT,
    }
    sys.stdout.write(json.dumps(payload, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
