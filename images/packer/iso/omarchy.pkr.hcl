// The ISO mode of images/build.py, for a catalog entry with "iso": Omarchy has no cloud image, so its pinned
// release ISO installs the system from a `cidata` drive (upstream's unattended install), and the template contract
// is then added over SSH. build.py passes every variable through PKR_VAR_*. The login exists for this build only.
packer {
  required_plugins {
    proxmox = {
      version = "1.2.4"
      source  = "github.com/hashicorp/proxmox"
    }
  }
}

variable "proxmox_url" { type = string }
variable "token_id" { type = string }
variable "token_secret" {
  type      = string
  sensitive = true
}
variable "node" { type = string }
variable "vmid" { type = number }
variable "name" { type = string }
variable "storage" { type = string }
variable "iso_storage" { type = string }
variable "iso_file" { type = string }
variable "bridge" { type = string }
variable "vlan" { type = number }
variable "build_ip" { type = string }
variable "build_mac" { type = string }
variable "build_gateway" { type = string }
variable "nameserver" { type = string }
variable "ssh_private_key_file" { type = string }
variable "ssh_public_key" { type = string }
variable "build_password" {
  type      = string
  sensitive = true
}
variable "build_password_hash" {
  type      = string
  sensitive = true
}

source "proxmox-iso" "omarchy" {
  proxmox_url              = var.proxmox_url
  username                 = var.token_id
  token                    = var.token_secret
  insecure_skip_tls_verify = false
  node                     = var.node
  vm_id                    = var.vmid
  vm_name                  = var.name
  template_name            = var.name
  template_description     = "ProxCloud OS template, see images/README.md"
  // No `tags` here: Proxmox checks the tags of a create on /vms/<id>, before the VM is in the pool, and the build
  // token has rights in the pool alone. build.py writes them when Packer is done.
  pool                     = "pc-templates"
  // The size of upstream's own example VM. It is the build VM only: a server gets its flavor's cores and memory.
  cores                    = 4
  memory                   = 8192
  cpu_type                 = "host"
  os                       = "l26"
  scsi_controller          = "virtio-scsi-single"
  // SeaBIOS, the default machine type, `vga: std` and a serial port, as on every other template: the installer
  // has a BIOS path, and a server made from this template needs no setting of its own.
  serials                  = ["socket"]
  // The agent is not in the system until the provisioners ran; build.py turns the flag on afterwards. Without
  // the flag Packer stops the VM with the ACPI power key, which base-omarchy.sh makes the guest obey.
  qemu_agent               = false
  cloud_init               = true
  cloud_init_storage_pool  = var.storage
  // No package upgrade by cloud-init on a server's first boot: Omarchy refuses an upgrade that does not come
  // from its own updater.
  cloud_init_disable_upgrade_packages = true
  task_timeout             = "15m"
  // Disk first: the empty disk falls through to the ISO once, and the installed system boots ever after.
  boot                     = "order=scsi0;ide2"

  vga {
    type = "std"
  }

  // 40 GiB: BUILD_DISK_GIB_BY_OS in build.py and the partition table in user_configuration.json say the same.
  disks {
    type         = "scsi"
    storage_pool = var.storage
    disk_size    = "40G"
    discard      = true
  }

  // build.py downloaded it through Proxmox, which checked the pinned SHA256.
  boot_iso {
    type     = "ide"
    index    = "2"
    iso_file = var.iso_file
    unmount  = true
  }

  // The installer's answers. Packer makes this ISO on the runner, uploads it, and deletes it from the store when
  // the build ends, whether it succeeded or not.
  additional_iso_files {
    type             = "ide"
    index            = "3"
    iso_storage_pool = var.iso_storage
    unmount          = true
    cd_label         = "cidata"
    cd_content = {
      "user_configuration.json" = file("${path.root}/user_configuration.json")
      "user_credentials.json" = jsonencode({
        root_enc_password = var.build_password_hash
        users = [{
          enc_password = var.build_password_hash
          groups       = []
          sudo         = true
          username     = "omarchy"
        }]
      })
      "authorized_keys" = "${var.ssh_public_key}\n"
      // The installed system knows DHCP only, and the installer reads no network answer. The live ISO's own
      // cloud-init (Arch's releng profile) reads this drive as NoCloud: it gives the live system the build
      // address, and its watcher puts a static NetworkManager profile, bound to the build MAC, into the target
      // once the installer's "Installing Arch + Omarchy" phase is done. base-omarchy.sh deletes the profile.
      "meta-data" = "instance-id: proxcloud-build-${var.vmid}\n"
      "network-config" = jsonencode({
        version = 2
        ethernets = {
          build = {
            match       = { macaddress = lower(var.build_mac) }
            addresses   = [var.build_ip]
            routes      = [{ to = "default", via = var.build_gateway }]
            nameservers = { addresses = [var.nameserver] }
          }
        }
      })
      "user-data" = format("#cloud-config\n%s", jsonencode({
        users = []
        write_files = [
          {
            path        = "/run/proxcloud/build.nmconnection"
            permissions = "0600"
            content     = <<-NM
              [connection]
              id=proxcloud-build
              type=ethernet
              autoconnect-priority=100

              [ethernet]
              mac-address=${var.build_mac}

              [ipv4]
              method=manual
              address1=${var.build_ip},${var.build_gateway}
              dns=${var.nameserver};

              [ipv6]
              method=disabled
            NM
          },
          {
            path        = "/run/proxcloud/target-net"
            permissions = "0755"
            content     = <<-SH
              #!/bin/sh
              i=0
              while [ $i -lt 3600 ]; do
                if python3 -c 'import json, sys; s = json.load(open("/run/omarchy-install/state.json")); sys.exit(not any(p.get("name") == "Installing Arch + Omarchy" and p.get("status") == "ok" for p in s.get("phases", [])))' 2>/dev/null && mountpoint -q /mnt; then
                  exec install -D -m 0600 /run/proxcloud/build.nmconnection /mnt/etc/NetworkManager/system-connections/proxcloud-build.nmconnection
                fi
                i=$((i + 1))
                sleep 1
              done
              exit 1
            SH
          },
        ]
        runcmd = [["systemd-run", "--unit=proxcloud-build-net", "/bin/sh", "/run/proxcloud/target-net"]]
      }))
    }
  }

  // The fixed MAC binds the build's static profile (cidata above) to this NIC, so no clone ever uses it.
  network_adapters {
    model       = "virtio"
    bridge      = var.bridge
    vlan_tag    = var.vlan == 0 ? "" : format("%d", var.vlan)
    mac_address = var.build_mac
  }

  ssh_username         = "omarchy"
  ssh_private_key_file = var.ssh_private_key_file
  ssh_host             = split("/", var.build_ip)[0]
  ssh_timeout          = "45m"
  // The live installer answers on the same address first and refuses this login. Packer gives up after ten
  // refusals unless told otherwise; ssh_timeout is the bound.
  ssh_handshake_attempts = 1000
}

build {
  sources = ["source.proxmox-iso.omarchy"]

  // The installed user's sudo asks for the password. The first script ends that: it locks the password and
  // gives the user the password-free sudo of a cloud image's default user.
  provisioner "shell" {
    execute_command = "echo '${var.build_password}' | sudo -S -p '' sh -eu {{ .Path }}"
    scripts         = ["${path.root}/../scripts/base-omarchy.sh"]
  }

  provisioner "shell" {
    execute_command = "sudo -n sh -eu {{ .Path }}"
    scripts         = ["${path.root}/../scripts/desktop-check.sh", "${path.root}/../scripts/cleanup.sh"]
  }
}
