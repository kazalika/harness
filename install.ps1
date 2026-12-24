#Requires -Version 5.1
[CmdletBinding()]
param(
    [string]$Version = $(if ($env:HARNESS_VERSION) { $env:HARNESS_VERSION } else { 'latest' }),
    [string]$InstallDir = $(if ($env:HARNESS_INSTALL_DIR) { $env:HARNESS_INSTALL_DIR } else { '' }),
    [switch]$FromSource,
    [switch]$SkipInit,
    [switch]$DryRun,
    [string]$LocalReleaseDir = ''
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

function Fail-Harness {
    param([Parameter(Mandatory = $true)][string]$Message)
    Write-Error "harness: $Message" -ErrorAction Continue
    exit 1
}

function Get-HarnessArch {
    $rawArch = ''
    try {
        $rawArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
    } catch {
        $rawArch = $env:PROCESSOR_ARCHITECTURE
    }
    switch -Regex ($rawArch) {
        '^(X64|AMD64)$' { return 'amd64' }
        '^ARM64$'       { return 'arm64' }
        default         { Fail-Harness "Unsupported architecture: $rawArch" }
    }
}

function Resolve-HarnessInstallDir {
    param([string]$Requested)
    if ([string]::IsNullOrWhiteSpace($Requested)) {
        if ([string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) {
            Fail-Harness 'LOCALAPPDATA is not set; pass -InstallDir explicitly'
        }
        return (Join-Path $env:LOCALAPPDATA 'Harness\bin')
    }
    if ([System.IO.Path]::IsPathRooted($Requested)) {
        return [System.IO.Path]::GetFullPath($Requested)
    }
    return [System.IO.Path]::GetFullPath((Join-Path (Get-Location).Path $Requested))
}

function Invoke-HarnessHttpsDownload {
    param(
        [Parameter(Mandatory = $true)][string]$Uri,
        [Parameter(Mandatory = $true)][string]$OutFile
    )
    $parsed = $null
    if (-not [System.Uri]::TryCreate($Uri, [System.UriKind]::Absolute, [ref]$parsed) -or $parsed.Scheme -ne 'https') {
        Fail-Harness "HTTPS is required for release downloads: $Uri"
    }
    try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    } catch {
        # PowerShell 7+ on modern .NET manages TLS 1.2/1.3 automatically.
    }
    $invokeParams = @{
        Uri             = $Uri
        OutFile         = $OutFile
        UseBasicParsing = $true
        MaximumRedirection = 5
    }
    Invoke-WebRequest @invokeParams | Out-Null
}

function Test-HarnessChecksum {
    param(
        [Parameter(Mandatory = $true)][string]$ManifestPath,
        [Parameter(Mandatory = $true)][string]$AssetName,
        [Parameter(Mandatory = $true)][string]$BinaryPath
    )
    if (-not (Test-Path -LiteralPath $ManifestPath -PathType Leaf)) {
        Fail-Harness "Missing SHA256SUMS manifest"
    }
    $lines = Get-Content -LiteralPath $ManifestPath -ErrorAction Stop
    $matchCount = 0
    $expected = ''
    foreach ($rawLine in $lines) {
        $line = $rawLine.TrimEnd("`r")
        if ([string]::IsNullOrEmpty($line)) {
            continue
        }
        if ($line -cmatch '^([0-9a-f]{64})  (.+)$') {
            $hash = $Matches[1]
            $file = $Matches[2]
            if ($file -ceq $AssetName) {
                $matchCount++
                $expected = $hash
            }
        } elseif ($line -match ([regex]::Escape($AssetName))) {
            Fail-Harness "Invalid SHA256SUMS entry for $AssetName"
        }
    }
    if ($matchCount -ne 1 -or $expected.Length -ne 64) {
        Fail-Harness "Invalid or missing SHA256SUMS entry for $AssetName"
    }
    $actual = (Get-FileHash -LiteralPath $BinaryPath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -cne $expected) {
        Fail-Harness "SHA-256 mismatch for $AssetName"
    }
}

function Build-HarnessFromSource {
    param(
        [Parameter(Mandatory = $true)][string]$TempRoot,
        [Parameter(Mandatory = $true)][string]$TargetVersion,
        [Parameter(Mandatory = $true)][string]$OutBinary
    )
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        Fail-Harness 'Go 1.22+ is required to build Harness from source'
    }
    $srcDir = ''
    if ($PSScriptRoot -and $TargetVersion -eq 'latest') {
        $modPath = Join-Path $PSScriptRoot 'go.mod'
        $cmdPath = Join-Path $PSScriptRoot 'cmd\harness'
        if ((Test-Path -LiteralPath $modPath -PathType Leaf) -and (Test-Path -LiteralPath $cmdPath -PathType Container)) {
            $srcDir = $PSScriptRoot
        }
    }
    if ([string]::IsNullOrEmpty($srcDir)) {
        if (-not (Get-Command git -ErrorAction SilentlyContinue)) {
            Fail-Harness 'git is required to clone Harness source'
        }
        $srcDir = Join-Path $TempRoot 'src'
        $ref = if ($TargetVersion -eq 'latest') { 'main' } else { $TargetVersion }
        & git clone --depth 1 --branch $ref https://github.com/kazalika/harness.git $srcDir
        if ($LASTEXITCODE -ne 0) {
            Fail-Harness "git clone failed for ref $ref"
        }
    }
    Push-Location -LiteralPath $srcDir
    $prevGoWork = $env:GOWORK
    $prevCgo = $env:CGO_ENABLED
    try {
        $env:GOWORK = 'off'
        $env:CGO_ENABLED = '0'
        & go build -trimpath -buildvcs=false '-ldflags=-s -w' -o $OutBinary ./cmd/harness
        if ($LASTEXITCODE -ne 0) {
            Fail-Harness 'go build failed'
        }
    } finally {
        $env:GOWORK = $prevGoWork
        $env:CGO_ENABLED = $prevCgo
        Pop-Location
    }
}

