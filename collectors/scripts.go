package collectors

// The PowerShell the collectors run. Each script is read-only, prints one
// JSON document, and turns dates into UTC ISO 8601 strings itself so Windows
// PowerShell 5.1's "/Date(...)/" form never reaches Go. Arrays are wrapped
// in @() but may still arrive as a lone object: decode them with ps.List.

const scriptCapacity = `
$cs = Get-CimInstance Win32_ComputerSystem
$vms = @()
if (Get-Command Get-VM -ErrorAction SilentlyContinue) {
  # Every VM's adapters in one call (cheap on hosts with many VMs), grouped
  # by VM id. IPAddresses is the guest's KVP data: empty while the VM is off
  # or without integration services.
  $nics = @{}
  @(Get-VMNetworkAdapter -VMName * -ErrorAction SilentlyContinue) | ForEach-Object {
    $k = $_.VMId.ToString()
    if (-not $nics.ContainsKey($k)) { $nics[$k] = New-Object System.Collections.ArrayList }
    [void]$nics[$k].Add($_)
  }
  $vms = @(Get-VM | ForEach-Object {
    $vm = $_
    $n = @()
    if ($nics.ContainsKey($vm.Id.ToString())) { $n = @($nics[$vm.Id.ToString()]) }
    [pscustomobject]@{
      hv_id = $vm.Id.Guid; name = $vm.Name; notes = $vm.Notes; state = $vm.State.ToString()
      vcpus = $vm.ProcessorCount
      startup_mb = [int64]($vm.MemoryStartup / 1MB); assigned_mb = [int64]($vm.MemoryAssigned / 1MB)
      demand_mb = [int64]($vm.MemoryDemand / 1MB)
      disks = @(Get-VMHardDiskDrive -VM $vm | ForEach-Object {
        $v = $null; try { $v = Get-VHD -Path $_.Path } catch {}
        [pscustomobject]@{ path = $_.Path; size_bytes = [int64]$v.FileSize; max_bytes = [int64]$v.Size }
      })
      macs = @($n | ForEach-Object { [string]$_.MacAddress })
      ips = @($n | ForEach-Object { $_.IPAddresses } | Where-Object { $_ } | ForEach-Object { [string]$_ })
    }
  })
}
$switches = @()
if (Get-Command Get-VMSwitch -ErrorAction SilentlyContinue) {
  $switches = @(Get-VMSwitch | ForEach-Object {
    [pscustomobject]@{ name = $_.Name; type = $_.SwitchType.ToString(); nic = $_.NetAdapterInterfaceDescription }
  })
}
$vols = @(Get-CimInstance Win32_Volume -Filter "DriveType=3" | Where-Object { $_.DriveLetter } | ForEach-Object {
  [pscustomobject]@{ path = $_.Name; label = $_.Label; fs = $_.FileSystem; total_bytes = [int64]$_.Capacity; free_bytes = [int64]$_.FreeSpace }
})
[pscustomobject]@{
  logical_processors = [int]$cs.NumberOfLogicalProcessors
  memory_total_bytes = [int64]$cs.TotalPhysicalMemory
  vms = $vms; vswitches = $switches; volumes = $vols
} | ConvertTo-Json -Depth 6 -Compress
`

