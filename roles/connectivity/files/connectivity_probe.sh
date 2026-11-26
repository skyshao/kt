#!/bin/bash
# ============================================================================
# connectivity 只读采集：节点基础事实 + SSH 登录策略 + 权限模型。
# 输出严格为 key=value 单行（供 Ansible 解析），不修改任何系统状态。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

# ---- 基础信息 ----
kv hostname "$(hostname -s 2>/dev/null)"
kv fqdn "$(hostname -f 2>/dev/null || hostname)"
kv os "$(. /etc/os-release 2>/dev/null && echo "${PRETTY_NAME:-unknown}")"
kv os_id "$(. /etc/os-release 2>/dev/null && echo "${ID:-unknown}")"
kv os_version "$(. /etc/os-release 2>/dev/null && echo "${VERSION_ID:-unknown}")"
if command -v rpm >/dev/null 2>&1; then
  kv os_family rpm
elif command -v dpkg >/dev/null 2>&1; then
  kv os_family deb
else
  kv os_family unknown
fi
kv kernel "$(uname -r)"
kv arch "$(uname -m)"
kv cpu_cores "$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 0)"
kv mem_mb "$(awk '/^MemTotal:/{printf "%d", $2/1024}' /proc/meminfo 2>/dev/null)"
kv virt "$(systemd-detect-virt 2>/dev/null || echo unknown)"

# ---- 网络 ----
kv ip_list "$(hostname -I 2>/dev/null)"
kv default_iface "$(ip -4 route show default 2>/dev/null | awk '/^default/{print $5; exit}')"
kv default_gw "$(ip -4 route show default 2>/dev/null | awk '/^default/{print $3; exit}')"
kv nic_count "$(ls /sys/class/net 2>/dev/null | grep -vc '^lo$')"

# ---- 运行时长 / 是否刚重装 ----
kv uptime_days "$(awk '{printf "%d", $1/86400}' /proc/uptime 2>/dev/null)"

# ---- 执行身份与提权模型 ----
kv is_root "$([ "$(id -u)" = 0 ] && echo yes || echo no)"
kv exec_user "$(id -un 2>/dev/null)"
if [ "$(id -u)" = 0 ]; then
  kv sudo_nopass yes
else
  sudo -n true >/dev/null 2>&1 && kv sudo_nopass yes || kv sudo_nopass no
fi

# ---- Python（Ansible 与 KubeKey 都依赖） ----
kv python3 "$(command -v python3 2>/dev/null || echo none)"
kv python3_ver "$(python3 -V 2>&1 | awk '{print $2}')"
if [ -x /usr/libexec/platform-python ]; then kv platform_python yes; else kv platform_python no; fi

# ---- SSH 登录策略（决定台账里的认证方式能不能用）----
eff=""
if command -v sshd >/dev/null 2>&1; then
  eff="$(sshd -T 2>/dev/null)"
fi
get_eff() { printf '%s\n' "$eff" | awk -v k="$1" 'tolower($1)==tolower(k){print $2; exit}'; }
get_cfg() { awk -v k="$1" 'tolower($1)==tolower(k){v=$2} END{print v}' /etc/ssh/sshd_config 2>/dev/null; }

p=$(get_eff port);           [ -n "${p:-}" ] || p=$(get_cfg Port);            kv ssh_port "${p:-22}"
p=$(get_eff permitrootlogin);[ -n "${p:-}" ] || p=$(get_cfg PermitRootLogin); kv ssh_permit_root "${p:-default}"
p=$(get_eff passwordauthentication); [ -n "${p:-}" ] || p=$(get_cfg PasswordAuthentication); kv ssh_password_auth "${p:-default}"
p=$(get_eff pubkeyauthentication);   [ -n "${p:-}" ] || p=$(get_cfg PubkeyAuthentication);   kv ssh_pubkey_auth "${p:-default}"
p=$(get_eff maxauthtries);   kv ssh_max_auth_tries "${p:-6}"

# 已下发的公钥数量（只统计，不改动；是否配互信由客户决定）
ak=0
for f in /root/.ssh/authorized_keys "$HOME/.ssh/authorized_keys"; do
  [ -r "$f" ] && ak=$(( ak + $(grep -cE '^(ssh-|ecdsa-|sk-)' "$f" 2>/dev/null || echo 0) ))
done
kv ssh_authorized_keys "$ak"

# ---- 安全项（只报告，不修改：这些不是本工具的职责）----
kv selinux "$(getenforce 2>/dev/null || echo absent)"
fw=$(systemctl is-active firewalld 2>/dev/null)
case "${fw:-}" in
  active) ;;
  *)
    u=$(systemctl is-active ufw 2>/dev/null)
    if [ "${u:-}" = active ]; then fw=ufw; else fw=inactive; fi
    ;;
esac
kv firewall "$fw"

# ---- 容量基线（/var 是容器镜像与 kubelet 数据的落点）----
kv root_fs "$(df -PT / 2>/dev/null | awk 'NR==2{print $2}')"
kv root_total_gb "$(df -Pk / 2>/dev/null | awk 'NR==2{printf "%d", $2/1024/1024}')"
kv root_free_gb "$(df -Pk / 2>/dev/null | awk 'NR==2{printf "%d", $4/1024/1024}')"
kv var_free_gb "$(df -Pk /var 2>/dev/null | awk 'NR==2{printf "%d", $4/1024/1024}')"

# ---- 时区（详细校时在 time 模块）----
kv timezone "$(timedatectl show -p Timezone --value 2>/dev/null || readlink -f /etc/localtime 2>/dev/null | sed 's#.*/zoneinfo/##')"
