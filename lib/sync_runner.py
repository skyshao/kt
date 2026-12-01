#!/usr/bin/env python3
"""kt sync 核心执行器：支持控制机中转同步目录至所有目标节点。

设计要点：
  1. 复用 kt 现有 inventory + ansible-vault 加密台账，不打通节点间 SSH 互信；
  2. 默认按账号自动提权（非 root 自动走 sudo -A，口令经临时 0700 askpass 传递，不进进程参数、用完即删）；
  3. 针对模型权重等大文件优化：SSH 心跳保活、默认 rsync 断点续传且不压缩、低并发、磁盘空间预检、单机自动重试；
  4. 无 rsync 环境支持回退到流式 tar（--engine tar 或 auto 自动降级）。
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Dict, List, Optional, Tuple

try:
    import yaml
except ImportError:
    print("[ERROR] 缺少 PyYAML，请先安装 python3-yaml 或 pyyaml", file=sys.stderr)
    sys.exit(1)


PRINT_LOCK = threading.Lock()
IS_TTY = sys.stdout.isatty()
C_RED = "\033[31m" if IS_TTY else ""
C_YEL = "\033[33m" if IS_TTY else ""
C_GRN = "\033[32m" if IS_TTY else ""
C_BLU = "\033[36m" if IS_TTY else ""
C_DIM = "\033[2m" if IS_TTY else ""
C_OFF = "\033[0m" if IS_TTY else ""


def log_info(msg: str) -> None:
    with PRINT_LOCK:
        print(f"{C_GRN}[INFO ]{C_OFF} {msg}", flush=True)


def log_warn(msg: str) -> None:
    with PRINT_LOCK:
        print(f"{C_YEL}[WARN ]{C_OFF} {msg}", file=sys.stderr, flush=True)


def log_err(msg: str) -> None:
    with PRINT_LOCK:
        print(f"{C_RED}[ERROR]{C_OFF} {msg}", file=sys.stderr, flush=True)


def log_step(msg: str) -> None:
    with PRINT_LOCK:
        print(f"{C_BLU}==>{C_OFF} {msg}", flush=True)


def log_dim(msg: str) -> None:
    with PRINT_LOCK:
        print(f"{C_DIM}{msg}{C_OFF}", flush=True)


def fmt_kb(kb: int) -> str:
    val = float(kb)
    for unit in ("KB", "MB", "GB", "TB"):
        if val < 1024.0 or unit == "TB":
            return f"{val:.2f} {unit}"
        val /= 1024.0
    return f"{kb} KB"


def fmt_duration(sec: float) -> str:
    s = int(sec)
    if s < 60:
        return f"{s}s"
    m, s = divmod(s, 60)
    if m < 60:
        return f"{m}m{s:02d}s"
    h, m = divmod(m, 60)
    return f"{h}h{m:02d}m{s:02d}s"


@dataclass
class HostConn:
    name: str
    host: str
    user: str = "root"
    port: int = 22
    password: str = ""
    become_password: str = ""
    key_file: str = ""
    become: bool = False
    remote_askpass: str = ""
    sudo_prefix: str = ""
    _sudo_ready: bool = False

    def ssh_opts(self) -> List[str]:
        opts = [
            "-o", "StrictHostKeyChecking=no",
            "-o", "UserKnownHostsFile=/dev/null",
            "-o", "LogLevel=ERROR",
            "-o", "ConnectTimeout=15",
            "-o", "ServerAliveInterval=30",
            "-o", "ServerAliveCountMax=20",
            "-p", str(self.port),
        ]
        if self.key_file:
            opts += ["-i", os.path.expanduser(self.key_file), "-o", "BatchMode=yes"]
        elif self.password:
            opts += ["-o", "PreferredAuthentications=password,keyboard-interactive,publickey"]
        else:
            opts += ["-o", "BatchMode=yes"]
        return opts

    def ssh_rsh_string(self) -> str:
        return "ssh " + " ".join(shlex.quote(x) for x in self.ssh_opts())

    def target_spec(self) -> str:
        return f"{self.user}@{self.host}"

    def wrap_sshpass(self, cmd: List[str]) -> Tuple[List[str], Dict[str, str]]:
        env = os.environ.copy()
        if self.password and not self.key_file:
            env["SSHPASS"] = self.password
            return ["sshpass", "-e"] + cmd, env
        return cmd, env

    def run_ssh(
        self,
        remote_cmd: str,
        *,
        stdin_data: Optional[bytes] = None,
        check: bool = False,
        capture: bool = True,
        timeout: Optional[int] = None,
    ) -> subprocess.CompletedProcess:
        cmd = ["ssh"] + self.ssh_opts() + [self.target_spec(), remote_cmd]
        full_cmd, env = self.wrap_sshpass(cmd)
        return subprocess.run(
            full_cmd,
            input=stdin_data,
            stdout=subprocess.PIPE if capture else None,
            stderr=subprocess.PIPE if capture else None,
            env=env,
            check=check,
            timeout=timeout,
        )

    def prepare_sudo(self) -> str:
        if self._sudo_ready:
            return self.sudo_prefix
        if not self.become:
            self.sudo_prefix = ""
            self._sudo_ready = True
            return ""
        # 先探测是否免密 sudo
        r = self.run_ssh("sudo -n true", timeout=20)
        if r.returncode == 0:
            self.sudo_prefix = "sudo"
            self._sudo_ready = True
            return self.sudo_prefix

        pw = self.become_password or self.password
        if not pw:
            raise RuntimeError(
                f"{self.name}: 账号 {self.user} 需要 sudo 提权，但未配置 become_password 且无免密 sudo"
                "（请检查 vault 台账或传 --no-become）"
            )
        # 通过 SSH stdin 写入临时 0700 askpass，避免口令出现在任何命令行或进程列表
        helper = "#!/bin/sh\nprintf '%s\\n' " + shlex.quote(pw) + "\n"
        setup_cmd = (
            "umask 077; f=$(mktemp /tmp/.kt-ap-XXXXXX) && "
            "cat > \"$f\" && chmod 700 \"$f\" && printf '%s' \"$f\""
        )
        r2 = self.run_ssh(setup_cmd, stdin_data=helper.encode("utf-8"), timeout=20)
        if r2.returncode != 0 or not r2.stdout.strip():
            err = r2.stderr.decode("utf-8", errors="replace").strip()
            raise RuntimeError(f"{self.name}: 初始化远程 sudo askpass 失败: {err}")
        self.remote_askpass = r2.stdout.decode("utf-8", errors="replace").strip()
        self.sudo_prefix = f"SUDO_ASKPASS={shlex.quote(self.remote_askpass)} sudo -A"
        self._sudo_ready = True
        return self.sudo_prefix

    def cleanup_sudo(self) -> None:
        if self.remote_askpass:
            try:
                self.run_ssh(f"rm -f {shlex.quote(self.remote_askpass)}", timeout=15)
            except Exception:
                pass
            self.remote_askpass = ""
        self._sudo_ready = False
        self.sudo_prefix = ""


def load_vault(vault_file: str, vault_client: str) -> dict:
    if not os.path.isfile(vault_file):
        return {}
    cmd = ["ansible-vault", "view", "--vault-password-file", vault_client, vault_file]
    r = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if r.returncode != 0:
        err = r.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"解密登录台账失败: {err}")
    return yaml.safe_load(r.stdout.decode("utf-8")) or {}


def load_inventory(inv_path: str) -> Tuple[Dict[str, dict], Dict[str, List[str]]]:
    r = subprocess.run(
        ["ansible-inventory", "-i", inv_path, "--list"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    if r.returncode != 0:
        err = r.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"解析主机清单失败 ({inv_path}): {err}")
    data = json.loads(r.stdout.decode("utf-8"))
    hostvars = data.get("_meta", {}).get("hostvars", {}) or {}
    host_groups: Dict[str, List[str]] = {}
    for group_name, group_val in data.items():
        if group_name == "_meta" or not isinstance(group_val, dict):
            continue
        for h in group_val.get("hosts", []) or []:
            host_groups.setdefault(h, []).append(group_name)
    return hostvars, host_groups


def list_target_hosts(inv_path: str, pattern: str) -> List[str]:
    r = subprocess.run(
        ["ansible", "-i", inv_path, pattern, "--list-hosts"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    if r.returncode != 0:
        err = r.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"解析目标主机模式失败 (-g {pattern}): {err}")
    hosts: List[str] = []
    for line in r.stdout.decode("utf-8", errors="replace").splitlines():
        s = line.strip()
        if not s or s.startswith("hosts ("):
            continue
        hosts.append(s)
    return hosts


def resolve_inventory_conn(
    hostname: str,
    hostvars: Dict[str, dict],
    host_groups: Dict[str, List[str]],
    vault: dict,
    no_become: bool,
) -> HostConn:
    hv = hostvars.get(hostname, {}) or {}
    groups = host_groups.get(hostname, [])

    group_creds = vault.get("vault_group_credentials") or {}
    host_creds = vault.get("vault_credentials") or {}

    g_cred: dict = {}
    if isinstance(group_creds, dict):
        for g in groups:
            if g in group_creds and isinstance(group_creds[g], dict):
                g_cred = group_creds[g]
                break

    h_cred = host_creds.get(hostname) if isinstance(host_creds, dict) else {}
    if not isinstance(h_cred, dict):
        h_cred = {}

    merged = dict(g_cred)
    merged.update({k: v for k, v in h_cred.items() if v not in (None, "")})

    def_user = vault.get("vault_default_user") or "root"
    def_pw = vault.get("vault_default_password") or ""
    def_bpw = vault.get("vault_default_become_password") or ""
    def_port = vault.get("vault_default_port") or 22
    def_key = vault.get("vault_default_key_file") or ""

    # 跳过未渲染的 Jinja2 模板字符串
    def clean_hv(key: str) -> str:
        val = hv.get(key)
        if val is None:
            return ""
        s = str(val)
        if "{{" in s and "}}" in s:
            return ""
        return s

    ip = clean_hv("ansible_host") or hostname
    user = str(merged.get("user") or clean_hv("ansible_user") or def_user or "root")
    password = str(merged.get("password") or def_pw or "")
    become_password = str(merged.get("become_password") or def_bpw or password or "")
    port_raw = merged.get("port") or clean_hv("ansible_port") or def_port or 22
    try:
        port = int(port_raw)
    except ValueError:
        port = 22
    key_file = str(merged.get("key_file") or def_key or "")
    become = (not no_become) and (user != "root")

    return HostConn(
        name=hostname,
        host=ip,
        user=user,
        port=port,
        password=password,
        become_password=become_password,
        key_file=key_file,
        become=become,
    )


def rsync_supports_progress2() -> bool:
    if not shutil.which("rsync"):
        return False
    try:
        r = subprocess.run(["rsync", "--version"], stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=5)
        first = r.stdout.decode("utf-8", errors="replace").splitlines()[0]
        # rsync  version 3.1.0+ 支持 --info=progress2
        import re
        m = re.search(r"version\s+(\d+)\.(\d+)", first)
        if m:
            return (int(m.group(1)), int(m.group(2))) >= (3, 1)
    except Exception:
        pass
    return False


def check_remote_cmd(conn: HostConn, tool: str) -> bool:
    r = conn.run_ssh(f"command -v {shlex.quote(tool)} >/dev/null 2>&1", timeout=15)
    return r.returncode == 0


def query_local_dir_kb(path: str) -> int:
    if not os.path.exists(path):
        return 0
    r = subprocess.run(["du", "-sk", path], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if r.returncode != 0:
        return 0
    try:
        return int(r.stdout.decode("utf-8").split()[0])
    except Exception:
        return 0


def query_local_avail_kb(path: str) -> int:
    p = Path(path)
    while not p.exists() and p != p.parent:
        p = p.parent
    r = subprocess.run(["df", "-Pk", str(p)], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if r.returncode != 0:
        return -1
    lines = r.stdout.decode("utf-8", errors="replace").splitlines()
    if len(lines) < 2:
        return -1
    parts = lines[-1].split()
    try:
        return int(parts[3])
    except Exception:
        return -1


def query_remote_dir_kb(conn: HostConn, path: str) -> int:
    sudo = conn.prepare_sudo()
    q = shlex.quote(path)
    cmd = f"{sudo} test -d {q} && {sudo} du -sk {q} | awk '{{print $1}}'"
    r = conn.run_ssh(cmd, timeout=120)
    if r.returncode != 0:
        return -1
    out = r.stdout.decode("utf-8", errors="replace").strip().splitlines()
    if not out:
        return -1
    try:
        return int(out[-1].strip())
    except ValueError:
        return -1


def query_remote_avail_and_existing_kb(conn: HostConn, dest_path: str) -> Tuple[int, int]:
    sudo = conn.prepare_sudo()
    q = shlex.quote(dest_path)
    script = (
        f"p={q}; "
        f"cur=0; if {sudo} test -d \"$p\"; then cur=$({sudo} du -sk \"$p\" 2>/dev/null | awk '{{print $1}}'); fi; "
        f"chk=\"$p\"; while [ ! -e \"$chk\" ] && [ \"$chk\" != \"/\" ]; do chk=$(dirname \"$chk\"); done; "
        f"avail=$(df -Pk \"$chk\" 2>/dev/null | tail -n 1 | awk '{{print $4}}'); "
        f"printf '%s %s\\n' \"${{avail:--1}}\" \"${{cur:-0}}\""
    )
    r = conn.run_ssh(script, timeout=60)
    if r.returncode != 0:
        return -1, 0
    parts = r.stdout.decode("utf-8", errors="replace").strip().split()
    if len(parts) < 2:
        return -1, 0
    try:
        return int(parts[0]), int(parts[1])
    except ValueError:
        return -1, 0


def run_with_retries(label: str, retries: int, fn) -> None:
    last_err: Optional[Exception] = None
    attempts = max(1, retries + 1)
    for attempt in range(1, attempts + 1):
        try:
            fn(attempt)
            return
        except Exception as exc:
            last_err = exc
            if attempt < attempts:
                wait_s = min(30, attempt * 5)
                log_warn(f"{label} 第 {attempt}/{attempts} 次失败：{exc}；{wait_s}s 后自动重试...")
                time.sleep(wait_s)
            else:
                raise last_err


def rsync_pull(
    src_conn: HostConn,
    src_path: str,
    stage_dir: str,
    args: argparse.Namespace,
    use_progress2: bool,
) -> None:
    sudo = src_conn.prepare_sudo()
    os.makedirs(stage_dir, exist_ok=True)
    src_clean = src_path.rstrip("/") + "/"
    dst_clean = stage_dir.rstrip("/") + "/"

    cmd = [
        "rsync",
        "-aH",
        "--partial",
        "--partial-dir=.kt-rsync-partial",
        "-e", src_conn.ssh_rsh_string(),
    ]
    if sudo:
        cmd += [f"--rsync-path={sudo} rsync"]
    if args.compress:
        cmd.append("-z")
    if args.delete:
        cmd.append("--delete")
    if args.bwlimit:
        cmd += [f"--bwlimit={args.bwlimit}"]
    for pat in args.exclude:
        cmd += [f"--exclude={pat}"]
    if use_progress2:
        cmd += ["--info=progress2"]
    else:
        cmd += ["--progress"]
    cmd += [f"{src_conn.target_spec()}:{src_clean}", dst_clean]

    full_cmd, env = src_conn.wrap_sshpass(cmd)
    r = subprocess.run(full_cmd, env=env)
    if r.returncode != 0:
        raise RuntimeError(f"rsync 拉取失败 (exit={r.returncode})")


def rsync_push(
    dst_conn: HostConn,
    stage_dir: str,
    dest_path: str,
    args: argparse.Namespace,
    use_progress2: bool,
) -> None:
    sudo = dst_conn.prepare_sudo()
    q_dest = shlex.quote(dest_path)
    mk = dst_conn.run_ssh(f"{sudo} mkdir -p {q_dest}", timeout=30)
    if mk.returncode != 0:
        err = mk.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"创建目标目录失败: {err}")

    src_clean = stage_dir.rstrip("/") + "/"
    dst_clean = dest_path.rstrip("/") + "/"

    cmd = [
        "rsync",
        "-aH",
        "--partial",
        "--partial-dir=.kt-rsync-partial",
        "-e", dst_conn.ssh_rsh_string(),
    ]
    if sudo:
        cmd += [f"--rsync-path={sudo} rsync"]
    if args.compress:
        cmd.append("-z")
    if args.delete:
        cmd.append("--delete")
    if args.backup:
        bak_dir = dest_path.rstrip("/") + f".bak.{args.run_id}"
        cmd += ["--backup", f"--backup-dir={bak_dir}"]
    if args.bwlimit:
        cmd += [f"--bwlimit={args.bwlimit}"]
    for pat in args.exclude:
        cmd += [f"--exclude={pat}"]
    if use_progress2 and args.forks == 1:
        cmd += ["--info=progress2"]
    cmd += [src_clean, f"{dst_conn.target_spec()}:{dst_clean}"]

    full_cmd, env = dst_conn.wrap_sshpass(cmd)
    r = subprocess.run(
        full_cmd,
        env=env,
        stdout=None if args.forks == 1 else subprocess.PIPE,
        stderr=None if args.forks == 1 else subprocess.PIPE,
    )
    if r.returncode != 0:
        err = ""
        if r.stderr:
            err = r.stderr.decode("utf-8", errors="replace").strip()[-300:]
        raise RuntimeError(f"rsync 推送失败 (exit={r.returncode}) {err}".strip())


def tar_pull(src_conn: HostConn, src_path: str, stage_dir: str, args: argparse.Namespace) -> None:
    sudo = src_conn.prepare_sudo()
    os.makedirs(stage_dir, exist_ok=True)
    excl = " ".join(f"--exclude={shlex.quote(p)}" for p in args.exclude)
    z_flag = "-z" if args.compress else ""
    remote_cmd = f"{sudo} tar -cf - {z_flag} {excl} -C {shlex.quote(src_path)} ."
    ssh_cmd = ["ssh"] + src_conn.ssh_opts() + [src_conn.target_spec(), remote_cmd]
    full_ssh, env = src_conn.wrap_sshpass(ssh_cmd)
    local_tar = ["tar", "-xf", "-"] + (["-z"] if args.compress else []) + ["-C", stage_dir]

    p1 = subprocess.Popen(full_ssh, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
    p2 = subprocess.Popen(local_tar, stdin=p1.stdout, stderr=subprocess.PIPE)
    assert p1.stdout is not None
    p1.stdout.close()
    _, err2 = p2.communicate()
    _, err1 = p1.communicate()
    if p1.returncode != 0 or p2.returncode != 0:
        e1 = err1.decode("utf-8", errors="replace").strip()
        e2 = err2.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"tar 拉取失败 (ssh={p1.returncode}, tar={p2.returncode}): {e1} {e2}".strip())


def tar_push(dst_conn: HostConn, stage_dir: str, dest_path: str, args: argparse.Namespace) -> None:
    sudo = dst_conn.prepare_sudo()
    q_dest = shlex.quote(dest_path)
    prep_parts = []
    if args.backup:
        bak_dir = dest_path.rstrip("/") + f".bak.{args.run_id}"
        q_bak = shlex.quote(bak_dir)
        prep_parts.append(f"if {sudo} test -d {q_dest}; then {sudo} cp -a {q_dest} {q_bak}; fi")
    if args.delete:
        prep_parts.append(f"{sudo} rm -rf {q_dest}")
    prep_parts.append(f"{sudo} mkdir -p {q_dest}")
    prep_cmd = " && ".join(prep_parts)
    r_prep = dst_conn.run_ssh(prep_cmd, timeout=120)
    if r_prep.returncode != 0:
        err = r_prep.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"目标目录准备失败: {err}")

    z_flag = "-z" if args.compress else ""
    local_tar = ["tar", "-cf", "-"] + (["-z"] if args.compress else [])
    for pat in args.exclude:
        local_tar += [f"--exclude={pat}"]
    local_tar += ["-C", stage_dir, "."]

    remote_cmd = f"{sudo} tar -xf - {z_flag} -C {q_dest}"
    ssh_cmd = ["ssh"] + dst_conn.ssh_opts() + [dst_conn.target_spec(), remote_cmd]
    full_ssh, env = dst_conn.wrap_sshpass(ssh_cmd)

    p1 = subprocess.Popen(local_tar, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    p2 = subprocess.Popen(full_ssh, stdin=p1.stdout, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
    assert p1.stdout is not None
    p1.stdout.close()
    _, err2 = p2.communicate()
    _, err1 = p1.communicate()
    if p1.returncode != 0 or p2.returncode != 0:
        e1 = err1.decode("utf-8", errors="replace").strip()
        e2 = err2.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"tar 推送失败 (tar={p1.returncode}, ssh={p2.returncode}): {e1} {e2}".strip())


def apply_post_attrs(dst_conn: HostConn, dest_path: str, args: argparse.Namespace) -> None:
    if not args.owner and not args.mode:
        return
    sudo = dst_conn.prepare_sudo()
    q_dest = shlex.quote(dest_path)
    cmds = []
    if args.owner:
        cmds.append(f"{sudo} chown -R {shlex.quote(args.owner)} {q_dest}")
    if args.mode:
        cmds.append(f"{sudo} chmod -R {shlex.quote(args.mode)} {q_dest}")
    r = dst_conn.run_ssh(" && ".join(cmds), timeout=120)
    if r.returncode != 0:
        err = r.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"设置属主/权限失败: {err}")


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(add_help=False)
    p.add_argument("--inventory", required=True)
    p.add_argument("--vault-file", required=True)
    p.add_argument("--vault-client", required=True)
    p.add_argument("--target", default="all")
    p.add_argument("--src", required=True)
    p.add_argument("--dest", default="")
    p.add_argument("--engine", choices=["auto", "rsync", "tar"], default="auto")
    p.add_argument("--forks", type=int, default=3)
    p.add_argument("--retries", type=int, default=3)
    p.add_argument("--bwlimit", default="")
    p.add_argument("--temp-dir", default="")
    p.add_argument("--keep-temp", action="store_true")
    p.add_argument("--delete", action="store_true")
    p.add_argument("--backup", action="store_true")
    p.add_argument("--compress", action="store_true")
    p.add_argument("--exclude", action="append", default=[])
    p.add_argument("--owner", default="")
    p.add_argument("--mode", default="")
    p.add_argument("--no-become", action="store_true")
    p.add_argument("--include-src", action="store_true")
    p.add_argument("--no-space-check", action="store_true")
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--list-hosts", action="store_true")
    p.add_argument("--run-id", required=True)
    p.add_argument("--src-user", default="")
    p.add_argument("--src-port", type=int, default=0)
    p.add_argument("--src-key", default="")
    return p.parse_args()


def main() -> int:
    args = parse_args()
    active_conns: List[HostConn] = []

    def cleanup_all() -> None:
        for c in active_conns:
            c.cleanup_sudo()

    def handle_sig(signum, _frame):
        log_warn(f"收到信号 {signum}，正在清理远程临时凭据...")
        cleanup_all()
        sys.exit(128 + signum)

    signal.signal(signal.SIGINT, handle_sig)
    signal.signal(signal.SIGTERM, handle_sig)

    try:
        hostvars, host_groups = load_inventory(args.inventory)
        vault = load_vault(args.vault_file, args.vault_client)
        target_names = list_target_hosts(args.inventory, args.target)
    except Exception as exc:
        log_err(str(exc))
        return 1

    # 1. 解析源端：本地目录 / inventory 主机 / 外部主机
    src_raw = args.src
    src_kind = ""
    src_path = ""
    src_conn: Optional[HostConn] = None
    src_inv_name = ""

    if ":" not in src_raw or os.path.exists(src_raw):
        src_kind = "local"
        src_path = os.path.abspath(src_raw)
        if not os.path.isdir(src_path):
            log_err(f"本地源目录不存在或不是目录：{src_path}")
            return 1
        dest_path = args.dest or (src_path if src_raw.startswith("/") else "")
        if not dest_path:
            log_err("源端为相对本地目录时必须显式指定目标目录，例如：./kt sync ./models /data/models")
            return 1
    else:
        host_spec, src_path = src_raw.split(":", 1)
        if not src_path:
            log_err(f"源路径格式不正确（缺少路径）：{src_raw}")
            return 1
        explicit_user = ""
        if "@" in host_spec:
            explicit_user, host_part = host_spec.split("@", 1)
        else:
            host_part = host_spec

        # 尝试匹配 inventory 主机（按主机名或 ansible_host IP）
        matched_inv = ""
        if host_part in hostvars:
            matched_inv = host_part
        else:
            for hn, hv in hostvars.items():
                if isinstance(hv, dict) and str(hv.get("ansible_host", "")) == host_part:
                    matched_inv = hn
                    break

        external_override = bool(args.src_user or args.src_key or os.environ.get("KT_SYNC_SRC_PASS"))
        if matched_inv and not external_override:
            src_kind = "inventory"
            src_inv_name = matched_inv
            src_conn = resolve_inventory_conn(matched_inv, hostvars, host_groups, vault, args.no_become)
            if explicit_user:
                src_conn.user = explicit_user
                src_conn.become = (not args.no_become) and (src_conn.user != "root")
            if args.src_port:
                src_conn.port = args.src_port
        else:
            src_kind = "external"
            ext_user = args.src_user or explicit_user or str(vault.get("vault_default_user") or "root")
            ext_port = args.src_port or 22
            ext_key = args.src_key or ""
            ext_pass = os.environ.get("KT_SYNC_SRC_PASS", "")
            src_conn = HostConn(
                name=host_part,
                host=host_part,
                user=ext_user,
                port=ext_port,
                password=ext_pass,
                become_password=ext_pass,
                key_file=ext_key,
                become=(not args.no_become) and (ext_user != "root"),
            )
            if matched_inv:
                src_inv_name = matched_inv
        dest_path = args.dest or src_path

    # 2. 过滤目标主机（默认自动排除源主机）
    if src_inv_name and not args.include_src and src_inv_name in target_names:
        target_names = [h for h in target_names if h != src_inv_name]
        log_dim(f"已自动排除源主机：{src_inv_name}（如需包含请加 --include-src）")

    if not target_names:
        log_err(f"目标主机列表为空（-g {args.target}）")
        return 1

    if args.list_hosts:
        print(f"  hosts ({len(target_names)}):")
        for h in target_names:
            print(f"    {h}")
        return 0

    target_conns = [
        resolve_inventory_conn(h, hostvars, host_groups, vault, args.no_become)
        for h in target_names
    ]
    if src_conn:
        active_conns.append(src_conn)
    active_conns.extend(target_conns)

    # 3. 检查本地 sshpass（若任一主机使用口令登录）
    needs_sshpass = any(c.password and not c.key_file for c in active_conns)
    if needs_sshpass and not shutil.which("sshpass"):
        log_err("控制机缺少 sshpass，无法使用口令登录同步。请安装：apt-get install -y sshpass 或 dnf install -y sshpass")
        return 1

    # 4. 确定中转目录
    if src_kind == "local":
        stage_dir = src_path
        should_cleanup_stage = False
    else:
        if args.temp_dir:
            stage_dir = os.path.abspath(args.temp_dir)
            should_cleanup_stage = not args.keep_temp
        else:
            stage_dir = f"/tmp/kt-sync-{args.run_id}"
            should_cleanup_stage = not args.keep_temp

    # 打印执行计划
    src_desc = (
        f"本机:{src_path}"
        if src_kind == "local"
        else f"{src_conn.name}({src_conn.user}@{src_conn.host}:{src_conn.port}):{src_path}"
    )
    step_title = "同步演练计划（--dry-run，不实际传输）" if args.dry_run else "目录同步计划"
    log_step(step_title)
    log_info(f"源端      : {src_desc}")
    log_info(f"目标路径  : {dest_path}")
    log_info(f"目标主机  : {', '.join(target_names)}（共 {len(target_names)} 台，并发={args.forks}）")
    if src_kind != "local":
        log_info(f"中转目录  : {stage_dir}（完成后{'保留' if args.keep_temp else '自动清理'}）")
    opts_desc = [
        f"引擎={args.engine}",
        f"提权={'关闭' if args.no_become else '自动'}",
        f"重试={args.retries}",
        f"镜像删除={'开' if args.delete else '关'}",
        f"备份={'开' if args.backup else '关'}",
        f"压缩={'开' if args.compress else '关'}",
    ]
    if args.bwlimit:
        opts_desc.append(f"限速={args.bwlimit}")
    if args.exclude:
        opts_desc.append(f"排除={','.join(args.exclude)}")
    log_info("同步选项  : " + " | ".join(opts_desc))

    if args.dry_run:
        return 0

    t_total = time.monotonic()
    try:
        # 5. 引擎探测
        engine = args.engine
        if engine in ("auto", "rsync"):
            local_rsync = bool(shutil.which("rsync"))
            missing: List[str] = []
            if not local_rsync:
                missing.append("控制机")
            if src_conn and not check_remote_cmd(src_conn, "rsync"):
                missing.append(f"源主机({src_conn.name})")
            if not missing:
                with concurrent.futures.ThreadPoolExecutor(max_workers=min(8, len(target_conns))) as ex:
                    futs = {ex.submit(check_remote_cmd, c, "rsync"): c.name for c in target_conns}
                    for f in concurrent.futures.as_completed(futs):
                        if not f.result():
                            missing.append(futs[f])
            if missing:
                if engine == "rsync":
                    log_err(f"指定了 --engine rsync，但以下节点缺少 rsync：{', '.join(missing)}")
                    return 1
                log_warn(
                    f"以下节点缺少 rsync（{', '.join(missing)}），自动降级为 tar 流式模式"
                    "（大文件建议安装 rsync 以支持断点续传）"
                )
                engine = "tar"
            else:
                engine = "rsync"

        use_progress2 = rsync_supports_progress2() if engine == "rsync" else False
        log_info(f"生效引擎  : {engine}")

        # 6. 磁盘空间预检
        if not args.no_space_check:
            log_step("磁盘空间预检")
            if src_kind == "local":
                src_kb = query_local_dir_kb(src_path)
            else:
                assert src_conn is not None
                src_kb = query_remote_dir_kb(src_conn, src_path)
                if src_kb < 0:
                    log_err(f"源目录不存在或无法读取：{src_conn.name}:{src_path}")
                    return 1

            need_kb = int(src_kb * 1.05) + 1024
            log_info(f"源目录大小: {fmt_kb(src_kb)}（预留 5% 余量需 {fmt_kb(need_kb)}）")

            if src_kind != "local":
                avail_local = query_local_avail_kb(stage_dir)
                existing_stage = query_local_dir_kb(stage_dir)
                if avail_local >= 0 and (avail_local + existing_stage) < need_kb:
                    log_err(
                        f"控制机中转目录空间不足：{stage_dir} 可用 {fmt_kb(avail_local)}，"
                        f"需要 {fmt_kb(need_kb)}。\n"
                        "  建议通过 --temp-dir <大盘路径> 指定空间充足的目录，或直接从控制机本地同步。"
                    )
                    return 1

            space_errs: List[str] = []
            with concurrent.futures.ThreadPoolExecutor(max_workers=min(8, len(target_conns))) as ex:
                futs = {
                    ex.submit(query_remote_avail_and_existing_kb, c, dest_path): c
                    for c in target_conns
                }
                for f in concurrent.futures.as_completed(futs):
                    c = futs[f]
                    avail_kb, cur_kb = f.result()
                    effective = avail_kb + (cur_kb if engine == "rsync" else 0)
                    if avail_kb >= 0 and effective < need_kb:
                        space_errs.append(
                            f"{c.name}({dest_path}): 可用 {fmt_kb(avail_kb)}，需要 {fmt_kb(need_kb)}"
                        )
            if space_errs:
                log_err("目标节点磁盘空间不足，已中止同步：\n  - " + "\n  - ".join(space_errs))
                return 1
            log_info("空间预检通过 ✓")

        # 7. 阶段 1：从源主机拉取到控制机中转目录
        if src_kind != "local":
            assert src_conn is not None
            log_step(f"阶段 1/2：从源主机拉取 {src_conn.name}:{src_path} -> {stage_dir}")
            t1 = time.monotonic()

            def do_pull(_attempt: int) -> None:
                if engine == "rsync":
                    rsync_pull(src_conn, src_path, stage_dir, args, use_progress2)
                else:
                    tar_pull(src_conn, src_path, stage_dir, args)

            run_with_retries(f"拉取[{src_conn.name}]", args.retries, do_pull)
            src_conn.cleanup_sudo()
            log_info(f"阶段 1 完成 ✓（耗时 {fmt_duration(time.monotonic() - t1)}）")

        # 8. 阶段 2：并发分发到所有目标主机
        log_step(f"阶段 2/2：同步到 {len(target_conns)} 台目标主机（并发={args.forks}）")
        results: List[Tuple[str, bool, float, str]] = []

        def sync_one(c: HostConn) -> Tuple[str, bool, float, str]:
            t0 = time.monotonic()
            log_info(f"[{c.name}] 开始同步 -> {c.host}:{dest_path}")
            try:
                def do_push(_attempt: int) -> None:
                    if engine == "rsync":
                        rsync_push(c, stage_dir, dest_path, args, use_progress2)
                    else:
                        tar_push(c, stage_dir, dest_path, args)

                run_with_retries(f"推送[{c.name}]", args.retries, do_push)
                apply_post_attrs(c, dest_path, args)
                dt = time.monotonic() - t0
                log_info(f"[{c.name}] 同步完成 ✓（耗时 {fmt_duration(dt)}）")
                return (c.name, True, dt, "OK")
            except Exception as exc:
                dt = time.monotonic() - t0
                log_err(f"[{c.name}] 同步失败（耗时 {fmt_duration(dt)}）：{exc}")
                return (c.name, False, dt, str(exc))
            finally:
                c.cleanup_sudo()

        with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, args.forks)) as ex:
            futs = [ex.submit(sync_one, c) for c in target_conns]
            for f in concurrent.futures.as_completed(futs):
                results.append(f.result())

        # 按原始目标顺序汇总输出
        order = {name: i for i, name in enumerate(target_names)}
        results.sort(key=lambda x: order.get(x[0], 9999))
        ok_cnt = sum(1 for _, ok, _, _ in results if ok)
        fail_cnt = len(results) - ok_cnt

        log_step(f"同步汇总（总耗时 {fmt_duration(time.monotonic() - t_total)}）")
        for name, ok, dt, msg in results:
            tag = f"{C_GRN}OK  {C_OFF}" if ok else f"{C_RED}FAIL{C_OFF}"
            extra = "" if ok else f"  ({msg})"
            print(f"  [{tag}] {name:<24s} {fmt_duration(dt):>8s}{extra}", flush=True)

        if fail_cnt > 0:
            log_err(f"完成：{ok_cnt} 成功，{fail_cnt} 失败。重跑相同命令可从断点继续（--keep-temp 可复用缓存）。")
            return 1
        log_info(f"全部 {ok_cnt} 台目标主机同步完成 ✓")
        return 0
    finally:
        cleanup_all()
        if should_cleanup_stage and os.path.isdir(stage_dir):
            log_dim(f"清理控制机中转目录：{stage_dir}")
            shutil.rmtree(stage_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