const scriptInventory = `
# OrNull runs a block and answers $null if it throws. (Not "Try": try is a
# keyword, so "OrNull { ... }" parses as a try block with no catch.)
function OrNull($b) { try { & $b } catch { $null } }
$cs = Get-CimInstance Win32_ComputerSystem
$bios = Get-CimInstance Win32_BIOS
$os = Get-CimInstance Win32_OperatingSystem
$cv = Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'
$cpus = @(Get-CimInstance Win32_Processor)
$arr = @(Get-CimInstance Win32_PhysicalMemoryArray)
$vmhost = OrNull { Get-VMHost }
$switches = @(OrNull { Get-VMSwitch })
[pscustomobject]@{
  system = [pscustomobject]@{
    manufacturer = $cs.Manufacturer; model = $cs.Model; serial = $bios.SerialNumber
    bios_version = $bios.SMBIOSBIOSVersion
    bios_date = if ($bios.ReleaseDate) { $bios.ReleaseDate.ToUniversalTime().ToString('o') } else { $null }
    secure_boot = OrNull { Confirm-SecureBootUEFI }
    tpm = OrNull { [bool](Get-CimInstance -Namespace root/cimv2/Security/MicrosoftTpm Win32_Tpm) }
  }
  cpu = [pscustomobject]@{
    model = $cpus[0].Name.Trim(); sockets = $cpus.Count
    cores = ($cpus | Measure-Object NumberOfCores -Sum).Sum; threads = ($cpus | Measure-Object NumberOfLogicalProcessors -Sum).Sum
    max_mhz = $cpus[0].MaxClockSpeed
    base_mhz = OrNull { (Get-ItemProperty 'HKLM:\HARDWARE\DESCRIPTION\System\CentralProcessor\0').'~MHz' }
    hypervisor_present = [bool]$cs.HypervisorPresent; firmware_virtualization = [bool]$cpus[0].VirtualizationFirmwareEnabled
  }
  memory = [pscustomobject]@{
    total_bytes = [int64]$cs.TotalPhysicalMemory
    slots_total = ($arr | Measure-Object MemoryDevices -Sum).Sum
    error_correction = if ($arr.Count) { [int]$arr[0].MemoryErrorCorrection } else { 0 }
    dimms = @(Get-CimInstance Win32_PhysicalMemory | ForEach-Object {
      [pscustomobject]@{ slot = $_.DeviceLocator; size_bytes = [int64]$_.Capacity; speed_mhz = [int]$_.ConfiguredClockSpeed
        part_number = "$($_.PartNumber)".Trim(); manufacturer = "$($_.Manufacturer)".Trim() }
    })
  }
  disks = @(OrNull { Get-PhysicalDisk } | ForEach-Object {
    [pscustomobject]@{ id = "$($_.DeviceId)"; model = $_.FriendlyName; serial = "$($_.SerialNumber)".Trim()
      firmware = $_.FirmwareVersion; size_bytes = [int64]$_.Size; media_type = "$($_.MediaType)"; bus_type = "$($_.BusType)" }
  })
  volumes = @(Get-CimInstance Win32_Volume -Filter "DriveType=3" | Where-Object { $_.DriveLetter } | ForEach-Object {
    $bl = OrNull { (Get-BitLockerVolume -MountPoint $_.DriveLetter).ProtectionStatus.ToString() }
    [pscustomobject]@{ path = $_.Name; label = $_.Label; fs = $_.FileSystem; size_bytes = [int64]$_.Capacity
      free_bytes = [int64]$_.FreeSpace; bitlocker = if ($bl) { $bl } else { 'unknown' } }
  })
  nics = @(Get-NetAdapter -Physical | ForEach-Object {
    $a = $_; $sw = $switches | Where-Object { $_.NetAdapterInterfaceDescription -eq $a.InterfaceDescription } | Select-Object -First 1
    [pscustomobject]@{ name = $a.Name; mac = $a.MacAddress; speed_bps = [int64]$a.Speed; driver_version = $a.DriverVersion
      vswitch = if ($sw) { $sw.Name } else { '' } }
  })
  vswitches = @($switches | ForEach-Object {
    [pscustomobject]@{ name = $_.Name; type = $_.SwitchType.ToString(); nic = $_.NetAdapterInterfaceDescription }
  })
  os = [pscustomobject]@{
    edition = $os.Caption; version = "$($cv.DisplayVersion)"; build = $os.BuildNumber; ubr = [int]$cv.UBR
    install_date = $os.InstallDate.ToUniversalTime().ToString('o'); domain = $cs.Domain
    timezone = (Get-TimeZone).Id; time_source = OrNull { (w32tm /query /source | Out-String).Trim() }
    edition_id = $cv.EditionID
  }
  hyperv = [pscustomobject]@{
    version = OrNull { (Get-Item "$env:windir\System32\vmms.exe").VersionInfo.ProductVersion }
    numa_nodes = @(OrNull { Get-VMHostNumaNode }).Count
    vm_path = $vmhost.VirtualMachinePath; vhd_path = $vmhost.VirtualHardDiskPath
    live_migration = [bool]$vmhost.VirtualMachineMigrationEnabled
  }
} | ConvertTo-Json -Depth 6 -Compress
`

