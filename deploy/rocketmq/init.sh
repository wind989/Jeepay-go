#!/bin/sh
set -eu

for attempt in $(seq 1 16); do
  topic_result=$(sh mqadmin updatetopic -n "$NAMESRV_ADDR" -c DefaultCluster -t ipay_notifications 2>&1) || true
  if printf '%s\n' "$topic_result" | grep -q 'create topic to .* success'; then
    group_result=$(sh mqadmin updateSubGroup -n "$NAMESRV_ADDR" -c DefaultCluster -g ipay_webhooks -m true 2>&1) || true
    if printf '%s\n' "$group_result" | grep -q 'create subscription group to .* success'; then
      exit 0
    fi
  fi
  echo "Waiting for RocketMQ provisioning (attempt $attempt)" >&2
  sleep 2
done
printf '%s\n%s\n' "$topic_result" "${group_result:-}" >&2
echo 'Could not provision ipay_notifications and ipay_webhooks' >&2
exit 1
