variable "region" {
  type    = string
  default = "ca-central-1"
}

variable "thing_name" {
  type        = string
  default     = "garage-door-1"
  description = "IoT thing name. It's also the only MQTT client ID the device certificate may use."
}

variable "topic_prefix" {
  type        = string
  default     = "garage/door-1"
  description = "MQTT topics for this door: <prefix>/commands (cloud -> Pi) and <prefix>/acks (Pi -> cloud)."
}

variable "device_csr_file" {
  type        = string
  default     = "device/garage-door-1.csr"
  description = <<-EOT
    The Pi's certificate signing request, relative to infra/main. The private
    key it was made from never leaves the Pi; scripts/iot-provision.sh fetches
    the CSR. The file is gitignored.
  EOT
}
