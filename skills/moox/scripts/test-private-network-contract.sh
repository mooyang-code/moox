#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SKILL="${ROOT}/skills/moox/SKILL.md"
REFERENCE="${ROOT}/skills/moox/references/private-network.md"
INSTALL="${ROOT}/skills/moox/references/install.md"
TEMPLATE="${ROOT}/moox.toml.example"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[[ -f "${REFERENCE}" ]] || fail "private network reference is missing"
grep -Fq 'references/private-network.md' "${SKILL}" || fail "SKILL.md does not route private-network to the reference"
grep -Fq '### 腾讯云私有网络' "${SKILL}" || fail "SKILL.md is missing the private network section"
grep -Fq 'references/private-network.md' "${INSTALL}" || fail "install.md does not point agents at private-network.md"

description="$(sed -n 's/^description: //p' "${SKILL}" | head -1)"
for trigger in 'CCN' '云联网' 'SCF 公网' 'SCF VPC' '内网组网' 'private-network' 'MOOX_ENTRY_ADDRESS'; do
  grep -Fq "${trigger}" <<<"${description}" || fail "skill description is missing the ${trigger} trigger"
done

# 示例配置必须说明 SCF 经同地域入口主机的私网地址接入。
for required in 'scf_plan.regions' 'entry_host' 'private_address'; do
  grep -Fq "${required}" "${TEMPLATE}" || fail "example is missing ${required} guidance"
done

for required in \
  'private_address' \
  'entry_host' \
  'scf_plan.regions' \
  'MOOX_ENTRY_ADDRESS' \
  'public_net_status' \
  'ModifyInstancesVpcAttribute' \
  'EventBus' \
  'collector function inspect'
do
  grep -Fq -- "${required}" "${REFERENCE}" || fail "reference is missing ${required}"
done

if ! grep -Eq '(\./bin/moox-cli|"\$MOOX_CLI") setup validate --file \./moox\.toml' "${REFERENCE}"; then
  fail "reference is missing setup validate --file ./moox.toml example"
fi

if grep -Eq '(cat|source)[[:space:]]+(\./)?moox\.secrets\.toml' "${REFERENCE}" "${SKILL}" "${INSTALL}"; then
  fail "docs must never instruct agents to cat or source moox.secrets.toml"
fi

echo 'PASS: skill private-network contract'
