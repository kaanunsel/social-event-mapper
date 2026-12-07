# Load Test Datasets (2026-12-07)

This directory contains verified, non-corrupted load test datasets collected on GCP (`sem-gke` in `europe-north2-a`, `e2-standard-4` 4-process Locust load generator, 1 Primary + 2 Read Replica `e2-small` PostgreSQL/PostGIS VMs).

## Test Runs (Chronological Order)

| Run ID | Started (UTC) | Finished (UTC) | Load Profile | Scaling Mode | Requests | Avg / Peak RPS | p50 / p95 / p99 Latency | Failure Rate | Read Replica Commit Share |
|---|---|---|---|---|---:|---:|---:|---:|---:|
| `exp-smoke-40u` | 2026-12-07 17:32:12Z | 2026-12-07 17:33:53Z | 40u, 10/s, 90s | Smoke verification (HPA ON) | 7,628 | 84.7 / 87.8 | 6 / 10 / 19 ms | 0.302%* | 88.09% |
| `exp-a-fixed-500u` | 2026-12-07 17:39:15Z | 2026-12-07 17:45:27Z | 500u, 10/s, 6m | **HPA OFF + CA OFF** (Fixed: 3 nodes, 1 `sem-api`, 1 `sem-web`) | 333,979 | 926.6 / 1,302.8 | 54 / 700 / 1,200 ms | 0.001% | 88.65% |
| `exp-b-hpa-500u` | 2026-12-07 17:51:48Z | 2026-12-07 17:57:58Z | 500u, 10/s, 6m | **HPA ON + CA ON** (Nodes `4→5`, `sem-api` `1→4`, `sem-web` `1→3`) | 450,050 | 1,249.8 / 1,455.1 | 7 / 100 / 240 ms | 0.0002% | 88.68% |

\* In `exp-smoke-40u`, the 23 failures were `HTTP 409` on `DELETE /events/:id/join-requests/me` due to missing `409` in the Locust status whitelist; this was fixed immediately before running `exp-a-fixed-500u` and `exp-b-hpa-500u`.

## Workload Characteristics (Main Experiments: `exp-a-fixed-500u` & `exp-b-hpa-500u`)

- **Login endpoint excluded:** `login_requests = 0` in all runs. Authenticated virtual users use pre-minted stateless HS256 JWTs for the seeded `lt_user_001`–`lt_user_420` pool so bcrypt CPU cost does not distort API/UI/DB scaling measurements.
- **Dual-tier stress (`sem-api` + `sem-web`):**
  - `BrowserGuestUser` (weight 4): `GET /`, `GET /assets/app.css` (239 KB), `GET /assets/app.js` (842 KB), `GET /api/docs/`, `GET /api/events` (PostGIS discovery), `GET /api/categories`.
  - `AuthenticatedEventUser` (weight 5): `GET /api/events` (PostGIS discovery), `GET /api/events/:id`, `GET /api/events/:id/comments`, `GET /api/me/notifications`, `GET /api/categories`, SPA shell/CSS, plus primary-DB writes (`POST /events/:id/join`, `PATCH /events/:id/leave`, `POST /events/:id/join-request`, `DELETE /events/:id/join-requests/me`).
  - Resulting traffic split: ~47–48% `sem-web` (UI/assets/docs), ~52–53% `sem-api` (read-heavy + write endpoints).
- **Unthrottled Load Generator:** `e2-standard-4` (4 vCPUs, 4 Locust `FastHttpUser` worker processes) peaked at `51.62%` CPU (`exp-a-fixed-500u`) and `56.43%` CPU (`exp-b-hpa-500u`).

## Reporting Notes (System Node Exclusion & Read-Replica Justification)

