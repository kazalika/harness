# Offline Windows release installation tests. Run from the repository root.
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$repoRoot = (Get-Location).Path
$installer = Join-Path $repoRoot 'install.ps1'
if (-not (Test-Path -LiteralPath $installer -PathType Leaf)) {
    throw "install.ps1 not found at $installer"
}

$arch = 'amd64'
try {
    if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() -eq 'Arm64') {
        $arch = 'arm64'
    }
} catch {}
$asset = "harness-windows-$arch.exe"

$tmp = Join-Path ([System.IO.Path]::GetTempPath()) ('harness-ps-test-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp -Force | Out-Null

try {
    $releaseDir = Join-Path $tmp 'release'
    $installDir = Join-Path $tmp 'test bin'
    New-Item -ItemType Directory -Path $releaseDir -Force | Out-Null

    # 1. Dry-run succeeds without touching InstallDir.
    & $installer -DryRun -Version v0.4.0 -InstallDir $installDir -LocalReleaseDir $releaseDir | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'DryRun exited non-zero' }
    if (Test-Path -LiteralPath $installDir) { throw 'DryRun created InstallDir' }

    # 2. Valid offline release asset + SHA256SUMS installs atomically.
    $assetPath = Join-Path $releaseDir $asset
    $manifestPath = Join-Path $releaseDir 'SHA256SUMS'
    $originalBytes = [System.Text.Encoding]::ASCII.GetBytes("fake-harness-binary-v1`n")
    [System.IO.File]::WriteAllBytes($assetPath, $originalBytes)
    $hash = (Get-FileHash -LiteralPath $assetPath -Algorithm SHA256).Hash.ToLowerInvariant()
    [System.IO.File]::WriteAllText($manifestPath, "$hash  $asset`n")

    & $installer -Version v0.4.0 -InstallDir $installDir -LocalReleaseDir $releaseDir -SkipInit | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Valid install failed' }
    $target = Join-Path $installDir 'harness.exe'
    if (-not (Test-Path -LiteralPath $target -PathType Leaf)) { throw 'Target harness.exe missing' }
    $installedBytes = [System.IO.File]::ReadAllBytes($target)
    if ([System.Convert]::ToBase64String($installedBytes) -ne [System.Convert]::ToBase64String($originalBytes)) {
        throw 'Installed binary bytes mismatch'
    }

    # 3. Tampered binary, duplicate checksum, and missing checksum MUST fail without altering target.
    $tamperedBytes = [System.Text.Encoding]::ASCII.GetBytes("tampered-binary`n")
    [System.IO.File]::WriteAllBytes($assetPath, $tamperedBytes)
    $tamperedHash = (Get-FileHash -LiteralPath $assetPath -Algorithm SHA256).Hash.ToLowerInvariant()

    $psExe = if (Get-Command pwsh -ErrorAction SilentlyContinue) { 'pwsh' } else { 'powershell' }

    foreach ($scenario in @('mismatch', 'duplicate', 'missing')) {
        switch ($scenario) {
            'duplicate' {
                [System.IO.File]::WriteAllText($manifestPath, "$tamperedHash  $asset`n$tamperedHash  $asset`n")
            }
            'missing' {
                [System.IO.File]::WriteAllText($manifestPath, '')
            }
        }
        $failed = $false
        try {
            & $psExe -NoProfile -ExecutionPolicy Bypass -File $installer -Version v0.4.0 -InstallDir $installDir -LocalReleaseDir $releaseDir -SkipInit 2>$null | Out-Null
            if ($LASTEXITCODE -ne 0) { $failed = $true }
        } catch {
            $failed = $true
        }
        if (-not $failed) {
            throw "Scenario '$scenario' unexpectedly succeeded"
        }
        $afterBytes = [System.IO.File]::ReadAllBytes($target)
        if ([System.Convert]::ToBase64String($afterBytes) -ne [System.Convert]::ToBase64String($originalBytes)) {
            throw "Scenario '$scenario' modified existing target binary"
        }
    }
    Write-Output 'install.ps1 offline verification passed'
} finally {
    if (Test-Path -LiteralPath $tmp) {
        Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}
