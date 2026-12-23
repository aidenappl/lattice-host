<#
  Builds the ubuntu-2404 golden image on this Hyper-V host from Ubuntu's own
  cloud image (APL-928) and registers it with lattice-host. No SSH, no
  installer, no KVP: the build VM provisions itself from a CIDATA seed,
  reports on COM1 and powers off.

    powershell -ExecutionPolicy Bypass -File images\ubuntu-2404\build.ps1 [-SwitchName External] [-WorkDir D:\Lattice\build] [-RunnerRef latest]

  Normally Lattice runs it: image_build (module images.build) extracts the
  copy embedded in lattice-host.exe and passes -LatticeHost. By hand, run it
  as an administrator; the agent's service account needs Hyper-V
  Administrators and modify on -WorkDir.

  Success needs the line LATTICE_BUILD_OK on the console; anything else exits
  1 with the last 40 console lines. The build VM is always removed.
#>
param(
  [string]$SwitchName,
  [string]$WorkDir = 'D:\Lattice\build',
  [string]$RunnerRef = 'latest',
  [int]$TimeoutMinutes = 40,
  [string]$LatticeHost
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'   # Invoke-WebRequest is 10x slower with the progress bar
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
$utf8 = New-Object Text.UTF8Encoding $false
function Say([string]$m) { Write-Host ('[{0:HH:mm:ss}] {1}' -f (Get-Date), $m) }
# Native commands run with EAP=Continue: under EAP=Stop, Windows PowerShell 5.1
# turns a native command's stderr (image import's progress) into a
# terminating NativeCommandError whenever its own stderr is redirected (agent,
# agent-ssh). Success is the exit code, never the stream.
function LH {
  $eap = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try { & $script:lh @args 2>&1 | ForEach-Object { Write-Host "$_" } } finally { $ErrorActionPreference = $eap }
  if ($LASTEXITCODE -ne 0) { throw "lattice-host $($args[0]) $($args[1]) failed ($LASTEXITCODE)" }
}
function ReadLF([string]$p) { [IO.File]::ReadAllText($p) -replace "`r`n", "`n" }   # a CRLF checkout must not reach bash
function StripConsole([string]$l) { ($l -replace "\x1b\[[0-9;?]*[A-Za-z]", '' -replace "`r", '').Trim() }

if ($RunnerRef -notmatch '^(latest|v\d+\.\d+\.\d+)$') { throw "-RunnerRef must be latest or vX.Y.Z" }
$lh = $LatticeHost
if (-not $lh) { $lh = (Get-Command lattice-host.exe -ErrorAction SilentlyContinue).Source }
if (-not $lh) {
  $svc = Get-CimInstance Win32_Service -Filter "Name='LatticeHost'"
  if ($svc) { $lh = ($svc.PathName -replace '^"([^"]+)".*$', '$1' -replace '^(\S+\.exe).*$', '$1') }
}
if (-not $lh -or -not (Test-Path $lh)) { throw 'lattice-host.exe not found (PATH or the LatticeHost service)' }
if (-not $SwitchName) { $SwitchName = (Get-VMSwitch -SwitchType External | Select-Object -First 1).Name }
if (-not $SwitchName) { throw 'no External switch; pass -SwitchName' }

# a. Ubuntu's cloud image, checked against SHA256SUMS (HTTPS), cached.
$base = 'https://cloud-images.ubuntu.com/noble/current'
$imgName = 'noble-server-cloudimg-amd64.img'
New-Item -ItemType Directory -Force -Path $WorkDir | Out-Null
# Windows PowerShell 5.1 returns .Content as byte[] unless the server sends a
# text/* type, and [string] on a byte[] joins the numbers ("56 98 51 ..."):
# decode the raw bytes instead.
$sumsResp = Invoke-WebRequest "$base/SHA256SUMS" -UseBasicParsing
$sums = if ($sumsResp.Content -is [byte[]]) { [Text.Encoding]::UTF8.GetString($sumsResp.Content) } else { [string]$sumsResp.Content }
if ($sums -notmatch ('(?m)^([0-9a-f]{64}) \*?' + [regex]::Escape($imgName) + '\s*$')) { throw "$imgName not in SHA256SUMS" }
$want = $Matches[1]
$cache = Join-Path $WorkDir $imgName
if (-not (Test-Path $cache) -or (Get-FileHash $cache -Algorithm SHA256).Hash -ne $want) {
  Say "downloading $imgName"
  Invoke-WebRequest "$base/$imgName" -OutFile "$cache.part" -UseBasicParsing
  if ((Get-FileHash "$cache.part" -Algorithm SHA256).Hash -ne $want) { Remove-Item "$cache.part"; throw "$imgName SHA-256 mismatch" }
  Move-Item -Force "$cache.part" $cache
}
Say "cloud image ok (sha256 $($want.Substring(0, 12)))"

# b. qcow2 -> fixed VHD (lattice-host, pure Go) -> dynamic VHDX, 16 GB.
$vmName = 'lattice-image-build-' + (Get-Date -Format yyyyMMddHHmm)
$version = Get-Date -Format yyyy.MM.dd
$dir = Join-Path $WorkDir $vmName
New-Item -ItemType Directory -Force -Path $dir | Out-Null
$vhdx = Join-Path $dir 'ubuntu-2404.vhdx'
$log = Join-Path $dir 'build-console.log'
LH image convert $cache --out "$dir\disk.vhd"
Convert-VHD -Path "$dir\disk.vhd" -DestinationPath $vhdx -VHDType Dynamic -BlockSizeBytes 1MB
Remove-Item "$dir\disk.vhd"
Resize-VHD -Path $vhdx -SizeBytes 16GB

# c+d. The build seed: provision.sh and cleanup.sh from this checkout.
$vars = @{
  provision_b64 = [Convert]::ToBase64String($utf8.GetBytes((ReadLF "$PSScriptRoot\scripts\provision.sh")))
  cleanup_b64   = [Convert]::ToBase64String($utf8.GetBytes((ReadLF "$PSScriptRoot\scripts\cleanup.sh")))
  runner_ref    = $RunnerRef
  image_version = $version
}
$ud = ReadLF "$PSScriptRoot\build\user-data.tmpl"
foreach ($k in $vars.Keys) { $ud = $ud.Replace("{{$k}}", (ConvertTo-Json ([string]$vars[$k]))) }
[IO.File]::WriteAllText("$dir\user-data", $ud, $utf8)
[IO.File]::WriteAllText("$dir\meta-data", "instance-id: $vmName`nlocal-hostname: lattice-image-build`n", $utf8)
LH image seed-iso --user-data "$dir\user-data" --meta-data "$dir\meta-data" --out "$dir\seed.iso"

# e. The build VM; COM1 is read into build-console.log by a background runspace.
$ok = $false
$reader = $null
try {
  $vm = New-VM -Name $vmName -Generation 2 -MemoryStartupBytes 4GB -VHDPath $vhdx -SwitchName $SwitchName -Path $dir
  Set-VM -VM $vm -ProcessorCount 2 -StaticMemory -AutomaticCheckpointsEnabled $false
  Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate MicrosoftUEFICertificateAuthority
  Add-VMDvdDrive -VM $vm -Path "$dir\seed.iso"
  Set-VMComPort -VM $vm -Number 1 -Path "\\.\pipe\$vmName"

  $reader = [powershell]::Create().AddScript({
      param($pipe, $log)
      $enc = New-Object Text.UTF8Encoding $false
      while ($true) {
        $c = New-Object IO.Pipes.NamedPipeClientStream('.', $pipe, [IO.Pipes.PipeDirection]::In)
        try { $c.Connect(2000) } catch { $c.Dispose(); Start-Sleep -Milliseconds 500; continue }
        $r = New-Object IO.StreamReader($c)
        while ($null -ne ($l = $r.ReadLine())) { [IO.File]::AppendAllText($log, $l + "`n", $enc) }
        $c.Dispose()
      }
    }).AddArgument($vmName).AddArgument($log)
  [void]$reader.BeginInvoke()

  Start-VM -VM $vm
  Say "started $vmName on switch '$SwitchName' (timeout $TimeoutMinutes min)"
  $t0 = Get-Date
  $next = 1
  while ($true) {
    Start-Sleep -Seconds 5
    $state = (Get-VM -Name $vmName).State
    $mins = ((Get-Date) - $t0).TotalMinutes
    if ($state -eq 'Off') { break }
    if ($mins -ge $TimeoutMinutes) { Say "timed out after $TimeoutMinutes min"; break }
    if ($mins -ge $next) {
      $last = if (Test-Path $log) { StripConsole ((Get-Content $log -Tail 1 -Encoding UTF8) -join '') } else { '(no console output yet)' }
      Say ('{0,2} min  {1,-8} {2}' -f $next, $state, $last)
      $next++
    }
  }
  Start-Sleep -Seconds 2   # let the reader drain the pipe
  $ok = (Test-Path $log) -and [bool](Select-String -Path $log -Pattern '^\s*LATTICE_BUILD_OK\s*$' -Quiet)
} finally {
  # f. Always remove the build VM (its disk stays for the import or is deleted below).
  if (Get-VM -Name $vmName -ErrorAction SilentlyContinue) {
    Stop-VM -Name $vmName -TurnOff -Force -ErrorAction SilentlyContinue
    Remove-VM -Name $vmName -Force
  }
  if ($reader) { [void]$reader.BeginStop($null, $null) }
}

if (-not $ok) {
  Say 'build FAILED; last 40 console lines:'
  if (Test-Path $log) { Get-Content $log -Tail 40 -Encoding UTF8 | ForEach-Object { Write-Host (StripConsole $_) } }
  Remove-Item -Force -ErrorAction SilentlyContinue $vhdx, "$dir\seed.iso"
  Say "console log kept at $log"
  exit 1
}

Say 'LATTICE_BUILD_OK; compacting'
# Full compaction needs the disk mounted read-only, which needs an
# administrator; the agent's virtual account falls back to Quick. Compaction
# only saves space, so it never fails the build.
try {
  Mount-VHD -Path $vhdx -ReadOnly
  try { Optimize-VHD -Path $vhdx -Mode Full } finally { Dismount-VHD -Path $vhdx }
} catch {
  Say "full compaction unavailable ($($_.Exception.Message)); trying quick"
  try { Optimize-VHD -Path $vhdx -Mode Quick } catch { Say "compaction skipped: $($_.Exception.Message)" }
}
LH image import $vhdx --name ubuntu-2404 --os 'Ubuntu 24.04 LTS' --version $version
LH image verify ubuntu-2404
Remove-Item -Force $vhdx, "$dir\seed.iso"
Say "done: ubuntu-2404 $version registered; console log at $log"
