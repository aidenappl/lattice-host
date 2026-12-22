# Lattice worker golden image: Ubuntu 24.04 LTS on Hyper-V Gen 2 (APL-928).
#
# Run on the Hyper-V host, as an administrator, from this folder:
#   packer init .
#   packer build -var "switch_name=External" .
# then register the result:
#   lattice-host image import output\ubuntu-2404\Virtual Hard Disks\ubuntu-2404.vhdx --name ubuntu-2404
#
# Nothing secret is baked in: the runner is installed but not enrolled, and
# the build user's password is removed before the image is captured.

packer {
  required_plugins {
    hyperv = {
      source  = "github.com/hashicorp/hyperv"
      version = ">= 1.1.4"
    }
  }
}

variable "iso_url" {
  type    = string
  default = "https://releases.ubuntu.com/24.04/ubuntu-24.04.3-live-server-amd64.iso"
}

# Check against https://releases.ubuntu.com/24.04/SHA256SUMS when bumping.
variable "iso_checksum" {
  type    = string
  default = "file:https://releases.ubuntu.com/24.04/SHA256SUMS"
}

variable "switch_name" {
  type        = string
  description = "Hyper-V switch with internet access (the build downloads packages)."
}

variable "disk_gb" {
  type    = number
  default = 16
}

# Throwaway password for the build user, used only while Packer connects;
# provision.sh locks the account before capture.
variable "build_password" {
  type      = string
  default   = "packer-build-only"
  sensitive = true
}

variable "runner_ref" {
  type        = string
  default     = "latest"
  description = "lattice-runner tag to build, or latest."
}

locals {
  version = formatdate("YYYY.MM.DD", timestamp())
}

source "hyperv-iso" "ubuntu-2404" {
  vm_name               = "ubuntu-2404"
  generation            = 2
  enable_secure_boot    = true
  secure_boot_template  = "MicrosoftUEFICertificateAuthority"
  cpus                  = 2
  memory                = 4096
  enable_dynamic_memory = false
  disk_size             = var.disk_gb * 1024
  disk_block_size       = 1
  switch_name           = var.switch_name
  iso_url               = var.iso_url
  iso_checksum          = var.iso_checksum
  http_directory        = "http"
  # GRUB on the live ISO waits 30 s at its menu; on a Gen 2 VM booting from
  # DVD it can take more than 5 s to appear, and a keystroke typed before
  # that is lost (the installer then starts without autoinstall).
  boot_wait             = "15s"
  boot_command = [
    "e<wait><down><down><down><end>",
    " autoinstall ds='nocloud;s=http://{{ .HTTPIP }}:{{ .HTTPPort }}/'",
    "<F10>"
  ]
  communicator           = "ssh"
  ssh_username           = "packer"
  ssh_password           = var.build_password
  ssh_timeout            = "30m"
  shutdown_command       = "sudo shutdown -P now"
  output_directory       = "output/ubuntu-2404"
  skip_export            = false
  headless               = true
}

build {
  sources = ["source.hyperv-iso.ubuntu-2404"]

  provisioner "shell" {
    execute_command = "echo '${var.build_password}' | sudo -S -E bash '{{ .Path }}'"
    environment_vars = ["RUNNER_REF=${var.runner_ref}", "IMAGE_VERSION=${local.version}"]
    scripts          = ["scripts/provision.sh", "scripts/cleanup.sh"]
    expect_disconnect = true
  }

  post-processor "manifest" {
    output     = "output/packer-manifest.json"
    strip_path = false
    custom_data = {
      name    = "ubuntu-2404"
      os      = "Ubuntu 24.04 LTS"
      version = local.version
    }
  }
}
