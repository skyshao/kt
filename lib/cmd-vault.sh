#!/usr/bin/env bash
# ============================================================================
# 登录台账（ansible-vault）管理。
# 台账里存的是「控制机连节点」用的账号信息，不代表节点之间存在互信：
# 本工具不会修改任何节点的 sshd 配置，也不在节点之间分发密钥。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

VAULT_FILE="$K8SPREP_VAULT_FILE"
EXAMPLE="$K8SPREP_VAULT_EXAMPLE"

usage() {
  cat <<'EOF'
用法: ./k8s-prep vault <子命令>

  init       由模板生成 group_vars/all/vault.yml 并加密（首次执行）
  edit       编辑台账（填入/修改现场账号口令）
  view       查看明文（注意终端留痕，看完清屏）
  names      只列出变量名，不显示取值
  check      校验文件已加密且口令可用
  rekey      更换 Vault 口令
  encrypt    把明文文件重新加密（decrypt 之后必须执行）
  decrypt    临时解密为明文（改完立刻 encrypt）

口令来源：K8SPREP_VAULT_PASSWORD / K8SPREP_VAULT_PASS_FILE / ./.vault_pass，
都没有时由 ansible-vault 交互式询问。
EOF
}

SUB="${1:-help}"
shift || true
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
