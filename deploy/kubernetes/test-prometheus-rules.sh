#!/usr/bin/env bash
# Render a chart's PrometheusRule and run its promtool unit tests.
#   ./test-prometheus-rules.sh relay-server [k8s-collector ...]
# Each chart keeps its tests in <chart>/tests/rules/*.test.yaml, which load
# the rendered groups from rules.yaml next to them.
set -euo pipefail

cd "$(dirname "$0")"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for chart in "$@"; do
  chart_work="$work/$chart"
  mkdir -p "$chart_work"
  helm template t "./$chart" --namespace nudgebee --set prometheusRule.enabled=true --api-versions monitoring.coreos.com/v1/PrometheusRule \
    --show-only templates/prometheusrule.yaml |
    awk '/^spec:/{f=1;next} f{sub(/^  /,"");print}' >"$chart_work/rules.yaml"
  cp "$chart"/tests/rules/*.test.yaml "$chart_work/"
  promtool check rules "$chart_work/rules.yaml"
  promtool test rules "$chart_work"/*.test.yaml
done
