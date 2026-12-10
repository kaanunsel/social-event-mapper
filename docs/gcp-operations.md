# GCP Operations Guide

## SEM Portal

Open [SEM Portal](https://portal.socialeventmapper.com) and sign in as `operator` with the existing controller password. The left menu opens four views.

| View | Data and refresh |
| --- | --- |
| Metrics | Grafana charts for pod CPU and memory, HTTPS load balancer traffic, and database VM CPU. Opens on the last hour and refreshes every 30 seconds. |
| Logs | Opens with API logs from the last hour. Switch sources above the dashboard and enter text in the search box to filter the selected source. An empty search clears the filter. Logs refresh every 30 seconds. |
| GCP Resources | Node names and readiness, assigned and unassigned pods in the `sem` namespace, zonal SEM VM states, and the Cloud Run worker deployment condition. Reads the APIs every 3 seconds. |
| Test Controller | Select Smoke, Baseline, or Stress beside Start Run. The view also lists runs, stop controls, reports, and artifact downloads. |

Grafana runs behind the portal at `/grafana/`. The portal authenticates its requests to Grafana with a Google-signed ID token for its workload identity. Grafana checks the issuer, audience, and controller service account email and grants a Viewer session.

Before the first portal release on an existing cluster, apply `deploy/kubernetes/portal-inventory.yaml` as a cluster administrator and apply the Terraform binding `google_cloud_run_v2_service_iam_member.portal_worker_status`. The release workflow updates the controller image, Grafana configuration, and gateway routes. The resume script also restores inventory permissions when recreating the cluster.

## Pausing and Resuming Before Demo (Zero Data Loss)

PostGIS data lives on the `sem-db` (primary) and `sem-db-replica-1` / `sem-db-replica-2` (streaming read replicas) persistent disks, and Grafana dashboards are provisioned from `deploy/kubernetes/grafana-dashboards.yaml`. Pausing releases the Gateway's public IPv4 address and retains the database disks.

### Pause all compute
```bash
./scripts/pause-gcp.sh
```
This script:
1. Pauses Cloud Scheduler jobs (`sem-event-lifecycle`, `sem-notification-cleanup`).
2. Deletes the GKE Gateway, which releases its ephemeral public IPv4 address, and then deletes the GKE cluster (`sem-gke`).
3. Deletes Cloud NAT (`sem-nat`).
4. Stops `sem-db-replica-1`, `sem-db-replica-2`, and then `sem-db` (preserving boot/data disks).

### Resume before demo
```bash
./scripts/resume-gcp.sh
```
This script:
1. Starts `sem-db` (primary) first, followed by `sem-db-replica-1` and `sem-db-replica-2`.
2. Recreates Cloud NAT and the GKE cluster via Terraform.
3. Applies Kubernetes configuration, secrets, workloads, and the Gateway. The script waits for GKE to assign an ephemeral public IPv4 address and prints it before waiting for workload rollouts.
4. Resumes Cloud Scheduler jobs.

After each resume, use the printed IP for the Cloudflare A records for `socialeventmapper.com` and `portal.socialeventmapper.com`. Use **DNS only** so the Google-managed certificate can validate the domains against the load balancer.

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

Pushing to `main` leaves the deployed version in place. [Tag and Release](../.github/workflows/tag-and-release.yml) calculates the version, tags the current `main` commit, publishes a GitHub Release with generated notes, and calls the deploy workflow. [Deploy Release to GCP](../.github/workflows/deploy-release.yml) deploys an existing tag and also runs on direct `v*` tag pushes by the repository owner.

### How to deploy a new release
With the repository owner account, open **Actions → Tag and Release → Run workflow** and select `main`. To run it from the GitHub CLI, use `gh workflow run tag-and-release.yml --ref main`.

The version comes from the highest stable SemVer tag reachable from `main`. Since that tag, a `BREAKING CHANGE` footer or `!` in the commit header takes precedence and increments the major version. A `feat` increments the minor version. A `fix`, `perf`, or `revert` increments the patch version. Other types do not trigger a release by themselves.

Both workflows query GCP directly. They require `sem-gke` and all three database VMs to be `RUNNING`, `sem-nat` to appear in the runtime status of `sem-router`, and the Cloud Run service `sem-worker` to report `Ready`. They also check that the existing Kubernetes workloads, Grafana configuration, Gateway, and portal route are present. The checks work with infrastructure started by any method. Tag and Release checks before publishing a tag or release. Deploy Release checks before building and pushing images, then checks again before migrations.

The deployer service account uses the Terraform `github_release_readiness` IAM binding to read Cloud Router status and VM state. The preflight uses read-only API calls.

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
