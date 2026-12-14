#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SKILL="${ROOT}/skills/moox/SKILL.md"
REFERENCE="${ROOT}/skills/moox/references/eventbus-credentials.md"
HOST_AGENT="${ROOT}/skills/moox/references/host-agent.md"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[[ -f "${REFERENCE}" ]] || fail "eventbus credentials reference is missing"
grep -Fq 'references/eventbus-credentials.md' "${SKILL}" || fail "SKILL.md does not route EventBus rotation to the reference"
grep -Fq '控制机上的 `export` 不会更新其他主机上的组件' "${SKILL}" || fail "SKILL.md does not say control export skips remote hosts"

description="$(sed -n 's/^description: //p' "${SKILL}" | head -1)"
for trigger in 'EventBus rotate' 'Authorization Violation' 'FIN-WAIT-2' 'certificate signature failure'; do
  grep -Fq "${trigger}" <<<"${description}" || fail "skill description is missing the ${trigger} trigger"
done

for required in \
  'fan-out' \
  'setup deploy --host' \
  'Authorization Violation' \
  'certificate signature failure' \
  'FIN-WAIT-2' \
  '只换了二进制' \
  'control 已经 export'
do
  grep -Fq -- "${required}" "${REFERENCE}" || fail "reference is missing ${required}"
done

if grep -Eq '(cat|source)[[:space:]]+(\./)?moox\.secrets\.toml' "${REFERENCE}"; then
  fail "reference must not instruct agents to dump moox.secrets.toml"
fi
if grep -Eq 'BEGIN CERTIFICATE|NATS_PASSWORD|password:' "${REFERENCE}"; then
  fail "reference must not embed certificates or passwords"
fi

grep -Fq 'setup deploy --host' "${HOST_AGENT}" || fail "host-agent.md does not document redeploying every host"
grep -Fq "没有 EventBus 令牌" "${HOST_AGENT}" || fail "host-agent.md does not say Host Agent has no EventBus token"

# 验证独立解压到 ~/.claude/skills/moox 后，eventbus-credentials.sh 不会越界调用上层 ../../../bin/moox-admin-cli
TMP_EB="$(mktemp -d "${TMPDIR:-/tmp}/moox-eb-script.XXXXXX")"
trap 'rm -rf "${TMP_EB}"' EXIT
mkdir -p "${TMP_EB}/bin" "${TMP_EB}/home/.claude/skills/moox/scripts"
cat > "${TMP_EB}/home/bin-trap" <<'EOF'
#!/usr/bin/env bash
exit 99
EOF
mkdir -p "${TMP_EB}/home/bin"
cp "${TMP_EB}/home/bin-trap" "${TMP_EB}/home/bin/moox-admin-cli"
chmod +x "${TMP_EB}/home/bin/moox-admin-cli"
cp "${ROOT}/skills/moox/scripts/eventbus-credentials.sh" "${TMP_EB}/home/.claude/skills/moox/scripts/eventbus-credentials.sh"
if bash "${TMP_EB}/home/.claude/skills/moox/scripts/eventbus-credentials.sh" ensure >/dev/null 2>&1; then
  fail "脱离源码仓独立解压的 eventbus-credentials.sh 不应越出 Skill 目录执行上层 bin/moox-admin-cli"
fi

echo 'PASS: skill eventbus credentials contract'
