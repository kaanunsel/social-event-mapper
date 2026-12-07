# Architecture & Engineering Decision Log

This document records major cloud infrastructure, performance, and scaling decisions made during the development and evaluation of **Social Event Mapper (SEM)** on GCP (CMPE 48A / CMPE 436). Each entry captures the problem encountered, empirical evidence, alternatives considered, the chosen solution, and operational trade-offs so they can be referenced directly in the final project report.

## Summary Index

| ID | Date | Decision | Status | Primary Impact |
|---|---|---|---|---|
| [ADR-001](#adr-001-disable-postgresql-llvm-jit-for-postgis-oltp-queries) | 2026-12-07 | Disable PostgreSQL LLVM JIT (`jit = off`) | Accepted & Implemented | 35× faster spatial queries, 19.6× throughput gain, 46.3% → 0.00% errors |
| [ADR-002](#adr-002-upgrade-locust-load-generator-vm-to-e2-standard-4-with-4-processes) | 2026-12-07 | Upgrade Locust runner VM from `e2-medium` to `e2-standard-4` (4 processes) | Accepted & Implemented | Eliminated load-generator saturation (51.6%–56.4% peak CPU at 500 users / 1,455 peak RPS) |
| [ADR-003](#adr-003-downsize-database-nodes-to-e2-small-and-add-2-postgresql-read-replicas) | 2026-12-07 | Downsize DB VMs to `e2-small` and move to 1 Primary + 2 Read Replicas (`3 × e2-small`) | Accepted & Empirically Validated | 88.7% DB tx & 97.2% scan offload, ~1.59 vCPU peak DB demand handled cleanly with primary ≤70.9% CPU |
| [ADR-004](#adr-004-500-user-elasticity-validation--gke-system-node-isolation) | 2026-12-07 | Validate 500-user dual-tier HPA + CA & isolate GKE system node (`bp6l`) in workload accounting | Accepted & Validated | +34.9% avg RPS (+54.3% steady-state), 7.7× lower p50 (54→7 ms), 7.0× lower p95 (700→100 ms), zero node saturation |

---

## ADR-001: Disable PostgreSQL LLVM JIT for PostGIS OLTP Queries

- **Date:** 2026-12-07
- **Status:** Accepted & Implemented
- **Evidence & Artifacts:**
  - Initial 120-user JIT profiling runs (historical pre-retest diagnostic archived in GCS; superseded in-repo by clean 500-user runs in `docs/presentation/data/`)
  - Permanent IaC config: `infra/terraform/scripts/db-startup.sh`, `infra/terraform/scripts/db-replica-startup.sh`

### Problem & Observed Symptoms
During initial 120-user Locust stress testing against a single API pod (`exp-a-fixed-1rep-v2`), the system collapsed far below expected throughput:
- Throughput stalled at **6.0 RPS** with a **25,000 ms** median latency and **46.3% HTTP 504 gateway timeouts**.
- `sem-db` (`e2-medium`) CPU spiked immediately to **196.6% burst** (2.0 vCPU ceiling), then hit the **100% sustained** (`1.0 vCPU`) throttle ceiling for the remainder of the run.
- API pod CPU remained low, proving the bottleneck was in the stateful database tier rather than the Go API.

### Root Cause Analysis
Running `EXPLAIN (ANALYZE, BUFFERS)` on the primary event discovery/detail spatial queries revealed that PostgreSQL's planner overestimated the cost of PostGIS expressions (notably `ST_DumpPoints` / spatial projections) beyond `jit_above_cost`. As a result, PostgreSQL triggered **LLVM JIT compilation (~303.0 ms per execution)** on short-lived OLTP queries whose actual execution time was under 10 ms (~330.9 ms total query duration).

### Decision
Disable PostgreSQL JIT compilation globally (`jit = off`):
1. Applied immediately on the live VM via `ALTER SYSTEM SET jit = off` + reload for verification.
2. Permanently codified `jit = off` in Terraform database bootstrap configs (`99-sem-primary.conf` and `99-sem-replica.conf`) so newly provisioned primary and replica VMs inherit the tuning automatically.

### Measured Results
Under the identical 120-user stress test (`exp-a-fixed-1rep-jitoff`):
- **Spatial query time:** `330.9 ms → 9.45 ms` (**~35× speedup**)
- **Throughput:** `6.0 RPS → 117.8 RPS` (**19.6× increase**)
- **Median latency:** `25,000 ms → 8 ms`
- **Error rate:** `46.3% → 0.00%` (across 25,985 requests)
- **Database VM CPU:** `196.6% → 19.1%` (**10.3× reduction**)

### Architectural Lesson (Amdahl's Law)
Scaling stateless Kubernetes pods before profiling and removing a stateful database bottleneck violates Amdahl's Law: extra API pods would only queue faster against a saturated DB. Fixing JIT first unlocked clean horizontal elasticity in the stateless API tier.

---

## ADR-002: Upgrade Locust Load-Generator VM to `e2-standard-4` with 4 Processes

- **Date:** 2026-12-07
- **Status:** Accepted & Implemented
- **Evidence & Artifacts:**
  - Historical 240-user diagnostic (`sem-locust-exp-b-hpa-240u` hitting `1.025` vCPU on `e2-medium`)
  - Post-upgrade verification on `e2-standard-4` (4 processes): `docs/presentation/data/exp-a-fixed-500u/gcp_vm_cpu.json` (51.6% peak CPU) and `docs/presentation/data/exp-b-hpa-500u/gcp_vm_cpu.json` (56.4% peak CPU)
  - Commits: `90ee27e` (`infra(load-test): upgrade Locust runner template to e2-standard-4 with 4 processes`), `8481830` (`devops(gcp): auto-inject Locust template URL and sync load-test scripts on resume`)
  - Modified files: `infra/terraform/load_test.tf`, `load-tests/runner-entrypoint.sh`, `tools/test-control/main.go`, `deploy/kubernetes/test-controller.yaml`, `scripts/resume-gcp.sh`

### Problem & Observed Symptoms
During 240-user HPA autoscaling experiments (`exp-b-hpa-240u`), `sem-api` scaled cleanly to 4 pods (GKE Cluster Autoscaler expanded nodes 3 → 4) and reached **690.5 peak RPS** with **0.00% steady-state errors**. However, after **~140 seconds**, measured throughput plateaued and client-side latency degraded even though the GKE cluster still had headroom:
- Cloud Monitoring showed the ephemeral Locust runner VM (`e2-medium`) reaching **102.5% CPU utilization** and exhausting its shared-core burst credits.
- Because `e2-medium` provides only **1.0 vCPU sustained** (with temporary 2.0 vCPU burst), sustained HTTPS/TLS traffic generation at ~680+ RPS throttled the **load generator itself**, distorting test measurements beyond 140s.
- Running Locust in a single Python process (`processes = 1`) also hit Python GIL saturation under high concurrency.

### Decision
1. **Dedicated-vCPU Runner Machine Type:** Upgraded `google_compute_instance_template.locust_runner` from `e2-medium` (shared-core, burstable) to **`e2-standard-4`** (4 dedicated vCPUs, 16 GiB RAM) so sustained high-RPS stress tests never exhaust CPU burst credits.
2. **Multi-Process Locust Execution:** Set `processes = "4"` in instance template metadata, `tools/test-control/main.go`, and defaulted `load-tests/runner-entrypoint.sh` to `nproc` so Locust spawns one worker process per vCPU.
3. **Zero-Drift Resume Automation:** Updated `scripts/resume-gcp.sh` to read `locust_instance_template` directly from Terraform outputs, inject it into `sem-test-controller`, and sync the latest `locustfile.py` and `runner-entrypoint.sh` to GCS on every environment resume.

### Cost & Operational Impact
- Because Locust VMs are **ephemeral** (spawned on demand by `sem-test-controller`, self-deleted upon test completion, and protected by GCS lease TTL reaping), upgrading to `e2-standard-4` adds only pennies per test run (~10–15 minutes of runtime) while guaranteeing accurate, unthrottled load-test data.

---

## ADR-003: Downsize Database Nodes to `e2-small` and Add 2 PostgreSQL Read Replicas

- **Date:** 2026-12-07
- **Status:** Accepted & Empirically Validated (500-user runs `exp-a-fixed-500u`, `exp-b-hpa-500u`)
- **Evidence & Artifacts:**
  - Workload profile: `load-tests/locustfile.py` (login-excluded dual-tier API+Web workload; heavy read skew across spatial `GET /events`, `GET /events/:id`, `GET /events/:id/comments`, `GET /categories`, `GET /me/notifications`)
  - Empirical 500-user validation data: `docs/presentation/data/exp-a-fixed-500u/db_summary.json`, `docs/presentation/data/exp-b-hpa-500u/db_summary.json`, `docs/presentation/data/exp-b-hpa-500u/gcp_vm_cpu.json`, `docs/presentation/charts/chart1_db_read_replica.png`
  - Infrastructure files: `infra/terraform/variables.tf`, `infra/terraform/secrets.tf`, `infra/terraform/database.tf`, `infra/terraform/outputs.tf`, `infra/terraform/scripts/db-startup.sh`, `infra/terraform/scripts/db-replica-startup.sh`
  - Backend routing: `backend/internal/infrastructure/config/config.go`, `backend/internal/infrastructure/database/postgres.go`, `backend/internal/adapter/in/postgres/runner.go`, `backend/internal/bootstrap/container.go`
  - Deployment & ops: `deploy/kubernetes/configmap.yaml`, `scripts/pause-gcp.sh`, `scripts/resume-gcp.sh`, `docs/gcp-operations.md`

### Problem & Motivation
Even after disabling JIT (ADR-001), the single `e2-medium` PostGIS VM (`sem-db`) reached **68–89% sustained CPU** (peaking at **1.28 vCPU** burst) under 240 users (690.5 RPS). With the upgraded `e2-standard-4` Locust generator (ADR-002), higher load tests would quickly saturate the single DB VM.

At the same time, SEM's access pattern is overwhelmingly **read-heavy**:
- Unauthenticated and authenticated discovery (`GET /events` with PostGIS spatial filtering/distance sorting)
- Event detail views (`GET /events/:id` firing concurrent location/tag/constraint/rating queries)
- Catalog and feed reads (`GET /categories`, `GET /me/notifications`, public profiles, comments, badges, favorite locations)
- Writes (`POST /events/:id/join`, join requests, login, event creation/edits) represent a much smaller fraction of database CPU time.

### Alternatives Considered

| Option | Sustained CPU | Burst CPU | Total RAM | Est. 30-Day Cost (Stockholm, VM + 15 GiB disks) | Assessment |
|---|---:|---:|---:|---:|---|
| `1 × e2-medium` (previous baseline) | 1.0 vCPU | 2.0 vCPU | 4 GiB | ~\$26.8 | Single read/write bottleneck at ~700 RPS |
| `3 × e2-micro` (1W + 2R) | 0.75 vCPU | 6.0 vCPU | 3 GiB | ~\$23.4 | Rejected: 1 GiB RAM risks OOM (Debian + Ops Agent + PostGIS); severe 0.25 vCPU throttle |
| **`3 × e2-small` (1W + 2R) — Chosen** | **1.5 vCPU** | **6.0 vCPU** | **6 GiB** | **~\$42.4** | **Best cost/performance: +50% sustained CPU & RAM over single `e2-medium` at ~half the cost of `3 × e2-medium`** |
| `1 × e2-medium` + `2 × e2-small` | 2.0 vCPU | 6.0 vCPU | 8 GiB | ~\$55.1 | Strong write headroom; kept one Terraform variable away (`db_primary_machine_type`) |
| `3 × e2-medium` (1W + 2R) | 3.0 vCPU | 6.0 vCPU | 12 GiB | ~\$80.4 | Over-budget for course credit allocation |

### Decision & Architecture
1. **3-Node `e2-small` PostgreSQL Streaming Replication Topology (Same Zone `europe-north2-a`):**
   - **Primary (Write + consistent reads):** `sem-db` (`10.10.0.10`, `e2-small`, 15 GiB `pd-balanced`)
   - **Read Replicas (Hot Standbys):** `sem-db-replica-1` (`10.10.0.11`) and `sem-db-replica-2` (`10.10.0.12`), each `e2-small` with 15 GiB `pd-balanced`.
   - Placed in the same zone (`europe-north2-a`) to eliminate inter-zone replication egress charges and minimize replication latency.
   - Machine types and replica count are parameterized via Terraform variables (`db_primary_machine_type`, `db_replica_machine_type`, `db_replica_count`) so the primary can be resized independently if write load grows.
2. **Memory-Bounded PostgreSQL Tuning for `e2-small` (2 GiB RAM) & Safe Replication Slots:**
   - Each VM configures `shared_buffers = 512MB`, `effective_cache_size = 1GB`, `work_mem = 4MB`, `maintenance_work_mem = 128MB`, `max_connections = 150`, and `jit = off`.
   - Primary configures `wal_level = replica`, dedicated `replicator` role (password in Secret Manager `sem-db-replication-password`), physical replication slots (`replica_1`, `replica_2`), and `max_slot_wal_keep_size = 2GB` to guarantee paused/offline replicas cannot fill the 15 GiB boot disk with retained WAL.
   - Replicas bootstrap idempotently via `pg_basebackup -Fp -Xs -P -R -S replica_<N>` only when `standby.signal` is absent, with `hot_standby = on` and `hot_standby_feedback = on`.
3. **Application-Level Read/Write Splitting in Go (`pgxpool`):**
   - Preferred over Pgpool-II to avoid an extra proxy hop/SPOF and SQL-parsing edge cases with `SELECT ... FOR UPDATE`, CTEs, and PostGIS functions.
   - Added optional `DB_READ_HOSTS`, `DB_MAX_CONNS` (`25`), and `DB_READ_MAX_CONNS` (`25`) config parameters. With HPA `maxReplicas = 4`, peak API connections per DB node stay bounded at `4 × 25 = 100 < 150`.
   - `database.OpenPoolSet` opens the primary pool (required) and best-effort read replica pools (startup continues with warning if a replica is temporarily unreachable).
   - `postgres.readRouter` distributes read queries round-robin across replicas and automatically fails over to the remaining replica or primary on connection/transport/shutdown errors (never retrying SQL errors, `pgx.ErrNoRows`, or canceled contexts).
   - `contextualRunner` guarantees that **any query executed inside a `UnitOfWork.RunInTx` transaction always stays on the primary transaction**.
4. **Explicit Consistency Boundaries:**
   - **Routed to Read Replicas (lag-tolerant):** PostGIS event discovery (`ListDiscoverableEvents`), event detail projections (`GetEventDetail`, host summary, collections, favorites), categories (`ListCategories`), notifications inbox/unread counts, comments/replies listings, public profiles/user search/locale lookups, badges, and favorite locations.
   - **Pinned to Primary (strict consistency):** All writes, all transactions, auth/OTP/refresh tokens, join eligibility & capacity locking, ticket issuance/scanning, own-profile reads/updates, admin mutations, schema migrations (`sem-db-migrate`), and Cloud Run scheduled jobs (`sem-worker`).
5. **Lifecycle Scripts:**
   - `scripts/pause-gcp.sh` stops read replicas first and then primary; `scripts/resume-gcp.sh` starts primary first and then read replicas.

### Empirical Validation (`3 × e2-small` vs. `1 × e2-medium` Under 500 Users)
Under the 6-minute, 500-concurrent-user HPA stress test (`exp-b-hpa-500u`, **450,050 requests**, **1,249.8 avg RPS / 1,455.1 peak RPS**, **0.0002% failure rate**):
1. **Verified Read Offload & Perfect Round-Robin Balance:**
   - **88.68%** of all PostgreSQL transactions (`289,949` on `sem-db-replica-1` + `290,413` on `sem-db-replica-2` vs. `74,086` on `sem-db` primary — a **50.0% / 50.0%** replica split).
   - **97.23%** of all table scans (`5.43M` + `5.43M` vs. `0.31M` on primary) and **86.40%** of returned tuples executed on read replicas.
   - **100%** of row writes (`42,835` inserts/updates/deletes) executed strictly on `sem-db` primary (`0` writes on replicas), with peak WAL replay lag of `40 B` (`exp-a-fixed-500u`) to `454 KB` (`exp-b-hpa-500u`, millisecond-level).
2. **Aggregate DB CPU Exceeded Single `e2-medium` Sustained Capacity:**
   - Measured peak VM CPU across the 3 `e2-small` nodes (each `0.5 vCPU` sustained): `sem-db` **70.9%** (`~0.35 vCPU`), `sem-db-replica-1` **119.4%** (`~0.60 vCPU`), `sem-db-replica-2` **128.7%** (`~0.64 vCPU`) → **~1.59 vCPU aggregate peak DB demand**.
   - On a single `e2-medium` (`1.0 vCPU` sustained), this ~1.59 vCPU load would have exhausted shared-core burst credits and hit sustained CPU throttling, degrading both reads and transactional writes.
3. **Write/Read Isolation & Primary Headroom:**
   - Offloading spatial PostGIS reads kept `sem-db` primary below **70.9%** peak CPU (well inside sustained capacity), isolating write transactions (`join`, `leave`, `join-request`, auth/tickets) from read contention.
4. **Horizontal Read Elasticity & Availability:**
   - Unlike vertical scaling (which requires downtime), additional read replicas can be added online, while primary sizing (`db_primary_machine_type`) remains independently tunable. Application-level `readRouter` automatically fails over to healthy replicas or primary on transport/shutdown errors, and live streaming standbys provide low-RTO manual promotion capability (`pg_ctl promote`).

### Trade-offs & Known Limitations
- **Eventual Consistency (Replication Lag):** Asynchronous streaming replication typically lags by a few milliseconds; lag-tolerant read endpoints accept this trade-off while transactional and auth flows stay on the primary.
- **No Automatic Primary Failover:** Native physical streaming replication provides horizontal read scaling and hot standbys, not automated leader election. Primary failure requires manual promotion (`pg_ctl promote`) unless an HA manager (e.g., Patroni + etcd) is added in future work.

---

## ADR-004: 500-User Elasticity Validation & GKE System Node Isolation

- **Date:** 2026-12-07
- **Status:** Accepted & Validated
- **Evidence & Artifacts:**
  - Verified 500-user datasets (login excluded, dual-tier `sem-api` + `sem-web` stress): `docs/presentation/data/exp-smoke-40u/`, `docs/presentation/data/exp-a-fixed-500u/`, `docs/presentation/data/exp-b-hpa-500u/`
  - Visual comparisons: `docs/presentation/charts/chart1_db_read_replica.png`, `docs/presentation/charts/chart2_fixed_vs_hpa.png`, `docs/presentation/charts/chart3_scaling_timeline.png`

### Experimental Design & Methodology
Earlier 120u/240u datasets were retired because they predated the `e2-standard-4` Locust upgrade (ADR-002) and the `3 × e2-small` read-replica rollout (ADR-003) and included bcrypt `/api/auth/login` bursts. The replacement benchmark suite uses:
- **Login excluded (`login_requests = 0`):** Pre-minted stateless HS256 JWTs for the 420 seeded `lt_user_*` accounts isolate API, UI, and DB scaling behavior from bcrypt password hashing.
- **Dual-tier realistic traffic:** ~47–48% `sem-web` (SPA HTML, 239 KB CSS, 842 KB JS, Swagger docs) and ~52–53% `sem-api` (PostGIS discovery, detail, comments, notifications, categories, plus primary-DB join/leave/join-request writes).
- **Unthrottled generator:** `e2-standard-4` (4 processes, `FastHttpUser`) peaked at **51.6%** (`exp-a-fixed-500u`) and **56.4%** (`exp-b-hpa-500u`) CPU.

### Measured Elasticity Results (500 Concurrent Users, 10/s Ramp, 6 Minutes)

| Metric | Fixed (`exp-a-fixed-500u`, HPA & CA OFF) | Elastic (`exp-b-hpa-500u`, HPA & CA ON) | Delta / Improvement |
|---|---|---|---|
| **App-Tier GKE Nodes** *(excl. system node `bp6l`)* | **2 → 2** (3 total cluster nodes) | **3 → 4** (4 → 5 total cluster nodes) | +1 app node via CA |
| **`sem-api` / `sem-web` Ready Pods** | **1 / 1** (fixed) | **1 → 4** / **1 → 3** | 4× API / 3× Web |
| **Total Requests (6 min)** | **333,979** | **450,050** | **+34.8%** |
| **Avg / Peak Throughput** | **926.6** / 1,302.8 RPS | **1,249.8** / 1,455.1 RPS | **+34.9%** avg RPS |
| **Steady-State Avg RPS (180–345s)** | **883.1 RPS** | **1,362.4 RPS** | **+54.3%** steady RPS |
| **Median (p50) / Avg Latency** | **54 ms** / 155.5 ms | **7 ms** / 24.6 ms | **7.7×** / **6.3×** faster |
| **p95 / p99 Latency (Full Run)** | **700 ms** / 1,200 ms | **100 ms** / 240 ms | **7.0×** / **5.0×** lower |
| **Steady-State p95 Latency (180–345s)** | **443.6 ms** | **38.4 ms** | **11.6×** lower |
| **Failure Rate** | 0.001% (3 / 333,979) | **0.0002%** (1 / 450,050) | Virtually 0% |
| **Peak App-Tier GKE Node CPU** *(excl. `bp6l`)* | **151.1%** (`g7cd` saturated) | **98.2%** (balanced: 74.9%–98.2%) | Eliminated node throttling |

### Dedicated GKE System Node Finding (`gke-sem-gke-sem-pool-b84456f7-bp6l`)
During all load tests, node `gke-sem-gke-sem-pool-b84456f7-bp6l` hosted **zero `sem` application pods** and remained flat at ~18–20% CPU. Inspection via `kubectl describe node` showed why:
- Each `e2-medium` GKE node provides **940m** allocatable CPU (after OS/kubelet reservations).
- At cluster boot, **19 cluster-system pods** landed on `bp6l`: mandatory DaemonSets (`424m`: `fluentbit-gke`, `gke-metadata-server`, `kube-proxy`, `node-local-dns`, `filestore-node`, `gke-metrics-agent`, `pdcsi-node`, `konnectivity-agent`, `netd`, `collector`) plus singleton cluster controllers (`312m`: `kube-dns` 110m, `kube-state-metrics` 105m, `metrics-server` 43m, `kube-dns-autoscaler` 20m, `konnectivity-agent-autoscaler` 10m, `filestore-lock-release-controller` 10m, `l7-default-backend` 10m, `event-exporter-gke` 3m, `gmp-operator` 1m) = **736m / 940m (78% requested)**, leaving only **204m** unallocated CPU.
- Because `sem-api` requests `250m` CPU (`250m > 204m`), Kubernetes scheduling strictly excluded `bp6l` (`Insufficient cpu`). For `sem-web` (`100m`), the scheduler's `LeastAllocated` scoring placed pods on newly scaled/emptier application nodes (`r2qd`, `svxc`, `g7cd`, `3g7p`) with `>500m` free CPU.
- **Reporting Convention:** Because `bp6l` effectively functions as a dedicated **GKE system/control-overhead node**, it is excluded from application-tier GKE workload node counts and CPU averages in charts and evaluation reports (and transparently documented as 1 excluded GKE system node).

---

## Template for Future Decisions

```markdown
## ADR-00X: <Short Title>

- **Date:** YYYY-MM-DD
- **Status:** Proposed | Accepted & Implemented | Superseded
- **Evidence & Artifacts:** <links to benchmark CSVs, charts, commits, files>

### Problem & Observed Symptoms
...

### Root Cause / Alternatives Considered
...

### Decision & Implementation
...

### Measured Results & Trade-offs
...
```
