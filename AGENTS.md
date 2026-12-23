# AGENTS.md — lattice-host

## What this repo is

`lattice-host` is the Lattice agent for **Windows Server / Hyper-V parent hosts** (Nexus project APL-921, phase 1 = APL-922). It runs as a Windows service, dials **out** to lattice-api over a WebSocket (`GET /ws/host`), and reports the host's inventory, metrics, health, Windows Update state and Hyper-V capacity. Lattice shows these on its **Servers** pages.

What it owns: collecting and shipping host data, the `lattice-host` CLI (join, service, run, collect) and its release binary.
What it does **not** own: anything Docker (`lattice-runner` runs inside the Linux VMs), the server-side protocol handling and storage (`lattice-api`, `socket/host_protocol.go`), and the install script: `lattice-api` owns `install/host.ps1` (served at `/install/host`); change it there, never here. Installs and re-installs go through it; routine upgrades go through `host_update` below.

**Read-only by default.** Out of the box it never changes the host. Write commands are refused with `host_job_status` failed `module_not_writable` unless their module is listed in `writable_modules` in `host.yaml`, which is empty by default and changed only by an operator on the host:

| Module | Commands | Status |
|--------|----------|--------|
| `hyperv` | `vm_create`, `vm_start`, `vm_stop`, `vm_resize`, `vm_delete`, `vm_console`, `vm_seed_detach` | built (APL-930) |
| `windows.updates` | `updates_install` | built (APL-931) |
| `windows.licence` | `licence_rearm` | built (APL-931) |
| `windows.reboot` | `host_reboot` | built (APL-931) |
| `agent.update` | `host_update` | built (APL-1024) |
| `images.build` | `image_build` | built (APL-928) |

There is no arbitrary-command endpoint, and there never will be.

## Stack & dependencies

- Go 1.26, a single static binary, cross-compiled `GOOS=windows GOARCH=amd64` (no cgo)
- `github.com/gorilla/websocket`: the outbound socket
- `golang.org/x/sys/windows`: PDH counters (syscalls into `pdh.dll`), DPAPI, the service control manager (`svc`, `svc/mgr`, `svc/eventlog`)
- `gopkg.in/yaml.v3`: `host.yaml`
- The seed ISO writer is our own (`seed/`): third-party Go ISO writers mangle names to ISO 9660 level 1, and cloud-init needs `user-data` / `meta-data` spelled exactly
- Windows PowerShell 5.1 (built into Windows Server): CIM/WMI, Hyper-V cmdlets, storage cmdlets, `w32tm`, `vssadmin`, the Windows Update Agent COM API
- No internal SDKs: lattice-host must run on a fresh host with nothing else installed

## Project structure

```
main.go            CLI: join, service install|uninstall|start|stop, run, collect --once --json, version
env/               host.yaml (api_url, writable_modules, intervals, build_dir), the agent dir, Version (set by -ldflags)
protocol/          the wire contract, mirroring lattice-api socket/host_protocol.go field for field
client/            join (POST /api/hosts/join) and the WebSocket with jittered reconnect
agent/             collection schedule, payload replay on reconnect, command handling (refresh / write / refuse)
winops/            windows.updates / windows.licence / windows.reboot: updates_install, licence_rearm, host_reboot
hyperv/            the hyperv module: vm_* commands, step journal, rollback; PowerShell in scripts.go
console/           COM1 capture per managed VM (named pipe → rolling buffer), secret redaction
seed/              NoCloud seed ISO writer (ISO 9660 + Joliet, label CIDATA), pure Go
diskconv/          qcow2 (Ubuntu cloud image) to fixed VHD, pure Go, for `image convert`
imagestore/        golden image registry: import (copy + sha256), list, verify, prune to 2 per name
images/ubuntu-2404/  build.ps1 + build/user-data.tmpl (golden-image build; embedded in the binary by images/embed.go), provision/cleanup scripts, cloud-init/ worker seed templates (images_test.go checks the seed contract and the build seed)
collectors/        capacity, metrics, inventory, health, updates; PowerShell scripts in scripts.go
  testdata/        PowerShell 5.1 output fixtures the tests replay
ps/                Executor interface, the real PowerShell executor, Fake, List[T] for PS's array quirk; FileRunner (RunFile: a .ps1 with streamed output lines)
pdh/               Sampler interface; native PDH on Windows, a stub elsewhere, Fake for tests
secret/            host token storage: DPAPI (machine scope) on Windows, a 0600 file elsewhere
service/           Windows service install/run (restart-on-failure recovery actions), RestartArmed; stubs off Windows
imagebuild/        images.build: image_build (extract the embedded build files, run build.ps1, stream progress, report)
selfupdate/        agent.update: host_update (download, verify, swap, restart via SCM recovery), pending-update marker, rollback
.github/workflows/ pr.yml (checks), release.yml (patch release on every push to main)
```

