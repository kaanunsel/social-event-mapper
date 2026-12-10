#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
TF_DIR="${REPO_ROOT}/infra/terraform"
K8S_DIR="${REPO_ROOT}/deploy/kubernetes"

PROJECT_ID="project-72f15835-9e20-4691-877"
REGION="europe-north2"
ZONE="europe-north2-a"
SCHEDULER_REGION="europe-west1"
CLUSTER="sem-gke"
GATEWAY_NAME="sem-gateway"
ROUTER="sem-router"
NAT="sem-nat"
DB_PRIMARY_VM="sem-db"
DB_REPLICA_VMS=("sem-db-replica-1" "sem-db-replica-2")

# Start primary first so streaming standbys can reconnect immediately on boot
for vm in "${DB_PRIMARY_VM}" "${DB_REPLICA_VMS[@]}"; do
  echo "==> Starting PostGIS VM ${vm}..."
  VM_STATUS="$(gcloud compute instances describe "${vm}" --zone="${ZONE}" --project="${PROJECT_ID}" --format='value(status)')"
  if [[ "${VM_STATUS}" != "RUNNING" ]]; then
    gcloud compute instances start "${vm}" --zone="${ZONE}" --project="${PROJECT_ID}" --quiet
  else
    echo "==> PostGIS VM ${vm} is already RUNNING."
  fi
done

echo "==> Recreating Cloud NAT and GKE cluster via Terraform..."
terraform -chdir="${TF_DIR}" init -input=false
terraform -chdir="${TF_DIR}" apply -auto-approve \
  -target=google_compute_router_nat.nat \
  -target=google_compute_managed_ssl_certificate.gateway_cert \
  -target=google_compute_instance_template.locust_runner \
  -target=google_container_cluster.primary \
  -target=google_container_node_pool.primary_nodes \
  -target=google_service_account_iam_member.workload_identity

LOCUST_INSTANCE_TEMPLATE="$(terraform -chdir="${TF_DIR}" output -raw locust_instance_template)"
RESULTS_BUCKET="$(terraform -chdir="${TF_DIR}" output -raw test_results_bucket)"

echo "==> Syncing load-test scripts to gs://${RESULTS_BUCKET}/scripts/..."
gcloud storage cp \
  "${REPO_ROOT}/load-tests/locustfile.py" \
  "${REPO_ROOT}/load-tests/runner-entrypoint.sh" \
  "gs://${RESULTS_BUCKET}/scripts/" --quiet

echo "==> Connecting to GKE cluster ${CLUSTER}..."
gcloud container clusters get-credentials "${CLUSTER}" --zone="${ZONE}" --project="${PROJECT_ID}" --quiet

echo "==> Applying base Kubernetes resources (namespace, service accounts, configmap)..."
kubectl apply -f "${K8S_DIR}/namespace.yaml"
kubectl apply -f "${K8S_DIR}/serviceaccounts.yaml"
kubectl apply -f "${K8S_DIR}/configmap.yaml"

echo "==> Syncing Kubernetes secrets from Google Secret Manager..."
DB_PASSWORD="$(gcloud secrets versions access latest --secret=sem-db-password --project="${PROJECT_ID}")"
JWT_SECRET="$(gcloud secrets versions access latest --secret=sem-jwt-secret --project="${PROJECT_ID}")"
RESEND_CLIENT_API_KEY="$(gcloud secrets versions access latest --secret=sem-resend-api-key --project="${PROJECT_ID}")"
CONTROLLER_PASSWORD="$(gcloud secrets versions access latest --secret=sem-controller-auth --project="${PROJECT_ID}")"

kubectl -n sem create secret generic sem-app-secrets \
  --from-literal=DB_PASSWORD="${DB_PASSWORD}" \
  --from-literal=JWT_SECRET="${JWT_SECRET}" \
  --from-literal=RESEND_CLIENT_API_KEY="${RESEND_CLIENT_API_KEY}" \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n sem create secret generic sem-controller-secrets \
  --from-literal=CONTROLLER_PASSWORD="${CONTROLLER_PASSWORD}" \
  --dry-run=client -o yaml | kubectl apply -f -

