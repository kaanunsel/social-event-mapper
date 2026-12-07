# Architecture & Engineering Decision Log

This document records major cloud infrastructure, performance, and scaling decisions made during the development and evaluation of **Social Event Mapper (SEM)** on GCP (CMPE 48A / CMPE 436). Each entry captures the problem encountered, empirical evidence, alternatives considered, the chosen solution, and operational trade-offs so they can be referenced directly in the final project report.

## Summary Index

| ID | Date | Decision | Status | Primary Impact |
|---|---|---|---|---|
| [ADR-001](#adr-001-disable-postgresql-llvm-jit-for-postgis-oltp-queries) | 2026-12-07 | Disable PostgreSQL LLVM JIT (`jit = off`) | Accepted & Implemented | 35× faster spatial queries, 19.6× throughput gain, 46.3% → 0.00% errors |
| [ADR-002](#adr-002-upgrade-locust-load-generator-vm-to-e2-standard-4-with-4-processes) | 2026-12-07 | Upgrade Locust runner VM from `e2-medium` to `e2-standard-4` (4 processes) | Accepted & Implemented | Eliminated load-generator CPU burst saturation after 140s |
| [ADR-003](#adr-003-downsize-database-nodes-to-e2-small-and-add-2-postgresql-read-replicas) | 2026-12-07 | Downsize DB VMs to `e2-small` and move to 1 Primary + 2 Read Replicas (`3 × e2-small`) | Accepted & Implemented | +50% sustained DB CPU & RAM for read-heavy PostGIS workload at ~half the cost of `3 × e2-medium` |

---

## ADR-001: Disable PostgreSQL LLVM JIT for PostGIS OLTP Queries

- **Date:** 2026-12-07
- **Status:** Accepted & Implemented
- **Evidence & Artifacts:**
  - Load test runs: `docs/presentation/data/exp-a-fixed-1rep-v2/` (JIT ON) vs. `docs/presentation/data/exp-a-fixed-1rep-jitoff/` (JIT OFF)
  - Cloud Monitoring VM CPU data: `docs/presentation/data/gcp_vm_cpu.json`
  - Visual comparison: `docs/presentation/charts/chart1_jit_impact.png`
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
  - Load test runs: `docs/presentation/data/exp-a-fixed-240u/`, `docs/presentation/data/exp-b-hpa-240u/`
  - Cloud Monitoring VM CPU data: `docs/presentation/data/gcp_vm_cpu.json` (`sem-locust-exp-b-hpa-240u` hitting `1.025` vCPU)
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
- **Status:** Accepted & Implemented
- **Evidence & Artifacts:**
  - Workload profile: `load-tests/locustfile.py` (heavy read skew: spatial `GET /events`, `GET /events/:id`, `GET /categories`, `GET /me/notifications`)
  - Prior DB saturation measurements: `docs/presentation/data/gcp_vm_cpu.json` (`sem-db` reaching `0.89–1.28 vCPU` at 240 users / 690.5 RPS even with `jit = off`)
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

### Trade-offs & Known Limitations
- **Eventual Consistency (Replication Lag):** Asynchronous streaming replication typically lags by a few milliseconds; lag-tolerant read endpoints accept this trade-off while transactional and auth flows stay on the primary.
- **No Automatic Primary Failover:** Native physical streaming replication provides horizontal read scaling and hot standbys, not automated leader election. Primary failure requires manual promotion (`pg_ctl promote`) unless an HA manager (e.g., Patroni + etcd) is added in future work.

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
