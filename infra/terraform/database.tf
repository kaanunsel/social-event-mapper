resource "google_compute_address" "db_internal_ip" {
  name         = "sem-db-internal-ip"
  subnetwork   = google_compute_subnetwork.main.id
  address_type = "INTERNAL"
  address      = "10.10.0.10"
  region       = var.region
}

resource "google_compute_address" "db_replica_internal_ip" {
  count        = var.db_replica_count
  name         = "sem-db-replica-${count.index + 1}-internal-ip"
  subnetwork   = google_compute_subnetwork.main.id
  address_type = "INTERNAL"
  address      = "10.10.0.${11 + count.index}"
  region       = var.region
}

resource "google_compute_firewall" "allow_db_ingress" {
  name    = "sem-allow-db-ingress"
  network = google_compute_network.vpc.id

  allow {
    protocol = "tcp"
    ports    = ["5432"]
  }

  source_ranges = [
    "10.10.0.0/20",
    "10.20.0.0/16",
  ]
  target_tags = ["sem-db"]
}

resource "google_compute_instance" "db" {
  name         = "sem-db"
  machine_type = var.db_primary_machine_type
  zone         = var.zone
  tags         = ["iap-ssh", "sem-db", "sem-db-primary"]

  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = var.db_disk_size_gb
      type  = "pd-balanced"
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.main.id
    network_ip = google_compute_address.db_internal_ip.address
  }

  service_account {
    email  = google_service_account.db_vm.email
    scopes = ["cloud-platform"]
  }

  metadata_startup_script = templatefile("${path.module}/scripts/db-startup.sh", {
    project_id                        = var.project_id
    db_password_secret_id             = google_secret_manager_secret.db_password.secret_id
    db_replication_password_secret_id = google_secret_manager_secret.db_replication_password.secret_id
    replica_count                     = var.db_replica_count
  })

  allow_stopping_for_update = true

  lifecycle {
    ignore_changes = [metadata_startup_script]
  }

  depends_on = [
    google_compute_router_nat.nat,
    google_secret_manager_secret_version.db_password,
    google_secret_manager_secret_version.db_replication_password,
    google_secret_manager_secret_iam_member.db_vm_read_password,
    google_secret_manager_secret_iam_member.db_vm_read_replication_password,
  ]
}

resource "google_compute_instance" "db_replica" {
  count        = var.db_replica_count
  name         = "sem-db-replica-${count.index + 1}"
  machine_type = var.db_replica_machine_type
  zone         = var.zone
  tags         = ["iap-ssh", "sem-db", "sem-db-replica"]

  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = var.db_disk_size_gb
      type  = "pd-balanced"
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.main.id
    network_ip = google_compute_address.db_replica_internal_ip[count.index].address
  }

  service_account {
    email  = google_service_account.db_vm.email
    scopes = ["cloud-platform"]
  }

  metadata_startup_script = templatefile("${path.module}/scripts/db-replica-startup.sh", {
    project_id                        = var.project_id
    primary_ip                        = google_compute_address.db_internal_ip.address
    replica_index                     = count.index + 1
    db_password_secret_id             = google_secret_manager_secret.db_password.secret_id
    db_replication_password_secret_id = google_secret_manager_secret.db_replication_password.secret_id
  })

  allow_stopping_for_update = true

  lifecycle {
    ignore_changes = [metadata_startup_script]
  }

  depends_on = [
    google_compute_instance.db,
    google_compute_router_nat.nat,
    google_secret_manager_secret_version.db_password,
    google_secret_manager_secret_version.db_replication_password,
    google_secret_manager_secret_iam_member.db_vm_read_password,
    google_secret_manager_secret_iam_member.db_vm_read_replication_password,
  ]
}
