#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)
cd "${ROOT}"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

require_text() {
  local file="$1" text="$2" description="$3"
  grep -Fq -- "${text}" "${file}" || fail "${description}: ${file}"
}

assert_loopback_server_services() {
	local config="$1"
	awk '
	function check_service() {
		if (name != "" && protocol != "timer" && ip != "127.0.0.1") {
			printf "%s: %s uses ip %s\n", FILENAME, name, (ip == "" ? "<default>" : ip)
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
	' "${config}" || fail "non-timer server listener is not loopback-only: ${config}"
}

# 用 tRPC 自己的配置加载遍历全部配置（含子目录与 trpc_go.*.yaml），按框架默认值和 server 级继承判断最终生效的值：
# 1. Linux 下 tRPC 对 tcp+trpc 服务默认启用 tnet，其空闲定时器会把每 30～60 秒才复用一次的连接提前关掉，
#    调用方随后读到 ReadFrame EOF（171）。所有 tcp+trpc 服务端必须显式声明 transport: go-net。
# 2. server.filter 非空的配置都必须列上追踪号过滤器 tracectx（日志中心设计 5.7）。
(cd packages/healthz && go run ./cmd/trpcconfigcheck ../../modules) || fail "tcp+trpc server must declare transport: go-net, and server.filter must list tracectx"

# tracectx 由 packages/tracecontext 在 init 里注册：配置里写了、进程没注册会在启动时 panic。
# 常驻组件经 logship 引入它（check-logship.sh 检查每个 main 都引入 logship）；logcenter 不引入 logship，自己引入。
require_text packages/logship/logship.go '_ "github.com/mooyang-code/moox/packages/tracecontext"' "logship must register the tracectx filter"
require_text modules/logcenter/cmd/logcenter/main.go '_ "github.com/mooyang-code/moox/packages/tracecontext"' "logcenter must register the tracectx filter"

modules=(admin collector eventbus factor hostagent monitor storage strategy trade)
validation_modules=(admin collector eventbus factor hostagent monitor storage strategy trade)

contains() {
  local needle="$1"
  shift
  local item
  for item in "$@"; do
    [[ "${item}" == "${needle}" ]] && return 0
  done
  return 1
}

[[ -f go.mod ]] || fail "missing root go.mod"
require_text go.mod 'trpc.group/trpc-go/trpc-filter/recovery v1.0.0' "missing recovery dependency in root go.mod"
require_text go.mod 'trpc.group/trpc-go/trpc-metrics-prometheus v1.0.0' "missing prometheus dependency in root go.mod"
require_text go.mod 'trpc.group/trpc-go/trpc-filter/validation v1.0.1' "missing validation dependency in root go.mod"

for module in "${modules[@]}"; do
	main="modules/${module}/cmd/server/main.go"
	if [[ "${module}" == factor ]]; then
		main="modules/factor/cmd/mgr/main.go"
	fi
	configs=("modules/${module}/config/trpc_go.yaml")
	if [[ "${module}" == storage ]]; then
		configs=(modules/storage/config/trpc_go*.yaml modules/storage/config/storage_view/trpc_go*.yaml)
	fi

	[[ -f "${main}" ]] || fail "missing server entrypoint for ${module}"

	require_text "${main}" 'trpc.group/trpc-go/trpc-filter/recovery' "missing recovery registration for ${module}"
	require_text "${main}" 'packages/healthz/trpcrecovery' "missing sanitized recovery registration for ${module}"
	require_text "${main}" 'trpc.group/trpc-go/trpc-metrics-prometheus' "missing prometheus registration for ${module}"

	for config in "${configs[@]}"; do
		[[ -f "${config}" ]] || fail "missing tRPC config for ${module}"
		require_text "${config}" '    - recovery' "missing recovery filter for ${module}"
		require_text "${config}" '    - prometheus' "missing prometheus filter for ${module}"
		require_text "${config}" '  metrics:' "missing metrics plugin namespace for ${module}"
		require_text "${config}" '    prometheus:' "missing prometheus plugin config for ${module}"
		require_text "${config}" '      ip: 127.0.0.1' "prometheus listener must remain loopback-only for ${module}"
		require_text "${config}" '      enablepush: false' "prometheus push must stay disabled for ${module}"
		if contains "${module}" "${validation_modules[@]}"; then
			require_text "${config}" '    - validation' "missing validation filter for ${module}"
			require_text "${config}" '      enable_error_log: false' "validation request logging must be disabled for ${module}"
		fi
	done

	if contains "${module}" "${validation_modules[@]}"; then
		require_text "${main}" 'trpc.group/trpc-go/trpc-filter/validation' "missing validation registration for ${module}"
	fi
done

# 主机网关只转发一次：只读调用的重发由调用方 gatewayclient 负责，网关再重试会放大上游请求量。
if grep -Fq -- 'client.WithFilter(' modules/hostgateway/internal/router/upstream.go; then
	fail 'host gateway upstream must not install client retry filters'
fi
if grep -Fq -- '          - baggage' modules/factor/config/trpc_go.yaml; then
	fail 'arbitrary W3C baggage must not cross the Factor to Storage boundary'
fi

# 原来没有文件日志的四个组件（日志中心设计 3.3）：主机网关、主机采集器、因子引擎、归档 worker。
# 它们不在上面的矩阵里（入口路径不同，也不全有 recovery 等过滤器），这里只查文件日志的配置。
for config in modules/hostgateway/config/trpc_go.yaml modules/hostagent/config/trpc_go.yaml \
	modules/factor/config/trpc_go.engine.yaml modules/archive/config/worker/trpc_go.yaml; do
	[[ -f "${config}" ]] || fail "missing tRPC config ${config}"
	require_text "${config}" '      - writer: file' "missing file log writer"
	require_text "${config}" '          log_path: ./logs' "missing file log path"
	require_text "${config}" '          max_size: 50' "file log must roll at 50MB"
	require_text "${config}" '          max_age: 3' "file log must keep at most 3 days"
	require_text "${config}" '          max_backups: 10' "file log must keep 10 backups"
done

# 各服务已经不再引入 trpc-log-cls，配置里再出现 writer: cls 会让进程在装配日志时直接退出；
# moox 输出由 logship（logcenter 自己在 main 里）在代码里装配，配置里不写 writer: moox。
if rg -n 'writer: (cls|moox)\b' modules/*/config deploy 2>/dev/null; then
	fail 'tRPC configs must not list writer: cls (no longer registered) or writer: moox (installed in code)'
fi

if rg -n '^  telemetry:$' modules/*/config/trpc_go*.yaml modules/*/config/*/trpc_go*.yaml; then
	fail 'tRPC configs must not declare an unregistered telemetry plugin'
fi

if rg -n 'filterextensions' modules/*/config/trpc_go*.yaml modules/*/config/*/trpc_go*.yaml modules/*/cmd/server/main.go; then
	fail 'filterextensions must remain deferred until method policies diverge'
fi

# tRPC 框架配置里的服务端只监听回环；对外的端口（11003、外部入口 11004）由主机网关自己的 app.yaml 配置。
for config in modules/*/config/trpc_go*.yaml modules/*/config/*/trpc_go*.yaml; do
	assert_loopback_server_services "${config}"
done

if rg -n '^  prometheus:$' modules/*/config/trpc_go*.yaml modules/*/config/*/trpc_go*.yaml; then
  fail 'prometheus must be nested under plugins.metrics.prometheus'
fi

if rg -n -g '*.yaml' -g '*.yml' -g '*.env' '^\s*(secret_id|secret_key|authorization|admin_jwt_secret):\s*[A-Za-z0-9][^[:space:]]*' modules deploy scripts; then
  fail 'committed remote logging credential found'
fi

printf 'PASS: tRPC plugin configuration and registration matrix\n'