echo "==> Applying Kubernetes workloads and Gateway..."
kubectl apply -f "${K8S_DIR}/otel-collector.yaml"
kubectl apply -f "${K8S_DIR}/api-deployment.yaml"
kubectl apply -f "${K8S_DIR}/web-deployment.yaml"
kubectl apply -f "${K8S_DIR}/grafana-dashboards.yaml"
kubectl apply -f "${K8S_DIR}/grafana.yaml"
kubectl apply -f "${K8S_DIR}/portal-inventory.yaml"
kubectl apply -f "${K8S_DIR}/test-controller.yaml"
kubectl -n sem set env deployment/sem-test-controller \
  "LOCUST_INSTANCE_TEMPLATE=${LOCUST_INSTANCE_TEMPLATE}"
kubectl apply -f "${K8S_DIR}/gateway.yaml"
kubectl apply -f "${K8S_DIR}/portal-routes.yaml"

echo "==> Waiting for the Gateway's public IPv4 address..."
kubectl -n sem wait "gateway/${GATEWAY_NAME}" --for='jsonpath={.status.addresses[*].value}' --timeout=15m
GATEWAY_IP="$(kubectl -n sem get "gateway/${GATEWAY_NAME}" -o 'jsonpath={.status.addresses[0].value}')"
if [[ ! "${GATEWAY_IP}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; then
  echo "Could not read a public IPv4 address for ${GATEWAY_NAME}." >&2
  exit 1
fi
printf '\nCloudflare A records (DNS only):\n  socialeventmapper.com -> %s\n  portal.socialeventmapper.com -> %s\n\n' \
  "${GATEWAY_IP}" "${GATEWAY_IP}"

echo "==> Waiting for rollouts..."
kubectl -n sem rollout status deployment/sem-otel-collector --timeout=300s
kubectl -n sem rollout status deployment/sem-api --timeout=300s
kubectl -n sem rollout status deployment/sem-web --timeout=300s
kubectl -n sem rollout status deployment/sem-test-controller --timeout=300s
kubectl -n sem rollout status deployment/sem-grafana --timeout=300s

echo "==> Resuming Cloud Scheduler jobs..."
for job in sem-event-lifecycle sem-notification-cleanup; do
  JOB_STATE="$(gcloud scheduler jobs describe "${job}" --location="${SCHEDULER_REGION}" --project="${PROJECT_ID}" --format='value(state)')"
  case "${JOB_STATE}" in
    PAUSED) gcloud scheduler jobs resume "${job}" --location="${SCHEDULER_REGION}" --project="${PROJECT_ID}" --quiet ;;
    ENABLED) ;;
    *) echo "Cloud Scheduler job ${job} is ${JOB_STATE:-unavailable}." >&2; exit 1 ;;
  esac
done

echo "==> Verifying prerequisites for releases..."
gcloud compute routers nats describe "${NAT}" --router="${ROUTER}" --region="${REGION}" --project="${PROJECT_ID}" >/dev/null
gcloud run services describe sem-worker --region="${REGION}" --project="${PROJECT_ID}" >/dev/null
for vm in "${DB_PRIMARY_VM}" "${DB_REPLICA_VMS[@]}"; do
  if [[ "$(gcloud compute instances describe "${vm}" --zone="${ZONE}" --project="${PROJECT_ID}" --format='value(status)')" != RUNNING ]]; then
    echo "PostGIS VM ${vm} is not RUNNING." >&2
    exit 1
  fi
done
kubectl -n sem create configmap sem-release-ready --from-literal=resumed=true --dry-run=client -o yaml | kubectl apply -f -

echo ""
echo "==> System resumed! Current pods:"
kubectl -n sem get pods
printf '\nGateway public IPv4: %s\n' "${GATEWAY_IP}"
