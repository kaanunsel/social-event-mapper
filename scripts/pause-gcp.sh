#!/usr/bin/env bash
set -euo pipefail

PROJECT_ID="project-72f15835-9e20-4691-877"
REGION="europe-north2"
ZONE="europe-north2-a"
SCHEDULER_REGION="europe-west1"
CLUSTER="sem-gke"
ROUTER="sem-router"
NAT="sem-nat"
GATEWAY_IP="sem-gateway-ip"
DB_PRIMARY_VM="sem-db"
DB_REPLICA_VMS=("sem-db-replica-1" "sem-db-replica-2")

echo "==> Pausing Cloud Scheduler jobs..."
gcloud scheduler jobs pause sem-event-lifecycle --location="${SCHEDULER_REGION}" --project="${PROJECT_ID}" --quiet || true
gcloud scheduler jobs pause sem-notification-cleanup --location="${SCHEDULER_REGION}" --project="${PROJECT_ID}" --quiet || true

if gcloud container clusters describe "${CLUSTER}" --zone="${ZONE}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  echo "==> Connecting to GKE cluster ${CLUSTER}..."
  gcloud container clusters get-credentials "${CLUSTER}" --zone="${ZONE}" --project="${PROJECT_ID}" --quiet

  echo "==> Deleting GKE Gateway sem-gateway to cleanly release Global Load Balancer..."
  kubectl -n sem delete gateway sem-gateway --ignore-not-found --wait=true || true

  echo "==> Deleting GKE cluster ${CLUSTER} (stops GKE cluster management fee)..."
  gcloud container clusters delete "${CLUSTER}" --zone="${ZONE}" --project="${PROJECT_ID}" --quiet
else
  echo "==> GKE cluster ${CLUSTER} already deleted, skipping."
fi

if gcloud compute routers nats describe "${NAT}" --router="${ROUTER}" --region="${REGION}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  echo "==> Deleting Cloud NAT ${NAT} on router ${ROUTER}..."
  gcloud compute routers nats delete "${NAT}" --router="${ROUTER}" --region="${REGION}" --project="${PROJECT_ID}" --quiet
else
  echo "==> Cloud NAT ${NAT} already deleted, skipping."
fi

# Stop read replicas first, then primary, so standbys flush cleanly before primary shuts down
for vm in "${DB_REPLICA_VMS[@]}" "${DB_PRIMARY_VM}"; do
  echo "==> Stopping PostGIS VM ${vm} (boot/data disk preserved)..."
  VM_STATUS="$(gcloud compute instances describe "${vm}" --zone="${ZONE}" --project="${PROJECT_ID}" --format='value(status)' 2>/dev/null || true)"
  if [[ "${VM_STATUS}" == "RUNNING" ]]; then
    gcloud compute instances stop "${vm}" --zone="${ZONE}" --project="${PROJECT_ID}" --quiet
  else
    echo "==> PostGIS VM ${vm} is already ${VM_STATUS:-not found}, skipping."
  fi
done

echo "==> Done! GKE cluster and Cloud NAT deleted; PostGIS primary and read replica VMs stopped. Global static IP (${GATEWAY_IP}), persistent disks, SSL cert, Secret Manager secrets, and GCS buckets are preserved."