function Install-HarnessAtomic {
    param(
        [Parameter(Mandatory = $true)][string]$SourceBinary,
        [Parameter(Mandatory = $true)][string]$Dir
    )
    New-Item -ItemType Directory -Path $Dir -Force | Out-Null
    $targetPath = Join-Path $Dir 'harness.exe'
    if (Test-Path -LiteralPath $targetPath -PathType Container) {
        Fail-Harness "$targetPath is a directory"
    }
    $stagePath = Join-Path $Dir ('.harness.' + [Guid]::NewGuid().ToString('N') + '.tmp.exe')
    $backupPath = "$targetPath.old.$PID." + [Guid]::NewGuid().ToString('N').Substring(0, 8)
    try {
        Copy-Item -LiteralPath $SourceBinary -Destination $stagePath -Force
        try {
            Move-Item -LiteralPath $stagePath -Destination $targetPath -Force -ErrorAction Stop
        } catch {
            if (-not (Test-Path -LiteralPath $targetPath -PathType Leaf)) {
                throw
            }
            # If harness.exe is currently running on Windows, rename it aside before moving the new binary into place.
            if (Test-Path -LiteralPath $backupPath -PathType Leaf) {
                Remove-Item -LiteralPath $backupPath -Force -ErrorAction SilentlyContinue
            }
            Move-Item -LiteralPath $targetPath -Destination $backupPath -Force -ErrorAction Stop
            try {
                Move-Item -LiteralPath $stagePath -Destination $targetPath -Force -ErrorAction Stop
            } catch {
                Move-Item -LiteralPath $backupPath -Destination $targetPath -Force -ErrorAction SilentlyContinue
                throw
            }
            Remove-Item -LiteralPath $backupPath -Force -ErrorAction SilentlyContinue
        }
    } finally {
        if (Test-Path -LiteralPath $stagePath -PathType Leaf) {
            Remove-Item -LiteralPath $stagePath -Force -ErrorAction SilentlyContinue
        }
    }
    return $targetPath
}

if ($Version -ne 'latest' -and $Version -cnotmatch '^v[0-9][A-Za-z0-9._+-]*$') {
    Fail-Harness "Invalid Version '$Version': expected 'latest' or a v-prefixed release tag"
}

