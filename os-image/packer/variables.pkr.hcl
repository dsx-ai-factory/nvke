# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

variable "architecture" {
  type        = string
  description = "Target guest architecture selected by the external build plan."

  validation {
    condition     = contains(["amd64", "arm64"], var.architecture)
    error_message = "The architecture value must be amd64 or arm64."
  }
}

variable "ubuntu_series" {
  type        = string
  description = "Ubuntu series of the installer ISO, e.g. 26.04. Gates release-specific packages."

  validation {
    condition     = contains(["24.04", "26.04"], var.ubuntu_series)
    error_message = "The ubuntu_series value must be 24.04 or 26.04."
  }
}

variable "capture_apt_acquisitions" {
  type        = bool
  default     = false
  description = "Retain autoinstall APT archives and export their metadata/byte capture in the variant output directory beside the image. This is not a full closure or authenticated acquisition receipt."
}

variable "material_manifest" {
  type        = string
  description = "Absolute path to the caller-authenticated material manifest. Materials are staged in its sibling materials directory."

  validation {
    condition     = startswith(var.material_manifest, "/") && can(file(var.material_manifest))
    error_message = "The material_manifest value must name an existing absolute file."
  }

  validation {
    condition = try(
      jsondecode(file(var.material_manifest)).schemaVersion == "nvke.nvidia.com/os-image-materials/v1",
      false,
    )
    error_message = "The material manifest must use schemaVersion nvke.nvidia.com/os-image-materials/v1."
  }

  validation {
    condition = try(
      length([
        for material in jsondecode(file(var.material_manifest)).materials : material
        if material.binding == "installer-iso" && material.path == "materials/installer-iso"
      ]) == 1 &&
      length([
        for material in jsondecode(file(var.material_manifest)).materials : material
        if material.binding == "image-inputs" && material.path == "materials/image-inputs"
      ]) == 1 &&
      length([
        for material in jsondecode(file(var.material_manifest)).materials : material
        if material.binding == "installer-iso" && material.kind == "disk-image" && material.path == "materials/installer-iso" && contains(["amd64", "arm64"], material.architecture) && can(regex("^sha256:[0-9a-f]{64}$", material.digest))
      ]) == 1 &&
      length([
        for material in jsondecode(file(var.material_manifest)).materials : material
        if material.binding == "image-inputs" && material.kind == "archive" && material.path == "materials/image-inputs" && contains(["amd64", "arm64"], material.architecture) && can(regex("^sha256:[0-9a-f]{64}$", material.digest))
      ]) == 1 &&
      [
        for material in jsondecode(file(var.material_manifest)).materials : material.architecture
        if material.binding == "installer-iso" && material.path == "materials/installer-iso"
        ][0] == [
        for material in jsondecode(file(var.material_manifest)).materials : material.architecture
        if material.binding == "image-inputs" && material.path == "materials/image-inputs"
      ][0],
      false,
    )
    error_message = "The material manifest must contain one installer-iso and one image-inputs record with matching amd64 or arm64 architecture and lowercase sha256 digests."
  }
}

variable "output_directory" {
  type        = string
  description = "Absolute caller-owned parent directory for image outputs and build logs."

  validation {
    condition     = startswith(var.output_directory, "/") && abspath(var.output_directory) == var.output_directory
    error_message = "The output_directory value must be a clean absolute path without dot segments."
  }
}

variable "build_log_directory" {
  type        = string
  default     = ""
  description = "Optional absolute directory for serial-console logs. Defaults to output_directory."

  validation {
    condition     = var.build_log_directory == "" || startswith(var.build_log_directory, "/")
    error_message = "The build_log_directory value must be empty or absolute."
  }
}

variable "ssh_private_key_file" {
  type        = string
  description = "Absolute path to the caller-owned private key used for Packer SSH."

  validation {
    condition     = startswith(var.ssh_private_key_file, "/") && fileexists(var.ssh_private_key_file)
    error_message = "The ssh_private_key_file value must name an existing absolute file."
  }
}

