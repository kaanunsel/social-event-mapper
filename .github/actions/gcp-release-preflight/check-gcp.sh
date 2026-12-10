#!/usr/bin/env bash
set -euo pipefail

project=project-72f15835-9e20-4691-877
region=europe-north2
zone=europe-north2-a

if ! status=$(gcloud container clusters describe sem-gke \
  --project="$project" --zone="$zone" --format='value(status)') || [[ "$status" != RUNNING ]]; then
  echo "::error::GKE cluster sem-gke must be RUNNING (status: ${status:-unavailable})."
  exit 1
fi

if ! gcloud compute routers get-status sem-router --project="$project" --region="$region" --format=json |
  jq -e 'any(.result.natStatus[]?; .name == "sem-nat")' >/dev/null; then
  echo '::error::Cloud NAT sem-nat is missing or unavailable on sem-router.'
  exit 1
fi

for vm in sem-db sem-db-replica-1 sem-db-replica-2; do
  if ! status=$(gcloud compute instances describe "$vm" \
    --project="$project" --zone="$zone" --format='value(status)') || [[ "$status" != RUNNING ]]; then
    echo "::error::Database VM $vm must be RUNNING (status: ${status:-unavailable})."
    exit 1
  fi
done

if ! gcloud run services describe sem-worker --project="$project" --region="$region" --format=json |
  jq -e 'any(.status.conditions[]?; .type == "Ready" and .status == "True")' >/dev/null; then
  echo '::error::Cloud Run service sem-worker is missing or not Ready.'
  exit 1
fi
