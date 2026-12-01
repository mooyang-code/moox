#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$ROOT"

reject() {
  local pattern=$1
  local message=$2
  shift 2
  if rg -n "$pattern" "$@"; then
    echo "$message" >&2
    exit 1
  fi
}

# Consumer declarations and durable names belong to packages/events and business code, not EventBus or business YAML.
reject '^consumers:|^consumer_templates:' \
  "EventBus must not own Consumer declarations" --glob '*.go' --glob '*.yaml' modules/eventbus
reject '(^|[[:space:]])([A-Za-z0-9_]*_durable|durable):' \
  "business YAML must not declare JetStream durable names" \
  --glob '*.yaml' modules

# Business modules must publish typed protobuf events through packages/events, never raw JetStream publish or BytesValue wrappers.
reject 'PublishRaw\(|Client\.Publish\(' \
  "business modules bypass the typed Event API" --glob '*.go' --glob '!**/*_test.go' modules
reject 'wrapperspb\.BytesValue|google\.protobuf\.BytesValue' \
  "events must use typed protobuf messages instead of BytesValue wrappers" \
  --glob '*.go' --glob '*.proto' --glob '!**/*_test.go' modules packages

# EventBus stream/subject/consumer/ACK settings are owned by packages/events Registry and code, not business module configs.
reject 'NATSURL|StreamName|SubjectPrefix|MaxMsgs|MaxInFlight|MaxDeliver' \
  "Storage must not expose EventBus topology settings" \
  --glob '*.go' modules/storage/internal/config modules/storage/cmd/server/main.go
reject '^[[:space:]]+(type|urls|nats_url|stream_name|subject_prefix|max_msgs|max_in_flight|max_deliver|embedded):' \
  "Storage YAML must not expose EventBus topology settings" \
  --glob '*.yaml' modules/storage/config
reject '^[[:space:]]+(stream|topic):' \
  "Monitor YAML must not expose Registry-owned stream/topic settings" \
  --glob '*.yaml' modules/monitor/config
# moox-factor-engine reaches the manager through the service gateway's HTTPS
# entry; its manager.url is a gateway address, not an EventBus setting.
reject 'NATS\.Stream|NATS\.Consumer|NATS\.URL\b|yaml:"stream"|yaml:"consumer"|yaml:"url"' \
  "Factor must not expose duplicate or fixed live EventBus settings" \
  --glob '*.go' --glob '!modules/factor/internal/engine/config.go' modules/factor/internal
reject '^[[:space:]]+(stream|consumer|url):' \
  "Factor YAML must not expose duplicate or fixed live EventBus settings" \
  --glob '*.yaml' --glob '!modules/factor/config/engine.yaml' modules/factor/config
reject '^[[:space:]]+(consumer|max_ack_pending|ack_wait|ack_wait_ms):' \
  "code-owned Consumer identity or ack settings must not appear in business YAML" \
  --glob '*.yaml' \
  modules/monitor/config modules/trade/config modules/storage/config

echo "event contract verification passed"
