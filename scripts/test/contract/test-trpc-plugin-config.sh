#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)
cd "${ROOT}"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

assert_loopback_server_services() {
	local config="$1"
	awk '
	function check_service() {
		if (name != "" && protocol != "timer" && ip != "127.0.0.1") {
			printf "%s：%s 监听 %s\n", FILENAME, name, (ip == "" ? "<默认地址>" : ip)
			failed = 1
		}
	}
	/^server:$/ { in_server = 1; next }
	in_server && /^(client|plugins):$/ { check_service(); in_server = 0; in_services = 0; next }
	in_server && /^  service:$/ { in_services = 1; next }
	in_server && in_services && /^    - name: / { check_service(); name = $3; ip = ""; protocol = ""; next }
	in_server && in_services && /^      ip: / { ip = $2; next }
	in_server && in_services && /^      protocol: / { protocol = $2; next }
	END { if (in_server) check_service(); exit failed }
	' "${config}" || fail "非 timer 的服务端没有只监听回环：${config}"
}

# 用 tRPC 自己的配置加载遍历全部配置（含子目录与 trpc_go.*.yaml），按框架默认值和 server 级继承判断最终生效的值：
# 1. Linux 下 tRPC 对 tcp+trpc 服务默认启用 tnet，其空闲定时器会把每 30～60 秒才复用一次的连接提前关掉，
#    调用方随后读到 ReadFrame EOF（171）。所有 tcp+trpc 服务端必须显式声明 transport: go-net。
# 2. server.filter 非空的配置都必须列上追踪号过滤器 tracectx（日志中心设计 5.7）。
(cd packages/healthz && go run ./cmd/trpcconfigcheck ../../modules) || fail "tcp+trpc 服务端必须声明 transport: go-net，server.filter 非空时必须列上 tracectx"

# tRPC 框架配置里的服务端只监听回环；对外的端口（11003、外部入口 11004）由主机网关自己的 app.yaml 配置。
for config in modules/*/config/trpc_go*.yaml modules/*/config/*/trpc_go*.yaml; do
	assert_loopback_server_services "${config}"
done

# 配置、环境文件与脚本里不提交明文凭据。
if rg -n -g '*.yaml' -g '*.yml' -g '*.env' '^\s*(secret_id|secret_key|authorization|admin_jwt_secret):\s*[A-Za-z0-9][^[:space:]]*' modules deploy scripts; then
	fail '配置里提交了明文凭据'
fi

printf 'PASS: tRPC 配置检查\n'
