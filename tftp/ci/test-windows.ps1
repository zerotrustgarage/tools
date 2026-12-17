<# Tests the actual release payload. No scan is started. Requires an elevated Windows
   test runner (windows-2025). The signed release uses -RequireSignatures; PR CI uses
   unsigned packages. UpgradeMsi is optional and used only by PR CI. #>
param(
  [Parameter(Mandatory)] [string] $Msi,
  [Parameter(Mandatory)] [string] $Portable,
  [Parameter(Mandatory)] [string] $Version,
  [string] $UpgradeMsi = '',
  [switch] $RequireSignatures
)
$ErrorActionPreference = 'Stop'
$Msi = (Resolve-Path $Msi).Path
$Portable = (Resolve-Path $Portable).Path
if ($UpgradeMsi) { $UpgradeMsi = (Resolve-Path $UpgradeMsi).Path }
$installDir = Join-Path $env:ProgramFiles 'ZTG TFTP'
$shortcut = Join-Path $env:ProgramData 'Microsoft\Windows\Start Menu\Programs\ZTG TFTP.lnk'
$files = @('ZTGTFTP.exe', 'ztg-tftp.exe', 'README.txt', 'THIRD-PARTY-NOTICES.txt', 'tftp.cdx.json')
$unpack = Join-Path $env:RUNNER_TEMP 'tftp-portable'

