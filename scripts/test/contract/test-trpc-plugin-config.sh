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

# 用 tRPC 自己的配置加载遍历全部配置（含子目录与 trpc_go.*.yaml），按框架与插件默认值、server/client 级继承判断最终生效的值
# （逐条说明见 packages/healthz/cmd/trpcconfigcheck/main.go 开头）：
# 1. 所有 tcp+trpc 服务端显式声明 transport: go-net（Linux 下默认的 tnet 会提前关掉低频复用的连接，调用方读到 ReadFrame EOF）。
# 2. server.filter 非空的配置都列上追踪号过滤器 tracectx（日志中心设计 5.7）。
# 3. 管理端口与指标插件的端口只监听 127.0.0.1，指标不推送。
# 4. 校验插件不记校验失败日志（否则完整请求连同口令、密钥会打进日志）。
# 5. 配置里的过滤器、插件和日志输出，在加载它的组件入口的依赖闭包（go list）里都有注册它的包。
(cd packages/healthz && go run ./cmd/trpcconfigcheck ../../modules) || fail "tRPC 配置检查没有通过，见上面逐条输出"

# tRPC 框架配置里的服务端只监听回环；对外的端口（11003、外部入口 11004）由主机网关自己的 app.yaml 配置。
for config in modules/*/config/trpc_go*.yaml modules/*/config/*/trpc_go*.yaml; do
	assert_loopback_server_services "${config}"
done

# 配置、环境文件与脚本里不提交明文凭据。
if rg -n -g '*.yaml' -g '*.yml' -g '*.env' '^\s*(secret_id|secret_key|authorization|admin_jwt_secret):\s*[A-Za-z0-9][^[:space:]]*' modules deploy scripts; then
	fail '配置里提交了明文凭据'
fi

# CNB 密钥扫描按 .scanignore 排除文件：整行通配（**、/**、**/*）等于整库不扫，只允许写具体路径。
if grep -nxE '[[:space:]]*/?\*\*(/\*)?[[:space:]]*' .scanignore; then
	fail '.scanignore 不能整库排除密钥扫描'
fi

printf 'PASS: tRPC 配置检查\n'