variable "ssh_public_key_file" {
  type        = string
  description = "Absolute path to the caller-owned public key injected by autoinstall for Packer SSH."

  validation {
    condition     = startswith(var.ssh_public_key_file, "/") && fileexists(var.ssh_public_key_file)
    error_message = "The ssh_public_key_file value must name an existing absolute file."
  }
}

variable "disk_size" {
  type        = string
  default     = "16G"
  description = "Build-time disk size shared by both variants, with headroom for the installer, FDE overhead and, on 26.04, the lock's kernel installed beside the installer's before the closure step removes it. The deployed disk grows on first boot."
}

variable "serial_console" {
  type        = string
  default     = ""
  description = "Serial console the INSTALLED system directs kernel output to. Empty selects the architecture default (ttyS0 on amd64, ttyAMA0 on arm64)."

  # A boundary, not a typo check: configure-console.sh writes this into a file
  # grub sources as shell, so anything accepted runs in the target. A bare tty
  # name rejects a quoted or chained payload before QEMU or the installer is
  # involved.
  validation {
    condition     = var.serial_console == "" || can(regex("^tty[A-Za-z0-9]+$", var.serial_console))
    error_message = "The serial_console value must be empty or a bare tty device name such as ttyS0, ttyS1 or ttyAMA0."
  }
}

variable "root_fs_label" {
  type        = string
  default     = "cloudimg-rootfs"
  description = "Filesystem label applied to the root volume for cloud-image discovery."

  validation {
    condition     = length(var.root_fs_label) > 0 && length(var.root_fs_label) <= 16
    error_message = "The root_fs_label value must contain 1 to 16 characters for ext4."
  }
}

variable "accelerator" {
  type        = string
  default     = "kvm"
  description = "QEMU accelerator: kvm or hvf for hardware virtualization, tcg for software emulation."

  validation {
    condition     = contains(["kvm", "hvf", "tcg"], var.accelerator)
    error_message = "The accelerator value must be kvm, hvf or tcg."
  }
}

variable "kernel_package" {
  type        = string
  default     = ""
  description = "Guest kernel package. Empty selects the architecture default (linux-nvidia on amd64, linux-nvidia-64k on arm64)."

  validation {
    condition     = var.kernel_package == "" || can(regex("^linux-[a-z0-9.-]+$", var.kernel_package))
    error_message = "The kernel_package value must be empty or a linux-* package name."
  }
}

variable "cpu_model" {
  type        = string
  default     = "host"
  description = "QEMU CPU model. Use host with KVM and max with TCG emulation."
}

variable "guest_memory_mib" {
  type        = number
  default     = 8192
  description = "Guest memory in MiB. 1024 is a schema floor, not a supported installer sizing recommendation; the default is 8192."

  validation {
    condition     = var.guest_memory_mib >= 1024 && floor(var.guest_memory_mib) == var.guest_memory_mib
    error_message = "The guest_memory_mib value must be an integer of at least 1024."
  }
}

variable "cpus" {
  type        = number
  default     = 4
  description = "Guest vCPU count."

  validation {
    condition     = var.cpus >= 1
    error_message = "The cpus value must be at least 1."
  }
}

variable "ssh_timeout" {
  type        = string
  default     = "60m"
  description = "Maximum time Packer waits for the complete installer run and reboot before SSH becomes available."
}

variable "boot_wait" {
  type        = string
  default     = "5s"
  description = "Delay before Packer types the autoinstall boot command into the patched ISO's extended GRUB window."
}

variable "luks_passphrase" {
  type        = string
  default     = "changeit"
  sensitive   = true
  description = "FDE-only bootstrap passphrase used during encrypted image construction; ignored by the non-FDE build."
}

# Make supplies the discovered pair. Direct Packer callers provide both paths.
variable "efi_firmware_code" {
  type        = string
  description = "UEFI firmware code blob."

  validation {
    condition     = length(var.efi_firmware_code) > 0
    error_message = "The firmware code path must not be empty."
  }
}