$script:msiStep = 0
function Run-Msi([string] $file, [string] $operation, [int] $expected = 0) {
  $script:msiStep++
  $name = '{0:00}-{1}-{2}' -f $script:msiStep, $operation.TrimStart('/'), [IO.Path]::GetFileNameWithoutExtension($file)
  $log = Join-Path $env:RUNNER_TEMP "tftp-msi-$name.log"
  $p = Start-Process msiexec.exe -ArgumentList @($operation, "`"$file`"", '/qn', '/norestart', '/l*v', "`"$log`"") -Wait -PassThru
  Write-Host "msiexec $operation $file -> $($p.ExitCode) (log $log)"
  if ($p.ExitCode -ne $expected) { Select-String -Path $log -Pattern 'Return value 3|Error 17|CustomAction|returned actual error|Note: 1: 2732' -Context 8,8 | Out-String | Write-Host; Get-Content $log -Tail 60; throw "msiexec $operation exited $($p.ExitCode), expected $expected" }
}
# Print and verify InstallExecuteSequence straight from the package under test, so
# a mis-sequenced build fails before any install and the table is in the job log.
function Assert-MsiSequence([string] $file) {
  $installer = New-Object -ComObject WindowsInstaller.Installer
  $db = $installer.GetType().InvokeMember('OpenDatabase', 'InvokeMethod', $null, $installer, @($file, 0))
  $view = $db.GetType().InvokeMember('OpenView', 'InvokeMethod', $null, $db, @('SELECT `Action`, `Sequence` FROM `InstallExecuteSequence`'))
  $view.GetType().InvokeMember('Execute', 'InvokeMethod', $null, $view, $null) | Out-Null
  $seq = @{}
  while ($true) {
    $rec = $view.GetType().InvokeMember('Fetch', 'InvokeMethod', $null, $view, $null)
    if ($null -eq $rec) { break }
    $seq[$rec.GetType().InvokeMember('StringData', 'GetProperty', $null, $rec, @(1))] = [int]$rec.GetType().InvokeMember('StringData', 'GetProperty', $null, $rec, @(2))
  }
  $view.GetType().InvokeMember('Close', 'InvokeMethod', $null, $view, $null) | Out-Null
  Write-Host "InstallExecuteSequence of ${file}:"
  $seq.GetEnumerator() | Where-Object { $_.Value -gt 0 } | Sort-Object Value | ForEach-Object { Write-Host ('  {0,6} {1}' -f $_.Value, $_.Key) }
  foreach ($a in 'FirewallRestore', 'FirewallRemove', 'FirewallRollback', 'FirewallRepairRollback', 'FirewallInstall') {
    if (-not $seq.ContainsKey($a)) { throw "$file has no $a in InstallExecuteSequence" }
    if ($seq[$a] -le $seq['CostFinalize'] -or $seq[$a] -le $seq['InstallInitialize']) { throw "$file schedules $a at $($seq[$a]), before costing (Windows Installer error 2732)" }
  }
  if (-not ($seq['FirewallRestore'] -lt $seq['FirewallRemove'] -and $seq['FirewallRemove'] -lt $seq['RemoveFiles'])) { throw "$file schedules firewall removal outside InstallInitialize..RemoveFiles" }
  if (-not ($seq['InstallFiles'] -lt $seq['FirewallInstall'] -and $seq['FirewallInstall'] -lt $seq['InstallFinalize'])) { throw "$file schedules FirewallInstall outside InstallFiles..InstallFinalize" }
}
function Assert-Signed([string] $file) {
  if (-not $RequireSignatures) { return }
  $sig = Get-AuthenticodeSignature $file
  if ($sig.Status -ne 'Valid' -or $sig.SignerCertificate.Subject -notmatch '(^|,\s*)CN=Proudlock Technology LLC(,|$)' -or -not $sig.TimeStamperCertificate) {
    throw "Invalid publisher, signature or timestamp on $file : $($sig.Status)"
  }
}
function Assert-Payload([string] $dir, [string] $version) {
  foreach ($file in $files) {
    if (-not (Test-Path (Join-Path $dir $file))) { throw "Missing $file in $dir" }
    if ($RequireSignatures) {
      if ($file.EndsWith('.exe')) { Assert-Signed (Join-Path $dir $file) }
    }
  }
  $cli = Join-Path $dir 'ztg-tftp.exe'
  $reported = & $cli version
  if ($LASTEXITCODE -ne 0 -or $reported -notlike "ztg-tftp $version+*") { throw "CLI version: $reported" }
  $p = Start-Process (Join-Path $dir 'ZTGTFTP.exe') -PassThru
  try {
    $ready = $false
    $clock = [Diagnostics.Stopwatch]::StartNew()
    # The first WebView2 start on a fresh runner has taken more than 30 s on some
    # images (December 2026), so allow 90 s and log the time to see the trend.
    while ($clock.Elapsed.TotalSeconds -lt 90) {
      Start-Sleep -Milliseconds 500
      $p.Refresh()
      if ($p.HasExited) { throw "Desktop app exited: $($p.ExitCode)" }
      # Only the frontend sets this versioned title after calling the Go binding.
      if ($p.MainWindowTitle -like "ZTG TFTP $version+*") { $ready = $true; break }
    }
    if (-not $ready) {
      Write-Host "Window title: '$($p.MainWindowTitle)'"
      Get-Process msedgewebview2 -ErrorAction SilentlyContinue | Format-Table Id, StartTime, CPU, WorkingSet64 -AutoSize | Out-String | Write-Host
      throw "Desktop frontend did not become ready within $([int]$clock.Elapsed.TotalSeconds) s"
    }
    Write-Host ("ok: desktop frontend ready after {0:N1} s" -f $clock.Elapsed.TotalSeconds)
  } finally {
    if (-not $p.HasExited) { Stop-Process -Id $p.Id -Force; $p.WaitForExit() }
  }
}

function Assert-Firewall {
  $rules = @(Get-NetFirewallRule -DisplayName 'ZTG TFTP *{2082e148-404e-4a7c-8477-f7472143b644}' -ErrorAction SilentlyContinue)
  if ($rules.Count -ne 4) { throw "Expected four program rules (UDP for TFTP, TCP for FTP mode), found $($rules.Count)" }
  $protocols = @{ UDP = 0; TCP = 0 }
  foreach ($rule in $rules) {
    if ([int]$rule.Profile -ne 3 -or $rule.Direction -ne 'Inbound' -or $rule.Action -ne 'Allow') { throw 'Firewall scope is incorrect' }
    $protocol = ($rule | Get-NetFirewallPortFilter).Protocol
    if (-not $protocols.ContainsKey($protocol)) { throw "Firewall protocol is incorrect: $protocol" }
    $protocols[$protocol]++
    $program = ($rule | Get-NetFirewallApplicationFilter).Program
    if (-not $program.StartsWith($installDir + '\')) { throw "Unexpected firewall program $program" }
  }
  if ($protocols.UDP -ne 2 -or $protocols.TCP -ne 2) { throw 'Expected one UDP and one TCP rule per program' }
}
function Remove-PrivateFixture([string] $path) {
  # Reclaim each directory before enumerating its protected children. Bulk /t
  # cannot traverse owner-only subdirectories before their ACLs are repaired.
  & takeown.exe /f $path /a | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "Cannot reclaim test fixture $path" }
  & icacls.exe $path /grant '*S-1-5-32-544:F' /c | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "Cannot grant fixture cleanup rights $path" }
  $item = Get-Item -LiteralPath $path -Force
  if ($item.PSIsContainer) {
    foreach ($child in Get-ChildItem -LiteralPath $path -Force) { Remove-PrivateFixture $child.FullName }
  }
  Remove-Item -LiteralPath $path -Force
}
function Test-Service {
  $base = Join-Path $env:ProgramData ('ZTGTFTP-CI-' + [guid]::NewGuid())
  New-Item -ItemType Directory -Path "$base\images" -Force | Out-Null
  & icacls.exe $base /grant '*S-1-5-19:(OI)(CI)F' | Out-Null
  if ($LASTEXITCODE -ne 0) { throw 'Cannot grant LocalService access to test data' }
  Set-Content "$base\images\boot.txt" 'test data'
  $config = Join-Path $base 'config.json'
  @{root="$base\images";audit_dir="$base\audit";bind='127.0.0.1';port=49699;duration='1h';indefinite=$true;event_log=$true;upload="$base\drop";upload_max=1024;free_floor=1} | ConvertTo-Json | Set-Content $config
  $cli = Join-Path $installDir 'ztg-tftp.exe'
  $created = $false
  try {
    & $cli service install --config $config
    if ($LASTEXITCODE -ne 0) { throw 'Service installation failed' }
    $created = $true
    $since = Get-Date
    try { Start-Service ZTGTFTP -ErrorAction Stop }
    catch {
      # Start-Service gives no reason. Print what the service and the Service
      # Control Manager recorded, then fail as before.
      & sc.exe queryex ZTGTFTP
      & sc.exe qc ZTGTFTP
      Get-WinEvent -FilterHashtable @{LogName='Application'; ProviderName='ZTGTFTP'; StartTime=$since} -ErrorAction SilentlyContinue |
        Format-List TimeCreated, Id, LevelDisplayName, Message
      Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName='Service Control Manager'; StartTime=$since} -ErrorAction SilentlyContinue |
        Format-List TimeCreated, Id, LevelDisplayName, Message
      throw
    }
    $service = Get-Service ZTGTFTP
    $service.WaitForStatus('Running', [TimeSpan]::FromSeconds(15))
    & $cli get --port 49699 --timeout 1 --for 15s 127.0.0.1 boot.txt "$base\download.txt"
    if ($LASTEXITCODE -ne 0) { throw 'Windows service did not serve a file' }
    & $cli put --port 49699 --timeout 1 --for 15s 127.0.0.1 "$base\images\boot.txt" startup-config
    if ($LASTEXITCODE -ne 0) { throw 'LocalService upload failed' }
    # The runner is a different identity from LocalService. Read the audit (not
    # private receipts) to locate the committed payload, then prove read denial.
    $record = $null
    for ($i=0; $i -lt 30 -and -not $record; $i++) {
      Start-Sleep -Milliseconds 100
      foreach ($log in Get-ChildItem "$base\audit" -Filter audit.jsonl -Recurse) {
        foreach ($line in Get-Content $log.FullName) {
          if (-not $line) { continue }
          $entry = $line | ConvertFrom-Json
          if ($entry.op -eq 'write' -and $entry.result -eq 'complete') { $record=$entry }
        }
      }
    }
    if (-not $record -or -not $record.stored_as) { throw 'Service upload did not commit' }
    $payload = Join-Path "$base\drop" $record.stored_as
    $denied = $false
    try { [void][System.IO.File]::ReadAllBytes($payload) }
    catch { $denied = $_.Exception -is [UnauthorizedAccessException] -or $_.Exception.InnerException -is [UnauthorizedAccessException] }
    if (-not $denied) { throw 'Another identity could read the LocalService upload' }
    & sc.exe control ZTGTFTP 6 | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'SCM configuration reload failed' }
  } finally {
    if ($created) {
      Stop-Service ZTGTFTP -ErrorAction SilentlyContinue
      (Get-Service ZTGTFTP).WaitForStatus('Stopped', [TimeSpan]::FromSeconds(15))
      & $cli service remove
      if ($LASTEXITCODE -ne 0) { throw 'Service removal failed' }
    }
    # Restore administrator ownership only during teardown of this disposable
    # fixture; ordinary reads above must respect the service's protected DACL.
    Remove-PrivateFixture $base
  }
}

