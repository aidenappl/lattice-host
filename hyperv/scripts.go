package hyperv

// PowerShell for the Hyper-V write operations. Every script gets its
// parameters as $p (ps.WithParams: base64 JSON, never interpolated) and
// addresses an existing VM by its Hyper-V id, which Go resolves first from
// the Notes marker. Each script is safe to re-run.

// scriptFind lists the VMs whose Notes carry this Lattice id, with what
// delete needs to know.
const scriptFind = `
$re = '(^|\s)lattice-vm:' + [string]$p.id + '(\s|$)'
@(Get-VM | Where-Object { $_.Notes -match $re } | ForEach-Object {
  $vm = $_
  [pscustomobject]@{ hv_id = $vm.Id.Guid; name = $vm.Name; state = $vm.State.ToString(); notes = $vm.Notes; path = $vm.Path
    vcpus = $vm.ProcessorCount; startup_mb = [int64]($vm.MemoryStartup / 1MB)
    disks = @(Get-VMHardDiskDrive -VM $vm | ForEach-Object { $_.Path })
    dvds = @(Get-VMDvdDrive -VM $vm | Where-Object { $_.Path } | ForEach-Object { $_.Path }) }
}) | ConvertTo-Json -Depth 4 -Compress
`

const scriptHostPaths = `
$h = Get-VMHost
[pscustomobject]@{ vhd_path = $h.VirtualHardDiskPath; vm_path = $h.VirtualMachinePath } | ConvertTo-Json -Compress
`

// scriptResizeVHD grows a VHD (online for a running Gen 2 VM's SCSI disk);
// it never shrinks.
const scriptResizeVHD = `
$v = Get-VHD -Path $p.path
$want = [int64]$p.size_bytes
if ($v.Size -lt $want) { Resize-VHD -Path $p.path -SizeBytes $want }
[pscustomobject]@{ size_bytes = [int64](Get-VHD -Path $p.path).Size } | ConvertTo-Json -Compress
`

// scriptNewVM creates the Gen 2 VM and marks it as Lattice's in the same
// run, so even a half-built VM can be found and rolled back.
const scriptNewVM = `
$vm = New-VM -Name $p.name -Generation 2 -MemoryStartupBytes ([int64]$p.ram_mb * 1MB) -VHDPath $p.vhd_path -Path $p.dir -SwitchName $p.vswitch
Set-VM -VM $vm -Notes $p.notes
[pscustomobject]@{ hv_id = $vm.Id.Guid } | ConvertTo-Json -Compress
`

const scriptConfigure = `
$vm = Get-VM -Id $p.hv_id
Set-VMProcessor -VM $vm -Count $p.vcpus
Set-VMMemory -VM $vm -DynamicMemoryEnabled $false -StartupBytes ([int64]$p.ram_mb * 1MB)
Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate MicrosoftUEFICertificateAuthority
$nic = Get-VMNetworkAdapter -VM $vm | Select-Object -First 1
Set-VMNetworkAdapter -VMNetworkAdapter $nic -StaticMacAddress $p.mac
if ($null -ne $p.vlan_id) { Set-VMNetworkAdapterVlan -VMNetworkAdapter $nic -Access -VlanId $p.vlan_id }
if (-not (Get-VMDvdDrive -VM $vm | Where-Object { $_.Path -eq $p.iso_path })) { Add-VMDvdDrive -VM $vm -Path $p.iso_path }
Set-VMComPort -VM $vm -Number 1 -Path $p.pipe
Set-VM -VM $vm -AutomaticStartAction Start -AutomaticStartDelay $p.start_delay_s -AutomaticStopAction ShutDown -Notes $p.notes
[pscustomobject]@{ ok = $true } | ConvertTo-Json -Compress
`

const scriptStart = `
$vm = Get-VM -Id $p.hv_id
if ($vm.State -ne 'Running') { Start-VM -VM $vm }
[pscustomobject]@{ state = (Get-VM -Id $p.hv_id).State.ToString() } | ConvertTo-Json -Compress
`

// scriptStop asks the guest to shut down, and powers it off if it is
// still on after the timeout (or at once when forced).
const scriptStop = `
$vm = Get-VM -Id $p.hv_id
if ($vm.State -ne 'Off') {
  if (-not $p.force) {
    $j = Stop-VM -VM $vm -Force -AsJob
    Wait-Job $j -Timeout $p.timeout_s | Out-Null
    Remove-Job $j -Force -ErrorAction SilentlyContinue
  }
  if ((Get-VM -Id $p.hv_id).State -ne 'Off') { Stop-VM -VM (Get-VM -Id $p.hv_id) -TurnOff -Force }
}
[pscustomobject]@{ state = (Get-VM -Id $p.hv_id).State.ToString() } | ConvertTo-Json -Compress
`

const scriptSetSize = `
$vm = Get-VM -Id $p.hv_id
if ($null -ne $p.vcpus) { Set-VMProcessor -VM $vm -Count $p.vcpus }
if ($null -ne $p.ram_mb) { Set-VMMemory -VM $vm -DynamicMemoryEnabled $false -StartupBytes ([int64]$p.ram_mb * 1MB) }
[pscustomobject]@{ ok = $true } | ConvertTo-Json -Compress
`

const scriptRemove = `
$vm = Get-VM -Id $p.hv_id -ErrorAction SilentlyContinue
if ($vm) {
  if ($vm.Notes -notmatch ('(^|\s)lattice-vm:' + [string]$p.id + '(\s|$)')) { throw 'refusing to remove a VM Lattice does not manage' }
  if ($vm.State -ne 'Off') { Stop-VM -VM $vm -TurnOff -Force }
  Remove-VM -VM $vm -Force
}
[pscustomobject]@{ ok = $true } | ConvertTo-Json -Compress
`

// scriptGet reads one VM by its Hyper-V id for vm_adopt/vm_release: found
// false when there is none. It reads only; nothing here changes the VM.
const scriptGet = `
$vm = Get-VM -Id $p.hv_id -ErrorAction SilentlyContinue
if ($vm) {
  [pscustomobject]@{ found = $true; hv_id = $vm.Id.Guid; name = $vm.Name; state = $vm.State.ToString(); notes = [string]$vm.Notes } | ConvertTo-Json -Compress
} else {
  [pscustomobject]@{ found = $false } | ConvertTo-Json -Compress
}
`

// scriptSetNotes replaces the Notes only if they still read what Go saw
// (compare-and-set, so a hand edit in between is never lost) and touches
// nothing else on the VM.
const scriptSetNotes = `
$vm = Get-VM -Id $p.hv_id
if ([string]$vm.Notes -cne [string]$p.expect) { throw 'the VM Notes changed while Lattice was updating them; retry' }
Set-VM -VM $vm -Notes ([string]$p.notes)
[pscustomobject]@{ notes = [string](Get-VM -Id $p.hv_id).Notes } | ConvertTo-Json -Compress
`

// scriptSeedDetach removes DVD drives holding this VM's seed.iso (DVD drives
// on SCSI can be removed while a Gen 2 VM runs).
const scriptSeedDetach = `
$vm = Get-VM -Id $p.hv_id
if ($vm.Notes -notmatch ('(^|\s)lattice-vm:' + [string]$p.id + '(\s|$)')) { throw 'refusing to change a VM Lattice does not manage' }
$d = @(Get-VMDvdDrive -VM $vm | Where-Object { $_.Path -and ($p.isos -contains $_.Path) })
$d | Remove-VMDvdDrive
[pscustomobject]@{ removed = $d.Count } | ConvertTo-Json -Compress
`