## Running, building & testing

| Command | What it does |
|---------|--------------|
| `dev test` | `go test ./...` (runs on macOS/Linux with stubs and fakes) |
| `dev vet` | `go vet` for this OS and for `GOOS=windows` |
| `dev build` | cross-builds `bin/lattice-host_windows_amd64.exe` |
| `dev check` | gofmt + both vets + tests |
| `dev run` | `collect --once --json` on this machine (off Windows every PowerShell collector reports an error; useful only to see the shape) |

On a host, as an administrator:

```powershell
lattice-host.exe join --api https://lattice-api.appleby.cloud --token <join token from Lattice > Servers>
lattice-host.exe service install            # creates LatticeHost and starts it (--no-start to skip)
lattice-host.exe collect --once --json      # every collector once, for tophatting; --only health,updates
```

The installer at `lattice-api` `/install/host` does the download, checksum, join and service install in one step.

## How code is written here

- Flat package-per-concern layout per `~/CLAUDE.md`; no `cmd/`, `internal/`, `pkg/`.
- **Every external call goes through an interface:** PowerShell/CIM/COM through `ps.Executor`, counters through `pdh.Sampler`. Collectors never call `exec` or syscalls directly. Tests replay `collectors/testdata/*.json` through `ps.Fake`.
- PowerShell scripts live in `collectors/scripts.go`. Each is read-only, prints one JSON document with `ConvertTo-Json -Depth 6 -Compress`, and formats dates itself as UTC ISO 8601 (`.ToUniversalTime().ToString('o')`), because PowerShell 5.1 renders `DateTime` as `/Date(...)/`.
- PowerShell 5.1 turns a one-element array into a bare object: decode every list with `ps.List[T]`.
- Scripts reach `powershell.exe -Command -` as **one stdin line** (`ps.StdinPayload`: the prelude and script base64-encoded, run through `Invoke-Expression` inside `try { … } catch { [Console]::Error.WriteLine($_); exit 1 }`). Raw multi-line stdin runs line by line, so a multi-line `[pscustomobject]@{ … }` never completes and prints nothing with exit 0: that emptied every inventory and capacity report up to v0.0.4 (APL-927). `-EncodedCommand` is avoided because of its 32K command-line limit.
- **Empty stdout is an error** (`powershell printed nothing`), except for list scripts that can legitimately find nothing: `ps.MayBeEmpty` (`vm_find`, `updates_search`, `vms_running`). A new script that ends in `@(...) | ConvertTo-Json` and may be empty must be added there; every other script must always print an object. `ps.Fake` follows the same rule.
- **Every script must parse.** `internal/pscheck` finds every `script*` string constant in the repo's Go files (collectors, winops, hyperv; the image build has no PowerShell) plus the `ps.StdinPayload` wrapper, and parses each with pwsh's `[System.Management.Automation.Language.Parser]::ParseInput`; any parse error, or a `function` named after a PowerShell keyword, fails the test. It skips without pwsh locally but **fails when `CI` is set**, and both workflows install a pinned, checksummed pwsh into `$RUNNER_TEMP` when the runner lacks one. Never name a helper after a keyword (`Try`, `Data`, `Filter`, …): `Try { … }` parses as a try block with no catch. v0.0.5's inventory died on exactly that; the helper is now `OrNull`.
- Script errors are logged as `ps.ErrSummary(stderr)`: up to three lines joined with " | ", skipping PowerShell's `+` source-echo and CategoryInfo trailers, so the position *and* the message ("At line:9 char:29 | The Try statement is missing its Catch or Finally block.") reach the log.
- `ps/executor_windows_test.go` runs real PowerShell on Windows; elsewhere `TestPowerShellSendsOneLineAndFailsOnEmpty` drives `PowerShell.JSON` through a stand-in executable.
- Scripts return **raw evidence**; Go decides statuses (health thresholds, licence parsing, classification) so the rules are unit-tested.
- A section a script can't read becomes `{error}` and the check reports `unknown`, never `ok`.
- Parameters reach PowerShell only through `ps.WithParams` (base64 JSON decoded into `$p`). Never format an API-supplied value into script text.
- Windows-only code sits in `*_windows.go` with an `*_other.go` stub, so `go test ./...` runs on the Mac and CI.
- Protocol changes: change `protocol/` and lattice-api `socket/host_protocol.go` together, and tell the other side first.

## Domain & architecture

