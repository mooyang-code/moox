#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"

violations=()

# Trade 协议字段统一使用 exchange，不再使用 provider / broker / venue / platform。
while IFS= read -r match; do
	violations+=("${match}: Trade proto 字段名应使用 exchange，禁止使用 provider/broker/venue/platform")
done < <(rg -n '^[[:space:]]*(optional[[:space:]]+|repeated[[:space:]]+)?[A-Za-z0-9_.]+[[:space:]]+(provider|broker|venue|platform)[[:space:]]*=' \
	modules/trade/proto packages/events/proto/eventpb/trade_events.proto --glob '*.proto' || true)

# Domain and core packages contain business rules and must not depend on delivery
# or persistence details. Infrastructure is the opposite direction of the edge.
for root in modules/*/internal/domain modules/*/internal/core; do
	[[ -d "${root}" ]] || continue
	while IFS= read -r match; do
		file="${match%%:*}"
		rest="${match#*:}"
		line="${rest%%:*}"
		violations+=("${file}:${line}: domain/core packages must not import internal application, service, infra, or rpc packages")
	done < <(rg -n '"github.com/mooyang-code/moox/modules/[^/]+/internal/(infra|service|services|application|rpc)/' "${root}" --glob '*.go' || true)
done

for root in modules/*/internal/infra; do
	[[ -d "${root}" ]] || continue
	while IFS= read -r match; do
		file="${match%%:*}"
		rest="${match#*:}"
		line="${rest%%:*}"
		violations+=("${file}:${line}: infrastructure packages must not import internal application, service, or rpc packages")
	done < <(rg -n '"github.com/mooyang-code/moox/modules/[^/]+/internal/(service|services|application|rpc)/' "${root}" --glob '*.go' || true)
done

while IFS= read -r directory; do
	violations+=("${directory}: generic internal/bus hides the event interaction role")
done < <(find modules -type d -path '*/internal/bus' -print 2>/dev/null || true)

while IFS= read -r match; do
	violations+=("${match}: transport-named business Consumer API is not allowed")
done < <(rg -n '\b(type|func New)NATSConsumer\b|\btype NATSConfig\b' \
	modules --glob '*.go' --glob '!**/*_test.go' || true)

while IFS= read -r match; do
	violations+=("${match}: eventconsumer packages must not declare Publisher implementations")
done < <(rg -n '^type [A-Za-z0-9_]*Publisher struct' \
	modules --glob '**/eventconsumer/*.go' --glob '!**/*_test.go' || true)

# Delivery and ACK policy belong to an eventconsumer transport adapter, not to
# the owner-domain handler. Collector taskrunner and Storage
# observability are explicit transport/telemetry exceptions rather than domain handlers.
while IFS= read -r match; do
	violations+=("${match}: JetStream delivery policy must stay inside an eventconsumer transport package")
done < <(rg -n 'jetstream\.(Delivery|HandlerResult)' modules \
	--glob '*.go' --glob '!**/*_test.go' --glob '!**/eventconsumer/**' \
	--glob '!modules/collector/internal/taskrunner/**' \
	--glob '!modules/storage/internal/observability/**' || true)

# packages/events is the sole owner of event names, streams, and subject
# patterns. Business modules consume Registry metadata instead of redeclaring it.
go test scripts/check/check-event-topology-declarations.go scripts/check/check-event-topology-declarations_test.go >/dev/null
while IFS= read -r match; do
	violations+=("${match}: Registry-owned event topology must not be redeclared in a business module")
done < <(go run scripts/check/check-event-topology-declarations.go modules)

while IFS= read -r directory; do
	violations+=("${directory}: module-level tests must live under test/, not tests/")
done < <(find modules -mindepth 2 -maxdepth 2 -type d -name tests -print 2>/dev/null || true)

while IFS= read -r match; do
	file="${match%%:*}"
	rest="${match#*:}"
	line="${rest%%:*}"
	violations+=("${file}:${line}: official tRPC timer network does not support params, disable, or location options")
done < <(rg -n 'network:.*[?&](params|disable|location)=' modules --glob '*.yaml' || true)

if [[ -d packages/doctor ]]; then
	while IFS= read -r match; do
		file="${match%%:*}"
		rest="${match#*:}"
		line="${rest%%:*}"
		violations+=("${file}:${line}: packages/doctor must remain a pure check and report package")
	done < <(rg -n '"(github.com/mooyang-code/moox/modules/|trpc.group/|gorm.io/|github.com/prometheus/)' packages/doctor --glob '*.go' || true)
fi

required_timer_services=(
	"modules/collector/config/trpc_go.yaml:trpc.moox.collector.kline_resample.timer"
)
for required in "${required_timer_services[@]}"; do
	file="${required%%:*}"
	service="${required#*:}"
	if ! rg -q --fixed-strings "name: ${service}" "${file}"; then
		violations+=("${file}: required timer service ${service} is not configured")
	fi
done

if (( ${#violations[@]} > 0 )); then
	{
		echo "package boundary violations:"
		printf '  %s\n' "${violations[@]}"
	} >&2
	exit 1
fi

echo "==> package boundaries passed"
