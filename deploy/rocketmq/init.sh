#!/bin/sh
set -eu

for attempt in $(seq 1 30); do
  if sh mqadmin updatetopic -n "$NAMESRV_ADDR" -c DefaultCluster -t ipay_notifications 2>&1 | grep -q 'create topic to .* success'; then
    if sh mqadmin updateSubGroup -n "$NAMESRV_ADDR" -c DefaultCluster -g ipay_webhooks 2>&1 | grep -q 'create subscription group to .* success'; then
      exit 0
    fi
  fi
  echo "Waiting for RocketMQ provisioning (attempt $attempt)" >&2
  sleep 2
done
echo 'Could not provision ipay_notifications and ipay_webhooks' >&2
exit 1
