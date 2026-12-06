param(
 [string]$NightlyRef,
 [string]$OutputWorktree,
 [switch]$Installer,
 [switch]$TestOnly
)
$ErrorActionPreference='Stop'
$OverlayCommits=@('c09dc19c42766b51de768fe64a83120e5a8eaa2f','9c994970b035f32e453b0e89b01b7cad22bbabcf')
$root=(Resolve-Path (Join-Path $PSScriptRoot '..')).Path
function Run([string]$exe,[string[]]$arguments){
 & $exe @arguments
 if($LASTEXITCODE -ne 0){throw "$exe failed (exit $LASTEXITCODE): $($arguments -join ' ')"}
}
if($NightlyRef){
 if(!$OutputWorktree){throw '-OutputWorktree is required for nightly ports.'}
 if(Test-Path $OutputWorktree){throw 'Output worktree already exists; use a new directory.'}
 $pin=(& git -C $root rev-parse --verify "$NightlyRef^{commit}")
 if($LASTEXITCODE -ne 0){throw 'Nightly source ref is not available; fetch the verified source first.'}
 Run git @('-C',$root,'worktree','add','--detach',$OutputWorktree,$pin.Trim())
 $root=(Resolve-Path $OutputWorktree).Path
 # Cherry-pick applies the full source patch, preserving the new nightly base.
 # Conflicts are retained for operator review; never continue on a failed pick.
 Run git (@('-C',$root,'cherry-pick') + $OverlayCommits)
}
if((& git -C $root status --porcelain --untracked-files=normal)){throw 'Use a clean source checkout or resolve and commit the nightly port first.'}
if($Installer -and $TestOnly){throw '-Installer and -TestOnly are mutually exclusive.'}
# Isolate test data; the production app is neither stopped nor started.
$testRoot=Join-Path ([System.IO.Path]::GetTempPath()) ("mtech-ao-build-"+[guid]::NewGuid())
New-Item -ItemType Directory $testRoot | Out-Null
$oldData=$env:AO_DATA_DIR;$oldCodex=$env:CODEX_HOME
$oldTeams=$env:VITE_AO_TEAMS
$oldOpenAI=$env:OPENAI_API_KEY;$oldAnthropic=$env:ANTHROPIC_API_KEY
try{
 $env:AO_DATA_DIR=Join-Path $testRoot 'ao-data'
 $env:CODEX_HOME=Join-Path $testRoot 'codex'
 $env:VITE_AO_TEAMS='off'
 Remove-Item Env:OPENAI_API_KEY,Env:ANTHROPIC_API_KEY -ErrorAction SilentlyContinue
 Push-Location (Join-Path $root 'backend')
 try{
  Run go @('test','-count=1','-p','2','./internal/daemon','./internal/service/campaign','./internal/httpd','-run','Test(Mjobs|Campaign|Adoption|Adopted|NativeGoalWitness)')
  Run go @('run','./cmd/genspec','-out','internal/httpd/apispec/openapi.yaml')
 }finally{Pop-Location}
 Push-Location (Join-Path $root 'frontend')
 try{
  Run npm.cmd @('ci')
  Run npm.cmd @('--prefix',(Join-Path $root 'packages/product-ui'),'ci')
  Run npm.cmd @('run','api:ts')
  Run npm.cmd @('test','--','src/renderer/components/CampaignPanel.test.tsx','src/renderer/lib/campaign-panel-client.test.ts','src/renderer/components/SessionsBoard.test.tsx')
  if(!$TestOnly){
   if($Installer){Run npm.cmd @('run','make')}else{Run npm.cmd @('run','package')}
  }
 }finally{Pop-Location}
 Write-Host "Source: $root"
 Write-Host "Build/test gate passed. Review generated schema changes and artifacts; no live installation was performed."
}finally{
 $env:AO_DATA_DIR=$oldData;$env:CODEX_HOME=$oldCodex;$env:VITE_AO_TEAMS=$oldTeams
 $env:OPENAI_API_KEY=$oldOpenAI;$env:ANTHROPIC_API_KEY=$oldAnthropic
 # Retain test directory for diagnostics; it contains only isolated test data.
}