**Enrolment.** An admin mints a single-use join token in Lattice (browser session only). `lattice-host join` posts `{join_token, hostname, os_family, os_version, hypervisor, agent_version}` to `/api/hosts/join` and receives `{server_id, host_token}` inside the responder envelope. The host token is long-lived; it is sealed with DPAPI (machine scope, fixed entropy) in `C:\ProgramData\Lattice\host-token.bin`, and `api_url` + `server_id` go to `host.yaml`.

**Socket.** `GET /ws/host` with `X-Host-Token`. The API pings every 25 s; the host drops the connection after 60 s of silence. Messages are capped at 1 MB. Reconnects back off exponentially from 1 s to 60 s with jitter (`client.Backoff`); a connection that lived 2 minutes resets the backoff. On every connect the host sends `host_registration`, then replays its latest inventory, capacity, health and updates.

**Schedule** (`host.yaml` `intervals`, defaults):

| Payload | When | Source |
|---------|------|--------|
| `host_metrics` | every 15 s | native PDH, plus the latest capacity snapshot for the VM list, volumes and total memory (no PowerShell) |
| `host_capacity` | every 60 s | `Get-VM`, `Get-VMHardDiskDrive`/`Get-VHD`, `Get-VMSwitch`, `Win32_Volume`, plus `images/*/manifest.json` |
| `host_inventory` | at start, hourly, and when the volume/switch set changes | CIM (`Win32_*`), `Get-PhysicalDisk`, `Get-NetAdapter`, `Get-VMHost`, registry |
| `host_health` | every 15 min | one PowerShell run for all checks (below) |
| `host_updates` | every 6 h and on `host_refresh` | WUA COM `Microsoft.Update.Session` (search + history only), reboot keys, `SoftwareLicensingProduct`/`Service`, `MSFT_MpComputerStatus` |

One PowerShell collector runs at a time (`agent.psMu`). Budget: under 1 % CPU and 100 MB; the agent reports its own CPU and private working set in `host_metrics.agent`.

