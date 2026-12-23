#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "${SCRIPT_DIR}"

if docker compose version >/dev/null 2>&1; then
    COMPOSE_CMD=(docker compose)
elif command -v docker-compose >/dev/null 2>&1; then
    COMPOSE_CMD=(docker-compose)
else
    echo "[ERROR] 未检测到 docker compose 或 docker-compose，请先安装 Docker Compose。" >&2
    exit 1
fi

gen_hex() {
    local bytes="${1:-24}"
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -hex "${bytes}"
    else
        head -c "${bytes}" /dev/urandom | od -An -tx1 | tr -d ' \n'
    fi
}

ensure_env() {
    mkdir -p "${SCRIPT_DIR}/data"
    if [[ ! -f "${SCRIPT_DIR}/.env" ]]; then
        if [[ ! -f "${SCRIPT_DIR}/.env.example" ]]; then
            echo "[ERROR] 缺少 .env 和 .env.example 文件！" >&2
            exit 1
        fi
        cp "${SCRIPT_DIR}/.env.example" "${SCRIPT_DIR}/.env"
        chmod 600 "${SCRIPT_DIR}/.env" || true

        local admin_tok
        local secret_key
        admin_tok="$(gen_hex 24)"
        secret_key="$(gen_hex 24)"
        sed -i "s|^LITEPAY_ADMIN_TOKEN=CHANGE_ME.*|LITEPAY_ADMIN_TOKEN=${admin_tok}|" "${SCRIPT_DIR}/.env"
        sed -i "s|^LITEPAY_SECRET_KEY=CHANGE_ME.*|LITEPAY_SECRET_KEY=${secret_key}|" "${SCRIPT_DIR}/.env"

        echo "=================================================================="
        echo "[INIT] 已基于 .env.example 自动初始化 .env 并生成随机安全密钥："
        echo "  LITEPAY_ADMIN_TOKEN=${admin_tok}"
        echo "  (请妥善保存 .env，切勿随意丢失 LITEPAY_SECRET_KEY)"
        echo "=================================================================="
    fi

    if grep -qE '^LITEPAY_(ADMIN_TOKEN|SECRET_KEY)=CHANGE_ME' "${SCRIPT_DIR}/.env"; then
        echo "[WARN] 检测到 .env 中仍存在默认的 CHANGE_ME 占位符密钥，请修改后再投产！" >&2
    fi
}

wait_healthy() {
    local bind_addr
    bind_addr="$(grep -E '^LITEPAY_HOST_BIND=' "${SCRIPT_DIR}/.env" 2>/dev/null | tail -n1 | cut -d'=' -f2- | tr -d ' "\r' || true)"
    if [[ -z "${bind_addr}" ]]; then
        bind_addr="127.0.0.1:18080"
    fi
    local health_url="http://${bind_addr}/healthz"
    echo "[INFO] 正在等待 LitePay 健康检查通过 (${health_url}) ..."
    for _ in {1..20}; do
        if command -v curl >/dev/null 2>&1; then
            if curl -fsS "${health_url}" >/dev/null 2>&1; then
                echo "[OK] LitePay 已启动并通过健康检查！"
                "${COMPOSE_CMD[@]}" ps
                return 0
            fi
        elif command -v wget >/dev/null 2>&1; then
            if wget -qO- "${health_url}" >/dev/null 2>&1; then
                echo "[OK] LitePay 已启动并通过健康检查！"
                "${COMPOSE_CMD[@]}" ps
                return 0
            fi
        fi
        sleep 1
    done
    echo "[WARN] 健康检查等待超时，请执行 './deploy.sh logs' 查看容器输出。" >&2
    "${COMPOSE_CMD[@]}" ps
}

usage() {
    cat <<'EOF'
用法: ./deploy.sh <command> [options]

命令选项:
  build      构建 LitePay Docker 镜像 (支持附加 --no-cache)
  up         启动/更新 LitePay 容器 (支持附加 --build 一并构建并启动)
  deploy     一键构建并启动 (等同于依次执行 build + up)
  restart    重启 LitePay 容器
  down       停止并移除容器（保留 ./data 数据目录）
  status     查看容器运行状态
  logs       查看实时容器日志 (-f)

示例:
  ./deploy.sh build
  ./deploy.sh up
  ./deploy.sh up --build
  ./deploy.sh deploy
EOF
}

if [[ $# -eq 0 ]]; then
    usage
    exit 1
fi

ACTION="$1"
shift

case "${ACTION}" in
    build)
        ensure_env
        echo "[INFO] 开始构建 LitePay Docker 镜像..."
        "${COMPOSE_CMD[@]}" build "$@"
        echo "[OK] 镜像构建完成。可执行 './deploy.sh up' 启动服务。"
        ;;
    up)
        ensure_env
        echo "[INFO] 启动 LitePay 服务容器..."
        "${COMPOSE_CMD[@]}" up -d "$@"
        wait_healthy
        ;;
    deploy|build-up)
        ensure_env
        echo "[INFO] 一键构建并发布 LitePay..."
        "${COMPOSE_CMD[@]}" build "$@"
        "${COMPOSE_CMD[@]}" up -d
        wait_healthy
        ;;
    restart)
        "${COMPOSE_CMD[@]}" restart "$@"
        wait_healthy
        ;;
    down)
        "${COMPOSE_CMD[@]}" down "$@"
        ;;
    status|ps)
        "${COMPOSE_CMD[@]}" ps "$@"
        ;;
    logs)
        "${COMPOSE_CMD[@]}" logs -f --tail=100 "$@"
        ;;
    -h|--help|help)
        usage
        ;;
    *)
        echo "[ERROR] 未知选项: ${ACTION}" >&2
        usage
        exit 1
        ;;
esac
