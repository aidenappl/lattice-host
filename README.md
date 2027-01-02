# lattice-host

Lattice agent for Windows Server / Hyper-V parent hosts: reports inventory, metrics, health, Windows Update state and Hyper-V capacity to Lattice.

> **appleby.cloud** · Go Windows service · read-only by default, Hyper-V VM writes opt-in (APL-921)

---

## Overview

`lattice-host` runs as the `LatticeHost` Windows service on a Hyper-V host. It dials out to lattice-api over a WebSocket and sends:

- **metrics** every 15 s: hypervisor CPU, memory, disks, NICs, virtual switches, per-VM CPU/memory/disk/NIC
- **capacity** every 60 s: VMs (with their Lattice VM id from Notes, and for every VM its guest IPs and MACs from one `Get-VMNetworkAdapter` call), volumes, switches, images (registered with `lattice-host image import`; rebuilt monthly by Lattice with `image_build` (module `images.build`, runs the embedded `images/ubuntu-2404/build.ps1`); see AGENTS.md "Golden image")
- **inventory** at start, hourly and on change: hardware, firmware, disks, NICs, OS, Hyper-V settings
- **health** every 15 min: disk health and wear, WHEA, unexpected shutdowns, NTFS/disk errors, VSS writers, time drift, Hyper-V services, VM heartbeats, checkpoint age, storage overprovisioning, certificates
- **updates** every 6 h: pending Windows updates and history, pending reboot, licence (eval expiry, rearms left), Defender

By default it changes nothing on the host. With `hyperv` in `writable_modules` (set on the host in `host.yaml`) it also builds and manages Lattice worker VMs: create from a golden image with a NoCloud seed, start, stop, resize, delete and serial console, only ever on VMs marked `lattice-vm:<id>`, and adopt or release an existing VM (`vm_adopt` / `vm_release`, APL-1369), which adds or removes that marker in its Notes and changes nothing else. Likewise `windows.updates`, `windows.licence` and `windows.reboot` enable installing Windows updates, rearming an evaluation licence and a planned reboot, each step sent by Lattice's patch flow, `images.build` lets Lattice rebuild the golden image on the host (`image_build`, progress streamed while it runs), and `agent.update` lets Lattice upgrade the agent itself (`host_update`: download a release, verify its checksum, swap, restart, roll back if the new version doesn't connect within 5 min). Anything not listed is refused (`module_not_writable`).

## Role in the appleby.cloud ecosystem

Part of **Lattice**: lattice-api enrols the host and stores what it reports, lattice-web shows it on the Servers pages, and lattice-runner runs inside the Linux VMs. The wire contract is `protocol/` here and `socket/host_protocol.go` in lattice-api.

## Tech stack

Go 1.26 (cross-compiled for Windows, no cgo), gorilla/websocket, golang.org/x/sys/windows (PDH, DPAPI, service manager), yaml.v3, Windows PowerShell 5.1 for CIM, Hyper-V and the Windows Update Agent API.

## Getting started

### Prerequisites

- Windows Server 2019+ with the Hyper-V role, an administrator PowerShell
- A join token from Lattice > Servers (single use, 30 minutes)
- For development: Go 1.26 on any OS

### Setup

Use the installer from Lattice > Servers, or by hand:

```powershell
lattice-host.exe join --api https://lattice-api.appleby.cloud --token <join token>
lattice-host.exe service install          # the service, plus the SYSTEM maintenance task LatticeHostMaint
lattice-host.exe collect --once --json   # check every collector
```

The service account needs **Hyper-V Administrators**, **Performance Monitor Users** and **Event Log Readers**; see AGENTS.md, "Service account and rights". It is not an administrator, so the steps that need one (searching and installing Windows updates, rearming the licence, scheduling a reboot) go to the `LatticeHostMaint` scheduled task, which runs one fixed action as SYSTEM per request. On a host whose service was installed before the task existed, run `lattice-host.exe service install-helper` once as an administrator. Lattice shows whether it is there (`maint_helper` on the server).

Threat model: a compromised agent can only *request* those fixed, strictly validated actions. It cannot change what runs as SYSTEM: the task runs a separate copy of the binary in `C:\Program Files\Lattice Host Maint`, which only SYSTEM and Administrators can write (the service's own exe is writable by the service account so it can update itself, so the task never runs it), the helper checks its location and ACLs before every request, and it updates its copy only to a newer release it downloads and verifies itself.

## Development

| Command | What it does |
|---------|--------------|
| `dev test` | Unit tests (fakes replace PowerShell and PDH, so they run on macOS/Linux) |
| `dev vet` | `go vet` for this OS and for Windows |
| `dev build` | Build `bin/lattice-host_windows_amd64.exe` |
| `dev check` | gofmt, both vets and tests |
| `dev run` | `collect --once --json` on this machine (errors off Windows; shows the shape) |

## Project structure

```
main.go       CLI (join, service, run, collect, version)
env/          host.yaml and paths
protocol/     wire contract with lattice-api
client/       join + outbound WebSocket
agent/        schedule and command handling
hyperv/       vm_* write commands (opt-in module)
winops/       updates_install, licence_rearm, host_reboot (opt-in modules); the helper's action table
maint/        the SYSTEM maintenance helper: task definition, request/result files, runner choice
imagebuild/   image_build: runs the embedded golden-image build (opt-in module images.build)
console/      VM serial console capture
seed/         NoCloud seed ISO writer
diskconv/     qcow2 → VHD for `image convert` (no qemu-img on the host)
imagestore/   golden image registry (image import/list/verify)
images/       golden-image build (build.ps1, from Ubuntu's cloud image; embedded in the binary for image_build) + cloud-init seed templates for worker VMs
collectors/   capacity, metrics, inventory, health, updates (+ testdata fixtures)
ps/ pdh/      PowerShell executor and PDH sampler interfaces
secret/       DPAPI-sealed host token
service/      Windows service
selfupdate/   host_update: agent self-update with rollback (opt-in module agent.update)
```

## Deployment

Every push to `main` cuts the next patch release with `lattice-host_windows_amd64.exe` and its `.sha256`, which lattice-api's `/install/host` installs and `host_update` upgrades to. `[release-minor]` or `[release-major]` in a commit message bumps further.

## Contributing & further reading

- [AGENTS.md](AGENTS.md): architecture, collectors, thresholds, rights, guardrails
- [lattice-api](https://github.com/aidenappl/lattice-api), [lattice-web](https://github.com/aidenappl/lattice-web), [lattice-runner](https://github.com/aidenappl/lattice-runner)
- Nexus project APL-921
