#!/usr/bin/env bash
set -euo pipefail

if ! kubectl -n sem --request-timeout=30s get configmap/sem-release-ready gateway/sem-gateway \
  deployment/sem-api deployment/sem-web deployment/sem-test-controller deployment/sem-grafana >/dev/null; then
  echo '::error::SEM infrastructure is not ready for releases. Run scripts/resume-gcp.sh and wait for it to finish.'
  exit 1
fi

if ! gcloud run services describe sem-worker --project=project-72f15835-9e20-4691-877 --region=europe-north2 >/dev/null; then
  echo '::error::The existing sem-worker Cloud Run service is unavailable.'
  exit 1
fi