variable "efi_firmware_vars" {
  type        = string
  description = "Matching UEFI firmware variables template."

  validation {
    condition     = length(var.efi_firmware_vars) > 0
    error_message = "The firmware variables path must not be empty."
  }
}

variable "ubuntu_snapshot" {
  type        = string
  default     = "20261119T000000Z"
  description = "snapshot.ubuntu.com snapshot ID (YYYYMMDDTHHMMSSZ) the installer and provisioning take every Ubuntu package from: the one place the build pins Ubuntu (#2206)."

  validation {
    condition     = can(regex("^[0-9]{8}T[0-9]{6}Z$", var.ubuntu_snapshot))
    error_message = "The ubuntu_snapshot value must be a snapshot ID such as 20261119T000000Z."
  }
}

variable "ubuntu_snapshot_base_url" {
  type        = string
  default     = "https://snapshot.ubuntu.com/ubuntu"
  description = "Base URL of the Ubuntu snapshot service, for a build network that reaches it through a mirror. One archive serves both architectures."

  validation {
    condition     = can(regex("^https?://[^ ]+[^/]$", var.ubuntu_snapshot_base_url))
    error_message = "The ubuntu_snapshot_base_url value must be an http(s) URL without a trailing slash."
  }
}

variable "ubuntu_source" {
  type        = string
  default     = "archive"
  description = "Where the installer and the installed system take Ubuntu packages from: archive, the live archive, or snapshot, the pinned ubuntu_snapshot (#2206). A release builds from the snapshot, so it is reproducible; an archive build is not, and it does not depend on snapshot.ubuntu.com."

  validation {
    condition     = contains(["snapshot", "archive"], var.ubuntu_source)
    error_message = "The ubuntu_source value must be snapshot or archive."
  }
}

# NVKR runs `packer build` on this project itself, not through the Makefile, and
# its image inputs carry no locked suite and no roots/<layout>. The default stays
# false so NVKR keeps the old path until its switch-over (phase 6 of #2677); the
# Makefile passes the value explicitly, so NVKE's own builds are on.
variable "install_from_suite" {
  type        = bool
  default     = false
  description = "Install the node's packages from the build's signed suite (#2211): provision.sh installs nvke-node-base and the kernel, bootloader and layout packages beside it, then removes everything else, and the installer installs only what it needs. The suite must hold the release lock's set, so fetch-artifacts.sh has to run with PUBLISH_LOCKED=1; the Makefile's INSTALL_FROM_SUITE (on by default) sets both. The default is false because NVKR runs Packer directly and stays on the previous path until it can supply the locked suite."
}

# The Makefile serves the suite from the host for the install
# (scripts/serve-installer-suite.py) and sets these three. Unset, the installer
# reads ubuntu_source as before.
variable "installer_suite_uri" {
  type        = string
  default     = ""
  description = "URI, as the guest sees it, of the build's signed suite served from the host during the install. Set, the installer reads that suite and nothing else (#2213); it needs install_from_suite, installer_suite and installer_suite_key_file."

  validation {
    condition     = var.installer_suite_uri == "" || can(regex("^http://[^ ]+/$", var.installer_suite_uri))
    error_message = "The installer_suite_uri value must be empty or an http URL ending in a slash."
  }
}

variable "installer_suite" {
  type        = string
  default     = ""
  description = "The suite's one dist, nvke-<version>, for installer_suite_uri."

  validation {
    condition     = var.installer_suite == "" || can(regex("^nvke-[A-Za-z0-9.+~_-]+$", var.installer_suite))
    error_message = "The installer_suite value must be empty or a suite name such as nvke-v0.1.0."
  }
}

variable "installer_suite_key_file" {
  type        = string
  default     = ""
  description = "Absolute path to the suite's ASCII-armored public key, which the installer's sources carry inline for installer_suite_uri."

  validation {
    condition     = var.installer_suite_key_file == "" || (startswith(var.installer_suite_key_file, "/") && fileexists(var.installer_suite_key_file))
    error_message = "The installer_suite_key_file value must be empty or name an existing absolute file."
  }
}
