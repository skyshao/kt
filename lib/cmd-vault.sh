#!/usr/bin/env bash
# ============================================================================
# 登录台账（ansible-vault）管理。
# 台账里存的是「控制机连节点」用的账号信息，不代表节点之间存在互信：
# 本工具不会修改任何节点的 sshd 配置，也不在节点之间分发密钥。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

# 与 doctor 一致的标记符号，本文件单独用，不依赖 cmd-doctor.sh
ng() { printf '  %s✗%s %s\n' "$C_RED" "$C_OFF" "$*"; }

VAULT_FILE="$K8SPREP_VAULT_FILE"
EXAMPLE="$K8SPREP_VAULT_EXAMPLE"

usage() {
  cat <<'EOF'
用法: ./k8s-prep vault <子命令>

参数:
  init       由模板生成 group_vars/all/vault.yml 并加密
  edit       编辑台账（填现场凭据）
  view       查看明文
  status     打印实际生效的字段（口令只显示长度）
  names      只列变量名
  check      校验已加密且口令可用
  rekey      更换 Vault 口令
  encrypt    重新加密
  decrypt    临时解密（改完立刻 encrypt）

口令来源：K8SPREP_VAULT_PASSWORD / K8SPREP_VAULT_PASS_FILE / ./.vault_pass，
都没有时交互询问。

示例:
  ./k8s-prep vault edit
  ./k8s-prep vault status
EOF
}

SUB="${1:-help}"
shift || true

# 帮助先出去：`vault -h` 只是想看用法，这时候控制机还没装 ansible 也不该拦
case "$SUB" in
  -h|--help|help) usage; exit 0 ;;
esac

command -v ansible-vault >/dev/null 2>&1 || die "未找到 ansible-vault，请先安装 ansible-core"

mapfile -t VAULT_ARGS < <(vault_args)

case "$SUB" in
  init)
    [[ -f "$VAULT_FILE" ]] && die "$VAULT_FILE 已存在。修改用 vault edit，换口令用 vault rekey"
    [[ -f "$EXAMPLE" ]] || die "缺少模板 $EXAMPLE"
    mkdir -p "$(dirname "$VAULT_FILE")"
    cp "$EXAMPLE" "$VAULT_FILE"
    chmod 600 "$VAULT_FILE"
    info "已由模板生成 $VAULT_FILE"
    if ((${#VAULT_ARGS[@]} > 0)); then
      ansible-vault encrypt "${VAULT_ARGS[@]}" "$VAULT_FILE"
      info "已用提供的口令加密"
    else
      info "下面设置 Vault 口令（请使用与交付介质分开保管的强口令）"
      ansible-vault encrypt "$VAULT_FILE"
    fi
    chmod 600 "$VAULT_FILE"
    info "完成。下一步：./k8s-prep vault edit 填入现场真实凭据"
    ;;

  edit|view|rekey)
    [[ -f "$VAULT_FILE" ]] || die "缺少 $VAULT_FILE，请先执行 ./k8s-prep vault init"
    ansible-vault "$SUB" "${VAULT_ARGS[@]}" "$VAULT_FILE"
    ;;

  encrypt)
    [[ -f "$VAULT_FILE" ]] || die "缺少 $VAULT_FILE"
    if head -n 1 "$VAULT_FILE" | grep -q '^\$ANSIBLE_VAULT'; then
      info "已是密文，无需重复加密"
    else
      ansible-vault encrypt "${VAULT_ARGS[@]}" "$VAULT_FILE"
      chmod 600 "$VAULT_FILE"
      info "已加密 ✓"
    fi
    ;;

  decrypt)
    [[ -f "$VAULT_FILE" ]] || die "缺少 $VAULT_FILE"
    ansible-vault decrypt "${VAULT_ARGS[@]}" "$VAULT_FILE"
    chmod 600 "$VAULT_FILE"
    warn "当前是明文状态！改完必须执行：./k8s-prep vault encrypt"
    ;;

  names)
    [[ -f "$VAULT_FILE" ]] || die "缺少 $VAULT_FILE"
    ansible-vault view "${VAULT_ARGS[@]}" "$VAULT_FILE" \
      | grep -E '^[a-zA-Z_][a-zA-Z0-9_]*:' | cut -d: -f1
    ;;

  status)
    [[ -f "$VAULT_FILE" ]] || die "缺少 $VAULT_FILE，请先执行 ./k8s-prep vault init"
    step "台账状态"
    dim "  文件：$VAULT_FILE"
    if head -n 1 "$VAULT_FILE" | grep -q '^\$ANSIBLE_VAULT'; then
      dim "  加密：是（\$ANSIBLE_VAULT）"
    else
      warn "  加密：否 —— 这是明文文件，里面是真实口令，改完请执行 ./k8s-prep vault encrypt"
    fi
    dim "  最后修改：$(date -r "$VAULT_FILE" '+%Y-%m-%d %H:%M:%S' 2>/dev/null || echo 未知)"
    # 旧布局残留：Ansible 不会读它，但人会误以为改的是它
    if [[ -f "${K8SPREP_ROOT}/group_vars/all_vault.yml" ]]; then
      warn "  另有旧台账 group_vars/all_vault.yml（Ansible 不加载它，改了也不生效）"
    fi
    if [[ -f "${EXAMPLE}" ]] && [[ "${EXAMPLE}" -nt "$VAULT_FILE" ]]; then
      warn "  group_vars/all/vault.yml.example 比台账还新 —— 确认没有把口令填进模板文件"
    fi

    ensure_vault_password
    mapfile -t VAULT_ARGS < <(vault_args)
    if ! _content="$(ansible-vault view "${VAULT_ARGS[@]}" "$VAULT_FILE" 2>&1)"; then
      printf '\n'
      ng "解密失败：$(head -n 2 <<<"$_content" | tr '\n' ' ')"
      dim "  口令不对请看：./.vault_pass / K8SPREP_VAULT_PASSWORD / K8SPREP_VAULT_PASS_FILE"
      exit 3
    fi

    printf '\n  实际生效字段（口令只显示长度，注释不计）：\n'
    ledger_mask_dump "${_content}"

    printf '\n'
    _rc=0
    ledger_preflight || _rc=$?
    case "${_rc}" in
      0) info "判定：${K8SPREP_LEDGER_MSG} —— 可以直接 ./k8s-prep check" ;;
      3) warn "判定：${K8SPREP_LEDGER_MSG}"
         dim "  只跑 check 也能过（要 sudo 口令）；apply 前补上 vault_default_become_password" ;;
      1) warn "判定：${K8SPREP_LEDGER_MSG}"
         dim "  改完再执行 ./k8s-prep vault status 复查，仍不对就核对上面「实际生效字段」" ;;
      4) warn "判定：${K8SPREP_LEDGER_MSG}"
         dim "  能用（按主机/组覆盖的凭据生效），但清单里没覆盖到的主机会登录失败" ;;
      *) warn "判定：${K8SPREP_LEDGER_MSG}" ;;
    esac
    ;;

  check)
    [[ -f "$VAULT_FILE" ]] || die "缺少 $VAULT_FILE，请先执行 ./k8s-prep vault init"
    head -n 1 "$VAULT_FILE" | grep -q '^\$ANSIBLE_VAULT' \
      || die "$VAULT_FILE 是明文，请执行：./k8s-prep vault encrypt"
    ensure_vault_password
    ansible-vault view "${VAULT_ARGS[@]}" "$VAULT_FILE" >/dev/null \
      && info "✓ 台账已加密，口令可用"
    ;;

  -h|--help|help) usage ;;
  *) die "未知子命令：$SUB" ;;
esac