$arch = Get-HarnessArch
$asset = "harness-windows-$arch.exe"
$resolvedDir = Resolve-HarnessInstallDir -Requested $InstallDir
$targetBinary = Join-Path $resolvedDir 'harness.exe'
$releaseBase = if ($Version -eq 'latest') {
    'https://github.com/kazalika/harness/releases/latest/download'
} else {
    "https://github.com/kazalika/harness/releases/download/$Version"
}

if ($DryRun) {
    Write-Output "Dry run:"
    Write-Output "  Version:    $Version"
    Write-Output "  Asset:      $asset"
    if (-not [string]::IsNullOrWhiteSpace($LocalReleaseDir)) {
        Write-Output "  Source:     local ($LocalReleaseDir)"
    } elseif ($FromSource) {
        Write-Output "  Source:     go build from source"
    } else {
        Write-Output "  Source:     $releaseBase/$asset"
    }
    Write-Output "  Target:     $targetBinary"
    exit 0
}

$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('harness-install-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tempRoot -Force | Out-Null

try {
    $downloadedBin = Join-Path $tempRoot $asset
    $manifestPath = Join-Path $tempRoot 'SHA256SUMS'

    if ($FromSource) {
        Build-HarnessFromSource -TempRoot $tempRoot -TargetVersion $Version -OutBinary $downloadedBin
    } elseif (-not [string]::IsNullOrWhiteSpace($LocalReleaseDir)) {
        $localAsset = Join-Path $LocalReleaseDir $asset
        $localManifest = Join-Path $LocalReleaseDir 'SHA256SUMS'
        if (-not (Test-Path -LiteralPath $localAsset -PathType Leaf)) {
            Fail-Harness "Local release asset not found: $localAsset"
        }
        if (-not (Test-Path -LiteralPath $localManifest -PathType Leaf)) {
            Fail-Harness "Local SHA256SUMS not found: $localManifest"
        }
        Copy-Item -LiteralPath $localAsset -Destination $downloadedBin -Force
        Copy-Item -LiteralPath $localManifest -Destination $manifestPath -Force
        Test-HarnessChecksum -ManifestPath $manifestPath -AssetName $asset -BinaryPath $downloadedBin
    } else {
        $downloaded = $false
        try {
            Invoke-HarnessHttpsDownload -Uri "$releaseBase/$asset" -OutFile $downloadedBin
            $downloaded = $true
        } catch {
            Write-Warning 'Release unavailable, building from source'
            if (Test-Path -LiteralPath $downloadedBin -PathType Leaf) {
                Remove-Item -LiteralPath $downloadedBin -Force -ErrorAction SilentlyContinue
            }
            Build-HarnessFromSource -TempRoot $tempRoot -TargetVersion $Version -OutBinary $downloadedBin
        }
        if ($downloaded) {
            try {
                Invoke-HarnessHttpsDownload -Uri "$releaseBase/SHA256SUMS" -OutFile $manifestPath
            } catch {
                Fail-Harness 'Cannot download SHA256SUMS'
            }
            Test-HarnessChecksum -ManifestPath $manifestPath -AssetName $asset -BinaryPath $downloadedBin
        }
    }

    $installedPath = Install-HarnessAtomic -SourceBinary $downloadedBin -Dir $resolvedDir
    Write-Output "Installed $installedPath"

    $skipInitFlag = $SkipInit.IsPresent -or ($env:HARNESS_SKIP_INIT -eq '1')
    if (-not $skipInitFlag) {
        & $installedPath init
        if ($LASTEXITCODE -ne 0) {
            Fail-Harness 'harness init failed'
        }
    }

    $pathEntries = @()
    if ($env:PATH) {
        $pathEntries = $env:PATH -split ';' | ForEach-Object { $_.Trim().TrimEnd('\') }
    }
    $normalizedDir = $resolvedDir.TrimEnd('\')
    if ($pathEntries -notcontains $normalizedDir) {
        Write-Output "Add this directory to PATH: $resolvedDir"
    }
    Write-Output "Next steps:"
    Write-Output "  harness doctor"
    Write-Output "  harness ui"
} finally {
    if (Test-Path -LiteralPath $tempRoot) {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}
