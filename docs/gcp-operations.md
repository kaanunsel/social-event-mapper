# GCP Operations Guide

## Pausing and Resuming Before Demo (Zero Data Loss)

PostGIS data lives on the `sem-db` (primary) and `sem-db-replica-1` / `sem-db-replica-2` (streaming read replicas) persistent disks, and Grafana dashboards live on `sem-grafana-pvc`. Pausing stops compute billing for the DB VMs, Cloud NAT, and GKE cluster without deleting database disks or the global static IP.

### Pause all compute
```bash
./scripts/pause-gcp.sh
```
This script:
1. Pauses Cloud Scheduler jobs (`sem-event-lifecycle`, `sem-notification-cleanup`).
2. Deletes the GKE Gateway and GKE cluster (`sem-gke`) to stop cluster management and node fees.
3. Deletes Cloud NAT (`sem-nat`).
4. Stops `sem-db-replica-1`, `sem-db-replica-2`, and then `sem-db` (preserving boot/data disks).

### Resume before demo
```bash
./scripts/resume-gcp.sh
```
This script:
1. Starts `sem-db` (primary) first, followed by `sem-db-replica-1` and `sem-db-replica-2`.
2. Recreates Cloud NAT and the GKE cluster via Terraform (preserving `sem-gateway-ip`).
3. Applies Kubernetes ConfigMap, Secret Manager-backed secrets, workloads, and Gateway, and waits for rollouts.
4. Resumes Cloud Scheduler jobs.

### Verifying PostgreSQL Read Replicas
On the primary VM (`sem-db`, `10.10.0.10`):
```bash
sudo -u postgres psql -c "SELECT application_name, client_addr, state, sync_state, pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn) AS replay_lag_bytes FROM pg_stat_replication;"
```
On each read replica (`sem-db-replica-1` / `sem-db-replica-2`, `10.10.0.11` / `10.10.0.12`):
```bash
sudo -u postgres psql -c "SELECT pg_is_in_recovery();"
```

---

## Release & Rolling Deploy via GitHub Actions

Pushing to `main` does **not** deploy to GCP. Deployments are triggered only when you create a tag (`v*`) or publish a GitHub Release (`.github/workflows/deploy-release.yml`).

### How to deploy a new release
```bash
git tag v1.0.1
git push origin v1.0.1
```
(Or create a Release in GitHub UI with tag `v1.0.1`.)

The workflow:
1. Authenticates to GCP via Workload Identity Federation (`sem-github-deployer`).
2. Builds and pushes `api:<tag>`, `web:<tag>`, and `test-control:<tag>` to Artifact Registry.
3. Runs the `sem-db-migrate` Kubernetes Job first. **If migrations fail, the deployment aborts immediately and no pods are updated.**
4. Performs a rolling update on `sem-api`, `sem-web`, and `sem-test-controller`, and updates the `sem-worker` Cloud Run service.

---

## Accessing Secrets

Secrets are stored in GCP Secret Manager (`project-72f15835-9e20-4691-877`):
```bash
gcloud secrets versions access latest --secret=sem-db-password --project=project-72f15835-9e20-4691-877
gcloud secrets versions access latest --secret=sem-db-replication-password --project=project-72f15835-9e20-4691-877
gcloud secrets versions access latest --secret=sem-jwt-secret --project=project-72f15835-9e20-4691-877
gcloud secrets versions access latest --secret=sem-controller-auth --project=project-72f15835-9e20-4691-877
gcloud secrets versions access latest --secret=sem-google-maps-web-api-key --project=project-72f15835-9e20-4691-877
```
