#!/usr/bin/env bash
# ============================================================================
# kt —— K8s 安装前置检查与批量运维工具（原生单二进制启动器）
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

_os="$(uname -s 2>/dev/null | tr '[:upper:]' '[:lower:]')"
_arch="$(uname -m 2>/dev/null)"
case "${_arch}" in
  x86_64|amd64)   _arch="amd64" ;;
  aarch64|arm64)  _arch="arm64" ;;
esac

_kt_go=""
if [[ -n "${KT_GO_BIN:-}" && -x "${KT_GO_BIN}" ]]; then
  _kt_go="${KT_GO_BIN}"
elif [[ -f "./bin/kt" ]]; then
  [[ -x "./bin/kt" ]] || chmod +x "./bin/kt" 2>/dev/null || true
  [[ -x "./bin/kt" ]] && _kt_go="./bin/kt"
elif [[ -n "${_os}" && -n "${_arch}" && -f "./dist/kt-${_os}-${_arch}" ]]; then
  [[ -x "./dist/kt-${_os}-${_arch}" ]] || chmod +x "./dist/kt-${_os}-${_arch}" 2>/dev/null || true
  [[ -x "./dist/kt-${_os}-${_arch}" ]] && _kt_go="./dist/kt-${_os}-${_arch}"
fi

if [[ -n "${_kt_go}" ]]; then
  export KT_ROOT="$PWD"
  exec "${_kt_go}" "$@"
fi

cat >&2 <<EOF
[ERROR] 未找到可用的 kt 原生二进制（期望位于 ./bin/kt 或 ./dist/kt-${_os:-linux}-${_arch:-amd64}）。

请任选一种方式初始化可执行文件：
  1. 若本机已安装 Go，运行：
     ./scripts/build.sh --install-bin
  2. 若本机无 Go，将预编译的 dist/kt-${_os:-linux}-${_arch:-amd64} 复制到 ./bin/kt 并赋权：
     mkdir -p ./bin && cp <路径>/kt-${_os:-linux}-${_arch:-amd64} ./bin/kt && chmod +x ./bin/kt
EOF
exit 1
