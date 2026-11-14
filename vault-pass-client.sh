#!/usr/bin/env bash
# ============================================================================
# 供 Ansible 调用的 vault 口令 client：ansible 执行本脚本，把 stdout 当口令。
# 口令只从环境变量读取，不落盘、不出现在任何配置文件里。
# 不要手工执行本脚本，也不要把口令写进本文件。
# ============================================================================
set -euo pipefail

if [[ -z "${K8SPREP_VAULT_PASSWORD:-}" ]]; then
  echo "K8SPREP_VAULT_PASSWORD 未设置：请通过 ./k8s-prep 交互输入，或预先 export" >&2
  exit 1
fi
printf '%s\n' "${K8SPREP_VAULT_PASSWORD}"