// scriptHealth gathers raw evidence for every check in one process. A
// section that fails carries {error}; Go turns that into status unknown.
const scriptHealth = `
function Section($b) { try { & $b } catch { [pscustomobject]@{ error = $_.Exception.Message } } }
function Events($filter, $max) {
  try { @(Get-WinEvent -FilterHashtable $filter -MaxEvents $max -ErrorAction Stop | ForEach-Object {
    [pscustomobject]@{ id = $_.Id; level = [int]$_.Level; provider = $_.ProviderName
      time = $_.TimeCreated.ToUniversalTime().ToString('o'); message = ("$($_.Message)" -split "\r?\n")[0] } }) }
  catch { if ($_.FullyQualifiedErrorId -like 'NoMatchingEventsFound*') { @() } else { throw } }
}
$now = Get-Date
[pscustomobject]@{
  physical_disks = Section { @(Get-PhysicalDisk | ForEach-Object {
    [pscustomobject]@{ id = "$($_.DeviceId)"; name = $_.FriendlyName; health = "$($_.HealthStatus)"; operational = "$($_.OperationalStatus)" } }) }
  reliability = Section { @(Get-PhysicalDisk | ForEach-Object {
    $d = $_; $r = $d | Get-StorageReliabilityCounter
    [pscustomobject]@{ id = "$($d.DeviceId)"; name = $d.FriendlyName; wear = $r.Wear; temperature = $r.Temperature
      temperature_max = $r.TemperatureMax; read_errors_uncorrected = $r.ReadErrorsUncorrected
      write_errors_uncorrected = $r.WriteErrorsUncorrected; power_on_hours = $r.PowerOnHours } }) }
  whea = Section { Events @{ LogName = 'System'; ProviderName = 'Microsoft-Windows-WHEA-Logger'; StartTime = $now.AddDays(-7) } 50 }
  shutdowns = Section { Events @{ LogName = 'System'; Id = 41, 6008; StartTime = $now.AddDays(-30) } 20 }
  ntfs = Section { Events @{ LogName = 'System'; ProviderName = 'Ntfs', 'disk', 'Microsoft-Windows-Ntfs'; Id = 7, 11, 51, 55, 98, 129, 153; StartTime = $now.AddDays(-7) } 50 }
  vss = Section { [pscustomobject]@{ text = (vssadmin list writers | Out-String) } }
  time = Section { $src = (w32tm /query /source | Out-String).Trim()
    [pscustomobject]@{ source = $src; text = (w32tm /stripchart /computer:$(($src -split ',')[0]) /samples:1 /dataonly | Out-String) } }
  services = Section { @(Get-Service vmms, vmcompute -ErrorAction SilentlyContinue | ForEach-Object {
    [pscustomobject]@{ name = $_.Name; status = $_.Status.ToString(); start_type = $_.StartType.ToString() } }) }
  integration = Section { @(Get-VM | Where-Object State -eq 'Running' | ForEach-Object {
    $vm = $_; $hb = Get-VMIntegrationService -VM $vm -Name Heartbeat -ErrorAction SilentlyContinue
    [pscustomobject]@{ name = $vm.Name; state = "$($vm.IntegrationServicesState)"; heartbeat = "$($hb.PrimaryStatusDescription)"; heartbeat_enabled = [bool]$hb.Enabled } }) }
  checkpoints = Section { @(Get-VMSnapshot -VMName * | ForEach-Object {
    [pscustomobject]@{ vm = $_.VMName; name = $_.Name; created = $_.CreationTime.ToUniversalTime().ToString('o') } }) }
  certs = Section { @(Get-ChildItem Cert:\LocalMachine\My | ForEach-Object {
    [pscustomobject]@{ subject = $_.Subject; thumbprint = $_.Thumbprint; not_after = $_.NotAfter.ToUniversalTime().ToString('o') } }) }
} | ConvertTo-Json -Depth 6 -Compress
`

