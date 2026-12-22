package winops

// Parameters arrive as $p (ps.WithParams). Every script prints one JSON object.

// scriptSearch lists pending software updates (same filter as host_updates).
const scriptSearch = `
$s = New-Object -ComObject Microsoft.Update.Session
$r = $s.CreateUpdateSearcher().Search("IsInstalled=0 and IsHidden=0 and Type='Software'")
@($r.Updates | ForEach-Object { [pscustomobject]@{ id = $_.Identity.UpdateID; title = $_.Title; input = [bool]$_.InstallationBehavior.CanRequestUserInput; eula = [bool]$_.EulaAccepted } }) | ConvertTo-Json -Compress
`

// scriptInstall downloads and installs exactly the ids in $p.ids. It never
// reboots. EULAs are accepted only for the selected updates.
const scriptInstall = `
$s = New-Object -ComObject Microsoft.Update.Session
$r = $s.CreateUpdateSearcher().Search("IsInstalled=0 and IsHidden=0 and Type='Software'")
$c = New-Object -ComObject Microsoft.Update.UpdateColl
foreach ($u in $r.Updates) { if ($p.ids -contains $u.Identity.UpdateID) { if (-not $u.EulaAccepted) { $u.AcceptEula() }; [void]$c.Add($u) } }
if ($c.Count -eq 0) { [pscustomobject]@{ results = @(); reboot_required = $false } | ConvertTo-Json -Compress; return }
$d = $s.CreateUpdateDownloader(); $d.Updates = $c; [void]$d.Download()
$i = $s.CreateUpdateInstaller(); $i.Updates = $c
$res = $i.Install()
$out = for ($k = 0; $k -lt $c.Count; $k++) { [pscustomobject]@{ id = $c.Item($k).Identity.UpdateID; title = $c.Item($k).Title; result = [int]$res.GetUpdateResult($k).ResultCode; hresult = ('0x{0:X8}' -f $res.GetUpdateResult($k).HResult) } }
[pscustomobject]@{ results = @($out); reboot_required = [bool]$res.RebootRequired } | ConvertTo-Json -Depth 4 -Compress
`

// scriptLicence reads the Windows licence (same source as host_updates).
const scriptLicence = `
$l = Get-CimInstance SoftwareLicensingProduct -Filter "PartialProductKey IS NOT NULL AND ApplicationID='55c92734-d682-4d71-983e-d6ec3f16059f'" | Select-Object -First 1
$svc = Get-CimInstance SoftwareLicensingService
[pscustomobject]@{ name = $l.Name; description = $l.Description; rearms = [int]$svc.RemainingWindowsReArmCount; grace_min = [int64]$l.GracePeriodRemaining } | ConvertTo-Json -Compress
`

const scriptRearm = `
$svc = Get-CimInstance SoftwareLicensingService
$r = Invoke-CimMethod -InputObject $svc -MethodName ReArmWindows
[pscustomobject]@{ code = [int64]$r.ReturnValue } | ConvertTo-Json -Compress
`

// scriptRunningManaged counts running VMs marked lattice-vm:<id>.
const scriptRunningManaged = `
if (-not (Get-Command Get-VM -ErrorAction SilentlyContinue)) { '[]'; return }
@(Get-VM | Where-Object { $_.State -ne 'Off' -and $_.Notes -match '(^|\s)lattice-vm:\d+(\s|$)' } | ForEach-Object { $_.Name }) | ConvertTo-Json -Compress
`

// scriptReboot schedules a restart with a planned reason code (2:17,
// planned OS hotfix), visible in the System event log.
const scriptReboot = `
& shutdown.exe /r /t $p.delay_s /d p:2:17 /c $p.reason
if ($LASTEXITCODE -ne 0) { throw "shutdown.exe exited $LASTEXITCODE" }
[pscustomobject]@{ scheduled = $true } | ConvertTo-Json -Compress
`
