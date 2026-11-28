#!/usr/bin/env bash
# ============================================================================
# 供 Ansible 调用的 vault 口令 client：ansible 执行本脚本，把 stdout 当口令。
# 口令只从环境变量读取，不落盘、不出现在任何配置文件里。
# 不要手工执行本脚本，也不要把口令写进本文件。
# ============================================================================
set -euo pipefail

if [[ -z "${KT_VAULT_PASSWORD:-}" ]]; then
  echo "KT_VAULT_PASSWORD 未设置：请通过 ./kt 交互输入，或预先 export" >&2
  exit 1
fi
printf '%s\n' "${KT_VAULT_PASSWORD}"
