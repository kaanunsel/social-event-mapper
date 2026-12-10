#!/usr/bin/env bash
set -euo pipefail

if ! kubectl -n sem --request-timeout=30s get gateway/sem-gateway \
  deployment/sem-api deployment/sem-web deployment/sem-test-controller >/dev/null ||
  ! kubectl -n sem --request-timeout=30s get \
    -f deploy/kubernetes/grafana-dashboards.yaml \
    -f deploy/kubernetes/grafana.yaml \
    -f deploy/kubernetes/portal-routes.yaml >/dev/null; then
  echo '::error::The Kubernetes resources required for deployment are missing or unavailable.'
  exit 1
fi
