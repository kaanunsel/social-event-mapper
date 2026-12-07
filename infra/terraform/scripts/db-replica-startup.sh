#!/usr/bin/env bash
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive

# Install PostgreSQL, PostGIS, and Google Cloud Ops Agent prerequisites
apt-get update -y
apt-get install -y postgresql postgis curl gnupg lsb-release

# Detect installed PostgreSQL major version
PG_VERSION=$(ls /etc/postgresql | sort -V | tail -n 1)
PG_CONF_DIR="/etc/postgresql/$${PG_VERSION}/main"
PG_DATA_DIR="/var/lib/postgresql/$${PG_VERSION}/main"
SLOT_NAME="replica_${replica_index}"

# Write idempotent PostgreSQL hot standby tuning for e2-small (2 GiB RAM)
mkdir -p "$${PG_CONF_DIR}/conf.d"
cat <<'EOF' > "$${PG_CONF_DIR}/conf.d/99-sem-replica.conf"
listen_addresses = '*'
max_connections = 150
shared_buffers = 512MB
effective_cache_size = 1GB
work_mem = 4MB
maintenance_work_mem = 128MB
jit = off

# Hot standby settings
hot_standby = on
hot_standby_feedback = on
max_standby_streaming_delay = 30s
EOF

# Allow read connections from VPC primary and GKE pod subnets
if ! grep -q "10.10.0.0/20" "$${PG_CONF_DIR}/pg_hba.conf"; then
  cat <<'EOF' >> "$${PG_CONF_DIR}/pg_hba.conf"
host    all             all             10.10.0.0/20            scram-sha-256
host    all             all             10.20.0.0/16            scram-sha-256
EOF
fi

# Fetch DB and replication passwords from Secret Manager
DB_PASSWORD=$(gcloud secrets versions access latest --secret="${db_password_secret_id}" --project="${project_id}")
REPL_PASSWORD=$(gcloud secrets versions access latest --secret="${db_replication_password_secret_id}" --project="${project_id}")

# Bootstrap standby data directory from primary only on initial provisioning
if [ ! -f "$${PG_DATA_DIR}/standby.signal" ]; then
  systemctl stop postgresql

  # Wait until primary accepts replication connections (up to 5 minutes)
  READY=0
  for attempt in $(seq 1 60); do
    if su - postgres -c "PGPASSWORD='$${REPL_PASSWORD}' psql 'host=${primary_ip} port=5432 user=replicator replication=true' -c 'IDENTIFY_SYSTEM'" >/dev/null 2>&1; then
      READY=1
      break
    fi
    echo "Waiting for primary ${primary_ip}:5432 replication endpoint (attempt $${attempt}/60)..."
    sleep 5
  done

  if [ "$${READY}" -ne 1 ]; then
    echo "Primary ${primary_ip}:5432 did not become ready for replication in time" >&2
    exit 1
  fi

  rm -rf "$${PG_DATA_DIR:?}"/*
  su - postgres -c "PGPASSWORD='$${REPL_PASSWORD}' pg_basebackup \
    -h '${primary_ip}' \
    -p 5432 \
    -U replicator \
    -D '$${PG_DATA_DIR}' \
    -Fp -Xs -P -R \
    -S '$${SLOT_NAME}'"

  chown -R postgres:postgres "$${PG_DATA_DIR}"
  chmod 700 "$${PG_DATA_DIR}"
fi

systemctl enable postgresql
systemctl restart postgresql

# Install and configure Google Cloud Ops Agent if not already installed
if ! dpkg -s google-cloud-ops-agent >/dev/null 2>&1; then
  curl -sSO https://dl.google.com/cloudagents/add-google-cloud-ops-agent-repo.sh
  bash add-google-cloud-ops-agent-repo.sh --also-install
  rm -f add-google-cloud-ops-agent-repo.sh
fi

cat <<EOF > /etc/google-cloud-ops-agent/config.yaml
logging:
  receivers:
    postgresql_log:
      type: postgresql_general
      include_paths:
        - /var/log/postgresql/postgresql-*.log
  service:
    pipelines:
      postgresql:
        receivers: [postgresql_log]
metrics:
  receivers:
    postgresql:
      type: postgresql
      endpoint: 127.0.0.1:5432
      username: postgres
      password: "$${DB_PASSWORD}"
      databases:
        - sem
  service:
    pipelines:
      postgresql:
        receivers: [postgresql]
EOF

systemctl restart google-cloud-ops-agent
