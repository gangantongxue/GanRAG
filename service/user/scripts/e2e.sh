#!/usr/bin/env bash
# User 服务真实环境认证冒烟测试
#
# 走「真实 MySQL + 真实迁移 + 真实配置 + TCP」完整链路：
#   发送验证码 -> 注册两轮 -> 登录两轮 -> GetUser -> refresh 轮换 -> 改密三轮 -> 新密码登录
# OPAQUE 客户端协议由 cmd/e2e（Go）执行，grpcurl 只负责触发验证码。
#
# 用法：在 service/user 目录下执行 ./scripts/e2e.sh
#
# 前置条件：
#   - task infra 已启动 MySQL/Redis
#   - 仓库根 .env 已配置（GANRAG_DATABASE_PASSWORD、GANRAG_JWT_SECRET、GANRAG_OPAQUE_KEY_MATERIAL）
#   - 已安装 grpcurl
#   - 50051 端口空闲（脚本自行编译并启动服务，结束自动停止）
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SERVICE_DIR="$(dirname "${SCRIPT_DIR}")"
cd "${SERVICE_DIR}"

ADDR="127.0.0.1:50051"
EMAIL="e2e_$(date +%s)@example.com"
PASSWORD="password123"
NEW_PASSWORD="new-pass-456"

WORK_DIR="$(mktemp -d /tmp/opencode/user-e2e.XXXXXX 2>/dev/null || mktemp -d)"
SERVER_LOG="${WORK_DIR}/server.log"
SERVER_PID=""

cleanup() {
  if [ -n "${SERVER_PID}" ] && kill -0 "${SERVER_PID}" 2>/dev/null; then
    kill "${SERVER_PID}" 2>/dev/null || true
    wait "${SERVER_PID}" 2>/dev/null || true
  fi
}
trap cleanup EXIT

fatal() {
  echo "✘ 致命错误：$1" >&2
  [ -f "${SERVER_LOG}" ] && { echo "--- 服务日志尾部 ---" >&2; tail -40 "${SERVER_LOG}" >&2; }
  exit 1
}

# 前置检查
command -v grpcurl >/dev/null || fatal "未安装 grpcurl"
[ -f ../../.env ] || fatal "仓库根 .env 不存在"

# 编译并启动服务
go build -o "${WORK_DIR}/user-server" ./cmd/server || fatal "编译失败"
"${WORK_DIR}/user-server" -config configs/config.yaml >"${SERVER_LOG}" 2>&1 &
SERVER_PID=$!

# 等待端口就绪（最多 30s）
for _ in $(seq 1 60); do
  if grpcurl -plaintext -connect-timeout 1 "${ADDR}" list >/dev/null 2>&1; then
    break
  fi
  if ! kill -0 "${SERVER_PID}" 2>/dev/null; then
    fatal "服务启动失败（进程已退出）"
  fi
  sleep 0.5
done
grpcurl -plaintext -connect-timeout 1 "${ADDR}" list >/dev/null 2>&1 || fatal "服务 30s 内未就绪"

# 触发验证码（dev 邮件通道把明文码写入日志）
grpcurl -plaintext -d "{\"email\":\"${EMAIL}\",\"scene\":\"register\"}" \
  "${ADDR}" user.v1.UserService/SendEmailCode >/dev/null 2>&1 || fatal "发送验证码失败"

CODE=""
for _ in $(seq 1 20); do
  CODE="$(grep -o '验证码：[0-9]\{6\}' "${SERVER_LOG}" | tail -1 | grep -o '[0-9]\{6\}' || true)"
  [ -n "${CODE}" ] && break
  sleep 0.3
done
[ -n "${CODE}" ] || fatal "未能从服务日志提取验证码（mail.host 是否已配置为真实 SMTP？）"

# 执行 OPAQUE 全链路
go run ./cmd/e2e -addr "${ADDR}" -email "${EMAIL}" -code "${CODE}" \
  -password "${PASSWORD}" -new-password "${NEW_PASSWORD}" || fatal "认证链路断言失败"

echo "✔ e2e 通过：${EMAIL}（服务日志：${SERVER_LOG}）"