# Provision the test runner if necessary, never from inside the MSI.
$runtime = 'HKLM:\SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}'
if (-not (Get-ItemProperty $runtime -ErrorAction SilentlyContinue).pv) {
  $bootstrapper = Join-Path $env:RUNNER_TEMP 'MicrosoftEdgeWebview2Setup.exe'
  Invoke-WebRequest 'https://go.microsoft.com/fwlink/p/?LinkId=2124703' -OutFile $bootstrapper
  $sig = Get-AuthenticodeSignature $bootstrapper
  if ($sig.Status -ne 'Valid' -or $sig.SignerCertificate.Subject -notlike '*O=Microsoft Corporation*') { throw 'Invalid Microsoft WebView2 bootstrapper signature' }
  $p = Start-Process $bootstrapper -ArgumentList @('/silent', '/install') -Wait -PassThru
  if ($p.ExitCode -ne 0) { throw "WebView2 setup exited $($p.ExitCode)" }
}

Assert-Signed $Msi
Assert-MsiSequence $Msi
if ($UpgradeMsi) { Assert-MsiSequence $UpgradeMsi }
Expand-Archive -Path $Portable -DestinationPath $unpack -Force
Assert-Payload $unpack $Version
# Exercise the exact elevated helper directly so netsh diagnostics remain visible.
Start-Service MpsSvc
& (Join-Path $unpack 'ztg-tftp.exe') firewall install
if ($LASTEXITCODE -ne 0) { throw 'Portable firewall helper preflight failed' }
& (Join-Path $unpack 'ztg-tftp.exe') firewall remove
if ($LASTEXITCODE -ne 0) { throw 'Portable firewall cleanup failed' }
if (Test-Path $installDir) { throw 'TFTP is already installed on this test runner' }
$installed = $false
$currentMsi = $Msi
$cleanupFailed = $false
try {
  Run-Msi $Msi '/i'
  $installed = $true
  if (-not (Test-Path $shortcut)) { throw 'All-users Start menu shortcut missing' }
  Assert-Payload $installDir $Version
  foreach ($file in $files) {
    if ((Get-FileHash (Join-Path $unpack $file)).Hash -ne (Get-FileHash (Join-Path $installDir $file)).Hash) {
      throw "MSI and portable payload differ: $file"
    }
  }
  Assert-Firewall
  Test-Service
  # Reinstall/repair must keep the installation working.
  Run-Msi $Msi '/fa'
  Assert-Payload $installDir $Version
  if ($UpgradeMsi) {
    Run-Msi $UpgradeMsi '/i'
    $currentMsi = $UpgradeMsi
    Assert-Firewall
    Assert-Payload $installDir $Version
    Run-Msi $Msi '/i' 1603 # downgrade is refused
  }
} finally {
  # A failure here must not replace the lifecycle error that brought us here.
  if ($installed) {
    try { Run-Msi $currentMsi '/x' }
    catch { Write-Warning "cleanup uninstall failed: $($_.Exception.Message)"; $cleanupFailed = $true }
  }
  Remove-Item $unpack -Recurse -Force
}
if ($cleanupFailed) { throw 'Final uninstall failed (see warning and uploaded msiexec logs)' }
foreach ($file in $files) {
  if (Test-Path (Join-Path $installDir $file)) { throw "Uninstall left $file behind" }
}
if (Test-Path $shortcut) { throw 'Uninstall left the shortcut behind' }
if (@(Get-NetFirewallRule -DisplayName 'ZTG TFTP *{2082e148-404e-4a7c-8477-f7472143b644}' -ErrorAction SilentlyContinue).Count -ne 0) { throw 'Uninstall left firewall rules' }
if (Test-Path 'HKLM:\Software\ZTG\TFTP') { throw 'Uninstall left TFTP registry entries behind' }
Write-Host 'TFTP portable, install, launch, repair, upgrade/downgrade and uninstall checks passed.'