// scriptUpdates reads the reboot-pending keys, the licence and Defender.
// None of it needs an administrator. The Windows Update search is
// scriptUpdatesSearch, run separately because it does (APL-931).
const scriptUpdates = `
$r = [ordered]@{}
$sm = Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager' -ErrorAction SilentlyContinue
$r.reboot = [pscustomobject]@{
  cbs = Test-Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending'
  wu = Test-Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired'
  file_rename = [bool]$sm.PendingFileRenameOperations
}
try {
  $p = Get-CimInstance SoftwareLicensingProduct -Filter "ApplicationID='55c92734-d682-4d71-983e-d6ec3f16059f' AND PartialProductKey IS NOT NULL" | Select-Object -First 1
  $svc = Get-CimInstance SoftwareLicensingService
  $r.licence = [pscustomobject]@{ name = $p.Name; description = $p.Description; license_status = [int]$p.LicenseStatus
    grace_minutes = [int64]$p.GracePeriodRemaining; sku_rearms = [int]$p.RemainingSkuReArmCount
    windows_rearms = [int]$svc.RemainingWindowsReArmCount }
} catch { $r.licence = [pscustomobject]@{ error = $_.Exception.Message } }
try {
  $d = Get-CimInstance -Namespace root/Microsoft/Windows/Defender MSFT_MpComputerStatus
  $r.defender = [pscustomobject]@{ enabled = [bool]$d.AntivirusEnabled; definitions_version = $d.AntivirusSignatureVersion
    definitions_updated = $d.AntivirusSignatureLastUpdated.ToUniversalTime().ToString('o') }
} catch { $r.defender = [pscustomobject]@{ error = $_.Exception.Message } }
[pscustomobject]$r | ConvertTo-Json -Depth 6 -Compress
`

// scriptUpdatesSearch is the read-only Windows Update search (action
// updates_search): every pending update (software and drivers, as
// host_updates reports them) with its type and whether it can ask for user
// input, plus the last 50 installs from the history. WUA refuses the search
// to a non-admin token (0x80070005), so a non-elevated agent runs it through
// the SYSTEM helper. A failed search still prints an object, check_ok false.
// UpdatesSearchScript is scriptUpdatesSearch, for the maint helper's
// updates_search action (winops.HelperActions).
var UpdatesSearchScript = scriptUpdatesSearch

const scriptUpdatesSearch = `
$r = [ordered]@{ check_ok = $false; check_error = $null; pending = @(); history = @() }
try {
  $session = New-Object -ComObject Microsoft.Update.Session
  $searcher = $session.CreateUpdateSearcher()
  $res = $searcher.Search("IsInstalled=0 and IsHidden=0")
  $r.pending = @(foreach ($u in $res.Updates) {
    [pscustomobject]@{ update_id = $u.Identity.UpdateID; kb = @($u.KBArticleIDs | ForEach-Object { "$_" }); title = $u.Title
      categories = @($u.Categories | ForEach-Object { $_.Name }); severity = "$($u.MsrcSeverity)"; size_bytes = [int64]$u.MaxDownloadSize
      released = if ($u.LastDeploymentChangeTime) { $u.LastDeploymentChangeTime.ToUniversalTime().ToString('o') } else { $null }
      reboot_behavior = [int]$u.InstallationBehavior.RebootBehavior; type = [int]$u.Type
      input = [bool]$u.InstallationBehavior.CanRequestUserInput }
  })
  $n = $searcher.GetTotalHistoryCount()
  if ($n -gt 0) {
    $r.history = @(foreach ($h in $searcher.QueryHistory(0, [Math]::Min($n, 50))) {
      if ($h.Operation -ne 1) { continue }
      [pscustomobject]@{ update_id = $h.UpdateIdentity.UpdateID; title = $h.Title; result_code = [int]$h.ResultCode
        hresult = [int64]$h.HResult; date = $h.Date.ToUniversalTime().ToString('o') }
    })
  }
  $r.check_ok = $true
} catch { $r.check_error = $_.Exception.Message }
[pscustomobject]$r | ConvertTo-Json -Depth 6 -Compress
`