- **Dedicated GKE System Node Excluded (`gke-sem-gke-sem-pool-b84456f7-bp6l`):** This node hosted 19 cluster-system pods (`kube-dns`, `kube-state-metrics`, `metrics-server`, DaemonSets, etc.) consuming `736m / 940m` (78%) allocatable CPU, leaving only `204m` free (< `250m` `sem-api` request). Zero `sem` pods were ever scheduled on `bp6l` (it stayed flat at `18–20%` CPU). Accordingly, charts and application-tier node metrics exclude `bp6l` as a dedicated GKE system node:
  - `exp-a-fixed-500u`: **2 fixed app-tier nodes** (`3g7p` peak `29.6%`, `g7cd` saturated at **`151.1%`** peak CPU).
  - `exp-b-hpa-500u`: **3 → 4 elastic app-tier nodes** (`3g7p` `74.9%`, `g7cd` `75.2%`, `r2qd` `98.2%`, `svxc` `95.0%` — zero node saturation).
- **Steady-State Comparison (`t = 180s–345s`, post-scaling):**
  - `exp-a-fixed-500u`: `883.1 RPS`, `p50 = 35.6 ms`, `p95 = 443.6 ms`, `p99 = 846.3 ms`.
  - `exp-b-hpa-500u`: `1,362.4 RPS` (**+54.3%**), `p50 = 6.7 ms` (**5.3× faster**), `p95 = 38.4 ms` (**11.6× faster**), `p99 = 146.4 ms` (**5.8× faster**).
- **Why `3× e2-small` (1W + 2R) Outperforms `1× e2-medium`:**
  - During `exp-b-hpa-500u`, aggregate peak DB CPU reached **~1.59 vCPU** (`sem-db` `70.9%` ≈ 0.35 vCPU, `replica-1` `119.4%` ≈ 0.60 vCPU, `replica-2` `128.7%` ≈ 0.64 vCPU) — exceeding a single `e2-medium`'s **1.0 vCPU sustained limit**.
  - `3× e2-small` delivers **+50% sustained CPU & RAM** (1.5 vCPU, 6 GiB), **3× burst** (6.0 vCPU), **88.68% transaction / 97.23% scan offload** (50/50 balanced across replicas), complete primary write isolation (`sem-db ≤ 70.9%` CPU, 0 replica writes), online horizontal read scaling, and hot-standby availability at roughly half the cost of `3× e2-medium`.

## Files Inside Each Run Directory

| File | Description |
|---|---|
| `summary.json` | Consolidated KPIs across Locust, K8s scaling, DB read-replica offload, and GCP VM CPU (best entry point for reports/charts). |
| `manifest.json` | Run metadata and exact UTC timestamps (`created_at`, `started_at`, `finished_at`). |
| `experiment_config.json` | Pre-test cluster snapshot: node count, Cluster Autoscaler settings, active HPAs, pod resource requests/limits, DB topology, runner config. |
| `locust_stats.csv` | Final per-endpoint and `Aggregated` Locust statistics (requests, failures, RPS, median, avg, p95, p99, max). |
| `locust_stats_history.csv` | 1-second resolution time series of active users, RPS, failures/s, and response-time percentiles. |
| `locust_failures.csv` | Failure breakdown by method, endpoint, error message, and count. |
| `runner.log` | Complete stdout/stderr log from the Locust runner VM. |
| `k8s_telemetry.csv` | ~14s-interval Kubernetes telemetry: node counts, `sem-api` & `sem-web` desired/ready/pending pods, pod CPU (`m`) & memory (`Mi`), HPA CPU %. |
| `db_telemetry.csv` | ~15s-interval PostgreSQL telemetry across all 3 DB nodes (`sem-db`, `sem-db-replica-1`, `sem-db-replica-2`): active connections, commits, block hits/reads, tuples returned/fetched/inserted/updated/deleted, WAL replay lag. |
| `db_summary.json` | Exact before/after PostgreSQL deltas per DB node, read-replica offload percentages, cache hit ratios, peak connections, max replay lag, and per-table scan/write deltas (`pg_stat_user_tables`). |
| `gcp_vm_cpu.json` | Raw GCP Cloud Monitoring `compute.googleapis.com/instance/cpu/utilization` time series for DB primary, both DB read replicas, all GKE nodes, and the Locust VM. |
| `gcp_vm_network.json` | Raw GCP Cloud Monitoring VM network `received_bytes_count` and `sent_bytes_count` time series. |
