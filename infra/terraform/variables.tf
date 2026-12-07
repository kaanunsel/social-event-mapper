variable "project_id" {
  description = "GCP project ID"
  type        = string
}

variable "region" {
  description = "Primary GCP region"
  type        = string
  default     = "europe-north2"
}

variable "zone" {
  description = "Primary GCP zone"
  type        = string
  default     = "europe-north2-a"
}

variable "scheduler_region" {
  description = "Cloud Scheduler region (Stockholm is not supported by Scheduler)"
  type        = string
  default     = "europe-west1"
}

variable "billing_account_id" {
  description = "GCP Billing Account ID (without billingAccounts/ prefix)"
  type        = string
}

variable "budget_amount" {
  description = "Monthly project budget alert threshold in billing account currency"
  type        = number
  default     = 5200
}

variable "budget_currency" {
  description = "Billing account currency code (must match the GCP billing account currency)"
  type        = string
  default     = "TRY"
}

variable "alert_email" {
  description = "Email address for budget and monitoring alerts"
  type        = string
}

variable "domain" {
  description = "Root domain name"
  type        = string
  default     = "socialeventmapper.com"
}

variable "db_primary_machine_type" {
  description = "Compute Engine machine type for the primary PostGIS VM"
  type        = string
  default     = "e2-small"
}

variable "db_replica_machine_type" {
  description = "Compute Engine machine type for PostGIS read replica VMs"
  type        = string
  default     = "e2-small"
}

variable "db_replica_count" {
  description = "Number of PostgreSQL streaming read replica VMs"
  type        = number
  default     = 2
}

variable "db_disk_size_gb" {
  description = "Boot/data disk size in GiB for each PostGIS VM"
  type        = number
  default     = 15
}