**Metrics notes.** On a Hyper-V parent `\Processor` only sees the root partition, so CPU comes from `\Hyper-V Hypervisor Logical Processor(*)` (total, hypervisor run time, wait per dispatch) and parent CPU from the root virtual processors; `\Processor` is the fallback without the role. Per-VM CPU averages `\Hyper-V Hypervisor Virtual Processor(<vm>:Hv VP n)\% Guest Run Time`. VM disk counters are matched by VHD path (the counter instance is the path with `\` → `-`). Virtual NIC counters carry no MAC, so they're paired with the VM's adapters in order (exact for one adapter per VM). `host_reserve_mb` = total memory − memory assigned to VMs. Rate counters need two samples: the first metrics after start have zeros.

**Health checks** (`collectors/health.go`):

| Key | ok / warn / crit |
|-----|------------------|
| `disk.health` | `Get-PhysicalDisk` HealthStatus: Warning → warn, anything else not Healthy → crit |
| `disk.reliability` | uncorrected read/write errors → crit; wear ≥ 80 % or temperature within 5 °C of its max (60 °C if unknown) → warn |
| `hardware.whea` | WHEA-Logger in 7 days: fatal/error → crit, corrected → warn |
| `os.unexpected_shutdown` | Kernel-Power 41 / 6008 in 30 days → warn, within 24 h → crit |
| `disk.ntfs_events` | disk/NTFS events 7, 11, 51, 55, 98, 129, 153 in 7 days: 7, 55, 98 → crit, others → warn |
| `vss.writers` | any writer not Stable or with a last error → warn |
| `time.drift` | `w32tm /stripchart` offset > 1 s → warn, > 60 s → crit |
| `hyperv.services` | vmms not running or missing → crit, vmcompute not running → warn |
| `vm.integration` | a running VM's heartbeat not OK, or integration services needing an update → warn |
| `checkpoints.age` | oldest checkpoint > 7 days → warn, > 30 days → crit |
| `storage.overprovisioning` | dynamic VHD growth room on a volume > its free space → warn; also under 10 % free → crit |
| `certs.expiring` | LocalMachine\My certificate expiring within 30 days → warn, 7 days → crit |

**Updates.** `pending[].id` is the KB number (`KB5048654`), else the update id. `reboot_pending` comes from CBS `RebootPending`, `WindowsUpdate\Auto Update\RebootRequired` and `PendingFileRenameOperations`; the first time it's seen is kept in `state.json` (`reboot_pending_since`) until it clears. Licence: eval when the description says `TIMEBASED_EVAL`; `expires_at` = now + `GracePeriodRemaining`; `rearms_remaining` = min(`RemainingSkuReArmCount`, `RemainingWindowsReArmCount`). `hresult` is hex (`0x8024001E`).

**Commands from the API.** `host_refresh {what: inventory|health|updates|capacity}` queues an immediate collection. Everything in `protocol.CommandModule` answers `host_job_status` failed `module_not_writable` (with `detail.module`); unknown types answer `unknown_command`. `connected` is ignored.

**Hyper-V write commands (`hyperv/`, module `hyperv`).** Payloads are in `protocol/protocol.go` (mirrored by lattice-api). Every command reports `host_job_status` with the API's `job_id`: `running` per step, then `succeeded` (detail carries the result) or `failed` (`error` is a code: `module_not_writable`, `bad_request`, `vm_not_found`, `image_not_found`, `step_failed`, `vm_busy`; `detail.message` the redacted cause). One command per Lattice VM at a time (`vm_busy`).

- **Managed VMs only.** A VM is Lattice's when its Notes contain `lattice-vm:<id>` (whole word). Go resolves the Hyper-V id from that marker before any change, two VMs with one marker is an error, and the remove script checks the Notes again. Unmanaged VMs are never stopped, changed or deleted.
- **`vm_create`**, idempotent on `lattice_vm_id`, journalled in `jobs\vm-<id>.json` (paths, Hyper-V id, completed steps, the seed's SHA-256 but never the seed: it holds a join token). Steps: `clone_image` (full copy of `images\<image>\…vhdx` to `<storage>\lattice-vm-<id>\disk0.vhdx`; no differencing disks) → `resize_disk` (`Resize-VHD` to `disk_gb`) → `seed_iso` (`seed.iso`, rewritten on every retry so a fresh join token takes effect) → `new_vm` (Gen 2, Notes set in the same run) → `configure` (vCPUs, static memory = `ram_mb`, Secure Boot template MicrosoftUEFICertificateAuthority, static MAC, optional VLAN, seed DVD, COM1 → `\\.\pipe\lattice-vm-<id>`, automatic start with delay, stop action ShutDown) → `start`. A repeat resumes after the last completed step; a finished VM answers at once (one found without a journal is adopted). On failure the VM is kept (`keep_on_failure`, default true) so the API can offer Retry/Destroy; with `keep_on_failure: false` the completed steps are rolled back (VM removed, its files deleted, journal dropped).
- **`vm_start`**; **`vm_stop`**: guest shutdown, power-off after `timeout_s` (default 120) or at once with `force`; **`vm_resize`**: disk grows online (never shrinks); a CPU/RAM change stops the VM, applies, and starts it again if it was running, even when the change failed.
- **`vm_delete`**: power off, `Remove-VM`, then delete files only inside its own `lattice-vm-<id>` folder (disk, seed ISO); anything attached from elsewhere is left and listed in `detail.skipped_files`. Deleting a VM that is already gone succeeds.
- **`vm_seed_detach`** `{job_id, lattice_vm_id}`: removes the DVD drive holding the VM's `seed.iso` (works while running) and deletes the file, only from the VM's own `lattice-vm-<id>` folder; other ISOs stay. Idempotent. Detail `{removed_drives, deleted_iso}`.
- **`vm_console`**: the last `lines` (default 200, max 2000) of COM1 from a 256 KB rolling buffer per VM, ANSI stripped, credentials redacted (`token=…`, `--token …`, `password: …`, prefixed keys like `ljt_…`, JWTs, bearer tokens). Capture starts with `vm_create`/`vm_start` and follows the managed VMs in each capacity snapshot.

**Golden image (`images/ubuntu-2404/`, APL-928).** Built on a Hyper-V host by `build.ps1` from **Ubuntu's own cloud image**: no installer, no SSH, no GRUB typing, no KVP (the old Packer `hyperv-iso` build timed out on SSH twice on Sterling and was removed). The result: Ubuntu 24.04 LTS, Gen 2, Secure Boot template MicrosoftUEFICertificateAuthority, Docker CE, lattice-runner built from its latest release tag into `/opt/lattice-runner` with its systemd unit installed **but not enabled and with no `.env`** (the unit is byte-identical to lattice-runner `cmd/setup.go` `serviceTemplate`; a test checks this when the runner repo is checked out next to this one), Go (the runner's `update.sh` rebuilds from source), `linux-tools-virtual`/`linux-cloud-tools-virtual` (its `hv-kvp-daemon` reports the guest IP to the host; `hyperv-daemons` is Debian's name and does not exist on Ubuntu 24.04), cloud-init limited to `datasource_list: [ NoCloud, None ]` (`/etc/cloud/cloud.cfg.d/99-lattice.cfg`, so it wins over the cloud image's `90_dpkg.cfg`) with growpart/resize_rootfs, serial console on ttyS0 (115200) and a getty there, snapd and `systemd-networkd-wait-online` off for a fast first boot. `cleanup.sh` leaves a pristine first boot: `.env`, SSH host keys, dbus machine-id, cloud-init's netplan file, any `ubuntu` user and apt lists removed, then `cloud-init clean --logs --seed --machine-id`.

**Monthly rebuild, via Lattice (`imagebuild/`, module `images.build`).** `image_build {job_id, image: "ubuntu-2404", runner_ref?: "latest"|"vX.Y.Z"}` runs the build below on the host; no agent-ssh session.

- `build.ps1`, `build/user-data.tmpl`, `scripts/provision.sh` and `scripts/cleanup.sh` are embedded in lattice-host.exe (`images.Build`, go:embed; a test checks they equal the repo files and cover every `$PSScriptRoot` path build.ps1 reads), so a build always uses the scripts of the running agent version. They are extracted to a fresh `src-*` directory under the build dir and deleted afterwards.
- **Build dir:** `build_dir` in host.yaml (optional; Sterling: `D:\Lattice\build`, C: is small), else `lattice-build` beside the host's `VirtualHardDiskPath` (`D:\Hyper-V\Virtual Hard Disks` → `D:\Hyper-V\lattice-build`), else `C:\ProgramData\Lattice\build`. It holds the cached cloud image and each build's folder and console log; ~10 GB free, and the service account needs modify on it.
- Runs `powershell.exe -File build.ps1 -WorkDir <dir> -RunnerRef <ref> -LatticeHost <this exe> -TimeoutMinutes 40` (`ps.RunFile`, 60 min overall), streaming its output. Every `Say` line (`[HH:mm:ss] …`) is progress: `host_job_status` running, step `build`, detail `{line}` plus `{minutes, state}` for the per-minute lines, **at most one every 15 s**, credentials redacted with vm_console's redactor. Reports go to whichever socket is live, so a reconnect mid-build loses nothing.
- **Succeeded:** detail `{image, version, build_dir, runner_ref, minutes}`, then a capacity refresh so the new image shows in `host_capacity`. **Failed** `image_build_failed`: detail `{message, console}`, `console` being the last 40 build-VM console lines build.ps1 dumps (or the last 40 output lines when it failed before the VM), redacted. `bad_request` for another image or a bad runner_ref.
- One at a time, and never alongside a Windows maintenance command: image_build and `winops` share one lock (`vm_busy` either way); `host_update` refuses while a build runs.
- The service account needs Hyper-V Administrators (it has it for capacity) and modify on the build dir. Full compaction needs an administrator (it mounts the VHDX); otherwise build.ps1 falls back to `Optimize-VHD -Mode Quick` and never fails a build over compaction.

How `build.ps1` works (~10 GB free in `-WorkDir`; by hand, run it as an administrator):

1. Downloads `noble-server-cloudimg-amd64.img` from `cloud-images.ubuntu.com/noble/current`, checks it against that directory's `SHA256SUMS` (over HTTPS; the GPG signature is not checked) and caches it in `-WorkDir`.
2. `lattice-host image convert` turns the qcow2 into a fixed VHD in pure Go (`diskconv/`; no third-party `qemu-img` on the host), `Convert-VHD` makes it a dynamic VHDX (1 MB blocks), `Resize-VHD` grows it to 16 GB (growpart fills it on the build boot).
3. `build/user-data.tmpl` is rendered like the worker seed (each `{{name}}` → JSON string): `write_files` puts `provision.sh`, `cleanup.sh` (base64 from the checkout, CRLF normalised) and `build.sh` in `/root`; `runcmd` runs `build.sh <runner ref> <image version>`, which logs to `/dev/ttyS0`, then prints `LATTICE_BUILD_OK` or `LATTICE_BUILD_FAILED provision|cleanup` and powers off. `users: []`, no SSH. `lattice-host image seed-iso` writes the CIDATA ISO.
4. A Gen 2 VM `lattice-image-build-<yyyyMMddHHmm>` (2 vCPU, 4 GB static, Secure Boot MicrosoftUEFICertificateAuthority, the disk, the seed DVD, the switch, COM1 → `\\.\pipe\<vmname>`) starts; a background runspace copies the pipe into `<WorkDir>\<vmname>\build-console.log`. One progress line a minute (minutes, state, last console line) until the VM is Off or `-TimeoutMinutes` (40) pass.
5. The VM is always removed (`finally`). Success needs a `LATTICE_BUILD_OK` line; otherwise exit 1 with the last 40 console lines (the log is kept, the disk deleted). On success: `Optimize-VHD -Mode Full` (mounted read-only; Quick, or skipped, without the rights), `image import --name ubuntu-2404 --os "Ubuntu 24.04 LTS" --version <yyyy.MM.dd>`, `image verify`.

```powershell
powershell -ExecutionPolicy Bypass -File images\ubuntu-2404\build.ps1 [-SwitchName External] [-WorkDir D:\Lattice\build] [-RunnerRef latest|vX.Y.Z]
lattice-host image list      # what host_capacity reports
lattice-host image verify    # re-hash against the manifests
```

The script uses `-LatticeHost` (image_build passes the agent's own exe), else `lattice-host.exe` on PATH or from the LatticeHost service, and the first External switch when `-SwitchName` is omitted. Native commands (`lattice-host image …`) run with `$ErrorActionPreference = 'Continue'` and are judged by `$LASTEXITCODE`: under `Stop`, Windows PowerShell 5.1 turns their stderr into a terminating error whenever its own stderr is redirected (the agent, agent-ssh). `internal/pscheck` parses it with pwsh in CI (every `*.ps1` in the repo).

`image import` copies the VHDX to `images\<name>\<name>-<version>.vhdx` (version defaults to the file's date, `YYYY.MM.DD`), hashing as it copies, then atomically replaces `manifest.json` (`name`, `os`, `version`, `path`, `sha256`, `size_bytes`, `built_at`) and keeps only the current and previous file. Clones are full copies, so replacing an image never affects existing VMs. **Rebuild monthly** (security updates; the first boot doesn't run `apt upgrade`), and whenever lattice-runner ships a release that new workers must start on: send `image_build` from Lattice (by hand, `build.ps1` still works). `noble/current` always serves the latest 24.04 cloud image, so a monthly build picks up the point releases and security updates.

**Seed contract (what lattice-api fills for `vm_create`).** Templates are in `images/ubuntu-2404/cloud-init/`. Every `{{name}}` is replaced by the **JSON encoding** of its value (strings become quoted strings, lists become arrays). JSON is valid YAML, so no value can break out of its field, and the runner's settings reach `.env` as separate argv elements, never through a shell string.

| File → payload field | Placeholder | Value |
|---|---|---|
| `user-data.tmpl` → `seed.user_data` | `hostname` | DNS label, e.g. `lattice-vm-12` |
| | `ssh_authorized_keys` | array of OpenSSH public keys for the `lattice` admin user (sudo, docker group, no password; password SSH is off) |
| | `orchestrator_url` | runner WebSocket URL, `wss://…/ws/worker` |
| | `worker_token` | the worker's token (lattice-runner `WORKER_TOKEN`); no newlines |
| | `worker_name` | runner name, usually the hostname |
| `meta-data.tmpl` → `seed.meta_data` | `instance_id` | unique per seed (e.g. `lattice-vm-12-<attempt>`): a new id makes cloud-init run again on a retry |
| | `hostname` | as above |
| `network-config.dhcp` → `seed.network_config` (optional) | `mac` | the VM's MAC as `00:15:5d:0a:0b:0c` (lowercase, colons) |

**The seed ISO carries the worker token.** Once the runner has connected, lattice-api sends `vm_seed_detach` for the VM, which detaches the seed DVD and deletes `seed.iso`; rotating the token afterwards is still recommended. A retry of `vm_create` before then rewrites the seed.

The "runner join" is the user-data `runcmd`: write `/opt/lattice-runner/.env` (mode 0600) with `ORCHESTRATOR_URL`, `WORKER_TOKEN`, `WORKER_NAME`, then `systemctl enable --now lattice-runner.service`. cloud-init keeps user-data root-only under `/var/lib/cloud`, and the seed ISO stays attached; treat the token as single-use and have the API rotate it once the runner connects.

**Windows maintenance (`winops/`, APL-931).** The API plans, drains workers and shuts VMs down; the host does only the single local step it is sent, one maintenance command at a time, and not during an image build (`vm_busy` otherwise; the lock is shared with `image_build`). Each needs its own module in `writable_modules`.

- **`updates_install`** (`windows.updates`) `{job_id, ids?}`: steps `search` → `install` through the Windows Update Agent COM API. Installs exactly the given update ids (from `host_updates.pending`), or every pending software update when `ids` is empty; updates that need user input are skipped (`detail.skipped_interactive`), unknown ids listed in `detail.not_pending`. **Never reboots**: `detail.reboot_required` tells the API to send `host_reboot`. Detail `installed[]`/`failed[]` with `{id, title, result, hresult}`; any failure fails the job. `nothing_to_install` when nothing matches. PowerShell timeout 3 h.
- **`licence_rearm`** (`windows.licence`) `{job_id}`: refused with `licence_not_eval` unless the licence name/description says evaluation, `no_rearms_left` at zero; then `SoftwareLicensingService.ReArmWindows` (step `rearm`). Takes effect after a reboot; verify the new expiry in the next `host_updates.licence`.
- **`host_reboot`** (`windows.reboot`) `{job_id, reason, delay_s? (default 30, max 600), allow_running_vms?}`: refused with `vms_running` (detail lists them) while any `lattice-vm:` VM is not Off, unless `allow_running_vms`. Schedules `shutdown.exe /r /d p:2:17` with the comment `Lattice: <reason>` (System event log) and reports succeeded once scheduled; the agent reconnecting after boot is the verification.

**Self-update (`selfupdate/`, module `agent.update`, APL-1024).** `host_update {job_id, version, allow_downgrade?}` replaces the agent with a published release and restarts it; every host upgrades from Lattice instead of an agent-ssh session each.

- **Checks first, binary untouched:** `version` must match `^v\d+\.\d+\.\d+$` (`bad_request`); the same version succeeds at once with `detail.noop`; an older one fails `downgrade_refused` unless `allow_downgrade` (a `dev` build may go anywhere). Refused with `vm_busy` while any other write command is in flight or another update runs, `not_a_service` when not started by the SCM, `restart_not_armed` when the service has no restart recovery action, `install_dir_not_writable` when the service account cannot write next to the exe.
- **`downloading`:** `lattice-host_windows_amd64.exe` and `.sha256` from `https://github.com/aidenappl/lattice-host/releases/download/<version>/` (release assets, no GitHub API, like `install/host.ps1`), staged as `lattice-host.new.exe` beside the exe. **`verifying`:** SHA-256 against the `.sha256` (`checksum_mismatch`) and `lattice-host.new.exe version` must print exactly `version` (`version_mismatch`); on either the staged file is deleted and nothing else changes.
- **`swapping`:** writes `update-pending.json` (job id, envelope ids, from, to, swapped_at), renames the running exe to `lattice-host.exe.old` (Windows allows renaming a running image), moves the new one into place (undone if that fails: `swap_failed`). **`restarting`:** reported, then the process exits abruptly.
- **Restart mechanism: SCM recovery, not a helper process.** `service install` sets restart-on-failure (10 s, 30 s, then 60 s; counter reset daily) and recovery on non-crash failures. An abrupt exit is a failure, so the SCM starts the new binary from the same path. Older installs already have the restart actions; `host_update` checks them (`RestartArmed`) before touching anything.
- **The new process settles it**, first thing in `run`: each start counts against the marker. Connected (the API's `connected`, after registration) within **5 min of the swap** → it reports `succeeded` (step `restarting`, `detail.version`, `from_version`, `starts`) and deletes the marker. A third start (two crashes) or the deadline → it renames itself to `.failed`, puts `.old` back, marks the marker `rolled_back` and exits; the SCM starts the old binary, which reports `failed` `update_rolled_back` with the reason. A marker still `pending` on the old version reports `update_interrupted`. `.old` is kept until the next update (manual rollback: stop the service, swap the files back).
- **Needs** the service account to have modify on the install dir (`C:\Program Files\Lattice Host`): LocalSystem (domain controllers) does; `NT SERVICE\LatticeHost` needs `install/host.ps1` to grant it (lattice-api).

**Files on the host** (`C:\ProgramData\Lattice`, `LATTICE_HOST_DIR` overrides): `host.yaml`, `host-token.bin`, `state.json`, `logs\lattice-host.log` (rolled at 10 MB), `images\<name>\manifest.json` + `<name>-<version>.vhdx` (golden images), `jobs\vm-<id>.json` (create journals).

### Service account and rights

`service install` registers **LatticeHost** (automatic, delayed start, restarts on failure), running `lattice-host.exe run`. By default it runs as the virtual account `NT SERVICE\LatticeHost`; pass `--account` (and `--password`, unless it's a gMSA) to use a dedicated local account. Either way grant only:

- **Hyper-V Administrators**: `Get-VM` (and, with `hyperv` writable, creating and changing VMs), `Get-VHD`, `Get-VMSwitch`, `Get-VMHost`, checkpoints, integration services
- **Performance Monitor Users**: PDH counters, including the Hyper-V ones
- **Event Log Readers**: the WHEA, Kernel-Power and disk events
- Read access to `C:\ProgramData\Lattice` and write access to its `logs`, `jobs`, `state.json`, `images` and `update-pending.json`; with `agent.update` writable, modify on the install dir (`C:\Program Files\Lattice Host`); with `images.build` writable, modify on the build dir (`build_dir`, see Golden image); with `hyperv` writable, modify on the VM storage path (the host's VirtualHardDiskPath or the `storage_path` the API sends) (the installer sets the ACL: SYSTEM and Administrators full, the service account modify)

Not granted, so these report `unknown` or a fallback when run by the service: `vssadmin` (Administrators only) → `vss.writers` unknown; `Get-BitLockerVolume` → `bitlocker: unknown`; `Get-StorageReliabilityCounter` may need Administrators on some drivers → `disk.reliability` unknown. Run `collect --once --json` as an administrator to see everything. Never run the service as LocalSystem or as a domain admin.

## Ecosystem & related repos

- **lattice-api**: enrolment (`/admin/servers/join-tokens`, `/api/hosts/join`), the host socket (`/ws/host`, `HostHub`), storage and the Servers API; `socket/host_protocol.go` is the other half of `protocol/`; `/install/host` downloads this repo's release assets.
- **lattice-web**: the Servers pages.
- **lattice-runner**: the Linux worker agent; the VMs a host creates (phase 3) run it.
- Release assets (a contract with `/install/host`): `lattice-host_windows_amd64.exe` and `lattice-host_windows_amd64.exe.sha256` (`<hex>  lattice-host_windows_amd64.exe`), tags `vX.Y.Z`, at `https://github.com/aidenappl/lattice-host/releases/download/<tag>/<asset>`.

## Operations

- **Deploy:** every push to `main` that touches code runs `release.yml`: tests, then the next patch tag (`[release-minor]` / `[release-major]` in a commit message, or a manual run, bump further), a Windows build with the version stamped in, and a GitHub release with both assets. Hosts upgrade in place with `host_update` (module `agent.update`), or by re-running the installer.
- **Where it runs:** the Hyper-V hosts Sterling and Waterfall (Windows Server 2022), reached for operations through agent-ssh (`/use hyperv`).
- **Logs:** `C:\ProgramData\Lattice\logs\lattice-host.log`; the Windows event source `LatticeHost` is registered for service events. Server-side, Lattice records host connects and payloads.
- **Common failures:** `join refused (401)`: the join token is used or older than 30 min; mint a new one. `socket closed: dial: … (HTTP 401)`: the host token was revoked; re-join. A collector error in the log (`capacity: Get-VM …access denied`): the service account is missing a group above. Metrics all zero: PDH failed to open (log says `pdh:`) or only one sample has been taken.

## Rules & guardrails

- **Read-only by default.** Nothing may change the host unless its module is in `writable_modules`; the agent refuses with `module_not_writable` otherwise. `writable_modules` is changed only by an operator on the host, never remotely.
- The `hyperv` module touches only VMs marked `lattice-vm:<id>` and deletes files only inside that VM's own folder. Keep both checks (Go and the PowerShell) when changing it.
- Never persist or log a seed's contents: user-data carries a join token.
- Nothing secret goes into the golden image. If you add a placeholder or rename one, update the table above, `images_test.go`, and tell whoever owns lattice-api's VM flow (it fills exactly that set).
- **No arbitrary command endpoint.** Never add a message type that runs a script or command supplied by the API.
- Never download or install updates in the read path: the updates collector only searches.
- Plain `http://` api_url is refused unless the host is localhost/127.0.0.1/::1: join and host tokens never cross the network unencrypted.
- Never log the host token or join token. Never print `host-token.bin`.
- Keep `protocol/` identical to lattice-api's `socket/host_protocol.go`; coordinate before changing either.
- Keep the release asset names; `/install/host` and `host_update` depend on them.
- `host_update` installs only a release of this repo, verified by its `.sha256` and its own `version` output; never add a URL or binary path to the payload.
- Stay inside the CPU/memory budget: don't add PowerShell to the 15 s metrics path.

### Nexus

Namespace `appleby`, tag `repo:lattice-host` (`.nexus.toml`). Check Nexus (APL-921 and its tasks) before starting, and record pain points and follow-ups there.

## Verification

```bash
gofmt -l .                                  # must print nothing
go vet ./... && GOOS=windows GOARCH=amd64 go vet ./...
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/lh.exe . && rm /tmp/lh.exe
```

CI (`pr.yml`) runs the same plus actionlint. Real-host verification: `lattice-host.exe collect --once --json` on a host, as the service account and as an administrator.

## Keeping this file updated

Any change to structure, commands, collectors, the schedule, thresholds, the protocol, the service account rights or the release assets updates this file (and `README.md` where setup changes) in the same PR.
