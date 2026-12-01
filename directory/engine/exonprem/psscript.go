package exonprem

// EnableRemoteMailboxScript is the fixed script dirsync.PowerShellRunner runs
// for EnableRemoteMailbox (design 8.2a, runbook 4.3). Nothing is ever spliced
// into it: it reads one JSON object from standard input (operation, server,
// model, user, domain, password, identity, remoteRoutingAddress,
// domainController), builds a PSCredential, clears the plain text, and passes
// identity and address to the cmdlets only as parameter values. The result is
// one compressed JSON object on standard output, or {"error":"message"}.
//
// Model hybrid-server (B): a remote PowerShell session to the Exchange server
// as the signed-in account with Kerberos, importing only Get-RemoteMailbox and
// Enable-RemoteMailbox:
//
//	New-PSSession -ConfigurationName Microsoft.Exchange -ConnectionUri http://<FQDN>/PowerShell/ -Authentication Kerberos -Credential $cred
//	Import-PSSession $Session -DisableNameChecking
//	https://learn.microsoft.com/en-us/powershell/exchange/connect-to-exchange-servers-using-remote-powershell
//
// ("the session is encrypted by the Kerberos token in the payload", so http is
// the documented scheme.)
//
// Model hybrid-tools (C): Invoke-Command -Authentication Kerberos to the host
// with the Exchange Server 2019 CU12 or later management tools, which loads
// the Recipient Management snap-in in that session ("Add-PSSnapin
// *RecipientManagement"; the account must be a domain admin or a member of
// the Recipient Management EMT group that Add-PermissionForEMT.ps1 creates):
// https://learn.microsoft.com/en-us/exchange/manage-hybrid-exchange-recipients-with-management-tools
// Never CredSSP.
//
// Cmdlets: Enable-RemoteMailbox -Identity -RemoteRoutingAddress [-DomainController]
// https://learn.microsoft.com/en-us/powershell/module/exchange/enable-remotemailbox
// and Get-RemoteMailbox -Identity [-DomainController]
// https://learn.microsoft.com/en-us/powershell/module/exchange/get-remotemailbox
//
// The step is idempotent: a user who already has a remote mailbox is not
// enabled again, and the existing mailbox is reported (alreadyEnabled) so the
// caller can compare its routing address.
const EnableRemoteMailboxScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding -ArgumentList $false
$code = 0
$sec = $null
$cred = $null
$session = $null
$step = {
  param($p)
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'
  if ($p.snapIn) {
    Add-PSSnapin -Name '*RecipientManagement'
    if (-not (Get-Command -Name Enable-RemoteMailbox -ErrorAction SilentlyContinue)) {
      throw 'The Exchange Recipient Management snap-in is not available on this host: install the Exchange Server 2019 CU12 or later management tools.'
    }
  }
  $dc = @{}
  if ($p.domainController) { $dc['DomainController'] = $p.domainController }
  $already = $true
  $m = @(Get-RemoteMailbox -Identity $p.identity -ErrorAction SilentlyContinue @dc)
  if ($m.Count -eq 0) {
    $already = $false
    $null = Enable-RemoteMailbox -Identity $p.identity -RemoteRoutingAddress $p.remoteRoutingAddress @dc
    $m = @(Get-RemoteMailbox -Identity $p.identity @dc)
  }
  if ($m.Count -ne 1) { throw 'Get-RemoteMailbox did not return exactly one remote mailbox for the user.' }
  ConvertTo-Json -Compress -InputObject ([ordered]@{
    distinguishedName = [string]$m[0].DistinguishedName
    userPrincipalName = [string]$m[0].UserPrincipalName
    remoteRoutingAddress = [string]$m[0].RemoteRoutingAddress
    primarySmtpAddress = [string]$m[0].PrimarySmtpAddress
    recipientTypeDetails = [string]$m[0].RecipientTypeDetails
    alreadyEnabled = $already
  })
}
try {
  $raw = [Console]::In.ReadToEnd()
  $in = ConvertFrom-Json -InputObject $raw
  Remove-Variable -Name raw
  if ([string]$in.operation -ne 'enable-remote-mailbox') { throw 'The script received input for another operation.' }
  $server = [string]$in.server
  $model = [string]$in.model
  $p = @{
    identity = [string]$in.identity
    remoteRoutingAddress = [string]$in.remoteRoutingAddress
    domainController = [string]$in.domainController
    snapIn = $false
  }
  $user = [string]$in.user
  if ([string]$in.domain) { $user = [string]$in.domain + '\' + $user }
  $sec = ConvertTo-SecureString -String ([string]$in.password) -AsPlainText -Force
  $in.password = $null
  Remove-Variable -Name in
  $cred = New-Object System.Management.Automation.PSCredential -ArgumentList $user, $sec
  if ($model -eq 'hybrid-server') {
    $session = New-PSSession -ConfigurationName Microsoft.Exchange -ConnectionUri ('http://' + $server + '/PowerShell/') -Authentication Kerberos -Credential $cred
    $null = Import-PSSession -Session $session -CommandName 'Get-RemoteMailbox', 'Enable-RemoteMailbox' -DisableNameChecking -AllowClobber
    $r = @(& $step $p)
  } elseif ($model -eq 'hybrid-tools') {
    $p.snapIn = $true
    $r = @(Invoke-Command -ComputerName $server -Credential $cred -Authentication Kerberos -ErrorAction Stop -ScriptBlock $step -ArgumentList $p)
  } else {
    throw 'This mailbox model has no on-premises Exchange step.'
  }
  if ($r.Count -eq 0) { throw 'The Exchange step returned no result.' }
  [Console]::Out.Write([string]$r[-1])
} catch {
  $code = 1
  [Console]::Out.Write((ConvertTo-Json -InputObject @{ error = [string]$_.Exception.Message } -Compress))
} finally {
  if ($null -ne $session) { Remove-PSSession -Session $session -ErrorAction SilentlyContinue }
  $cred = $null
  if ($null -ne $sec) { $sec.Dispose() }
  [Console]::Out.Flush()
}
exit $code
`

// opEnable is the operation the script accepts.
const opEnable = "enable-remote-mailbox"
